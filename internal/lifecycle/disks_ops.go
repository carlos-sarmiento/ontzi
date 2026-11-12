package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// The warm-disk tools (docs/warm-disks.md). A warm disk belongs to the
// verified agent identity, not to a session: every session of that agent can
// fill it or attach copies of it, and another agent gets not_found.

// CreateDisk creates a warm disk for the caller's agent.
func (m *Manager) CreateDisk(ctx context.Context, caller Caller, name string, sizeGiB int, mountPath string) (*store.Disk, error) {
	if err := validDiskName(name); err != nil {
		return nil, m.refuseDisk(ctx, caller, err)
	}
	if sizeGiB < 1 || sizeGiB > m.cfg.Limits.DiskMaxGiB {
		e := errf(CodeInvalidArgument, "size_gib must be 1-%d", m.cfg.Limits.DiskMaxGiB)
		return nil, m.refuseDisk(ctx, caller, e)
	}
	if err := validMountPath(mountPath); err != nil {
		return nil, m.refuseDisk(ctx, caller, err)
	}
	var refusal *Error
	var disk *store.Disk
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		n, err := t.AgentDiskCount(caller.Agent)
		if err != nil {
			return err
		}
		if n >= m.cfg.Limits.DisksPerAgent {
			refusal = errf(CodeDiskLimit, "this agent already has %d warm disks", n)
			return nil
		}
		if _, err := t.AgentDiskByName(caller.Agent, name); err == nil {
			refusal = errf(CodeDiskExists, "this agent already has a disk named %s", name)
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		// The disk must one day hold a working image of its own size.
		used, err := m.warmPoolUsed(t)
		if err != nil {
			return err
		}
		if used+int64(sizeGiB)<<30 > int64(m.cfg.Limits.WarmPoolGiB)<<30 {
			refusal = errf(CodeWarmPoolFull, "the %d GiB warm pool has %d GiB left",
				m.cfg.Limits.WarmPoolGiB, (int64(m.cfg.Limits.WarmPoolGiB)<<30-used)>>30)
			return nil
		}
		disk = &store.Disk{ID: newID("dsk_"), Agent: caller.Agent, Name: name, SizeGiB: sizeGiB,
			MountPath: mountPath, State: store.DiskEmpty, CreatedAt: m.now()}
		if err := t.InsertDisk(disk); err != nil {
			return err
		}
		return t.LogEvent(store.Event{SessionID: caller.SessionID, Agent: caller.Agent, Kind: "disk_create",
			Detail: map[string]any{"disk_id": disk.ID, "name": name, "size_gib": sizeGiB, "mount_path": mountPath}})
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return nil, m.refuseDisk(ctx, caller, refusal)
	}
	return disk, nil
}

// ListDisks is the agent's own disks, with state and version.
func (m *Manager) ListDisks(ctx context.Context, caller Caller) ([]*store.Disk, error) {
	return m.st.AgentDisks(ctx, caller.Agent)
}

// DeleteDisk removes a disk's images and marks its row deleted. A filling disk
// is busy: its fill has to end first.
func (m *Manager) DeleteDisk(ctx context.Context, caller Caller, id string) error {
	d, err := m.st.Disk(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && d.Agent != caller.Agent) {
		return errf(CodeNotFound, "no such disk")
	}
	if err != nil {
		return err
	}
	if d.State == store.DiskDeleted {
		return errf(CodeNotFound, "no such disk")
	}
	if d.State == store.DiskFilling {
		return errf(CodeDiskBusy, "disk %s is being filled by container %s", id, d.FillingContainerID)
	}
	var ok bool
	err = m.st.Tx(ctx, func(t *store.Tx) error {
		var err error
		_, ok, err = t.DeleteDisk(id)
		if err != nil || !ok {
			return err
		}
		return t.LogEvent(store.Event{SessionID: caller.SessionID, Agent: caller.Agent, Kind: "disk_delete",
			Detail: map[string]any{"disk_id": id, "name": d.Name, "version": d.Version}})
	})
	if err != nil {
		return err
	}
	if !ok {
		// Someone claimed it between the read and the update.
		return errf(CodeDiskBusy, "disk %s is being filled by another container", id)
	}
	if err := os.RemoveAll(m.diskDir(id)); err != nil {
		m.log.Error("warm disk: remove images", "disk", id, "err", err)
	}
	return nil
}

// refuseDisk logs a disk refusal the way a container refusal is logged.
func (m *Manager) refuseDisk(ctx context.Context, caller Caller, e *Error) error {
	_ = m.st.LogEvent(ctx, store.Event{SessionID: caller.SessionID, Agent: caller.Agent, Kind: "refused",
		Detail: map[string]any{"error": e.Code}})
	return e
}

// reconcileDisks runs the warm-disk rules in the doc's order, each disk under
// the lock of the container that filled it.
func (m *Manager) reconcileDisks(ctx context.Context) error {
	var errs []error
	note := func(step string, err error) {
		if err != nil {
			m.log.Error("reconcile warm disks", "step", step, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", step, err))
		}
	}
	disks, err := m.st.AllDisks(ctx)
	if err != nil {
		return err
	}
	for _, d := range disks {
		switch d.State {
		case store.DiskReady:
			// Rule 1: the row says version N but v<N>.img is missing while the
			// last fill's working image is there: finish the rename a crash cut
			// short between the row update and the rename. The cheap check
			// comes first so the common case takes no lock at all.
			pending, err := m.sealPending(ctx, d)
			if err != nil {
				note("finish seal", err)
				continue
			}
			if !pending {
				continue
			}
			cid, err := m.fillOwner(ctx, d)
			if err != nil {
				note("fill owner", err)
				continue
			}
			if cid == "" {
				continue
			}
			unlock := m.lock(cid)
			err = m.finishSeal(ctx, d)
			unlock()
			if err != nil {
				note("finish seal", err)
			}
		case store.DiskFilling:
			// Rule 2: the service died during the fill's stop. provisioning,
			// running and stopping are left alone: a live VM or a stop in
			// progress owns the fill, and stop seals or discards it itself.
			if d.FillingContainerID == "" {
				note("fill owner", fmt.Errorf("disk %s is filling with no container", d.ID))
				continue
			}
			if !m.fillInterrupted(ctx, d.FillingContainerID) {
				continue
			}
			unlock := m.lock(d.FillingContainerID)
			err := m.interruptFill(ctx, d, d.FillingContainerID)
			unlock()
			if err != nil {
				note("interrupt fill", err)
			}
		}
	}
	// Rule 3, after rules 1 and 2.
	if err := m.removeDiskOrphans(ctx); err != nil {
		note("disk orphans", err)
	}
	if err := m.expireDisks(ctx); err != nil {
		note("disk expiry", err)
	}
	return errors.Join(errs...)
}

// fillOwner is the container whose lock guards a disk: the one filling it, or
// the one whose fill row ended last.
func (m *Manager) fillOwner(ctx context.Context, d *store.Disk) (string, error) {
	if d.FillingContainerID != "" {
		return d.FillingContainerID, nil
	}
	r, err := m.st.LastFillRow(ctx, d.ID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return r.ContainerID, nil
}

// finishSeal completes a seal whose rename a crash skipped.
func (m *Manager) finishSeal(ctx context.Context, d *store.Disk) error {
	if d.Version < 1 {
		return nil
	}
	dst := m.sealedPath(d.ID, d.Version)
	switch _, err := os.Stat(dst); {
	case err == nil:
		return nil // the seal did finish
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	r, err := m.st.LastFillRow(ctx, d.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	src := m.fillPath(d.ID, r.ContainerID)
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil // nothing to finish
	} else if err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	m.log.Warn("finished an interrupted warm disk seal", "disk", d.ID, "version", d.Version, "container", r.ContainerID)
	os.Remove(m.sealedPath(d.ID, d.Version-1))
	return nil
}

// fillInterrupted reports whether a filling disk's container has reached a
// state where only the reconciler can end the fill. It reads the row without a
// lock, so a pass never queues behind a live create; interruptFill re-checks it
// under the lock before it acts.
func (m *Manager) fillInterrupted(ctx context.Context, cid string) bool {
	c, err := m.st.Container(ctx, cid)
	if errors.Is(err, store.ErrNotFound) {
		return true // the row is gone, which is as good as destroyed
	}
	if err != nil {
		m.log.Error("warm disk: read filling container", "container", cid, "err", err)
		return false
	}
	return c.State == store.StateStopped || c.State == store.StateDestroyed
}

// sealPending reports whether rule 1 has work for this disk: its sealed image
// is missing while the last fill's working image is still there.
func (m *Manager) sealPending(ctx context.Context, d *store.Disk) (bool, error) {
	if d.Version < 1 {
		return false, nil
	}
	if _, err := os.Stat(m.sealedPath(d.ID, d.Version)); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	r, err := m.st.LastFillRow(ctx, d.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = os.Stat(m.fillPath(d.ID, r.ContainerID))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// interruptFill discards a fill whose container reached stopped or destroyed
// while the disk row still says filling.
func (m *Manager) interruptFill(ctx context.Context, d *store.Disk, cid string) error {
	c, err := m.st.Container(ctx, cid)
	if errors.Is(err, store.ErrNotFound) {
		c = &store.Container{ID: cid, Agent: d.Agent}
	} else if err != nil {
		return err
	}
	if c.State != store.StateStopped && c.State != store.StateDestroyed {
		return nil
	}
	m.log.Warn("discarding a warm disk fill interrupted by a restart", "disk", d.ID, "container", cid)
	m.discardFill(ctx, c, d.ID, "interrupted")
	return nil
}

// removeDiskOrphans is rule 3: after rules 1 and 2, delete any working image
// no filling disk or pending seal names, and any sealed version below the
// disk's current one. A directory no disk row names at all goes entirely.
//
// It holds diskMu and reads the rows itself, after taking it: a snapshot from
// the start of the pass would miss a fill claimed or a version sealed since,
// and delete its image.
func (m *Manager) removeDiskOrphans(ctx context.Context) error {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	disks, err := m.st.AllDisks(ctx)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	known := map[string]bool{}
	for _, d := range disks {
		known[d.ID] = true
		for _, p := range m.diskImages(d) {
			keep[p] = true
		}
		// A rule-1 case still to be renamed is not an orphan.
		if d.State == store.DiskReady && d.Version >= 1 {
			if _, err := os.Stat(m.sealedPath(d.ID, d.Version)); errors.Is(err, os.ErrNotExist) {
				if r, err := m.st.LastFillRow(ctx, d.ID); err == nil {
					keep[m.fillPath(d.ID, r.ContainerID)] = true
				}
			}
		}
	}
	names, err := m.st.DiskIDs(ctx)
	if err != nil {
		return err
	}
	for id := range names {
		known[id] = true
	}
	entries, err := os.ReadDir(m.disksDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		if !known[id] {
			if err := os.RemoveAll(m.diskDir(id)); err != nil {
				errs = append(errs, err)
				continue
			}
			m.log.Warn("removed a warm disk directory with no row", "dir", "disks/"+id)
			_ = m.st.LogEvent(ctx, store.Event{Kind: "orphan_removed", Detail: map[string]any{"what": "directory disks/" + id}})
			continue
		}
		files, err := os.ReadDir(m.diskDir(id))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			p := filepath.Join(m.diskDir(id), f.Name())
			if keep[p] {
				continue
			}
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			m.log.Warn("removed an orphaned warm disk image", "file", "disks/"+id+"/"+f.Name())
		}
	}
	return errors.Join(errs...)
}

// expireDisks deletes the images of empty and ready disks idle past
// disk_idle_days and marks their rows deleted.
func (m *Manager) expireDisks(ctx context.Context) error {
	before := m.now().Add(-m.cfg.Limits.DiskIdle.Duration)
	rows, err := m.st.IdleDisks(ctx, before)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range rows {
		var ok bool
		err := m.st.Tx(ctx, func(t *store.Tx) error {
			var err error
			_, ok, err = t.DeleteDisk(d.ID)
			if err != nil || !ok {
				return err
			}
			return t.LogEvent(store.Event{Agent: d.Agent, Kind: "disk_expired",
				Detail: map[string]any{"disk_id": d.ID, "name": d.Name, "version": d.Version}})
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue // it started being filled in between
		}
		if err := os.RemoveAll(m.diskDir(d.ID)); err != nil {
			errs = append(errs, err)
			continue
		}
		m.log.Info("warm disk expired", "disk", d.ID, "agent", d.Agent)
	}
	return errors.Join(errs...)
}
