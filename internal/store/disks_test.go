package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDiskStateTransitions covers the conditional updates the fill lifecycle
// depends on: the claim only takes a free disk, and seal and discard both end a
// fill only while it is still the given container's, so a create can never end
// another create's fill.
func TestDiskStateTransitions(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state", "ontzi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Unix(1000, 0).UTC()
	tx := func(f func(db *Tx) error) {
		t.Helper()
		if err := st.Tx(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	tx(func(db *Tx) error {
		return db.InsertDisk(&Disk{ID: "dsk_a", Agent: "agent-a", Name: "cache", SizeGiB: 5,
			MountPath: "/cache", State: DiskEmpty, CreatedAt: now})
	})

	// The claim takes the disk only from empty or ready.
	var claimed bool
	tx(func(db *Tx) error {
		var err error
		claimed, err = db.ClaimFill("dsk_a", "ctr_1")
		return err
	})
	if !claimed {
		t.Fatal("claim of an empty disk refused")
	}
	tx(func(db *Tx) error {
		return db.InsertContainerDisk(&ContainerDisk{ContainerID: "ctr_1", DiskID: "dsk_a",
			Mode: DiskModeFill, Slot: 1, MountPath: "/cache"})
	})
	tx(func(db *Tx) error {
		if ok, err := db.ClaimFill("dsk_a", "ctr_2"); err != nil || ok {
			t.Errorf("second claim = %v %v, want false", ok, err)
		}
		return nil
	})
	// The owner cannot claim it twice either.
	tx(func(db *Tx) error {
		if ok, err := db.ClaimFill("dsk_a", "ctr_1"); err != nil || ok {
			t.Errorf("re-claim by the owner = %v %v, want false", ok, err)
		}
		return nil
	})

	// Only the filling container can seal or discard it.
	tx(func(db *Tx) error {
		if _, ok, err := db.SealFill("dsk_a", "ctr_2"); err != nil || ok {
			t.Errorf("seal by another container = %v %v, want false", ok, err)
		}
		if ok, err := db.DiscardFill("dsk_a", "ctr_2"); err != nil || ok {
			t.Errorf("discard by another container = %v %v, want false", ok, err)
		}
		return nil
	})
	d, err := st.Disk(ctx, "dsk_a")
	if err != nil {
		t.Fatal(err)
	}
	if d.State != DiskFilling || d.Version != 0 || d.FillingContainerID != "ctr_1" {
		t.Fatalf("the refused seal changed the row: %+v", d)
	}

	// The real seal: version up, state ready, sealed_at set, claim cleared, and
	// the fill row ended in the same transaction.
	var version int
	tx(func(db *Tx) error {
		var ok bool
		var err error
		version, ok, err = db.SealFill("dsk_a", "ctr_1")
		if err != nil || !ok {
			t.Fatalf("seal = %d %v %v", version, ok, err)
		}
		return nil
	})
	if version != 1 {
		t.Fatalf("sealed version %d, want 1", version)
	}
	d, _ = st.Disk(ctx, "dsk_a")
	if d.State != DiskReady || d.Version != 1 || d.FillingContainerID != "" || d.SealedAt == nil {
		t.Fatalf("after the seal: %+v", d)
	}
	rows, err := st.ContainerDisks(ctx, "ctr_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].EndedAt == nil {
		t.Fatalf("the fill row was not ended: %+v", rows)
	}
	// Sealing twice does not bump the version again.
	tx(func(db *Tx) error {
		if v, ok, err := db.SealFill("dsk_a", "ctr_1"); err != nil || ok {
			t.Errorf("second seal = %d %v %v, want false", v, ok, err)
		}
		return nil
	})

	// A refill, then a discard: the state returns to what the version implies
	// (ready at 1, empty at 0) and the claim is cleared.
	tx(func(db *Tx) error {
		if ok, err := db.ClaimFill("dsk_a", "ctr_3"); err != nil || !ok {
			t.Fatalf("refill claim = %v %v", ok, err)
		}
		return db.InsertContainerDisk(&ContainerDisk{ContainerID: "ctr_3", DiskID: "dsk_a",
			Mode: DiskModeFill, Slot: 1, MountPath: "/cache"})
	})
	tx(func(db *Tx) error {
		if ok, err := db.DiscardFill("dsk_a", "ctr_3"); err != nil || !ok {
			t.Fatalf("discard = %v %v", ok, err)
		}
		return nil
	})
	d, _ = st.Disk(ctx, "dsk_a")
	if d.State != DiskReady || d.Version != 1 || d.FillingContainerID != "" {
		t.Fatalf("discard at version 1: %+v", d)
	}
	rows, _ = st.ContainerDisks(ctx, "ctr_3")
	if len(rows) != 1 || rows[0].EndedAt == nil {
		t.Fatalf("the discarded fill row was not ended: %+v", rows)
	}

	// A disk that is being filled cannot be deleted; one that is not can. The
	// deleted row still answers an ID lookup but leaves the per-agent count,
	// the listings and its name.
	tx(func(db *Tx) error {
		if ok, err := db.ClaimFill("dsk_a", "ctr_4"); err != nil || !ok {
			t.Fatalf("claim for the delete test = %v %v", ok, err)
		}
		if _, ok, err := db.DeleteDisk("dsk_a"); err != nil || ok {
			t.Errorf("delete of a filling disk = %v %v, want false", ok, err)
		}
		return nil
	})
	tx(func(db *Tx) error {
		if ok, err := db.DiscardFill("dsk_a", "ctr_4"); err != nil || !ok {
			t.Fatalf("discard for the delete test = %v %v", ok, err)
		}
		prev, ok, err := db.DeleteDisk("dsk_a")
		if err != nil || !ok || prev != DiskReady {
			t.Fatalf("delete = %q %v %v", prev, ok, err)
		}
		return nil
	})
	d, _ = st.Disk(ctx, "dsk_a")
	if d.State != DiskDeleted {
		t.Fatalf("deleted row: %+v", d)
	}
	ids, err := st.DiskIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ids["dsk_a"] {
		t.Fatal("a deleted disk vanished from DiskIDs")
	}
	live, err := st.AllDisks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 0 {
		t.Fatalf("AllDisks still lists a deleted disk: %+v", live)
	}
	tx(func(db *Tx) error {
		return db.InsertDisk(&Disk{ID: "dsk_b", Agent: "agent-a", Name: "cache", SizeGiB: 5,
			MountPath: "/cache", State: DiskEmpty, CreatedAt: now})
	})
	n, err := st.AgentDisks(ctx, "agent-a")
	if err != nil || len(n) != 1 || n[0].ID != "dsk_b" {
		t.Fatalf("a deleted row blocks its name or is still listed: %+v %v", n, err)
	}
	// The name is unique among live rows only, and only per agent.
	if err := st.Tx(ctx, func(db *Tx) error {
		return db.InsertDisk(&Disk{ID: "dsk_c", Agent: "agent-a", Name: "cache", SizeGiB: 5,
			MountPath: "/other", State: DiskEmpty, CreatedAt: now})
	}); err == nil {
		t.Fatal("a duplicate live name was accepted")
	}
	if err := st.Tx(ctx, func(db *Tx) error {
		return db.InsertDisk(&Disk{ID: "dsk_d", Agent: "ghost", Name: "cache", SizeGiB: 5,
			MountPath: "/other", State: DiskEmpty, CreatedAt: now})
	}); err != nil {
		t.Fatalf("another agent's same name refused: %v", err)
	}

	// Idle expiry: a disk that was never filled or copied is idle from its
	// creation (the deleted row is not), and TouchDisk puts it back out of the
	// window. The live disks are dsk_b (agent-a) and dsk_d (ghost); dsk_c was the
	// rejected duplicate name and was never inserted.
	idle, err := st.IdleDisks(ctx, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if ids := idleIDs(idle); ids != "dsk_b dsk_d" {
		t.Fatalf("idle disks = %q, want %q", ids, "dsk_b dsk_d")
	}
	tx(func(db *Tx) error { return db.TouchDisk("dsk_b") })
	idle, _ = st.IdleDisks(ctx, now.Add(time.Hour))
	if ids := idleIDs(idle); ids != "dsk_d" {
		t.Fatalf("after TouchDisk, idle = %q, want %q", ids, "dsk_d")
	}
}

func idleIDs(ds []*Disk) string {
	s := make([]string, 0, len(ds))
	for _, d := range ds {
		s = append(s, d.ID)
	}
	return strings.Join(s, " ")
}
