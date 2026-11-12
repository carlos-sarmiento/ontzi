package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// A fill belongs to the VM that claimed it and ends with that VM's stop, so
// nothing may attach one later. The one way a fill row can still be open on a
// stopped container is a stop whose DetachLoop failed, left for reconciler
// rule 2; these tests cover what a resume does then.

// TestResumeNeverReattachesAnOpenFill: the image detaches on the retry, so the
// fill is closed as interrupted and the VM boots with no warm disk at all.
func TestResumeNeverReattachesAnOpenFill(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "stuck", "/cache", 5)
	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	wp := e.m.fillPath(d.ID, iss.ID)

	// Stop with the fill's detach failing, which leaves the row open.
	e.rt.mu.Lock()
	e.rt.failDetachFor = map[string]bool{wp: true}
	e.rt.mu.Unlock()
	if _, err := e.m.Release(ctx, a, iss.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskFilling || got.FillingContainerID != iss.ID {
		t.Fatalf("a failed detach should leave the fill open: %+v", got)
	}

	e.rt.mu.Lock()
	e.rt.failDetachFor = nil
	e.rt.mu.Unlock()
	iss2, err := e.m.Resume(ctx, a, iss.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(iss2.Disks) != 0 {
		t.Fatalf("resume reattached the fill: %+v", iss2.Disks)
	}
	spec := e.rt.started[len(e.rt.started)-1]
	if len(spec.Disks) != 0 || spec.DisksList != "" {
		t.Fatalf("resume passed the fill to the VM: %+v %q", spec.Disks, spec.DisksList)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskEmpty || got.FillingContainerID != "" {
		t.Fatalf("resume left the disk filling: %+v", got)
	}
	if exists(t, wp) {
		t.Fatal("resume left the working image behind")
	}
	kinds := e.kinds(t, iss.ID)
	if countKind(kinds, "disk_fill_discarded") != 1 || countKind(kinds, "disk_seal") != 0 {
		t.Fatalf("resume events %v", kinds)
	}

	// Closing it left the disk clean: it fills and seals again.
	next := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	if got := e.diskRow(t, d.ID); got.State != store.DiskFilling {
		t.Fatalf("the disk could not be refilled: %+v", got)
	}
	if _, err := e.m.Release(ctx, a, next.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskReady || got.Version != 1 {
		t.Fatalf("the refill did not seal: %+v", got)
	}
}

// TestResumeRefusesAStuckFill: when the image will not detach even then, the
// resume is refused with nothing booted and the container left retryable, and
// rule 2 still owns the fill.
func TestResumeRefusesAStuckFill(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "stuck", "/cache", 5)
	iss := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	wp := e.m.fillPath(d.ID, iss.ID)
	e.rt.mu.Lock()
	e.rt.failDetachFor = map[string]bool{wp: true}
	e.rt.mu.Unlock()
	if _, err := e.m.Release(ctx, a, iss.ID); err != nil {
		t.Fatal(err)
	}

	before := len(e.rt.started)
	if _, err := e.m.Resume(ctx, a, iss.ID, time.Hour); code(err) != CodeProvisionFailed {
		t.Fatalf("resume with a stuck fill: %v", err)
	}
	if len(e.rt.started) != before {
		t.Fatal("resume booted a VM with the working image still attached")
	}
	// Refusing rather than destroying keeps /work: the container is stopped
	// again and can be retried.
	c, err := e.st.Container(ctx, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != store.StateStopped {
		t.Fatalf("a refused resume left the container %s", c.State)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskFilling {
		t.Fatalf("a refused resume disturbed the disk: %+v", got)
	}

	// Rule 2 still owns it.
	e.rt.mu.Lock()
	e.rt.failDetachFor = nil
	e.rt.mu.Unlock()
	if err := e.m.reconcileDisks(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskEmpty || got.FillingContainerID != "" {
		t.Fatalf("rule 2 did not take the stuck fill over: %+v", got)
	}
	if exists(t, wp) {
		t.Fatal("rule 2 left the working image behind")
	}
	iss2, err := e.m.Resume(ctx, a, iss.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(iss2.Disks) != 0 {
		t.Fatalf("the retry attached %+v", iss2.Disks)
	}
}
