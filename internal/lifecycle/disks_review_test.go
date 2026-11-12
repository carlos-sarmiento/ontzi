package lifecycle

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// TestOrphanSweepReadsRowsUnderTheLock: rule 3 must not judge files against
// rows read before a fill was claimed or a version sealed. A fill claimed and
// a version sealed while a reconciler pass is under way both survive its
// sweep, and the version the seal replaced is removed.
func TestOrphanSweepReadsRowsUnderTheLock(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")

	sealing := e.newDisk(t, a, "sealing", "/seal", 5)
	filler := e.createWith(t, a, DiskSpec{ID: sealing.ID, Mode: store.DiskModeFill})
	if _, err := e.m.Release(ctx, a, filler.ID); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	refiller := e.createWith(t, a, DiskSpec{ID: sealing.ID, Mode: store.DiskModeFill})
	fresh := e.newDisk(t, a, "fresh", "/fresh", 5)

	// The pass's snapshot, taken before either change below.
	if _, err := e.st.AllDisks(ctx); err != nil {
		t.Fatal(err)
	}
	// After it: a second version is sealed, and a new fill is claimed.
	if _, err := e.m.Release(ctx, a, refiller.ID); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	claimer := e.createWith(t, a, DiskSpec{ID: fresh.ID, Mode: store.DiskModeFill})

	if err := e.m.reconcileDisks(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.diskRow(t, sealing.ID); got.Version != 2 || !exists(t, e.m.sealedPath(sealing.ID, 2)) {
		t.Fatalf("the sweep removed the newly sealed version: row %+v", got)
	}
	if exists(t, e.m.sealedPath(sealing.ID, 1)) {
		t.Fatal("the replaced version was kept")
	}
	if !exists(t, e.m.fillPath(fresh.ID, claimer.ID)) {
		t.Fatal("the sweep removed a fill claimed during the pass")
	}
}

// TestOrphanSweepRacesClaimsAndSeals runs sweeps against claims and releases
// at once (go test -race): no in-use image is ever removed.
func TestOrphanSweepRacesClaimsAndSeals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "busy", "/busy", 5)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = e.m.removeDiskOrphans(ctx)
			}
		}
	}()
	for i := 0; i < 5; i++ {
		c := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
		if !exists(t, e.m.fillPath(d.ID, c.ID)) {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d: the sweep removed a fresh fill", i)
		}
		if _, err := e.m.Release(ctx, a, c.ID); err != nil {
			t.Fatal(err)
		}
		e.m.Wait()
		row := e.diskRow(t, d.ID)
		if !exists(t, e.m.sealedPath(d.ID, row.Version)) {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d: the sweep removed sealed version %d", i, row.Version)
		}
	}
	close(stop)
	wg.Wait()
}

// TestFullPoolOfStoppedContainersStopsNobody: the container disk pool counts
// stopped containers, so stopping a running one cannot relieve it. With free
// space above the floor the reconciler leaves running containers alone, and
// alerts once rather than every pass.
func TestFullPoolOfStoppedContainersStopsNobody(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	stopped := e.create(t, a)
	if _, err := e.m.Release(ctx, a, stopped.ID); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	e.clk.add(time.Second)
	running := e.create(t, e.caller("s2"))
	// The fake allocates 1 MiB per data disk: with the pool shrunk to 0 GiB
	// after both creates, the stopped container's disk alone fills it.
	e.m.cfg.Limits.DiskPoolGiB = 0

	for i := 0; i < 3; i++ {
		e.m.Reconcile(ctx)
		e.m.Wait()
	}
	if c, _ := e.st.Container(ctx, running.ID); c.State != store.StateRunning {
		t.Fatalf("a full pool stopped a running container: %s/%s", c.State, c.StopReason)
	}
	if n := e.al.count("disk pool full"); n != 1 {
		t.Fatalf("pool alerts: %d, want 1", n)
	}
}

// TestDestroyKeepsAPendingSealsImage: a seal whose rename failed leaves the row
// at the new version and the working image as its only copy. Destroying the
// filling container before the reconciler runs must not delete it; rule 1 then
// renames it into place and a copy works.
func TestDestroyKeepsAPendingSealsImage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	d := e.newDisk(t, a, "pending", "/pending", 5)
	filler := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	// The VM is gone and the row is sealed, but the rename never happened.
	if _, err := e.m.Release(ctx, a, filler.ID); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	wp := e.m.fillPath(d.ID, filler.ID)
	v1 := e.m.sealedPath(d.ID, 1)
	if err := os.Rename(v1, wp); err != nil {
		t.Fatal(err)
	}

	e.m.Destroy(ctx, filler.ID)
	if !exists(t, wp) {
		t.Fatal("destroy deleted the only image of the disk's current version")
	}
	if err := e.m.reconcileDisks(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(t, v1) || exists(t, wp) {
		t.Fatalf("rule 1 did not finish the seal: v1 %v, working %v", exists(t, v1), exists(t, wp))
	}
	b := e.caller("s2")
	c := e.createWith(t, b, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	if !exists(t, e.m.copyPath(c.ID, 1)) {
		t.Fatal("no copy after the seal finished")
	}
}

// TestCloneVersionKeepsTheCause: a version gone with no newer one reports the
// clone's not-exist error, wrapped.
func TestCloneVersionKeepsTheCause(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := e.sealedDisk(t, e.caller("s1"), "gone", "/gone", 5)
	if err := os.Remove(e.m.sealedPath(d.ID, d.Version)); err != nil {
		t.Fatal(err)
	}
	_, _, err := e.m.cloneVersion(ctx, d.ID, d.Version, filepath.Join(t.TempDir(), "dst.img"))
	if !errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "%!w") {
		t.Fatalf("err %v", err)
	}
}
