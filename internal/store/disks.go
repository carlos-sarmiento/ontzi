package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Disk is one row of disks: a warm disk owned by an agent identity, not by a
// session (docs/warm-disks.md).
type Disk struct {
	ID                 string
	Agent              string
	Name               string
	SizeGiB            int
	MountPath          string
	State              string
	Version            int // 0 until the first seal
	FillingContainerID string
	CreatedAt          time.Time
	SealedAt           *time.Time
	LastUsedAt         *time.Time
}

// ContainerDisk is one row of container_disks: a fill or a copy attached to
// one container. Version is nil for a fill; Slot 1-4 names the guest device
// /dev/ontzi-disk-<slot>. Ended_at is set when a fill ends.
type ContainerDisk struct {
	ContainerID string
	DiskID      string
	Mode        string
	Version     *int
	Slot        int
	MountPath   string
	EndedAt     *time.Time
}

const diskCols = `id, agent, name, size_gib, mount_path, state, version,
filling_container_id, created_at, sealed_at, last_used_at`

func scanDisk(row scanner) (*Disk, error) {
	var d Disk
	var created int64
	var sealed, used sql.NullInt64
	var filling sql.NullString
	err := row.Scan(&d.ID, &d.Agent, &d.Name, &d.SizeGiB, &d.MountPath, &d.State,
		&d.Version, &filling, &created, &sealed, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.FillingContainerID = filling.String
	d.CreatedAt = fromUnix(created)
	d.SealedAt, d.LastUsedAt = optFrom(sealed), optFrom(used)
	return &d, nil
}

// InsertDisk inserts a warm disk row.
func (t *Tx) InsertDisk(d *Disk) error {
	_, err := t.tx.Exec(`INSERT INTO disks (`+diskCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.Agent, d.Name, d.SizeGiB, d.MountPath, d.State, d.Version,
		nullable(d.FillingContainerID), unix(d.CreatedAt), optUnix(d.SealedAt), optUnix(d.LastUsedAt))
	return err
}

// Disk reads one disk by ID regardless of owner.
func (t *Tx) Disk(id string) (*Disk, error) {
	return scanDisk(t.tx.QueryRow(`SELECT `+diskCols+` FROM disks WHERE id=?`, id))
}

// Disk reads one disk by ID regardless of owner.
func (s *Store) Disk(ctx context.Context, id string) (*Disk, error) {
	return scanDisk(s.db.QueryRowContext(ctx, `SELECT `+diskCols+` FROM disks WHERE id=?`, id))
}

// AgentDiskByName returns the agent's live disk with that name.
func (t *Tx) AgentDiskByName(agent, name string) (*Disk, error) {
	return scanDisk(t.tx.QueryRow(`SELECT `+diskCols+` FROM disks WHERE agent=? AND name=? AND state<>?`, agent, name, DiskDeleted))
}

func (s *Store) queryDisks(ctx context.Context, where string, args ...any) ([]*Disk, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+diskCols+` FROM disks WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Disk
	for rows.Next() {
		d, err := scanDisk(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AgentDisks lists an agent's disks (deleted rows excluded).
func (s *Store) AgentDisks(ctx context.Context, agent string) ([]*Disk, error) {
	return s.queryDisks(ctx, `agent=? AND state<>?`, agent, DiskDeleted)
}

// AllDisks lists every disk that is not deleted (reconciler, pool accounting).
func (s *Store) AllDisks(ctx context.Context) ([]*Disk, error) {
	return s.queryDisks(ctx, `state<>?`, DiskDeleted)
}

// AllDisks lists every disk that is not deleted, inside a transaction (pool
// accounting runs in the admission transaction).
func (t *Tx) AllDisks() ([]*Disk, error) {
	return t.disks(`state<>?`, DiskDeleted)
}

// AgentDiskCount is how many disks the agent has that are not deleted.
func (t *Tx) AgentDiskCount(agent string) (int, error) {
	var n int
	err := t.tx.QueryRow(`SELECT COUNT(*) FROM disks WHERE agent=? AND state<>?`, agent, DiskDeleted).Scan(&n)
	return n, err
}

// DiskIDs is every disk ID in the table, deleted rows included: what the
// orphan sweep needs to tell an unrowed directory from a deleted disk's.
func (s *Store) DiskIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM disks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// LastFillRow returns the disk's most recent fill row outside a transaction.
func (s *Store) LastFillRow(ctx context.Context, diskID string) (*ContainerDisk, error) {
	var out *ContainerDisk
	err := s.Tx(ctx, func(t *Tx) error {
		var err error
		out, err = t.LastFillRow(diskID)
		return err
	})
	return out, err
}

func (t *Tx) disks(where string, args ...any) ([]*Disk, error) {
	rows, err := t.tx.Query(`SELECT `+diskCols+` FROM disks WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Disk
	for rows.Next() {
		d, err := scanDisk(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DisksIn lists the non-deleted disks in any of the given states.
func (s *Store) DisksIn(ctx context.Context, states ...string) ([]*Disk, error) {
	if len(states) == 0 {
		return nil, nil
	}
	args := make([]any, len(states))
	for i, st := range states {
		args[i] = st
	}
	return s.queryDisks(ctx, `state IN (`+repeat("?", len(states))+`)`, args...)
}

// IdleDisks lists empty and ready disks unused since before (last_used_at,
// falling back to created_at for a disk that was never filled or copied).
func (s *Store) IdleDisks(ctx context.Context, before time.Time) ([]*Disk, error) {
	return s.queryDisks(ctx, `state IN (?,?) AND COALESCE(last_used_at, created_at) <= ?`,
		DiskEmpty, DiskReady, unix(before))
}

// TouchDisk records that the disk was used now (every fill and copy).
func (t *Tx) TouchDisk(id string) error {
	_, err := t.tx.Exec(`UPDATE disks SET last_used_at=? WHERE id=?`, unix(t.s.now()), id)
	return err
}

// ClaimFill is the conditional fill claim: it takes the disk only from empty
// or ready. It reports false (disk_busy) when another create claimed it first.
func (t *Tx) ClaimFill(id, containerID string) (bool, error) {
	res, err := t.tx.Exec(`UPDATE disks SET state=?, filling_container_id=? WHERE id=? AND state IN (?,?)`,
		DiskFilling, containerID, id, DiskEmpty, DiskReady)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SealFill promotes a container's working image to the next version, but only
// while the fill is still that container's (the same WHERE as DiscardFill).
// It returns the new version and whether the row was this one's; ok is false
// when the fill was already ended or taken over, and then nothing changed.
// The fill row's ended_at is set in the same transaction.
func (t *Tx) SealFill(id, containerID string) (version int, ok bool, err error) {
	d, err := t.Disk(id)
	if err != nil {
		return 0, false, err
	}
	v := d.Version + 1
	res, err := t.tx.Exec(`UPDATE disks SET version=?, state=?, sealed_at=?, filling_container_id=NULL
WHERE id=? AND state=? AND filling_container_id=?`,
		v, DiskReady, unix(t.s.now()), id, DiskFilling, containerID)
	if err != nil {
		return 0, false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return d.Version, false, nil
	}
	if err := t.endFill(id, containerID); err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// DiscardFill ends a fill without sealing: the disk returns to the state its
// version implies (empty at 0, else ready), under the same WHERE as SealFill.
func (t *Tx) DiscardFill(id, containerID string) (ok bool, err error) {
	res, err := t.tx.Exec(`UPDATE disks SET state=CASE WHEN version=0 THEN ? ELSE ? END,
filling_container_id=NULL WHERE id=? AND state=? AND filling_container_id=?`,
		DiskEmpty, DiskReady, id, DiskFilling, containerID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := t.endFill(id, containerID); err != nil {
		return false, err
	}
	return true, nil
}

// endFill stamps the container's open fill row for this disk as ended.
func (t *Tx) endFill(diskID, containerID string) error {
	_, err := t.tx.Exec(`UPDATE container_disks SET ended_at=?
WHERE container_id=? AND disk_id=? AND mode=? AND ended_at IS NULL`,
		unix(t.s.now()), containerID, diskID, DiskModeFill)
	return err
}

// DeleteDisk marks a disk deleted (the row is kept), refusing a filling one.
// prev is the state it was in; ok is false when it was not deletable.
func (t *Tx) DeleteDisk(id string) (prev string, ok bool, err error) {
	d, err := t.Disk(id)
	if err != nil {
		return "", false, err
	}
	res, err := t.tx.Exec(`UPDATE disks SET state=?, filling_container_id=NULL WHERE id=? AND state IN (?,?)`,
		DiskDeleted, id, DiskEmpty, DiskReady)
	if err != nil {
		return d.State, false, err
	}
	n, err := res.RowsAffected()
	return d.State, n == 1, err
}

const containerDiskCols = `container_id, disk_id, mode, version, slot, mount_path, ended_at`

func scanContainerDisk(row scanner) (*ContainerDisk, error) {
	var cd ContainerDisk
	var ver sql.NullInt64
	var ended sql.NullInt64
	err := row.Scan(&cd.ContainerID, &cd.DiskID, &cd.Mode, &ver, &cd.Slot, &cd.MountPath, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if ver.Valid {
		v := int(ver.Int64)
		cd.Version = &v
	}
	cd.EndedAt = optFrom(ended)
	return &cd, nil
}

// InsertContainerDisk records a fill or a copy on a container.
func (t *Tx) InsertContainerDisk(cd *ContainerDisk) error {
	var ver any
	if cd.Version != nil {
		ver = *cd.Version
	}
	_, err := t.tx.Exec(`INSERT INTO container_disks (`+containerDiskCols+`) VALUES (?,?,?,?,?,?,?)`,
		cd.ContainerID, cd.DiskID, cd.Mode, ver, cd.Slot, cd.MountPath, optUnix(cd.EndedAt))
	return err
}

func (t *Tx) containerDisks(where string, args ...any) ([]*ContainerDisk, error) {
	rows, err := t.tx.Query(`SELECT `+containerDiskCols+` FROM container_disks WHERE `+where+` ORDER BY slot`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ContainerDisk
	for rows.Next() {
		cd, err := scanContainerDisk(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cd)
	}
	return out, rows.Err()
}

// ContainerDisks lists a container's disks by slot (fills and copies).
func (t *Tx) ContainerDisks(containerID string) ([]*ContainerDisk, error) {
	return t.containerDisks(`container_id=?`, containerID)
}

// ContainerDisks lists a container's disks by slot (fills and copies).
func (s *Store) ContainerDisks(ctx context.Context, containerID string) ([]*ContainerDisk, error) {
	var out []*ContainerDisk
	err := s.Tx(ctx, func(t *Tx) error {
		var err error
		out, err = t.containerDisks(`container_id=?`, containerID)
		return err
	})
	return out, err
}

// OpenFills lists the fill rows a container still owns (ended_at unset): the
// ones stop must seal or discard, and the ones destroy must discard.
func (t *Tx) OpenFills(containerID string) ([]*ContainerDisk, error) {
	return t.containerDisks(`container_id=? AND mode=? AND ended_at IS NULL`, containerID, DiskModeFill)
}

// LastFillRow returns the disk's most recent fill row, which names the
// working image reconciler rule 1 may still have to rename.
func (t *Tx) LastFillRow(diskID string) (*ContainerDisk, error) {
	return scanContainerDisk(t.tx.QueryRow(`SELECT `+containerDiskCols+`
FROM container_disks WHERE disk_id=? AND mode=? ORDER BY COALESCE(ended_at, 0) DESC, slot DESC LIMIT 1`, diskID, DiskModeFill))
}

// FillOwners maps every container that has an open fill row to its disks.
func (t *Tx) FillOwners() (map[string][]*ContainerDisk, error) {
	rows, err := t.containerDisks(`mode=?`, DiskModeFill)
	if err != nil {
		return nil, err
	}
	out := map[string][]*ContainerDisk{}
	for _, cd := range rows {
		out[cd.ContainerID] = append(out[cd.ContainerID], cd)
	}
	return out, nil
}
