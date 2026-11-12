package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/carlos-sarmiento/ontzi/internal/lifecycle"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// warmGate is the warm-disk phase (docs/warm-disks.md): create a disk, fill it
// from one VM, release to seal it, copy it into a second VM, and check the copy
// is a reflink that costs the pool next to nothing. It runs on the real host
// filesystem, so it is the check for FICLONE and FIEMAP on /var/lib.
func warmGate(ctx context.Context, m *lifecycle.Manager, st *store.Store, rt *runtime.Host, dataDir, listen string, proxyHost ssh.PublicKey, caller lifecycle.Caller, base lifecycle.CreateRequest) error {
	d := step("warm: create disk")
	disk, err := m.CreateDisk(ctx, caller, "gate-warm", 20, "/warm")
	if err = d(err); err != nil {
		return err
	}
	defer func() {
		d := step("warm: delete disk")
		err := m.DeleteDisk(ctx, caller, disk.ID)
		fmt.Println(d(err))
	}()

	boot := func(mode string) (*lifecycle.Issued, *ssh.Client, error) {
		req := base
		req.Disks = []lifecycle.DiskSpec{{ID: disk.ID, Mode: mode}}
		iss, err := m.Create(ctx, caller, req)
		if err != nil {
			return nil, nil, err
		}
		claim, err := m.TakeTransfer(ctx, caller.SessionID, caller.Agent, iss.Handle)
		if err != nil {
			return iss, nil, err
		}
		key := claim.Data
		if err := claim.Confirm(ctx); err != nil {
			return iss, nil, err
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return iss, nil, err
		}
		c, err := ssh.Dial("tcp", listen, &ssh.ClientConfig{User: runtime.GuestUser, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.FixedHostKey(proxyHost), Timeout: 10 * time.Second})
		return iss, c, err
	}
	run := func(c *ssh.Client, cmd string) (string, error) {
		s, err := c.NewSession()
		if err != nil {
			return "", err
		}
		defer s.Close()
		var o, e bytes.Buffer
		s.Stdout, s.Stderr = &o, &e
		err = s.Run(cmd)
		return strings.TrimSpace(o.String() + e.String()), err
	}
	destroy := func(id string) {
		m.Destroy(ctx, id)
	}
	v1 := filepath.Join(dataDir, "disks", disk.ID, "v1.img")
	measure := func(label string, iss *lifecycle.Issued) {
		if iss == nil || len(iss.Disks) == 0 {
			return
		}
		cp := filepath.Join(dataDir, "containers", iss.ID, fmt.Sprintf("disk-%d.img", iss.Disks[0].Slot))
		cu, e1 := rt.UnsharedBytes(cp)
		vu, e2 := rt.UnsharedBytes(v1)
		ca, _ := rt.DiskAllocatedBytes(cp)
		fmt.Printf("   [%s] copy unshared=%d MiB allocated=%d MiB (%v) | v1 unshared=%d MiB (%v)\n", label, cu>>20, ca>>20, e1, vu>>20, e2)
	}

	// Fill.
	d = step("warm: fill VM mounts the disk read-write and writes 2 GiB")
	a, ca, err := boot(store.DiskModeFill)
	if a != nil {
		defer destroy(a.ID)
	}
	if err == nil {
		defer ca.Close()
		var out string
		out, err = run(ca, "findmnt -no FSTYPE,OPTIONS /warm && sudo chown build:build /warm && echo warm-v1 > /warm/marker && dd if=/dev/urandom of=/warm/blob bs=1M count=2048 status=none && sync && sha256sum /warm/blob | cut -c1-16")
		fmt.Printf("   %s\n", strings.ReplaceAll(out, "\n", " | "))
		if err == nil && !strings.Contains(out, "rw") {
			err = fmt.Errorf("fill not mounted rw: %q", out)
		}
	}
	if err = d(err); err != nil {
		return err
	}
	sum, err := run(ca, "sha256sum /warm/blob | cut -c1-16")
	if err == nil && len(sum) != 16 {
		err = fmt.Errorf("blob hash %q", sum)
	}
	if err != nil {
		return fmt.Errorf("warm: hash the filled blob: %w", err)
	}

	d = step("warm: release seals v1")
	if _, err = m.Release(ctx, caller, a.ID); err == nil {
		for i := 0; i < 180; i++ {
			cur, derr := st.Disk(ctx, disk.ID)
			if derr != nil {
				err = derr
				break
			}
			disk = cur
			if disk.State == store.DiskReady && disk.Version == 1 {
				break
			}
			time.Sleep(time.Second)
		}
		if err == nil && (disk.State != store.DiskReady || disk.Version != 1) {
			err = fmt.Errorf("disk %s v%d after release", disk.State, disk.Version)
		}
	}
	if err = d(err); err != nil {
		return err
	}
	if alloc, e := rt.DiskAllocatedBytes(v1); e == nil {
		fmt.Printf("   v1 allocated %d MiB\n", alloc>>20)
	}

	// Copy.
	start := time.Now()
	d = step("warm: copy VM sees v1 read-write on its own copy")
	b, cb, err := boot(store.DiskModeCopy)
	if b != nil {
		defer destroy(b.ID)
	}
	if err == nil {
		defer cb.Close()
		fmt.Printf("   create with copy took %s\n", time.Since(start).Round(time.Millisecond))
		measure("booted, before write", b)
		var out string
		out, err = run(cb, "cat /warm/marker; sha256sum /warm/blob | cut -c1-16; echo copy-write > /warm/scratch && echo wrote")
		fmt.Printf("   %s\n", strings.ReplaceAll(out, "\n", " | "))
		if want := "warm-v1\n" + sum + "\nwrote"; err == nil && out != want {
			err = fmt.Errorf("copy contents %q, want marker and blob %s", out, sum)
		}
	}
	if err = d(err); err != nil {
		return err
	}

	measure("after write", b)
	d = step("warm: copy is a reflink and costs the pool next to nothing")
	evs, err := st.Events(ctx, b.ID)
	reflink := false
	for _, e := range evs {
		if e.Kind == "disk_copy" {
			reflink, _ = e.Detail["reflink"].(bool)
		}
	}
	slot := b.Disks[0].Slot
	cp := filepath.Join(dataDir, "containers", b.ID, fmt.Sprintf("disk-%d.img", slot))
	unshared, uerr := rt.UnsharedBytes(cp)
	fmt.Printf("   reflink=%v unshared=%d MiB\n", reflink, unshared>>20)
	if err == nil {
		switch {
		case uerr != nil:
			err = uerr
		case !reflink:
			err = fmt.Errorf("copy fell back to a sparse copy (no FICLONE on %s)", dataDir)
		case unshared > 256<<20:
			err = fmt.Errorf("copy has %d MiB unshared, want under 256", unshared>>20)
		}
	}
	return d(err)
}
