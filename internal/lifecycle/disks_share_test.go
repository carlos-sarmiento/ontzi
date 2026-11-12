package lifecycle

import (
	"context"
	"os"
	"testing"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// TestDisksAreSharedAcrossOneAgentsSessions is FR-2b's one exception to
// session-owned storage: a disk belongs to the agent, so any session of that
// agent fills it and any other session copies what that fill sealed.
func TestDisksAreSharedAcrossOneAgentsSessions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.caller("s1")
	d := e.newDisk(t, owner, "shared", "/cache", 5)

	filler := e.caller("s2")
	f := e.createWith(t, filler, DiskSpec{ID: d.ID, Mode: store.DiskModeFill})
	if _, err := e.m.Release(ctx, filler, f.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskReady || got.Version != 1 {
		t.Fatalf("another session's fill did not seal: %+v", got)
	}

	copier := e.caller("s3")
	iss := e.createWith(t, copier, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	if len(iss.Disks) != 1 || iss.Disks[0].MountPath != "/cache" || iss.Disks[0].Version != 1 {
		t.Fatalf("another session could not copy it: %+v", iss.Disks)
	}
	// Ownership is the agent, not the session: the creating session may still
	// delete what another session filled.
	if _, err := e.m.Release(ctx, copier, iss.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteDisk(ctx, owner, d.ID); err != nil {
		t.Fatalf("the creating session could not delete the disk: %v", err)
	}
}

// TestTwoCopiesRunAtOnce is the unit-level version of the build-host gate check:
// two containers hold copies of the same sealed version together, each writes
// to its own, and neither the sibling nor the sealed version ever sees it.
func TestTwoCopiesRunAtOnce(t *testing.T) {
	e := newEnv(t)
	a := e.caller("s1")
	d := e.sealedDisk(t, a, "shared", "/cache", 5)
	sealed := e.m.sealedPath(d.ID, 1)
	before, err := os.ReadFile(sealed)
	if err != nil {
		t.Fatal(err)
	}

	first := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	second := e.createWith(t, a, DiskSpec{ID: d.ID, Mode: store.DiskModeCopy})
	p1, p2 := e.m.copyPath(first.ID, 1), e.m.copyPath(second.ID, 1)
	if p1 == p2 {
		t.Fatal("the two containers share one image")
	}
	if err := os.WriteFile(p1, []byte("written by the first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(p2); err != nil || string(b) != string(before) {
		t.Fatalf("the sibling copy saw the write: %q %v", b, err)
	}
	if b, err := os.ReadFile(sealed); err != nil || string(b) != string(before) {
		t.Fatalf("the sealed version saw the write: %q %v", b, err)
	}
	if got := e.diskRow(t, d.ID); got.State != store.DiskReady || got.Version != 1 {
		t.Fatalf("copies changed the disk row: %+v", got)
	}
}
