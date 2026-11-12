package lifecycle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/config"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// Warm disk tests (docs/warm-disks.md): the fill lifecycle, copies, the
// reconciler rules and the pool accounting.

func (e *env) callerAs(session, agent string) Caller {
	c := e.caller(session)
	c.Agent = agent
	return c
}

func (e *env) newDisk(t *testing.T, c Caller, name, mount string, sizeGiB int) *store.Disk {
	t.Helper()
	d, err := e.m.CreateDisk(context.Background(), c, name, sizeGiB, mount)
	if err != nil {
		t.Fatalf("disk_create %s: %v", name, err)
	}
	return d
}

func (e *env) diskRow(t *testing.T, id string) *store.Disk {
	t.Helper()
	d, err := e.m.st.Disk(context.Background(), id)
	if err != nil {
		t.Fatalf("read disk %s: %v", id, err)
	}
	return d
}

func (e *env) createWith(t *testing.T, c Caller, disks ...DiskSpec) *Issued {
	t.Helper()
	req, err := e.m.Normalize(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Disks = disks
	iss, err := e.m.Create(context.Background(), c, req)
	if err != nil {
		t.Fatalf("create with %+v: %v", disks, err)
	}
	return iss
}

// sealedDisk fills a disk once and releases, which is the only way a disk
// legitimately gets a version.
func (e *env) sealedDisk(t *testing.T, c Caller, name, mount string, sizeGiB int) *store.Disk {
	t.Helper()
	ctx := context.Background()
	d := e.newDisk(t, c, name, mount, sizeGiB)
	iss := e.createWith(t, c, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	if _, err := e.m.Release(ctx, c, iss.ID); err != nil {
		t.Fatalf("release the filling container: %v", err)
	}
	d = e.diskRow(t, d.ID)
	if d.State != store.DiskReady || d.Version != 1 {
		t.Fatalf("after fill and release: state %s version %d", d.State, d.Version)
	}
	return d
}

func (e *env) containerDisks(t *testing.T, id string) []*store.ContainerDisk {
	t.Helper()
	rows, err := e.m.st.ContainerDisks(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (e *env) kinds(t *testing.T, container string) []string {
	t.Helper()
	evs, err := e.m.st.Events(context.Background(), container)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Kind)
	}
	return out
}

func hasKind(kinds []string, want string) bool {
	for _, k := range kinds {
		if k == want {
			return true
		}
	}
	return false
}

func countKind(kinds []string, want string) int {
	n := 0
	for _, k := range kinds {
		if k == want {
			n++
		}
	}
	return n
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err == nil {
		return true
	}
	if os.IsNotExist(err) {
		return false
	}
	t.Fatalf("stat %s: %v", path, err)
	return false
}

// TestFillThenReleaseSeals covers the seal path end to end: the claim, the
// working image, the guest device and list file, e2fsck, the row update, the
// rename and the removal of the version the new one replaces.
func TestFillThenReleaseSeals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "pnpm-store", "/cache/pnpm", 5)

	if got := e.diskRow(t, d.ID); got.State != store.DiskEmpty || got.Version != 0 || got.Agent != "agent-a" {
		t.Fatalf("fresh disk: %+v", got)
	}

	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	wp := e.m.fillPath(d.ID, iss.ID)
	got := e.diskRow(t, d.ID)
	if got.State != store.DiskFilling || got.FillingContainerID != iss.ID {
		t.Fatalf("while filling: %+v", got)
	}
	if !exists(t, wp) {
		t.Fatalf("working image %s missing", wp)
	}
	rows := e.containerDisks(t, iss.ID)
	if len(rows) != 1 || rows[0].Mode != store.DiskModeFill || rows[0].Slot != 1 || rows[0].Version != nil || rows[0].EndedAt != nil {
		t.Fatalf("fill row: %+v", rows)
	}
	if !exists(t, e.m.diskPath(iss.ID)) {
		t.Fatal("the container's own data disk is missing")
	}

	// The VM got its own device plus the list the guest mounts from.
	spec := e.rt.started[len(e.rt.started)-1]
	if len(spec.Disks) != 1 {
		t.Fatalf("VM disks %+v", spec.Disks)
	}
	gd := spec.Disks[0]
	if gd.GuestDevice != "/dev/ontzi-disk-1" || gd.MountPath != "/cache/pnpm" || gd.HostDevice == "" || gd.HostDevice == spec.LoopDevice {
		t.Fatalf("guest disk %+v (data loop %s)", gd, spec.LoopDevice)
	}
	if spec.DisksList != e.m.disksListFile(iss.ID) {
		t.Fatalf("disks list %q, want %q", spec.DisksList, e.m.disksListFile(iss.ID))
	}
	b, err := os.ReadFile(spec.DisksList)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "/dev/ontzi-disk-1\t/cache/pnpm\n" {
		t.Fatalf("disks list contents %q", b)
	}
	if fi, err := os.Stat(spec.DisksList); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("disks list mode %v (guest reads it as an unprivileged user)", fi.Mode())
	}
	if !hasKind(e.kinds(t, iss.ID), "disk_fill") {
		t.Fatal("no disk_fill event")
	}

	// Release seals: fsck, conditional row update, then the rename.
	if _, err := e.m.Release(ctx, a, iss.ID); err != nil {
		t.Fatal(err)
	}
	if !e.rt.fsckPath(wp) {
		t.Fatal("e2fsck did not run on the working image")
	}
	got = e.diskRow(t, d.ID)
	if got.State != store.DiskReady || got.Version != 1 || got.FillingContainerID != "" {
		t.Fatalf("after release: %+v", got)
	}
	if got.SealedAt == nil {
		t.Fatal("sealed_at not set")
	}
	sealed := e.m.sealedPath(d.ID, 1)
	if !exists(t, sealed) {
		t.Fatalf("sealed image %s missing", sealed)
	}
	if exists(t, wp) {
		t.Fatal("the working image survived the seal")
	}
	kinds := e.kinds(t, iss.ID)
	if countKind(kinds, "disk_seal") != 1 || countKind(kinds, "disk_fill_discarded") != 0 {
		t.Fatalf("seal events %v", kinds)
	}
	rows = e.containerDisks(t, iss.ID)
	if len(rows) != 1 || rows[0].EndedAt == nil {
		t.Fatalf("the fill row was not ended: %+v", rows)
	}

	// A second fill becomes version 2 and deletes version 1: copies are
	// independent clones, so nothing still needs the old one.
	iss2 := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	if !exists(t, e.m.fillPath(d.ID, iss2.ID)) {
		t.Fatal("second working image missing")
	}
	if _, err := e.m.Release(ctx, a, iss2.ID); err != nil {
		t.Fatal(err)
	}
	got = e.diskRow(t, d.ID)
	if got.State != store.DiskReady || got.Version != 2 {
		t.Fatalf("after the second seal: %+v", got)
	}
	if !exists(t, e.m.sealedPath(d.ID, 2)) {
		t.Fatal("version 2 missing")
	}
	if exists(t, sealed) {
		t.Fatal("version 1 survived being replaced")
	}
}

// TestFillDiscardedOnLeaseExpiry: only a released stop seals. Any other reason
// throws the working image away, so a half-built cache never becomes the
// version everyone copies.
func TestFillDiscardedOnLeaseExpiry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "deps", "/deps", 5)
	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	wp := e.m.fillPath(d.ID, iss.ID)

	if err := e.m.Stop(ctx, iss.ID, store.ReasonLeaseExpired, "agent-a"); err != nil {
		t.Fatal(err)
	}
	got := e.diskRow(t, d.ID)
	if got.State != store.DiskEmpty || got.Version != 0 || got.FillingContainerID != "" {
		t.Fatalf("after a lease-expired stop: %+v", got)
	}
	if exists(t, wp) {
		t.Fatal("the discarded working image survived")
	}
	if exists(t, e.m.sealedPath(d.ID, 1)) {
		t.Fatal("a lease-expired stop sealed a version")
	}
	kinds := e.kinds(t, iss.ID)
	if countKind(kinds, "disk_seal") != 0 || countKind(kinds, "disk_fill_discarded") != 1 {
		t.Fatalf("discard events %v", kinds)
	}
	evs, err := e.m.st.Events(ctx, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		if ev.Kind == "disk_fill_discarded" && ev.Detail["reason"] == store.ReasonLeaseExpired {
			found = true
		}
	}
	if !found {
		t.Fatal("the discard event does not say why")
	}
	// The disk is fillable again.
	if iss2 := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill}); e.diskRow(t, d.ID).State != store.DiskFilling {
		t.Fatalf("a discarded disk could not be refilled: %+v", iss2)
	}
}

// TestFillDiscardedOnFsckFailure: an image e2fsck will not certify is thrown
// away and the operator is told, rather than sealed and handed to every later
// container.
func TestFillDiscardedOnFsckFailure(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "deps", "/deps", 5)
	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	e.rt.mu.Lock()
	e.rt.fsckErr = os.ErrPermission
	e.rt.mu.Unlock()

	if _, err := e.m.Release(ctx, a, iss.ID); err != nil {
		t.Fatal(err)
	}
	got := e.diskRow(t, d.ID)
	if got.State != store.DiskEmpty || got.Version != 0 {
		t.Fatalf("after a failed fsck: %+v", got)
	}
	if exists(t, e.m.fillPath(d.ID, iss.ID)) || exists(t, e.m.sealedPath(d.ID, 1)) {
		t.Fatal("an uncertified image survived")
	}
	kinds := e.kinds(t, iss.ID)
	if countKind(kinds, "disk_seal") != 0 {
		t.Fatalf("a failed fsck sealed a version: %v", kinds)
	}
	evs, _ := e.m.st.Events(ctx, iss.ID)
	bad := true
	for _, ev := range evs {
		if ev.Kind == "disk_fill_discarded" && ev.Detail["reason"] == "fsck_failed" {
			bad = false
		}
	}
	if bad {
		t.Fatalf("no fsck_failed discard among %v", kinds)
	}
	if !e.al.has("could not seal a warm disk") {
		t.Fatalf("no alert raised, alerts were %v", e.al.list)
	}
}

// TestCopyThenTakeoverResumeDestroy follows a copy through the container's
// whole life: cloned into the container's own directory at create, kept across
// stop, reattached by a resume under the new session after a takeover, and
// deleted only when the container is destroyed.
func TestCopyThenTakeoverResumeDestroy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.sealedDisk(t, a, "node-modules", "/work/node_modules", 5)
	sealed := e.m.sealedPath(d.ID, 1)

	b := e.caller("s2")
	iss := e.createWith(t, b, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	cp := e.m.copyPath(iss.ID, 1)
	if !exists(t, cp) {
		t.Fatalf("copy %s missing", cp)
	}
	if !exists(t, sealed) {
		t.Fatal("the sealed version the copy came from is gone")
	}
	rows := e.containerDisks(t, iss.ID)
	if len(rows) != 1 || rows[0].Mode != store.DiskModeCopy || rows[0].Version == nil || *rows[0].Version != 1 || rows[0].Slot != 1 || rows[0].MountPath != "/work/node_modules" || rows[0].EndedAt != nil {
		t.Fatalf("copy row: %+v", rows)
	}
	spec := e.rt.started[len(e.rt.started)-1]
	if len(spec.Disks) != 1 || spec.Disks[0].GuestDevice != "/dev/ontzi-disk-1" || spec.Disks[0].MountPath != "/work/node_modules" {
		t.Fatalf("VM disks %+v", spec.Disks)
	}
	if len(iss.Disks) != 1 || iss.Disks[0].MountPath != "/work/node_modules" || iss.Disks[0].Name != "node-modules" || iss.Disks[0].Version != 1 || iss.Disks[0].Slot != 1 {
		t.Fatalf("create output disks: %+v", iss.Disks)
	}
	if !hasKind(e.kinds(t, iss.ID), "disk_copy") {
		t.Fatal("no disk_copy event")
	}
	if reflink, ok := e.rt.cloneResult(cp); !ok || !reflink {
		t.Fatalf("clone did not report a reflink: %v %v", reflink, ok)
	}
	// The sealed disk is untouched by the copy: it is still ready at version 1.
	if got := e.diskRow(t, d.ID); got.State != store.DiskReady || got.Version != 1 || got.FillingContainerID != "" {
		t.Fatalf("the sealed disk changed: %+v", got)
	}

	// Stop keeps the copy: it belongs to the container, not to the VM.
	if _, err := e.m.Release(ctx, b, iss.ID); err != nil {
		t.Fatal(err)
	}
	if !exists(t, cp) {
		t.Fatal("stop deleted the container's copy")
	}

	// Takeover moves the container (same ID, so the copy needs no moving) and
	// resume reattaches it under the new session.
	c2 := e.callerAs("s3", "agent-a")
	if _, err := e.m.Takeover(ctx, c2, iss.ID); err != nil {
		t.Fatal(err)
	}
	iss2, err := e.m.Resume(ctx, c2, iss.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if iss2.ID != iss.ID {
		t.Fatalf("resume changed the container id: %s vs %s", iss2.ID, iss.ID)
	}
	spec = e.rt.started[len(e.rt.started)-1]
	if len(spec.Disks) != 1 || spec.Disks[0].GuestDevice != "/dev/ontzi-disk-1" || spec.Disks[0].MountPath != "/work/node_modules" {
		t.Fatalf("resume did not reattach the copy: %+v", spec.Disks)
	}
	if spec.DisksList != e.m.disksListFile(iss.ID) {
		t.Fatalf("resume lost the disks list: %q", spec.DisksList)
	}
	if !exists(t, cp) {
		t.Fatal("takeover lost the copy")
	}
	if len(iss2.Disks) != 1 || iss2.Disks[0].MountPath != "/work/node_modules" {
		t.Fatalf("resume output disks: %+v", iss2.Disks)
	}

	// Destroy deletes the container's copy and detaches its loop.
	e.m.Destroy(ctx, iss.ID)
	if exists(t, cp) {
		t.Fatal("destroy left the copy behind")
	}
	if _, err := os.Stat(filepath.Dir(cp)); !os.IsNotExist(err) {
		t.Fatalf("destroy left the container directory: %v", err)
	}
	e.rt.mu.Lock()
	attached := 0
	for _, back := range e.rt.loops {
		if back == cp {
			attached++
		}
	}
	e.rt.mu.Unlock()
	if attached != 0 {
		t.Fatalf("destroy left the copy's loop attached")
	}
	// The sealed disk and its image are untouched: other containers still
	// copy from it.
	if got := e.diskRow(t, d.ID); got.State != store.DiskReady || got.Version != 1 {
		t.Fatalf("destroying a copy changed the disk: %+v", got)
	}
	if !exists(t, sealed) {
		t.Fatal("destroying a copy deleted the sealed version")
	}
}

// TestCopyFallsBackToSparseCopy: a filesystem without reflink (XFS without it,
// or an image on ext4) still gets a working copy, and the event says so.
func TestCopyFallsBackToSparseCopy(t *testing.T) {
	e := newEnv(t)
	a := e.caller("s1")
	d := e.sealedDisk(t, a, "store", "/store", 5)
	e.rt.mu.Lock()
	e.rt.cloneSparse = true
	e.rt.mu.Unlock()

	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	cp := e.m.copyPath(iss.ID, 1)
	if reflink, ok := e.rt.cloneResult(cp); !ok || reflink {
		t.Fatalf("expected the sparse fallback, got reflink=%v ok=%v", reflink, ok)
	}
	evs, err := e.m.st.Events(context.Background(), iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	saw := false
	for _, ev := range evs {
		if ev.Kind == "disk_copy" {
			saw = true
			if ev.Detail["reflink"] != false {
				t.Fatalf("disk_copy does not record the sparse copy: %+v", ev.Detail)
			}
		}
	}
	if !saw {
		t.Fatal("no disk_copy event")
	}
}

// TestResumeReattachesCopiesButNoFill: a fill ends at the stop and never comes
// back, while the container's own copies do.
func TestResumeReattachesCopiesButNoFill(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.sealedDisk(t, a, "base", "/base", 5)

	// One container fills the disk again and is stopped rather than released,
	// so its fill is discarded; another container holds a copy.
	f := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	c := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	if err := e.m.Stop(ctx, f.ID, store.ReasonGrantRevoked, "agent-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Release(ctx, a, c.ID); err != nil {
		t.Fatal(err)
	}

	iss, err := e.m.Resume(ctx, a, c.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(iss.Disks) != 1 || iss.Disks[0].Mode != store.DiskModeCopy {
		t.Fatalf("resume attached %+v", iss.Disks)
	}
	spec := e.rt.started[len(e.rt.started)-1]
	if len(spec.Disks) != 1 || spec.Disks[0].GuestDevice != runtime.GuestDiskDevice(1) {
		t.Fatalf("resume VM disks %+v", spec.Disks)
	}
	// The fill was discarded, not left attached to the stopped container.
	if exists(t, e.m.fillPath(d.ID, f.ID)) {
		t.Fatal("the discarded fill image survived")
	}
}

// TestCopyRetryWhenSealDeletesTheVersion covers the race a reviewer flagged: a
// copy admitted against version 1 can reach the clone just as a seal deletes
// version 1. It re-reads the row, clones the version the disk holds now, and
// records that version.
func TestCopyRetryWhenSealDeletesTheVersion(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.sealedDisk(t, a, "cache", "/cache", 5)

	// The create reads version 1 at admission, then blocks making its data
	// disk. While it is blocked a seal lands: version 2 exists, version 1 is
	// gone and the row says 2.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	e.rt.mu.Lock()
	e.rt.onCreateDisk = func(string) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	e.rt.mu.Unlock()

	req, err := e.m.Normalize(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Disks = []DiskSpec{{ID: d.ID, Mode: store.DiskModeCopy}}
	type res struct {
		iss *Issued
		err error
	}
	done := make(chan res, 1)
	go func() {
		iss, err := e.m.Create(ctx, a, req)
		done <- res{iss, err}
	}()
	<-entered

	if err := os.WriteFile(e.m.sealedPath(d.ID, 2), []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.m.sealedPath(d.ID, 1)); err != nil {
		t.Fatal(err)
	}
	if err := e.m.st.Tx(ctx, func(tx *store.Tx) error {
		ok, err := tx.ClaimFill(d.ID, "ctr_sealer")
		if err != nil || !ok {
			return fmt.Errorf("claim: %v %v", ok, err)
		}
		_, ok2, err := tx.SealFill(d.ID, "ctr_sealer")
		if err != nil || !ok2 {
			return fmt.Errorf("seal: %v %v", ok2, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	close(release)

	r := <-done
	if r.err != nil {
		t.Fatalf("create after the racing seal: %v", r.err)
	}
	b, err := os.ReadFile(e.m.copyPath(r.iss.ID, 1))
	if err != nil {
		t.Fatalf("the retry produced no copy: %v", err)
	}
	if string(b) != "v2" {
		t.Fatalf("the retry cloned the wrong version: %q", b)
	}
	// The row and the tool output record the version actually copied.
	rows := e.containerDisks(t, r.iss.ID)
	if len(rows) != 1 || rows[0].Version == nil || *rows[0].Version != 2 {
		t.Fatalf("copy row recorded %+v, want version 2", rows)
	}
	if len(r.iss.Disks) != 1 || r.iss.Disks[0].Version != 2 {
		t.Fatalf("output recorded %+v, want version 2", r.iss.Disks)
	}
}

// craftFilling makes a disk look like a create that died halfway: the row says
// filling for a container that no longer owns a VM, and its working image is on
// disk.
func (e *env) craftFilling(t *testing.T, diskID, containerID string, slot int) string {
	t.Helper()
	err := e.m.st.Tx(context.Background(), func(tx *store.Tx) error {
		ok, err := tx.ClaimFill(diskID, containerID)
		if err != nil || !ok {
			return fmt.Errorf("claim: %v %v", ok, err)
		}
		return tx.InsertContainerDisk(&store.ContainerDisk{ContainerID: containerID, DiskID: diskID,
			Mode: store.DiskModeFill, Slot: slot, MountPath: "/craft"})
	})
	if err != nil {
		t.Fatal(err)
	}
	wp := e.m.fillPath(diskID, containerID)
	if err := os.MkdirAll(filepath.Dir(wp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wp, []byte("working"), 0o600); err != nil {
		t.Fatal(err)
	}
	return wp
}

// TestConcurrentFillClaimKeepsTheWinner: the conditional claim is the guard
// when two creates pass admission against the same free disk. The loser gets
// disk_busy, the winner's fill is untouched, and the loser leaves no working
// image or row behind.
func TestConcurrentFillClaimKeepsTheWinner(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "contested", "/cache", 5)
	winner := e.create(t, a)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	e.rt.mu.Lock()
	e.rt.onCreateDisk = func(string) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	e.rt.mu.Unlock()

	req, err := e.m.Normalize(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Disks = []DiskSpec{{ID: d.ID, Mode: store.DiskModeFill}}
	errc := make(chan error, 1)
	go func() {
		_, err := e.m.Create(ctx, a, req)
		errc <- err
	}()
	<-entered // the loser is past admission, which saw the disk free

	// The other create wins the claim while the loser is mid-provision.
	if err := e.m.st.Tx(ctx, func(tx *store.Tx) error {
		ok, err := tx.ClaimFill(d.ID, winner.ID)
		if err != nil || !ok {
			return fmt.Errorf("winner claim: %v %v", ok, err)
		}
		return tx.InsertContainerDisk(&store.ContainerDisk{ContainerID: winner.ID, DiskID: d.ID,
			Mode: store.DiskModeFill, Slot: 1, MountPath: "/cache"})
	}); err != nil {
		t.Fatal(err)
	}
	close(release)

	if got := <-errc; code(got) != CodeDiskBusy {
		t.Fatalf("the loser got %v, want %s", got, CodeDiskBusy)
	}
	got := e.diskRow(t, d.ID)
	if got.State != store.DiskFilling || got.FillingContainerID != winner.ID {
		t.Fatalf("the loser disturbed the disk row: %+v", got)
	}
	rows := e.containerDisks(t, winner.ID)
	if len(rows) != 1 || rows[0].Mode != store.DiskModeFill || rows[0].EndedAt != nil {
		t.Fatalf("the winner's fill row changed: %+v", rows)
	}
	// The loser is gone: destroyed, with no fill row of its own.
	losers, err := e.m.st.SessionContainers(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range losers {
		if c.ID == winner.ID || c.State != store.StateDestroyed {
			continue
		}
		if r := e.containerDisks(t, c.ID); len(r) != 0 {
			t.Fatalf("the loser left a disk row: %+v", r)
		}
		if exists(t, e.m.fillPath(d.ID, c.ID)) {
			t.Fatalf("the loser left a working image in %s", c.ID)
		}
	}
	// And the disk is still fillable by the winner's release path.
	if _, err := e.m.Release(ctx, a, winner.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskReady || got.Version != 1 {
		t.Fatalf("the winner's seal broke: %+v", got)
	}
}

// TestReconcilerRule1FinishesInterruptedSeal: a crash between the row update
// and the rename leaves a ready disk whose image is still named after the fill.
// The row alone tells the reconciler what to do.
func TestReconcilerRule1FinishesInterruptedSeal(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "half", "/cache", 5)
	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	wp := e.m.fillPath(d.ID, iss.ID)

	// The seal's transaction landed - row update and event, which happen
	// together - but the rename did not.
	if err := e.m.st.Tx(ctx, func(tx *store.Tx) error {
		_, ok, err := tx.SealFill(d.ID, iss.ID)
		if err != nil || !ok {
			return fmt.Errorf("seal: %v %v", ok, err)
		}
		return tx.LogEvent(store.Event{SessionID: "s1", Agent: "agent-a", ContainerID: iss.ID,
			Kind: "disk_seal", Detail: map[string]any{"disk_id": d.ID, "version": 1}})
	}); err != nil {
		t.Fatal(err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskReady || got.Version != 1 {
		t.Fatalf("setup: %+v", got)
	}
	if exists(t, e.m.sealedPath(d.ID, 1)) {
		t.Fatal("setup: the image is already in place")
	}

	if err := e.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(t, e.m.sealedPath(d.ID, 1)) {
		t.Fatal("rule 1 did not finish the rename")
	}
	if exists(t, wp) {
		t.Fatal("rule 1 left the working image behind")
	}
	if n := countKind(e.kinds(t, iss.ID), "disk_seal"); n != 1 {
		t.Fatalf("rule 1 logged %d disk_seal events, want the one the seal logged", n)
	}
	// Idempotent: a second pass has nothing to do.
	if err := e.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(t, e.m.sealedPath(d.ID, 1)) {
		t.Fatal("the second pass destroyed the sealed image")
	}
}

// TestReconcilerRule2DiscardsOnlyInterruptedFills: a filling disk whose
// container reached stopped or destroyed is discarded as interrupted, while a
// stop still in progress owns its fill and is left alone.
func TestReconcilerRule2DiscardsOnlyInterruptedFills(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")

	d1 := e.newDisk(t, a, "dead", "/one", 5)
	stopped := e.create(t, a)
	if _, err := e.m.Release(ctx, a, stopped.ID); err != nil {
		t.Fatal(err)
	}
	wp1 := e.craftFilling(t, d1.ID, stopped.ID, 1)

	d2 := e.newDisk(t, a, "busy", "/two", 5)
	stopping := e.create(t, a)
	if ok, err := e.m.MarkStopping(ctx, stopping.ID, store.ReasonReleased); !ok || err != nil {
		t.Fatalf("MarkStopping: %v %v", ok, err)
	}
	wp2 := e.craftFilling(t, d2.ID, stopping.ID, 1)

	// The rules directly, not the whole pass: the pass would first finish the
	// stopping container's own stop, which is exactly what must not happen here.
	if err := e.m.reconcileDisks(ctx); err != nil {
		t.Fatal(err)
	}

	got := e.diskRow(t, d1.ID)
	if got.State != store.DiskEmpty || got.FillingContainerID != "" {
		t.Fatalf("the stopped container's fill was not discarded: %+v", got)
	}
	if exists(t, wp1) {
		t.Fatal("the discarded working image survived")
	}
	kinds := e.kinds(t, stopped.ID)
	if countKind(kinds, "disk_fill_discarded") != 1 || countKind(kinds, "disk_seal") != 0 {
		t.Fatalf("discard events for the stopped container: %v", kinds)
	}
	var reason any
	if evs, err := e.m.st.Events(ctx, stopped.ID); err == nil {
		for _, ev := range evs {
			if ev.Kind == "disk_fill_discarded" {
				reason = ev.Detail["reason"]
			}
		}
	}
	if reason != "interrupted" {
		t.Fatalf("discard reason %v, want interrupted", reason)
	}

	if got := e.diskRow(t, d2.ID); got.State != store.DiskFilling || got.FillingContainerID != stopping.ID {
		t.Fatalf("the reconciler took over a stop in progress: %+v", got)
	}
	if !exists(t, wp2) {
		t.Fatal("the reconciler deleted a fill a stop still owns")
	}
}

// TestReconcilerRule3RemovesUnrowedImages: after rules 1 and 2, anything no row
// names goes, and the one working image that is named stays.
func TestReconcilerRule3RemovesUnrowedImages(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "swept", "/cache", 5)

	// Two sealed versions, each sealed by hand so its working image is left
	// behind as a stale file, then a third create fills it for real.
	first := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	if _, ok, err := e.forceSeal(d.ID, first.ID); err != nil || !ok {
		t.Fatalf("first seal: %v %v", ok, err)
	}
	v1 := e.m.sealedPath(d.ID, 1)
	if err := os.WriteFile(v1, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	if _, ok, err := e.forceSeal(d.ID, second.ID); err != nil || !ok {
		t.Fatalf("second seal: %v %v", ok, err)
	}
	v2 := e.m.sealedPath(d.ID, 2)
	if err := os.WriteFile(v2, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	third := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})

	// An image no row names at all, and a whole directory with no disk row.
	stray := e.m.fillPath(d.ID, "ctr_ghost")
	if err := os.WriteFile(stray, []byte("stray"), 0o600); err != nil {
		t.Fatal(err)
	}
	ghostDir := e.m.diskDir("dsk_ghost")
	if err := os.MkdirAll(ghostDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ghostDir, "v1.img"), []byte("nobody"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := e.m.reconcileDisks(ctx); err != nil {
		t.Fatal(err)
	}

	// The in-progress fill and the current version survive.
	if !exists(t, e.m.fillPath(d.ID, third.ID)) {
		t.Fatal("rule 3 deleted an in-progress fill")
	}
	if !exists(t, v2) {
		t.Fatal("rule 3 deleted the current version")
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskFilling || got.FillingContainerID != third.ID {
		t.Fatalf("rule 3 disturbed the filling disk: %+v", got)
	}
	// Everything unrowed is gone.
	for _, gone := range []string{v1, stray} {
		if exists(t, gone) {
			t.Fatalf("rule 3 left %s behind", gone)
		}
	}
	for _, c := range []string{first.ID, second.ID} {
		if exists(t, e.m.fillPath(d.ID, c)) {
			t.Fatalf("rule 3 left the stale working image of %s behind", c)
		}
	}
	if exists(t, ghostDir) {
		t.Fatal("rule 3 left a directory with no disk row behind")
	}
}

// forceSeal runs the seal's row update only, leaving the working image where it
// is, which is what a crash between the update and the rename leaves.
func (e *env) forceSeal(diskID, containerID string) (int, bool, error) {
	var (
		version int
		ok      bool
	)
	err := e.m.st.Tx(context.Background(), func(tx *store.Tx) error {
		var err error
		version, ok, err = tx.SealFill(diskID, containerID)
		return err
	})
	return version, ok, err
}

// TestReconcilerExpiresIdleDisks: a disk nobody has filled or copied for
// disk_idle_days is gone, images and row state both, while a disk in use and a
// disk being filled are not.
func TestReconcilerExpiresIdleDisks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	old := e.newDisk(t, a, "old", "/old", 5)
	fresh := e.newDisk(t, a, "fresh", "/fresh", 5)

	e.clk.add(31 * 24 * time.Hour)
	if err := e.m.st.Tx(ctx, func(tx *store.Tx) error { return tx.TouchDisk(fresh.ID) }); err != nil {
		t.Fatal(err)
	}
	// A disk being filled now is never expired, however old its row is.
	busy := e.newDisk(t, a, "busy", "/busy", 5)
	filling := e.createWith(t, a, DiskSpec{ID: busy.ID, Mode: store.DiskModeFill})

	if err := e.m.reconcileDisks(ctx); err != nil {
		t.Fatal(err)
	}

	if got := e.diskRow(t, old.ID); got.State != store.DiskDeleted {
		t.Fatalf("the idle disk is %+v", got)
	}
	if exists(t, e.m.diskDir(old.ID)) {
		t.Fatal("the expired disk kept its images")
	}
	evs, err := e.m.st.QueryEvents(ctx, store.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		if ev.Kind == "disk_expired" && ev.Detail["disk_id"] == old.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("no disk_expired event for %s among %v", old.ID, evs)
	}
	if got := e.diskRow(t, fresh.ID); got.State != store.DiskEmpty {
		t.Fatalf("a recently used disk expired: %+v", got)
	}
	if got := e.diskRow(t, busy.ID); got.State != store.DiskFilling || got.FillingContainerID != filling.ID {
		t.Fatalf("a filling disk expired: %+v", got)
	}
	if !exists(t, e.m.fillPath(busy.ID, filling.ID)) {
		t.Fatal("the filling disk's working image was deleted")
	}
}

// TestWarmPoolAccounting: the warm pool has its own budget, a create reserves
// room for a full working image next to the sealed version, and a copy is
// exempt because it costs the container pool instead.
func TestWarmPoolAccounting(t *testing.T) {
	e := newEnvTweak(t, func(l *config.Limits) {
		l.WarmPoolGiB = 6
		l.DiskMaxGiB = 200
	})
	ctx := context.Background()
	a := e.caller("s1")

	// A disk that cannot ever fit the pool is refused at creation.
	if _, err := e.m.CreateDisk(ctx, a, "huge", 10, "/huge"); code(err) != CodeWarmPoolFull {
		t.Fatalf("oversized disk: %v", err)
	}
	d := e.newDisk(t, a, "fits", "/fits", 4) // 4 of 6 GiB

	// The fill needs room for the sealed version and a full working image, so
	// 2x4 does not fit and the create is refused before anything is written.
	req, err := e.m.Normalize(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Disks = []DiskSpec{{ID: d.ID, Mode: store.DiskModeFill}}
	if _, err := e.m.Create(ctx, a, req); code(err) != CodeWarmPoolFull {
		t.Fatalf("fill over the warm pool: %v", err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskEmpty || got.FillingContainerID != "" {
		t.Fatalf("a refused fill disturbed the disk: %+v", got)
	}
	cs, err := e.m.st.SessionContainers(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 0 {
		t.Fatalf("a refused fill left containers behind: %+v", cs)
	}
	if exists(t, e.m.disksDir()) && len(dirEntries(t, e.m.diskDir(d.ID))) != 0 {
		t.Fatalf("a refused fill wrote images: %v", dirEntries(t, e.m.diskDir(d.ID)))
	}

	// Copies are exempt: they are thin clones charged to the container pool, so
	// a warm pool with no room left must still let one in.
	e.m.cfg.Limits.WarmPoolGiB = 300
	ready := e.sealedDisk(t, e.caller("s2"), "sealed", "/sealed", 4)
	e.m.cfg.Limits.WarmPoolGiB = 1
	if iss := e.createWith(t, a, DiskSpec{ID: ready.ID, Mode: store.DiskModeCopy}); len(iss.Disks) != 1 {
		t.Fatalf("a copy was refused by the warm pool: %+v", iss.Disks)
	}
}

// TestCopiesCountAgainstTheContainerPoolByUnsharedBytes: a copy costs the
// container disk pool what FIEMAP says is unshared, so a container whose VM has
// written 600 GiB of it makes the next create refuse.
func TestCopiesCountAgainstTheContainerPoolByUnsharedBytes(t *testing.T) {
	e := newEnv(t)
	a := e.caller("s1")
	d := e.sealedDisk(t, a, "big", "/big", 100)

	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	cp := e.m.copyPath(iss.ID, 1)
	// A fresh clone is nearly free: the container pool holds data disks plus
	// copies by their unshared bytes, and this one has written nothing.
	req, err := e.m.Normalize(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Create(context.Background(), a, req); err != nil {
		t.Fatalf("create alongside a fresh copy: %v", err)
	}
	// ...until its VM writes enough of the clone to fill the pool.
	e.rt.mu.Lock()
	e.rt.unshared[cp] = int64(e.m.cfg.Limits.DiskPoolGiB) << 30
	e.rt.mu.Unlock()
	if _, err := e.m.Create(context.Background(), a, req); code(err) != CodeDiskPoolFull {
		t.Fatalf("create with a full container pool: %v", err)
	}
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// TestDiskCreateValidation covers what the tool refuses and what it accepts.
func TestDiskCreateValidation(t *testing.T) {
	e := newEnvTweak(t, func(l *config.Limits) { l.DisksPerAgent = 50 })
	ctx := context.Background()
	a := e.caller("s1")
	bad := []struct {
		what, name, mount string
		size              int
	}{
		{"empty name", "", "/cache", 5},
		{"name with a slash", "a/b", "/cache", 5},
		{"long name", strings.Repeat("x", 65), "/cache", 5},
		{"zero size", "ok", "/cache", 0},
		{"negative size", "ok", "/cache", -1},
		{"size over the limit", "ok", "/cache", e.m.cfg.Limits.DiskMaxGiB + 1},
		{"relative path", "ok", "cache", 5},
		{"dot dot", "ok", "/cache/../cache", 5},
		{"trailing slash", "ok", "/cache/", 5},
		{"double slash", "ok", "//cache", 5},
		{"root", "ok", "/", 5},
		{"data", "ok", "/data", 5},
		{"work", "ok", "/work", 5},
		{"under proc", "ok", "/proc/x", 5},
		{"under sys", "ok", "/sys/x", 5},
		{"under dev", "ok", "/dev/x", 5},
		{"under run", "ok", "/run/x", 5},
		{"under etc", "ok", "/etc/x", 5},
		{"under usr", "ok", "/usr/x", 5},
		{"under boot", "ok", "/boot/x", 5},
	}
	for _, tc := range bad {
		if _, err := e.m.CreateDisk(ctx, a, tc.name, tc.size, tc.mount); code(err) != CodeInvalidArgument {
			t.Errorf("%s: got %v, want %s", tc.what, err, CodeInvalidArgument)
		}
	}
	// The paths that look reserved but are not, including the one the design
	// calls out: a warm disk may replace the guest's Docker store.
	for _, mount := range []string{"/cache", "/var/lib/docker", "/var/lib/docker/overlay", "/work2", "/data2", "/datap"} {
		name := "d" + strings.NewReplacer("/", "-", ".", "-").Replace(strings.TrimPrefix(mount, "/"))
		if _, err := e.m.CreateDisk(ctx, a, name, 1, mount); err != nil {
			t.Errorf("mount %s refused: %v", mount, err)
		}
	}
}

// TestDiskOwnershipAndLimits covers the agent boundary, the per-agent count and
// the delete rules, including that a deleted name becomes reusable.
func TestDiskOwnershipAndLimits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	other := e.callerAs("s9", "ghost")

	d := e.newDisk(t, a, "mine", "/mine", 5)
	if _, err := e.m.CreateDisk(ctx, a, "mine", 5, "/other"); code(err) != CodeDiskExists {
		t.Fatalf("duplicate name: %v", err)
	}
	// Names are unique per agent, so another agent may use the same one; it
	// still cannot see this agent's disk (checked in the create path below).
	if _, err := e.m.CreateDisk(ctx, other, "mine", 5, "/mine"); err != nil {
		t.Fatalf("another agent could not reuse the name: %v", err)
	}
	for _, n := range []string{"two", "three", "four"} {
		e.newDisk(t, a, n, "/"+n, 1)
	}
	if _, err := e.m.CreateDisk(ctx, a, "five", 1, "/five"); code(err) != CodeDiskLimit {
		t.Fatalf("fifth disk: %v", err)
	}

	// Only the agent's own disks are listed, and a deleted one is not.
	got, err := e.m.ListDisks(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("list for agent-a: %d disks", len(got))
	}
	// The other agent sees only its own disk of the same name.
	if got, err := e.m.ListDisks(ctx, other); err != nil || len(got) != 1 || got[0].ID == d.ID || got[0].Agent != "ghost" {
		t.Fatalf("list leaked across agents: %+v %v", got, err)
	}

	// A filling disk is busy; deleting it otherwise works and frees the name.
	filling := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	if err := e.m.DeleteDisk(ctx, a, d.ID); code(err) != CodeDiskBusy {
		t.Fatalf("delete a filling disk: %v", err)
	}
	if err := e.m.DeleteDisk(ctx, other, d.ID); code(err) != CodeNotFound {
		t.Fatalf("another agent deleted my disk: %v", err)
	}
	if err := e.m.DeleteDisk(ctx, a, "dsk_nosuch"); code(err) != CodeNotFound {
		t.Fatalf("delete an unknown disk: %v", err)
	}
	if _, err := e.m.Release(ctx, a, filling.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteDisk(ctx, a, d.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskDeleted {
		t.Fatalf("deleted disk row: %+v", got)
	}
	if exists(t, e.m.diskDir(d.ID)) {
		t.Fatal("delete left the images behind")
	}
	if !hasKind(e.kinds(t, filling.ID), "disk_seal") {
		t.Fatal("setup: the disk was never sealed, so the delete had no images")
	}
	if got, err := e.m.ListDisks(ctx, a); err != nil || len(got) != 3 {
		t.Fatalf("a deleted disk is still listed: %+v %v", got, err)
	}
	// The name is free again: the unique index covers live rows only.
	if _, err := e.m.CreateDisk(ctx, a, "mine", 5, "/mine"); err != nil {
		t.Fatalf("reuse a deleted name: %v", err)
	}
	// A deleted disk cannot be attached.
	req, err := e.m.Normalize(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Disks = []DiskSpec{{ID: d.ID, Mode: store.DiskModeCopy}}
	if _, err := e.m.Create(ctx, a, req); code(err) != CodeNotFound {
		t.Fatalf("attach a deleted disk: %v", err)
	}
}

// TestCreateDiskArgumentChecks covers the disks argument of create.
func TestCreateDiskArgumentChecks(t *testing.T) {
	e := newEnvTweak(t, func(l *config.Limits) { l.DisksPerAgent = 50 })
	ctx := context.Background()
	a := e.caller("s1")
	empty := e.newDisk(t, a, "empty", "/empty", 1)
	ready := e.sealedDisk(t, a, "ready", "/ready", 1)
	nestedA := e.sealedDisk(t, a, "nesta", "/cache", 1)
	nestedB := e.sealedDisk(t, a, "nestb", "/cache/sub", 1)
	other := e.callerAs("s9", "ghost")

	bad := []struct {
		what string
		want string
		spec []DiskSpec
	}{
		{"unknown mode", CodeInvalidArgument, []DiskSpec{{ID: ready.ID, Mode: "rw"}}},
		{"empty mode", CodeInvalidArgument, []DiskSpec{{ID: ready.ID, Mode: ""}}},
		{"no such disk", CodeNotFound, []DiskSpec{{ID: "dsk_nosuch", Mode: store.DiskModeCopy}}},
		{"another agent's disk", CodeNotFound, []DiskSpec{{ID: ready.ID, Mode: store.DiskModeCopy}}},
		{"copy before the first seal", CodeDiskNotReady, []DiskSpec{{ID: empty.ID, Mode: store.DiskModeCopy}}},
		{"listed twice", CodeInvalidArgument, []DiskSpec{{ID: ready.ID, Mode: store.DiskModeCopy}, {ID: ready.ID, Mode: store.DiskModeCopy}}},
		{"two fills", CodeInvalidArgument, []DiskSpec{{ID: ready.ID, Mode: store.DiskModeFill}, {ID: empty.ID, Mode: store.DiskModeFill}}},
		{"nested mount paths", CodeInvalidArgument, []DiskSpec{{ID: nestedA.ID, Mode: store.DiskModeCopy}, {ID: nestedB.ID, Mode: store.DiskModeCopy}}},
		{"more than the limit", CodeInvalidArgument, []DiskSpec{
			{ID: ready.ID, Mode: store.DiskModeCopy}, {ID: ready.ID, Mode: store.DiskModeCopy},
			{ID: ready.ID, Mode: store.DiskModeCopy}, {ID: ready.ID, Mode: store.DiskModeCopy},
			{ID: ready.ID, Mode: store.DiskModeCopy}}},
	}
	for _, tc := range bad {
		req, err := e.m.Normalize(nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Disks = tc.spec
		c := a
		if tc.what == "another agent's disk" {
			c = other
		}
		if _, err := e.m.Create(ctx, c, req); code(err) != tc.want {
			t.Errorf("%s: got %v, want %s", tc.what, err, tc.want)
		}
	}

	// Two copies at once are fine, and each keeps its own slot and path.
	third := e.sealedDisk(t, a, "third", "/third", 1)
	iss := e.createWith(t, a, DiskSpec{ID: ready.ID, Mode: store.DiskModeCopy}, DiskSpec{ID: third.ID, Mode: store.DiskModeCopy})
	if len(iss.Disks) != 2 || iss.Disks[0].Slot != 1 || iss.Disks[1].Slot != 2 {
		t.Fatalf("two copies: %+v", iss.Disks)
	}
	if iss.Disks[0].MountPath != "/ready" || iss.Disks[1].MountPath != "/third" {
		t.Fatalf("two copies lost their paths: %+v", iss.Disks)
	}
	spec := e.rt.started[len(e.rt.started)-1]
	if len(spec.Disks) != 2 || spec.Disks[0].GuestDevice != "/dev/ontzi-disk-1" || spec.Disks[1].GuestDevice != "/dev/ontzi-disk-2" {
		t.Fatalf("two copies at the VM: %+v", spec.Disks)
	}
	b, err := os.ReadFile(spec.DisksList)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "/dev/ontzi-disk-1\t/ready\n/dev/ontzi-disk-2\t/third\n" {
		t.Fatalf("disks list %q", b)
	}
}
