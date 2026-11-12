// Command ontzi-gate runs the Phase 1 gate on the build host: the real runtime
// (ontzi-containerd, Kata, CNI, loop disk, guest image) driven by the real
// lifecycle and SSH proxy, without Nebartva. Run as root with a config whose
// data_dir is a scratch directory; it never touches another container.
//
//	ontzi-gate -config gate.yaml [-make-check-repo DIR]
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/carlos-sarmiento/ontzi/internal/config"
	"github.com/carlos-sarmiento/ontzi/internal/keys"
	"github.com/carlos-sarmiento/ontzi/internal/lifecycle"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/sshproxy"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

type alerts struct{ log *slog.Logger }

func (a alerts) Alert(_ context.Context, title, msg string) {
	a.log.Warn("ALERT", "title", title, "msg", msg)
}

func main() {
	cfgPath := flag.String("config", "", "gate config")
	skipPull := flag.Bool("skip-pull", false, "use the guest image already in ontzi-containerd")
	cmd := flag.String("cmd", "", "extra command to run in the VM after the checks (e.g. a make check)")
	warm := flag.Bool("warm", true, "run the warm-disk phase (fill, seal, reflink copy)")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(*cfgPath, *skipPull, *cmd, *warm, log); err != nil {
		fmt.Println("GATE FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("GATE PASS")
}

func step(name string) func(error) error {
	start := time.Now()
	fmt.Printf("== %s\n", name)
	return func(err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		fmt.Printf("   ok (%s)\n", time.Since(start).Round(time.Millisecond))
		return nil
	}
}

func run(cfgPath string, skipPull bool, extra string, warm bool, log *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	paths := runtime.DefaultHostPaths
	if err := runtime.EnableMemoryController(paths.Cgroup); err != nil {
		return err
	}
	rt, err := runtime.NewHost(ctx, runtime.HostConfig{ContainerdSocket: cfg.ContainerdSocket, KataConfig: cfg.KataConfig,
		GuestImage: cfg.GuestImage, CNIConfDir: cfg.CNIConfDir, CNIBinDir: cfg.CNIBinDir, Paths: paths})
	if err != nil {
		return err
	}
	defer rt.Close()
	if !skipPull {
		done := step("pull guest image")
		if err := done(rt.PullImage(ctx)); err != nil {
			return err
		}
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state", "ontzi.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	m := lifecycle.New(cfg, st, rt, alerts{log}, log)
	// The live service on the same host sweeps every ctr_ VM it has no row
	// for, which killed gate VMs mid-check whenever its reconciler ticked.
	m.SetIDPrefix("gate_")
	if err := m.EnsureDirs(); err != nil {
		return err
	}
	m.SetLeftoverDirs(paths.KataVM, paths.KataSandboxes, paths.KataShared, paths.TaskDir)
	proxyKey, _ := keys.Generate("gate-proxy")
	proxy := sshproxy.New(st, m, proxyKey.Signer, log)
	m.SetSessionCloser(proxy)
	l, err := net.Listen("tcp", cfg.ListenSSH)
	if err != nil {
		return err
	}
	defer l.Close()
	go proxy.Serve(l)

	caller := lifecycle.Caller{SessionID: "gate-session", Agent: "gate", GrantID: "gate-grant", GrantExpiresAt: time.Now().Add(2 * time.Hour)}
	mem, cpus, mins := 8, 4, 60
	req, _ := m.Normalize(&mem, &cpus, &mins)

	if warm {
		if err := warmGate(ctx, m, st, rt, cfg.DataDir, cfg.ListenSSH, proxyKey.Public, caller, req); err != nil {
			return err
		}
	}

	done := step("create (boot to sshd)")
	iss, err := m.Create(ctx, caller, req)
	if err = done(err); err != nil {
		return err
	}
	id := iss.ID
	defer func() {
		d := step("destroy and leftovers")
		m.Destroy(ctx, id)
		c, _ := st.Container(ctx, id)
		var e error
		if c == nil || c.State != store.StateDestroyed {
			e = fmt.Errorf("container not destroyed")
		}
		// Only the gate's own VMs: the live service's ctr_ leases share the
		// namespace and are not leftovers.
		if all, err := rt.VMs(ctx); err != nil {
			e = err
		} else {
			var left []string
			for _, v := range all {
				if strings.HasPrefix(v, "gate_") {
					left = append(left, v)
				}
			}
			if len(left) > 0 {
				e = fmt.Errorf("leftover VMs: %v", left)
			}
		}
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "containers", id)); err == nil {
			e = fmt.Errorf("container dir still present")
		}
		fmt.Println(d(e))
	}()

	done = step("key download (one time)")
	var keyPEM []byte
	claim, err := m.TakeTransfer(ctx, caller.SessionID, caller.Agent, iss.Handle)
	if err == nil {
		keyPEM = claim.Data
		err = claim.Confirm(ctx)
	}
	if err == nil {
		if again, e := m.TakeTransfer(ctx, caller.SessionID, caller.Agent, iss.Handle); e == nil {
			again.Release()
			err = fmt.Errorf("handle usable twice")
		}
	}
	if err = done(err); err != nil {
		return err
	}
	signer, err := ssh.ParsePrivateKey(keyPEM)
	if err != nil {
		return err
	}
	client, err := ssh.Dial("tcp", cfg.ListenSSH, &ssh.ClientConfig{User: runtime.GuestUser, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(proxyKey.Public), Timeout: 10 * time.Second})
	if err != nil {
		return fmt.Errorf("ssh via proxy: %w", err)
	}
	defer client.Close()
	sh := func(cmd string) (string, error) {
		s, err := client.NewSession()
		if err != nil {
			return "", err
		}
		defer s.Close()
		// Separate buffers: the session copies stdout and stderr in two
		// goroutines, and two concurrent bytes.Buffer.ReadFrom calls on one
		// buffer can truncate it (an empty stderr erased the output).
		var stdout, stderr bytes.Buffer
		s.Stdout, s.Stderr = &stdout, &stderr
		err = s.Run(cmd)
		return strings.TrimSpace(stdout.String() + stderr.String()), err
	}
	checks := []struct{ name, cmd, want string }{
		{"guest kernel differs from host", "uname -r", ""},
		{"login is a regular user with sudo", "printf '%s:%s ' \"$(id -un)\" \"$(id -u)\"; sudo -n id -u", runtime.GuestUser + ":2000 0"},
		{"no io.weight, weighted containers start", "test ! -e /sys/fs/cgroup/io.weight && docker run --rm --blkio-weight 10 busybox true && echo weight-ok", "weight-ok"},
		{"pulls use the mirror", "docker info --format '{{.RegistryConfig.Mirrors}}'", "registry-mirror.example.com"},
		{"data disk is virtio-blk at /data", "readlink -f /sys/dev/block/$(printf '%d:%d' 0x$(stat -c %t /dev/ontzi-data) 0x$(stat -c %T /dev/ontzi-data))/device/driver; findmnt -no SOURCE,FSTYPE /data", "virtio_blk"},
		{"/work and docker on the disk", "findmnt -no FSTYPE /work; findmnt -no FSTYPE /var/lib/docker", "ext4"},
		{"limits", "ulimit -n; cat /proc/sys/kernel/threads-max", "1048576"},
		{"conntrack table", "cat /proc/sys/net/netfilter/nf_conntrack_max", "262144"},
		{"docker overlay", "docker info --format '{{.Driver}}'", "overlay"},
		{"docker run with egress", "docker run --rm busybox wget -qO- -T 10 https://github.com/ >/dev/null 2>&1; docker run --rm busybox nslookup fedoraproject.org >/dev/null && echo dns-ok", "dns-ok"},
		{"toolchains", "go version && cargo --version && uv --version && pnpm --version", "go version"},
		{"write /work", "echo gate > /work/gate.txt && cat /work/gate.txt", "gate"},
	}
	host, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	for _, c := range checks {
		d := step(c.name)
		out, err := sh(c.cmd)
		if err == nil && c.want != "" && !strings.Contains(out, c.want) {
			err = fmt.Errorf("output %q lacks %q", out, c.want)
		}
		if err == nil && c.name == "guest kernel differs from host" {
			if out == "" {
				err = fmt.Errorf("no guest kernel version")
			} else if out == strings.TrimSpace(string(host)) {
				err = fmt.Errorf("guest kernel %s equals host", out)
			}
		}
		fmt.Printf("   %s\n", strings.ReplaceAll(out, "\n", " | "))
		if err = d(err); err != nil {
			return err
		}
	}
	if extra != "" {
		d := step("extra: " + extra)
		s, _ := client.NewSession()
		s.Stdout, s.Stderr = os.Stdout, os.Stdout
		err := s.Run(extra)
		s.Close()
		if err = d(err); err != nil {
			return err
		}
	}

	d := step("release (stop + backup), proxy session closed")
	row, err := m.Release(ctx, caller, id)
	if err == nil {
		for i := 0; i < 120; i++ {
			row, _ = st.Container(ctx, id)
			if row.State == store.StateStopped {
				break
			}
			time.Sleep(time.Second)
		}
		if row.State != store.StateStopped {
			err = fmt.Errorf("state %s after release", row.State)
		} else if _, e := client.NewSession(); e == nil {
			err = fmt.Errorf("proxy session survived stop")
		} else if row.BackupID == "" {
			err = fmt.Errorf("no backup recorded")
		}
	}
	if err = d(err); err != nil {
		return err
	}
	b, _ := st.Backup(ctx, row.BackupID)
	fmt.Printf("   backup %s state=%s size=%d peak_mem=%v\n", b.ID, b.State, b.SizeBytes, row.PeakMemBytes)

	d = step("resume on same disk, file survives")
	iss2, err := m.Resume(ctx, caller, id, time.Hour)
	if err == nil {
		var k []byte
		var c2 *lifecycle.TransferClaim
		c2, err = m.TakeTransfer(ctx, caller.SessionID, caller.Agent, iss2.Handle)
		if err == nil {
			k = c2.Data
			err = c2.Confirm(ctx)
		}
		if err == nil {
			s2, _ := ssh.ParsePrivateKey(k)
			c2, e := ssh.Dial("tcp", cfg.ListenSSH, &ssh.ClientConfig{User: runtime.GuestUser, Auth: []ssh.AuthMethod{ssh.PublicKeys(s2)},
				HostKeyCallback: ssh.FixedHostKey(proxyKey.Public), Timeout: 10 * time.Second})
			if e != nil {
				err = e
			} else {
				s, _ := c2.NewSession()
				out, e := s.Output("cat /work/gate.txt")
				if e != nil || strings.TrimSpace(string(out)) != "gate" {
					err = fmt.Errorf("after resume: %q %v", out, e)
				}
				c2.Close()
			}
			// the old key must no longer work
			if _, e := ssh.Dial("tcp", cfg.ListenSSH, &ssh.ClientConfig{User: runtime.GuestUser, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.FixedHostKey(proxyKey.Public), Timeout: 10 * time.Second}); e == nil && err == nil {
				err = fmt.Errorf("old key still accepted after resume")
			}
		}
	}
	if err = d(err); err != nil {
		return err
	}
	_ = io.Discard
	return nil
}
