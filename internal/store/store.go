// Package store is ontzi's SQLite state: containers, backups, transfers,
// the audit events and revoked grants. Times are stored as Unix seconds.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Container states (exhaustive).
const (
	StateProvisioning = "provisioning"
	StateRunning      = "running"
	StateStopping     = "stopping"
	StateStopped      = "stopped"
	StateDestroyed    = "destroyed"
)

// Stop reasons (exhaustive).
const (
	ReasonReleased     = "released"
	ReasonLeaseExpired = "lease_expired"
	ReasonGrantExpired = "grant_expired"
	ReasonGrantRevoked = "grant_revoked"
	ReasonVMDied       = "vm_died"
	ReasonDiskPressure = "disk_pressure"
	// ReasonProvisionInterrupted: a restart interrupted a resume.
	ReasonProvisionInterrupted = "provision_interrupted"
)

// Backup states (exhaustive).
const (
	BackupTaking    = "taking"
	BackupAvailable = "available"
	BackupSkipped   = "skipped"
	BackupFailed    = "failed"
	BackupExpired   = "expired"
	BackupEvicted   = "evicted"
)

// Disk states (exhaustive), docs/warm-disks.md.
const (
	DiskEmpty   = "empty"   // created, never sealed (version 0)
	DiskFilling = "filling" // a working image is attached to one VM
	DiskReady   = "ready"   // a sealed version exists
	DiskDeleted = "deleted" // images removed; the row is kept
)

// Container-disk modes (exhaustive).
const (
	DiskModeFill = "fill" // one container fills the disk; ends at its stop
	DiskModeCopy = "copy" // a per-container clone of the sealed version
)

// ErrNotFound means no row matched (including rows owned by another session).
var ErrNotFound = errors.New("store: not found")

// ErrConflict means a compare-and-set on state lost.
var ErrConflict = errors.New("store: state changed")

// transitions lists every legal container state change.
var transitions = map[string][]string{
	StateProvisioning: {StateRunning, StateStopping, StateDestroyed},
	StateRunning:      {StateStopping},
	StateStopping:     {StateStopped, StateDestroyed},
	StateStopped:      {StateProvisioning, StateDestroyed},
}

// Legal reports whether from -> to is an allowed transition.
func Legal(from, to string) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// Container is one row of containers.
type Container struct {
	ID             string
	SessionID      string
	Agent          string
	GrantID        string
	GrantExpiresAt time.Time
	State          string
	MemoryGiB      int
	CPUs           int
	CreatedAt      time.Time
	LeaseEndsAt    time.Time
	StoppedAt      *time.Time
	GraceEndsAt    *time.Time
	StopReason     string
	IP             string
	HopPubkey      string
	AgentKeyFP     string
	BackupID       string
	PeakMemBytes   int64
	VMSeq          int
}

// VMID is the containerd container and task ID of the current VM.
func (c *Container) VMID() string { return fmt.Sprintf("%s-%d", c.ID, c.VMSeq) }

// Backup is one row of backups.
type Backup struct {
	ID          string
	ContainerID string
	SessionID   string
	State       string
	SizeBytes   int64
	CreatedAt   time.Time
	ExpiresAt   *time.Time
	SkipReason  string
}

// Transfer is one pending key download.
type Transfer struct {
	Handle      string
	SessionID   string
	ContainerID string
	ExpiresAt   time.Time
	Path        string
}

// Event is one audit record.
type Event struct {
	At          time.Time
	SessionID   string
	Agent       string
	ContainerID string
	Kind        string
	Detail      map[string]any
}

// eventKinds is the events.kind CHECK list. The released schema
// (PRAGMA user_version 0) had the base list; the warm-disk kinds arrived with
// version 1, which migrate() installs by rebuilding the table.
const eventKinds = `'create','extend','stop','resume','restore','destroy','backup_taken','backup_skipped','backup_failed','backup_evicted','backup_expired','key_issued','key_downloaded','grant_revoked','orphan_removed','refused','takeover','disk_create','disk_fill','disk_seal','disk_fill_discarded','disk_copy','disk_delete','disk_expired'`

// disksSchema is the part of the schema that version 1 adds.
const disksSchema = `
CREATE TABLE IF NOT EXISTS disks (
  id TEXT PRIMARY KEY,
  agent TEXT NOT NULL,
  name TEXT NOT NULL,
  size_gib INTEGER NOT NULL,
  mount_path TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('empty','filling','ready','deleted')),
  version INTEGER NOT NULL DEFAULT 0,
  filling_container_id TEXT,
  created_at INTEGER NOT NULL,
  sealed_at INTEGER,
  last_used_at INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS disks_agent_name ON disks(agent, name) WHERE state<>'deleted';
CREATE TABLE IF NOT EXISTS container_disks (
  container_id TEXT NOT NULL,
  disk_id TEXT NOT NULL,
  mode TEXT NOT NULL CHECK (mode IN ('fill','copy')),
  version INTEGER,
  slot INTEGER NOT NULL,
  mount_path TEXT NOT NULL,
  ended_at INTEGER,
  PRIMARY KEY (container_id, slot)
);
CREATE INDEX IF NOT EXISTS container_disks_disk ON container_disks(disk_id);
`

// schemaVersion is the PRAGMA user_version this build needs.
const schemaVersion = 1

// Store wraps the database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS containers (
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
);
`

// Open opens (and creates) the database at path in WAL mode. It creates
// path's directory (mode 0700) first: on a fresh host nothing else has made
// data_dir/state yet, and SQLite does not create directories.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("store: create %s: %w", filepath.Dir(path), err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, now: time.Now}, nil
}

// migrate brings a database written by an older build up to schemaVersion.
// Production already has the version 0 schema, whose events.kind CHECK list
// predates the warm-disk kinds; a CHECK constraint cannot be altered in place,
// so events is rebuilt (create events_new with the extended CHECK, copy, drop,
// rename, recreate its index) and the new tables are added, all in one
// transaction, before user_version is raised. A database already at or above
// schemaVersion is left alone.
func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("store: user_version: %w", err)
	}
	if v >= schemaVersion {
		return nil
	}
	if v != 0 {
		return fmt.Errorf("store: unknown schema version %d", v)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`
CREATE TABLE events_new (
  at INTEGER NOT NULL,
  session_id TEXT NOT NULL,
  agent TEXT NOT NULL,
  container_id TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN (` + eventKinds + `)),
  detail TEXT NOT NULL
);
INSERT INTO events_new (at, session_id, agent, container_id, kind, detail)
  SELECT at, session_id, agent, container_id, kind, detail FROM events;
DROP TABLE events;
ALTER TABLE events_new RENAME TO events;
CREATE INDEX IF NOT EXISTS events_container ON events(container_id);
` + disksSchema + `
PRAGMA user_version = ` + fmt.Sprint(schemaVersion) + `;`); err != nil {
		return fmt.Errorf("store: migrate to v%d: %w", schemaVersion, err)
	}
	return tx.Commit()
}

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Now is the store's clock.
func (s *Store) Now() time.Time { return s.now() }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Tx runs fn in one immediate transaction.
func (s *Store) Tx(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(&Tx{tx: tx, s: s}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Tx is a transaction handle.
type Tx struct {
	tx *sql.Tx
	s  *Store
}

func unix(t time.Time) int64 { return t.Unix() }

func optUnix(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Unix()
}

func fromUnix(v int64) time.Time { return time.Unix(v, 0).UTC() }

func optFrom(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromUnix(v.Int64)
	return &t
}

const containerCols = `id, session_id, agent, grant_id, grant_expires_at, state, memory_gib, cpus,
created_at, lease_ends_at, stopped_at, grace_ends_at, stop_reason, ip, hop_pubkey, agent_key_fp,
backup_id, peak_mem_bytes, vm_seq`

type scanner interface{ Scan(...any) error }

func scanContainer(row scanner) (*Container, error) {
	var c Container
	var grantExp, created, lease int64
	var stopped, grace sql.NullInt64
	var fp sql.NullString
	err := row.Scan(&c.ID, &c.SessionID, &c.Agent, &c.GrantID, &grantExp, &c.State, &c.MemoryGiB, &c.CPUs,
		&created, &lease, &stopped, &grace, &c.StopReason, &c.IP, &c.HopPubkey, &fp,
		&c.BackupID, &c.PeakMemBytes, &c.VMSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.GrantExpiresAt, c.CreatedAt, c.LeaseEndsAt = fromUnix(grantExp), fromUnix(created), fromUnix(lease)
	c.StoppedAt, c.GraceEndsAt = optFrom(stopped), optFrom(grace)
	c.AgentKeyFP = fp.String
	return &c, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// InsertContainer inserts a new row.
func (t *Tx) InsertContainer(c *Container) error {
	_, err := t.tx.Exec(`INSERT INTO containers (`+containerCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.SessionID, c.Agent, c.GrantID, unix(c.GrantExpiresAt), c.State, c.MemoryGiB, c.CPUs,
		unix(c.CreatedAt), unix(c.LeaseEndsAt), optUnix(c.StoppedAt), optUnix(c.GraceEndsAt), c.StopReason,
		c.IP, c.HopPubkey, nullable(c.AgentKeyFP), c.BackupID, c.PeakMemBytes, c.VMSeq)
	return err
}

// UpdateContainer writes every mutable column, but only if the row is still
// in state from (compare-and-set). It refuses illegal transitions.
func (t *Tx) UpdateContainer(c *Container, from string) error {
	if from != c.State && !Legal(from, c.State) {
		return fmt.Errorf("store: illegal transition %s -> %s", from, c.State)
	}
	res, err := t.tx.Exec(`UPDATE containers SET session_id=?, grant_id=?, grant_expires_at=?, state=?,
memory_gib=?, cpus=?, lease_ends_at=?, stopped_at=?, grace_ends_at=?, stop_reason=?, ip=?, hop_pubkey=?,
agent_key_fp=?, backup_id=?, peak_mem_bytes=?, vm_seq=? WHERE id=? AND state=?`,
		c.SessionID, c.GrantID, unix(c.GrantExpiresAt), c.State, c.MemoryGiB, c.CPUs, unix(c.LeaseEndsAt),
		optUnix(c.StoppedAt), optUnix(c.GraceEndsAt), c.StopReason, c.IP, c.HopPubkey, nullable(c.AgentKeyFP),
		c.BackupID, c.PeakMemBytes, c.VMSeq, c.ID, from)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
	}
	return nil
}

// Container reads one row by ID regardless of owner.
func (t *Tx) Container(id string) (*Container, error) {
	return scanContainer(t.tx.QueryRow(`SELECT `+containerCols+` FROM containers WHERE id=?`, id))
}

// Container reads one row by ID regardless of owner.
func (s *Store) Container(ctx context.Context, id string) (*Container, error) {
	return scanContainer(s.db.QueryRowContext(ctx, `SELECT `+containerCols+` FROM containers WHERE id=?`, id))
}

// OwnedContainer reads a row only if session owns it and it is not destroyed.
func (s *Store) OwnedContainer(ctx context.Context, id, session string) (*Container, error) {
	c, err := s.Container(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.SessionID != session || c.State == StateDestroyed {
		return nil, ErrNotFound
	}
	return c, nil
}

// ByAgentKey returns the running container whose agent key has fingerprint fp.
func (s *Store) ByAgentKey(ctx context.Context, fp string) (*Container, error) {
	return scanContainer(s.db.QueryRowContext(ctx, `SELECT `+containerCols+` FROM containers WHERE agent_key_fp=? AND state='running'`, fp))
}

func (s *Store) queryContainers(ctx context.Context, where string, args ...any) ([]*Container, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+containerCols+` FROM containers WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Container
	for rows.Next() {
		c, err := scanContainer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SessionContainers lists a session's non-destroyed containers.
func (s *Store) SessionContainers(ctx context.Context, session string) ([]*Container, error) {
	return s.queryContainers(ctx, `session_id=? AND state<>'destroyed'`, session)
}

// ContainersIn lists rows in any of the given states.
func (s *Store) ContainersIn(ctx context.Context, states ...string) ([]*Container, error) {
	if len(states) == 0 {
		return nil, nil
	}
	q := "state IN (?" + repeat(",?", len(states)-1) + ")"
	args := make([]any, len(states))
	for i, st := range states {
		args[i] = st
	}
	return s.queryContainers(ctx, q, args...)
}

func repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}

// Admission is what create's step 1 checks.
type Admission struct {
	SessionActive int
	AllocatedMiB  int64
}

// Admission counts the session's live containers and the allocated memory
// (limit plus base) of every provisioning, running or stopping container.
func (t *Tx) Admission(session string, baseMiB int) (Admission, error) {
	var a Admission
	err := t.tx.QueryRow(`SELECT COUNT(*) FROM containers WHERE session_id=? AND state IN ('provisioning','running','stopping')`, session).Scan(&a.SessionActive)
	if err != nil {
		return a, err
	}
	err = t.tx.QueryRow(`SELECT COALESCE(SUM(memory_gib*1024 + ?),0) FROM containers WHERE state IN ('provisioning','running','stopping')`, baseMiB).Scan(&a.AllocatedMiB)
	return a, err
}

// AllocatedMiB is the allocated memory of every live VM.
func (s *Store) AllocatedMiB(ctx context.Context, baseMiB int) (int64, error) {
	var v int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(memory_gib*1024 + ?),0) FROM containers WHERE state IN ('provisioning','running','stopping')`, baseMiB).Scan(&v)
	return v, err
}

// LogEvent appends an audit event.
func (t *Tx) LogEvent(e Event) error {
	detail := e.Detail
	if detail == nil {
		detail = map[string]any{}
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	at := e.At
	if at.IsZero() {
		at = t.s.now()
	}
	_, err = t.tx.Exec(`INSERT INTO events (at, session_id, agent, container_id, kind, detail) VALUES (?,?,?,?,?,?)`,
		unix(at), e.SessionID, e.Agent, e.ContainerID, e.Kind, string(b))
	return err
}

// LogEvent appends an audit event outside any other transaction.
func (s *Store) LogEvent(ctx context.Context, e Event) error {
	return s.Tx(ctx, func(t *Tx) error { return t.LogEvent(e) })
}

// Events returns a container's events, oldest first (audit queries).
func (s *Store) Events(ctx context.Context, containerID string) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, session_id, agent, container_id, kind, detail FROM events WHERE container_id=? ORDER BY rowid`, containerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		var detail string
		if err := rows.Scan(&at, &e.SessionID, &e.Agent, &e.ContainerID, &e.Kind, &detail); err != nil {
			return nil, err
		}
		e.At = fromUnix(at)
		_ = json.Unmarshal([]byte(detail), &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}

// RevokeGrant records a revoked grant; it is idempotent.
func (t *Tx) RevokeGrant(grantID string) error {
	_, err := t.tx.Exec(`INSERT OR IGNORE INTO revoked_grants (grant_id, revoked_at) VALUES (?,?)`, grantID, unix(t.s.now()))
	return err
}

// GrantRevoked reports whether grantID was revoked.
func (t *Tx) GrantRevoked(grantID string) (bool, error) {
	var n int
	err := t.tx.QueryRow(`SELECT COUNT(*) FROM revoked_grants WHERE grant_id=?`, grantID).Scan(&n)
	return n > 0, err
}

// RevokedGrantContainers lists provisioning and running rows whose grant was revoked.
func (s *Store) RevokedGrantContainers(ctx context.Context) ([]*Container, error) {
	return s.queryContainers(ctx, `state IN ('provisioning','running') AND grant_id IN (SELECT grant_id FROM revoked_grants)`)
}

// InsertTransfer records a pending key download.
func (t *Tx) InsertTransfer(tr Transfer) error {
	_, err := t.tx.Exec(`INSERT INTO transfers (handle, session_id, container_id, expires_at, path) VALUES (?,?,?,?,?)`,
		tr.Handle, tr.SessionID, tr.ContainerID, unix(tr.ExpiresAt), tr.Path)
	return err
}

func scanTransfer(row scanner) (*Transfer, error) {
	var tr Transfer
	var exp int64
	err := row.Scan(&tr.Handle, &tr.SessionID, &tr.ContainerID, &exp, &tr.Path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	tr.ExpiresAt = fromUnix(exp)
	return &tr, nil
}

// Transfer reads a transfer by handle.
func (s *Store) Transfer(ctx context.Context, handle string) (*Transfer, error) {
	return scanTransfer(s.db.QueryRowContext(ctx, `SELECT handle, session_id, container_id, expires_at, path FROM transfers WHERE handle=?`, handle))
}

// ContainerTransfers lists the transfers of a container.
func (t *Tx) ContainerTransfers(containerID string) ([]Transfer, error) {
	return t.transfers(`container_id=?`, containerID)
}

// ExpiredTransfers lists transfers past their expiry.
func (s *Store) ExpiredTransfers(ctx context.Context) ([]Transfer, error) {
	var out []Transfer
	err := s.Tx(ctx, func(t *Tx) error {
		var err error
		out, err = t.transfers(`expires_at<=?`, unix(s.now()))
		return err
	})
	return out, err
}

// AllTransfers lists every transfer.
func (s *Store) AllTransfers(ctx context.Context) ([]Transfer, error) {
	var out []Transfer
	err := s.Tx(ctx, func(t *Tx) error {
		var err error
		out, err = t.transfers(`1=1`)
		return err
	})
	return out, err
}

func (t *Tx) transfers(where string, args ...any) ([]Transfer, error) {
	rows, err := t.tx.Query(`SELECT handle, session_id, container_id, expires_at, path FROM transfers WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Transfer
	for rows.Next() {
		tr, err := scanTransfer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *tr)
	}
	return out, rows.Err()
}

// DeleteTransfer removes a transfer row.
func (t *Tx) DeleteTransfer(handle string) error {
	_, err := t.tx.Exec(`DELETE FROM transfers WHERE handle=?`, handle)
	return err
}

// DeleteTransfer removes a transfer row.
func (s *Store) DeleteTransfer(ctx context.Context, handle string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.DeleteTransfer(handle) })
}

const backupCols = `id, container_id, session_id, state, size_bytes, created_at, expires_at, skip_reason`

func scanBackup(row scanner) (*Backup, error) {
	var b Backup
	var created int64
	var exp sql.NullInt64
	err := row.Scan(&b.ID, &b.ContainerID, &b.SessionID, &b.State, &b.SizeBytes, &created, &exp, &b.SkipReason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	b.CreatedAt, b.ExpiresAt = fromUnix(created), optFrom(exp)
	return &b, nil
}

// InsertBackup inserts a backup row.
func (t *Tx) InsertBackup(b *Backup) error {
	_, err := t.tx.Exec(`INSERT INTO backups (`+backupCols+`) VALUES (?,?,?,?,?,?,?,?)`,
		b.ID, b.ContainerID, b.SessionID, b.State, b.SizeBytes, unix(b.CreatedAt), optUnix(b.ExpiresAt), b.SkipReason)
	return err
}

// UpdateBackup writes a backup's mutable columns.
func (t *Tx) UpdateBackup(b *Backup) error {
	_, err := t.tx.Exec(`UPDATE backups SET session_id=?, state=?, size_bytes=?, expires_at=?, skip_reason=? WHERE id=?`,
		b.SessionID, b.State, b.SizeBytes, optUnix(b.ExpiresAt), b.SkipReason, b.ID)
	return err
}

// Backup reads one backup.
func (t *Tx) Backup(id string) (*Backup, error) {
	return scanBackup(t.tx.QueryRow(`SELECT `+backupCols+` FROM backups WHERE id=?`, id))
}

// Backup reads one backup.
func (s *Store) Backup(ctx context.Context, id string) (*Backup, error) {
	return scanBackup(s.db.QueryRowContext(ctx, `SELECT `+backupCols+` FROM backups WHERE id=?`, id))
}

func (s *Store) queryBackups(ctx context.Context, where string, args ...any) ([]*Backup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+backupCols+` FROM backups WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Backup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SessionBackups lists a session's backups.
func (s *Store) SessionBackups(ctx context.Context, session string) ([]*Backup, error) {
	return s.queryBackups(ctx, `session_id=?`, session)
}

// BackupsIn lists backups in a state.
func (s *Store) BackupsIn(ctx context.Context, state string) ([]*Backup, error) {
	return s.queryBackups(ctx, `state=?`, state)
}

// AvailableBackupBytes sums the size of available backups.
func (t *Tx) AvailableBackupBytes() (int64, error) {
	var v int64
	err := t.tx.QueryRow(`SELECT COALESCE(SUM(size_bytes),0) FROM backups WHERE state='available'`).Scan(&v)
	return v, err
}

// OldestAvailableBackup returns the oldest available backup.
func (t *Tx) OldestAvailableBackup() (*Backup, error) {
	return scanBackup(t.tx.QueryRow(`SELECT ` + backupCols + ` FROM backups WHERE state='available' ORDER BY created_at, id LIMIT 1`))
}

// LiveContainerIDs lists the IDs of every non-destroyed container.
func (t *Tx) LiveContainerIDs() ([]string, error) {
	rows, err := t.tx.Query(`SELECT id FROM containers WHERE state<>'destroyed'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// EventFilter narrows an audit query; empty fields match everything.
type EventFilter struct {
	ContainerID string
	SessionID   string
	Since       time.Time
	Limit       int // newest Limit events; 0 means 1000
}

// QueryEvents returns events matching f, oldest first.
func (s *Store) QueryEvents(ctx context.Context, f EventFilter) ([]Event, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx, `SELECT at, session_id, agent, container_id, kind, detail FROM (
		SELECT rowid, at, session_id, agent, container_id, kind, detail FROM events
		WHERE (?1 = '' OR container_id = ?1) AND (?2 = '' OR session_id = ?2) AND at >= ?3
		ORDER BY rowid DESC LIMIT ?4) ORDER BY rowid`, f.ContainerID, f.SessionID, unix(f.Since), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		var detail string
		if err := rows.Scan(&at, &e.SessionID, &e.Agent, &e.ContainerID, &e.Kind, &detail); err != nil {
			return nil, err
		}
		e.At = fromUnix(at)
		_ = json.Unmarshal([]byte(detail), &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Summary is the operator status: containers by state, live sessions,
// allocated memory and backup use.
type Summary struct {
	ByState          map[string]int
	Sessions         int
	AllocatedMiB     int64
	BackupsAvailable int
	BackupBytes      int64
}

// Summarize computes the operator status.
func (s *Store) Summarize(ctx context.Context, baseMiB int) (Summary, error) {
	sum := Summary{ByState: map[string]int{}}
	rows, err := s.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM containers WHERE state != 'destroyed' GROUP BY state`)
	if err != nil {
		return sum, err
	}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return sum, err
		}
		sum.ByState[st] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return sum, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT session_id) FROM containers WHERE state IN ('provisioning','running','stopping')`).Scan(&sum.Sessions); err != nil {
		return sum, err
	}
	if sum.AllocatedMiB, err = s.AllocatedMiB(ctx, baseMiB); err != nil {
		return sum, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size_bytes),0) FROM backups WHERE state='available'`).Scan(&sum.BackupsAvailable, &sum.BackupBytes)
	return sum, err
}
