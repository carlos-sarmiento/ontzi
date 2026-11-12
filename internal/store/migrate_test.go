package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// oldSchema is the released build's schema (PRAGMA user_version 0), copied
// verbatim from it: events.kind has a CHECK list without the warm-disk kinds
// and there are no disks tables. Production databases already have exactly
// this, so Open has to upgrade it in place rather than rely on
// CREATE TABLE IF NOT EXISTS, which cannot change a CHECK constraint.
const oldSchema = `CREATE TABLE IF NOT EXISTS containers (
  id TEXT PRIMARY KEY,
  session_id TEXT NOT NULL,
  agent TEXT NOT NULL,
  grant_id TEXT NOT NULL,
  grant_expires_at INTEGER NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('provisioning','running','stopping','stopped','destroyed')),
  memory_gib INTEGER NOT NULL,
  cpus INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  lease_ends_at INTEGER NOT NULL,
  stopped_at INTEGER,
  grace_ends_at INTEGER,
  stop_reason TEXT NOT NULL DEFAULT '' CHECK (stop_reason IN ('','released','lease_expired','grant_expired','grant_revoked','vm_died','disk_pressure','provision_interrupted')),
  ip TEXT NOT NULL DEFAULT '',
  hop_pubkey TEXT NOT NULL DEFAULT '',
  agent_key_fp TEXT,
  backup_id TEXT NOT NULL DEFAULT '',
  peak_mem_bytes INTEGER NOT NULL DEFAULT 0,
  vm_seq INTEGER NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX IF NOT EXISTS containers_agent_key ON containers(agent_key_fp) WHERE agent_key_fp IS NOT NULL;
CREATE INDEX IF NOT EXISTS containers_session ON containers(session_id);
CREATE TABLE IF NOT EXISTS backups (
  id TEXT PRIMARY KEY,
  container_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('taking','available','skipped','failed','expired','evicted')),
  size_bytes INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  expires_at INTEGER,
  skip_reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS transfers (
  handle TEXT PRIMARY KEY,
  session_id TEXT NOT NULL,
  container_id TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  path TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
  at INTEGER NOT NULL,
  session_id TEXT NOT NULL,
  agent TEXT NOT NULL,
  container_id TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('create','extend','stop','resume','restore','destroy','backup_taken','backup_skipped','backup_failed','backup_evicted','backup_expired','key_issued','key_downloaded','grant_revoked','orphan_removed','refused','takeover')),
  detail TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_container ON events(container_id);
CREATE TABLE IF NOT EXISTS revoked_grants (
  grant_id TEXT PRIMARY KEY,
  revoked_at INTEGER NOT NULL
);`

// TestMigrateFromV0 opens a database written by the released build and checks
// that Open rebuilds events with the extended kind list, keeps the rows, keeps
// the index, adds the warm-disk tables and records the version.
func TestMigrateFromV0(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "ontzi.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO events (at, session_id, agent, container_id, kind, detail)
VALUES (1,'s1','agent-a','ctr_1','create','{"memory_gib":8}')`); err != nil {
		t.Fatalf("seed with the old kind list: %v", err)
	}
	// The old schema really does reject a warm-disk kind: that is what makes
	// this a migration and not just a CREATE TABLE IF NOT EXISTS.
	if _, err := db.Exec(`INSERT INTO events (at, session_id, agent, container_id, kind, detail)
VALUES (2,'s1','agent-a','','disk_seal','{}')`); err == nil {
		db.Close()
		t.Fatal("the old schema accepted disk_seal; the test schema is not the old one")
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on a v0 database: %v", err)
	}
	defer st.Close()

	var v int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	ctx := context.Background()

	evs, err := st.Events(ctx, "ctr_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Kind != "create" || evs[0].Detail["memory_gib"] != float64(8) {
		t.Fatalf("pre-migration events did not survive: %+v", evs)
	}

	// Every kind, old and new, is accepted after the migration.
	for _, kind := range []string{"create", "takeover", "disk_create", "disk_fill", "disk_seal",
		"disk_fill_discarded", "disk_copy", "disk_delete", "disk_expired"} {
		if err := st.LogEvent(ctx, Event{SessionID: "s1", Agent: "agent-a", Kind: kind}); err != nil {
			t.Fatalf("kind %s after migration: %v", kind, err)
		}
	}
	// And an unknown one is still refused.
	if err := st.LogEvent(ctx, Event{Kind: "not_a_kind"}); err == nil {
		t.Fatal("an unknown kind was accepted")
	}

	// The events index came through the rebuild.
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='events_container'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("events_container index missing after the migration")
	}

	// The new tables are usable.
	now := time.Unix(100, 0).UTC()
	if err := st.Tx(ctx, func(tx *Tx) error {
		if err := tx.InsertDisk(&Disk{ID: "dsk_1", Agent: "agent-a", Name: "cache", SizeGiB: 5,
			MountPath: "/cache", State: DiskEmpty, CreatedAt: now}); err != nil {
			return err
		}
		claimed, err := tx.ClaimFill("dsk_1", "ctr_1")
		if err != nil || !claimed {
			t.Fatalf("ClaimFill = %v, %v", claimed, err)
		}
		return tx.InsertContainerDisk(&ContainerDisk{ContainerID: "ctr_1", DiskID: "dsk_1",
			Mode: DiskModeFill, Slot: 1, MountPath: "/cache"})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Disk(ctx, "dsk_1"); err != nil {
		t.Fatalf("disks table after migration: %v", err)
	}
	if cds, err := st.ContainerDisks(ctx, "ctr_1"); err != nil || len(cds) != 1 {
		t.Fatalf("container_disks after migration: %+v, %v", cds, err)
	}

	// A second Open is a no-op (a fresh database lands on schemaVersion too).
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer st2.Close()
	if evs, err := st2.QueryEvents(ctx, EventFilter{SessionID: "s1"}); err != nil || len(evs) != 10 {
		t.Fatalf("events after re-Open = %d, %v (want the seeded one plus the nine kinds)", len(evs), err)
	}
}

// TestFreshDatabaseIsMigrated checks a brand new database ends at
// schemaVersion with the extended kind list, the same shape as an upgraded one.
func TestFreshDatabaseIsMigrated(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state", "ontzi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var v int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	if err := st.LogEvent(context.Background(), Event{Kind: "disk_expired"}); err != nil {
		t.Fatalf("a fresh database rejected disk_expired: %v", err)
	}
}
