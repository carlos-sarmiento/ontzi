package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"

	"strings"

	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// Warm disk paths under data_dir (docs/warm-disks.md):
//
//	disks/<id>/v<version>.img            sealed version
//	disks/<id>/fill-<container id>.img   the one working image
//	containers/<id>/disk-<slot>.img      a copy, owned by the container
func (m *Manager) disksDir() string { return filepath.Join(m.dataDir, "disks") }
func (m *Manager) diskDir(id string) string {
	return filepath.Join(m.disksDir(), id)
}
func (m *Manager) sealedPath(diskID string, version int) string {
	return filepath.Join(m.diskDir(diskID), "v"+strconv.Itoa(version)+".img")
}
func (m *Manager) fillPath(diskID, containerID string) string {
	return filepath.Join(m.diskDir(diskID), "fill-"+containerID+".img")
}
func (m *Manager) copyPath(containerID string, slot int) string {
	return filepath.Join(m.containerDir(containerID), "disk-"+strconv.Itoa(slot)+".img")
}

// disksListFile is the file bound read-only at /etc/ontzi/disks: one line per
// disk, guest device and mount path, tab separated.
func (m *Manager) disksListFile(containerID string) string {
	return filepath.Join(m.containerDir(containerID), "disks")
}

// diskImagePath is the image file a container_disks row names.
func (m *Manager) diskImagePath(r *store.ContainerDisk) string {
	if r.Mode == store.DiskModeFill {
		return m.fillPath(r.DiskID, r.ContainerID)
	}
	return m.copyPath(r.ContainerID, r.Slot)
}

// DiskSpec is one entry of create and restore's disks argument.
type DiskSpec struct {
	ID   string
	Mode string // fill or copy
}

// DiskOutcome is one warm disk attached to a new container, as the tool reports it.
type DiskOutcome struct {
	ID        string
	Name      string
	Mode      string
	MountPath string
	Version   int
	Slot      int
}

// diskAttach is one resolved disk to attach: the row plus the mode asked for.
type diskAttach struct {
	disk *store.Disk
	mode string
}

// Mount paths a warm disk may never claim: /data is the container's own disk,
// /work is the guest's bind of /data/work, and the rest are the kernel and
// system trees the guest needs intact. /var/lib/docker is deliberately not on
// the list: the guest mounts warm disks after its own binds, so a warm disk
// there replaces the data disk's /data/docker.
var (
	reservedMountPaths    = []string{"/", "/data", "/work"}
	reservedMountPrefixes = []string{"/proc", "/sys", "/dev", "/run", "/etc", "/usr", "/boot"}
)

// validMountPath checks a warm disk's guest mount path: absolute, normalized
// and outside the reserved paths.
func validMountPath(p string) *Error {
	if !path.IsAbs(p) {
		return errf(CodeInvalidArgument, "mount_path must be absolute, got %q", p)
	}
	if p != path.Clean(p) {
		return errf(CodeInvalidArgument, "mount_path must be normalized (no dot, dot-dot or trailing slash), got %q", p)
	}
	for _, r := range reservedMountPaths {
		if p == r {
			return errf(CodeInvalidArgument, "mount_path %q is reserved", p)
		}
	}
	for _, r := range reservedMountPrefixes {
		if p == r || strings.HasPrefix(p, r+"/") {
			return errf(CodeInvalidArgument, "mount_path %q is under the reserved path %s", p, r)
		}
	}
	return nil
}

// nestedMountPaths reports whether two mount paths are the same or one is
// under the other, which two disks on one container may not do.
func nestedMountPaths(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// validDiskName keeps a name usable in a listing and free of path separators.
func validDiskName(s string) *Error {
	if s == "" || len(s) > 64 || strings.ContainsAny(s, "/ ") || strings.ContainsAny(s, "\x00\n\t") {
		return errf(CodeInvalidArgument, "name must be 1-64 characters without a slash or space")
	}
	return nil
}

// warmPoolUsed is the allocated bytes of every sealed and working image: the
// warm pool's own budget, apart from the container disk pool.
func (m *Manager) warmPoolUsed(t *store.Tx) (int64, error) {
	disks, err := t.AllDisks()
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, d := range disks {
		for _, p := range m.diskImages(d) {
			n, err := m.rt.DiskAllocatedBytes(p)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
			sum += n
		}
	}
	return sum, nil
}

// diskImages is the image files a disk row owns right now: its sealed version
// and, while a fill is open, its working image.
func (m *Manager) diskImages(d *store.Disk) []string {
	var out []string
	if d.Version >= 1 {
		out = append(out, m.sealedPath(d.ID, d.Version))
	}
	if d.State == store.DiskFilling && d.FillingContainerID != "" {
		out = append(out, m.fillPath(d.ID, d.FillingContainerID))
	}
	return out
}

// checkDisks is create step 1 for the disks argument: every disk must belong
// to the caller's agent (another agent's disk is not_found), be in the state
// its mode needs, and leave room in the warm pool for a working image. A
// container may fill at most one disk and its disks may not share or nest
// mount paths.
func (m *Manager) checkDisks(t *store.Tx, caller Caller, specs []DiskSpec) ([]diskAttach, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	l := m.cfg.Limits
	if len(specs) > l.DisksPerContainer {
		return nil, errf(CodeInvalidArgument, "at most %d disks per container, got %d", l.DisksPerContainer, len(specs))
	}
	var (
		want  []diskAttach
		fills int
		need  int64
		seen  = map[string]bool{}
	)
	for _, s := range specs {
		if s.Mode != store.DiskModeFill && s.Mode != store.DiskModeCopy {
			return nil, errf(CodeInvalidArgument, "mode must be fill or copy, got %q", s.Mode)
		}
		d, err := t.Disk(s.ID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (d.Agent != caller.Agent || d.State == store.DiskDeleted)) {
			return nil, errf(CodeNotFound, "no such disk")
		}
		if err != nil {
			return nil, err
		}
		if seen[d.ID] {
			return nil, errf(CodeInvalidArgument, "disk %s is listed twice", d.ID)
		}
		seen[d.ID] = true
		switch s.Mode {
		case store.DiskModeFill:
			fills++
			if d.State != store.DiskEmpty && d.State != store.DiskReady {
				return nil, errf(CodeDiskBusy, "disk %s is being filled by another container", d.ID)
			}
			// Room for a full working image next to the sealed version it is
			// cloned from: the pool has to hold both, so a fill reserves twice
			// its size rather than the few bytes a thin image costs at birth.
			need += 2 * int64(d.SizeGiB) << 30
		case store.DiskModeCopy:
			if d.Version < 1 {
				return nil, errf(CodeDiskNotReady, "disk %s has no sealed version to copy", d.ID)
			}
			// A copy is a thin clone: it costs the container pool by its
			// unshared bytes as its VM writes, not the warm pool.
		}
		want = append(want, diskAttach{disk: d, mode: s.Mode})
	}
	if fills > 1 {
		return nil, errf(CodeInvalidArgument, "a container may fill at most one disk, got %d", fills)
	}
	for i, a := range want {
		if err := validMountPath(a.disk.MountPath); err != nil {
			return nil, err
		}
		for _, b := range want[i+1:] {
			if nestedMountPaths(a.disk.MountPath, b.disk.MountPath) {
				return nil, errf(CodeInvalidArgument, "mount paths %q and %q overlap", a.disk.MountPath, b.disk.MountPath)
			}
		}
	}
	if need > 0 {
		used, err := m.warmPoolUsed(t)
		if err != nil {
			return nil, err
		}
		if used+need > int64(l.WarmPoolGiB)<<30 {
			return nil, errf(CodeWarmPoolFull, "the %d GiB warm pool has %d GiB left and cannot fit this fill", l.WarmPoolGiB, (int64(l.WarmPoolGiB)<<30-used)>>30)
		}
	}
	return want, nil
}

// claimFills takes each fill in its own transaction: the conditional claim
// first, then the row that names the working image. The claim comes before the
// file exists so the orphan sweep (reconciler rule 3) never sees an unnamed
// working image, and it is conditional so a create that lost the race returns
// disk_busy instead of overwriting the winner.
func (m *Manager) claimFills(ctx context.Context, caller Caller, id string, want []diskAttach) error {
	for i, a := range want {
		if a.mode != store.DiskModeFill {
			continue
		}
		slot := i + 1
		// The claim commits under diskMu: a sweep that starts after it reads
		// the row naming fill-<id>.img, so the image created below is never
		// an orphan to it.
		m.diskMu.Lock()
		err := m.st.Tx(ctx, func(t *store.Tx) error {
			ok, err := t.ClaimFill(a.disk.ID, id)
			if err != nil {
				return err
			}
			if !ok {
				return errf(CodeDiskBusy, "disk %s is being filled by another container", a.disk.ID)
			}
			if err := t.InsertContainerDisk(&store.ContainerDisk{ContainerID: id, DiskID: a.disk.ID,
				Mode: store.DiskModeFill, Slot: slot, MountPath: a.disk.MountPath}); err != nil {
				return err
			}
			if err := t.TouchDisk(a.disk.ID); err != nil {
				return err
			}
			return t.LogEvent(store.Event{SessionID: caller.SessionID, Agent: caller.Agent, ContainerID: id,
				Kind: "disk_fill", Detail: map[string]any{"disk_id": a.disk.ID, "name": a.disk.Name,
					"slot": slot, "mount_path": a.disk.MountPath, "version": a.disk.Version}})
		})
		m.diskMu.Unlock()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(m.diskDir(a.disk.ID), 0o700); err != nil {
			return err
		}
		wp := m.fillPath(a.disk.ID, id)
		if a.disk.Version < 1 {
			if err := m.rt.CreateDisk(ctx, wp, a.disk.SizeGiB); err != nil {
				return err
			}
			continue
		}
		if _, _, err := m.cloneVersion(ctx, a.disk.ID, a.disk.Version, wp); err != nil {
			return err
		}
	}
	return nil
}

// cloneCopies clones the sealed version of each copy into the container's own
// directory and records the row. A copy is part of the container from here on:
// it survives stop, moves with the container, and is deleted at destroy.
func (m *Manager) cloneCopies(ctx context.Context, caller Caller, id string, want []diskAttach) error {
	for i, a := range want {
		if a.mode != store.DiskModeCopy {
			continue
		}
		slot := i + 1
		cp := m.copyPath(id, slot)
		reflink, version, err := m.cloneVersion(ctx, a.disk.ID, a.disk.Version, cp)
		if err != nil {
			return err
		}
		err = m.st.Tx(ctx, func(t *store.Tx) error {
			if err := t.InsertContainerDisk(&store.ContainerDisk{ContainerID: id, DiskID: a.disk.ID,
				Mode: store.DiskModeCopy, Version: &version, Slot: slot, MountPath: a.disk.MountPath}); err != nil {
				return err
			}
			if err := t.TouchDisk(a.disk.ID); err != nil {
				return err
			}
			return t.LogEvent(store.Event{SessionID: caller.SessionID, Agent: caller.Agent, ContainerID: id,
				Kind: "disk_copy", Detail: map[string]any{"disk_id": a.disk.ID, "name": a.disk.Name,
					"slot": slot, "mount_path": a.disk.MountPath, "version": version, "reflink": reflink}})
		})
		if err != nil {
			os.Remove(cp)
			return err
		}
	}
	return nil
}

// cloneVersion clones a sealed version to dst and reports which version it
// actually copied. A copy can race the seal that deletes the old version: on
// ENOENT the row is re-read and the clone retried once from whatever version
// the disk holds now, and the caller records that version rather than the one
// admission saw.
func (m *Manager) cloneVersion(ctx context.Context, diskID string, version int, dst string) (reflink bool, cloned int, err error) {
	reflink, err = m.rt.CloneFile(ctx, m.sealedPath(diskID, version), dst)
	if !errors.Is(err, fs.ErrNotExist) {
		return reflink, version, err
	}
	cloneErr := err
	os.Remove(dst)
	cur, err := m.st.Disk(ctx, diskID)
	if err != nil {
		return false, 0, err
	}
	if cur.Version == version {
		return false, 0, fmt.Errorf("warm disk %s version %d is gone: %w", diskID, version, cloneErr)
	}
	reflink, err = m.rt.CloneFile(ctx, m.sealedPath(diskID, cur.Version), dst)
	return reflink, cur.Version, err
}

// attachContainerDisks attaches every image the container owns and whose fill
// has not ended, and writes the guest's disk list. Copies come back on a
// resume; a fill never does, because its row was ended at the stop.
func (m *Manager) attachContainerDisks(ctx context.Context, id string, attachFills bool) ([]runtime.GuestDisk, []DiskOutcome, error) {
	rows, err := m.st.ContainerDisks(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	var (
		guest    []runtime.GuestDisk
		outcomes []DiskOutcome
	)
	var list strings.Builder
	for _, r := range rows {
		if r.EndedAt != nil {
			continue
		}
		if r.Mode == store.DiskModeFill && !attachFills {
			// A fill belongs to the VM that claimed it and ends with that VM's
			// stop, so a boot that claimed no fill never attaches one. closeStaleFills
			// closes any row still open from an earlier VM; getting here means it
			// could not, which is worth a log rather than a mounted working image.
			m.log.Error("warm disk: refusing to reattach a fill", "container", id, "disk", r.DiskID)
			continue
		}
		p := m.diskImagePath(r)
		if _, err := os.Stat(p); err != nil {
			return nil, nil, fmt.Errorf("warm disk %s image %s: %w", r.DiskID, p, err)
		}
		dev, err := m.loopForPath(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		guestDev := runtime.GuestDiskDevice(r.Slot)
		guest = append(guest, runtime.GuestDisk{HostDevice: dev, GuestDevice: guestDev, MountPath: r.MountPath})
		version := 0
		if r.Version != nil {
			version = *r.Version
		}
		name := ""
		if d, err := m.st.Disk(ctx, r.DiskID); err == nil {
			name = d.Name
		}
		outcomes = append(outcomes, DiskOutcome{ID: r.DiskID, Name: name, Mode: r.Mode, MountPath: r.MountPath, Version: version, Slot: r.Slot})
		list.WriteString(guestDev + "\t" + r.MountPath + "\n")
	}
	if len(guest) > 0 {
		if err := writeFile(m.disksListFile(id), []byte(list.String())); err != nil {
			return nil, nil, err
		}
	}
	return guest, outcomes, nil
}

// closeStaleFills closes any fill a container still owns from an earlier VM.
// It exists for one window: a stop whose DetachLoop failed left the row open for
// the reconciler, and a resume in that window must not boot a VM with the
// working image attached (spec: a fill never outlives the VM that filled it).
// The image may still be mounted, so it is detached before the row is closed,
// and if it will not detach the resume is refused with the error - destroying
// the container over a stuck warm-disk loop would throw away /work for nothing.
func (m *Manager) closeStaleFills(ctx context.Context, c *store.Container) error {
	rows, err := m.st.ContainerDisks(ctx, c.ID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Mode != store.DiskModeFill || r.EndedAt != nil {
			continue
		}
		wp := m.fillPath(r.DiskID, c.ID)
		if _, err := os.Stat(wp); err == nil {
			if err := m.rt.DetachLoop(ctx, wp); err != nil {
				return errf(CodeProvisionFailed, "warm disk %s is still attached from the container's previous run", r.DiskID)
			}
		}
		m.log.Warn("closing a warm disk fill left open by an earlier stop", "container", c.ID, "disk", r.DiskID)
		m.discardFill(ctx, c, r.DiskID, "interrupted")
	}
	return nil
}

// endFills ends every fill the container still owns, after its VM is gone: the
// teardown may have SIGKILLed the task after 30 s, so the guest may never have
// unmounted. A released stop seals the working image as the next version;
// every other stop discards it. The row is always updated before the file is
// renamed or deleted, so a crash leaves a state the reconciler can finish from
// the row alone.
func (m *Manager) endFills(ctx context.Context, c *store.Container, reason string) {
	rows, err := m.st.ContainerDisks(ctx, c.ID)
	if err != nil {
		m.log.Error("warm disks: list fills", "container", c.ID, "err", err)
		return
	}
	for _, r := range rows {
		if r.Mode != store.DiskModeFill || r.EndedAt != nil {
			continue
		}
		wp := m.fillPath(r.DiskID, c.ID)
		if err := m.rt.DetachLoop(ctx, wp); err != nil {
			// e2fsck on a mounted image would corrupt it, so leave the fill
			// open: reconciler rule 2 discards it once the row is stopped.
			m.log.Error("warm disk: detach fill; reconciler will retry", "container", c.ID, "disk", r.DiskID, "err", err)
			continue
		}
		if reason != store.ReasonReleased {
			m.discardFill(ctx, c, r.DiskID, reason)
			continue
		}
		if err := m.rt.Fsck(ctx, wp); err != nil {
			m.log.Error("warm disk fsck failed", "container", c.ID, "disk", r.DiskID, "err", err)
			m.discardFill(ctx, c, r.DiskID, "fsck_failed")
			m.notify.Alert(ctx, "ontzi could not seal a warm disk",
				fmt.Sprintf("e2fsck failed on the working image of disk %s filled by %s (%v); the fill was discarded.", r.DiskID, c.ID, err))
			continue
		}
		m.sealFill(ctx, c, r.DiskID, wp)
	}
}

// sealFill promotes the working image to the next version. The update is
// conditional, so a fill that is no longer this container's is dropped without
// touching anyone else's image.
func (m *Manager) sealFill(ctx context.Context, c *store.Container, diskID, wp string) {
	var (
		version int
		ok      bool
	)
	// The row update, the rename and the old version's removal happen under
	// diskMu, so the orphan sweep never sees v<N+1>.img with a row still at N.
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		var err error
		version, ok, err = t.SealFill(diskID, c.ID)
		if err != nil || !ok {
			return err
		}
		return t.LogEvent(store.Event{SessionID: c.SessionID, Agent: c.Agent, ContainerID: c.ID,
			Kind: "disk_seal", Detail: map[string]any{"disk_id": diskID, "version": version}})
	})
	if err != nil {
		m.log.Error("warm disk: seal row", "container", c.ID, "disk", diskID, "err", err)
		return
	}
	if !ok {
		// The fill is no longer this container's: its working image is ours to
		// delete, and nothing else is logged.
		os.Remove(wp)
		return
	}
	if err := os.Rename(wp, m.sealedPath(diskID, version)); err != nil {
		// The row already says version, so reconciler rule 1 finishes it.
		m.log.Error("warm disk: rename sealed image; reconciler will finish", "container", c.ID, "disk", diskID, "err", err)
		m.notify.Alert(ctx, "ontzi could not rename a sealed warm disk",
			fmt.Sprintf("Disk %s version %d could not be renamed into place (%v); the reconciler retries every pass.", diskID, version, err))
		return
	}
	// Copies are independent clones, so nothing depends on the old version.
	os.Remove(m.sealedPath(diskID, version-1))
}

// discardFill ends a fill without sealing it, under the same WHERE as the seal.
func (m *Manager) discardFill(ctx context.Context, c *store.Container, diskID, reason string) {
	var ok bool
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		var err error
		ok, err = t.DiscardFill(diskID, c.ID)
		if err != nil || !ok {
			return err
		}
		return t.LogEvent(store.Event{SessionID: c.SessionID, Agent: c.Agent, ContainerID: c.ID,
			Kind: "disk_fill_discarded", Detail: map[string]any{"disk_id": diskID, "reason": reason}})
	})
	if err != nil {
		m.log.Error("warm disk: discard row", "container", c.ID, "disk", diskID, "err", err)
		return
	}
	// The working image is named after this container, so removing it can
	// never touch another create's fill.
	if err := os.Remove(m.fillPath(diskID, c.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.log.Error("warm disk: remove working image", "container", c.ID, "disk", diskID, "err", err)
	}
}

// destroyDisks detaches and deletes the container's copies and discards any
// fill it still owns (a failed create discards; it never seals). It leaves an
// ended fill's image alone.
func (m *Manager) destroyDisks(ctx context.Context, c *store.Container) error {
	rows, err := m.st.ContainerDisks(ctx, c.ID)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range rows {
		p := m.diskImagePath(r)
		if err := m.rt.DetachLoop(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("detach %s: %w", p, err))
			continue
		}
		if r.Mode == store.DiskModeCopy {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", p, err))
			}
			continue
		}
		if r.EndedAt == nil {
			m.discardFill(ctx, c, r.DiskID, "destroyed")
		}
		// An ended fill's image is never destroy's to remove: it was renamed
		// into place, discarded, or it is a seal whose rename failed and is
		// now the only copy of the disk's current version (reconciler rule 1
		// renames it). Rule 3 sweeps it once no row needs it.
	}
	return errors.Join(errs...)
}
