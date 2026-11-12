package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// Reconcile runs one reconciler pass, in the plan's order.
func (m *Manager) Reconcile(ctx context.Context) error {
	var errs []error
	note := func(step string, err error) {
		if err != nil {
			m.log.Error("reconcile", "step", step, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", step, err))
		}
	}
	now := m.now()
	st := m.st

	// Finish rows a crash left stopping (stop resumes from step 2).
	if rows, err := st.ContainersIn(ctx, store.StateStopping); err == nil {
		for _, c := range rows {
			if !m.provisioningInFlight(c.ID) {
				note("finish stopping", m.Stop(ctx, c.ID, c.StopReason, ""))
			}
		}
	} else {
		note("list stopping", err)
	}

	// Rows a crash left provisioning (nothing holds their lock). A first
	// boot (create, restore) has no user data yet and is destroyed; a resume
	// is stopped, so its disk and grace hour survive.
	if rows, err := st.ContainersIn(ctx, store.StateProvisioning); err == nil {
		for _, c := range rows {
			if m.provisioningInFlight(c.ID) {
				continue
			}
			note("recover provisioning", m.recoverProvisioning(ctx, c.ID))
		}
	} else {
		note("list provisioning", err)
	}

	// Leases and grants.
	if rows, err := st.ContainersIn(ctx, store.StateRunning); err == nil {
		for _, c := range rows {
			switch {
			case !now.Before(c.LeaseEndsAt):
				m.StopAsync(c.ID, store.ReasonLeaseExpired, "")
			case !now.Before(c.GrantExpiresAt):
				m.StopAsync(c.ID, store.ReasonGrantExpired, "")
			}
		}
	} else {
		note("list running", err)
	}

	// Revoked grants (safety net for the hook).
	if rows, err := st.RevokedGrantContainers(ctx); err == nil {
		for _, c := range rows {
			m.handleRevoked(ctx, c)
		}
	} else {
		note("revoked grants", err)
	}

	// Dead VMs.
	if rows, err := st.ContainersIn(ctx, store.StateRunning); err == nil {
		for _, c := range rows {
			up, err := m.rt.VMRunning(ctx, c.VMID())
			if err != nil {
				note("vm status", err)
				continue
			}
			if !up {
				m.StopAsync(c.ID, store.ReasonVMDied, "")
			}
		}
	} else {
		note("list running", err)
	}

	// Grace.
	if rows, err := st.ContainersIn(ctx, store.StateStopped); err == nil {
		for _, c := range rows {
			if c.GraceEndsAt != nil && !now.Before(*c.GraceEndsAt) {
				m.Destroy(ctx, c.ID)
			}
		}
	} else {
		note("list stopped", err)
	}

	// Backups and transfers.
	note("expire backups", m.ExpireBackups(ctx))
	if trs, err := st.ExpiredTransfers(ctx); err == nil {
		for _, tr := range trs {
			os.Remove(tr.Path)
			note("delete transfer", st.DeleteTransfer(ctx, tr.Handle))
		}
	} else {
		note("expired transfers", err)
	}

	// Warm disks, after the container rows have settled: rules 1-3 in order,
	// then idle expiry (docs/warm-disks.md).
	note("warm disks", m.reconcileDisks(ctx))

	// Orphans.
	note("orphans", m.removeOrphans(ctx))

	// Disk pressure: only the volume's real free space stops a container.
	// The container disk pool (data disks by allocated size, copies by their
	// unshared bytes) counts stopped containers too, so stopping one never
	// shrinks it; admission enforces it, and here it only alerts, once per
	// crossing.
	var poolBytes int64
	if err := m.st.Tx(ctx, func(t *store.Tx) error {
		var err error
		poolBytes, err = m.liveDiskBytes(t)
		return err
	}); err != nil {
		note("disk pool", err)
	} else if poolBytes >= int64(m.cfg.Limits.DiskPoolGiB)<<30 {
		if m.poolAlerted.CompareAndSwap(false, true) {
			m.notify.Alert(ctx, "ontzi container disk pool full", fmt.Sprintf("the container disk pool holds %d of %d GiB; creates and copies are refused until containers are destroyed", poolBytes>>30, m.cfg.Limits.DiskPoolGiB))
		}
	} else {
		m.poolAlerted.Store(false)
	}
	if free, err := m.rt.FreeBytes(m.dataDir); err == nil {
		if free < int64(m.cfg.Limits.DiskFreeFloorGiB)<<30 {
			if rows, err := st.ContainersIn(ctx, store.StateRunning); err == nil && len(rows) > 0 {
				sort.Slice(rows, func(i, j int) bool { return rows[i].CreatedAt.After(rows[j].CreatedAt) })
				victim := rows[0]
				m.notify.Alert(ctx, "ontzi disk pressure", fmt.Sprintf("%s has %d GiB free; stopping newest container %s", m.dataDir, free>>30, victim.ID))
				m.StopAsync(victim.ID, store.ReasonDiskPressure, "")
			}
		}
	} else {
		note("free space", err)
	}

	// Memory alert.
	if alloc, err := st.AllocatedMiB(ctx, m.cfg.Limits.VMBaseMiB); err == nil {
		pool := int64(m.cfg.Limits.MemoryPoolGiB) * 1024
		if alloc*10 > pool*9 {
			m.notify.Alert(ctx, "ontzi memory pool above 90%", fmt.Sprintf("%d of %d MiB allocated", alloc, pool))
		}
	} else {
		note("allocated memory", err)
	}
	return errors.Join(errs...)
}

// provisioningInFlight reports whether a goroutine holds the container's
// lock (a create or resume is in flight and will finish the row itself).
func (m *Manager) provisioningInFlight(id string) bool {
	v, ok := m.locks.Load(id)
	if !ok {
		return false
	}
	mu := v.(interface {
		TryLock() bool
		Unlock()
	})
	if mu.TryLock() {
		mu.Unlock()
		return false
	}
	return true
}

// removeOrphans removes VMs, namespaces and Kata state for every VM ID that
// is not a live row's current VM ID, and loop devices and directories with
// no live row.
func (m *Manager) removeOrphans(ctx context.Context) error {
	rows, err := m.st.ContainersIn(ctx, store.StateProvisioning, store.StateRunning, store.StateStopping, store.StateStopped)
	if err != nil {
		return err
	}
	liveVM := map[string]bool{}
	liveID := map[string]bool{}
	for _, c := range rows {
		liveID[c.ID] = true
		if c.State == store.StateProvisioning || c.State == store.StateRunning {
			liveVM[c.VMID()] = true
		}
	}
	var errs []error
	alert := func(what string) {
		m.log.Warn("orphan removed", "what", what)
		_ = m.st.LogEvent(ctx, store.Event{Kind: "orphan_removed", Detail: map[string]any{"what": what}})
		m.notify.Alert(ctx, "ontzi removed an orphan", what)
	}
	vmIDs := map[string]bool{}
	if vms, err := m.rt.VMs(ctx); err == nil {
		for _, v := range vms {
			vmIDs[v] = true
		}
	} else {
		errs = append(errs, err)
	}
	if nss, err := m.rt.NetNamespaces(ctx); err == nil {
		for _, v := range nss {
			vmIDs[v] = true
		}
	} else {
		errs = append(errs, err)
	}
	for _, v := range m.kataStateIDs() {
		vmIDs[v] = true
	}
	for vm := range vmIDs {
		if liveVM[vm] || !strings.HasPrefix(vm, m.idPrefix) {
			continue
		}
		if m.provisioningInFlight(containerOf(vm)) {
			continue
		}
		if err := m.teardownVM(ctx, vm); err != nil {
			errs = append(errs, err)
			continue
		}
		alert("vm " + vm)
	}
	if devs, err := m.rt.LoopDevices(ctx); err == nil {
		for dev, back := range devs {
			if !strings.HasPrefix(back, m.ContainersDir()+"/") {
				continue
			}
			id := filepath.Base(filepath.Dir(back))
			if liveID[id] || m.provisioningInFlight(id) {
				continue
			}
			if err := m.rt.Unmount(ctx, filepath.Join(m.containerDir(id), "mnt")); err != nil {
				errs = append(errs, err)
			}
			if err := m.rt.DetachLoop(ctx, back); err != nil {
				errs = append(errs, err)
				continue
			}
			alert("loop device " + dev)
		}
	} else {
		errs = append(errs, err)
	}
	if entries, err := os.ReadDir(m.ContainersDir()); err == nil {
		for _, e := range entries {
			id := e.Name()
			if liveID[id] || m.provisioningInFlight(id) {
				continue
			}
			if err := os.RemoveAll(m.containerDir(id)); err != nil {
				errs = append(errs, err)
				continue
			}
			alert("directory containers/" + id)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	if trs, err := m.st.AllTransfers(ctx); err == nil {
		known := map[string]bool{}
		for _, tr := range trs {
			known[filepath.Base(tr.Path)] = true
		}
		if entries, err := os.ReadDir(m.transfersDir()); err == nil {
			for _, e := range entries {
				if !known[e.Name()] {
					os.Remove(filepath.Join(m.transfersDir(), e.Name()))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// containerOf strips the -<vm_seq> suffix from a VM ID.
func containerOf(vmID string) string {
	if i := strings.LastIndex(vmID, "-"); i > 0 {
		return vmID[:i]
	}
	return vmID
}

// kataStateIDs lists VM IDs that still have Kata state dirs.
func (m *Manager) kataStateIDs() []string {
	var out []string
	for _, dir := range m.leftoverDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			out = append(out, e.Name())
		}
	}
	return out
}

// SetLeftoverDirs sets the directories whose entries name VM IDs with Kata
// state (orphan sweep).
func (m *Manager) SetLeftoverDirs(dirs ...string) { m.leftoverDirs = dirs }

// RunReconciler runs Reconcile once now and then every interval until ctx ends.
func (m *Manager) RunReconciler(ctx context.Context, interval time.Duration) {
	fails := 0
	tick := func() {
		if err := m.rt.Ping(ctx); err != nil {
			fails++
			m.log.Error("containerd unavailable", "err", err, "consecutive", fails)
			if fails == 3 {
				m.notify.Alert(ctx, "ontzi: containerd unavailable", err.Error())
			}
			return
		}
		fails = 0
		if err := m.Reconcile(ctx); err != nil {
			m.log.Warn("reconcile pass had errors", "err", err)
		}
	}
	tick()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tick()
		}
	}
}

var _ = slog.Default

// recoverProvisioning finishes a row a crash left provisioning.
func (m *Manager) recoverProvisioning(ctx context.Context, id string) error {
	unlock := m.lock(id)
	c, err := m.st.Container(ctx, id)
	if err != nil {
		unlock()
		return err
	}
	if c.State != store.StateProvisioning {
		unlock()
		return nil
	}
	if c.VMSeq <= 1 {
		m.log.Warn("destroying container left provisioning by a restart", "container", id)
		m.destroyLocked(ctx, id)
		unlock()
		return nil
	}
	m.log.Warn("stopping resumed container left provisioning by a restart", "container", id)
	err = m.st.Tx(ctx, func(t *store.Tx) error {
		cur, err := t.Container(id)
		if err != nil || cur.State != store.StateProvisioning {
			return err
		}
		cur.State, cur.AgentKeyFP, cur.StopReason = store.StateStopping, "", store.ReasonProvisionInterrupted
		if err := t.UpdateContainer(cur, store.StateProvisioning); err != nil {
			return err
		}
		trs, err := t.ContainerTransfers(id)
		if err != nil {
			return err
		}
		for _, tr := range trs {
			os.Remove(tr.Path)
			if err := t.DeleteTransfer(tr.Handle); err != nil {
				return err
			}
		}
		return nil
	})
	unlock()
	if err != nil {
		return err
	}
	return m.Stop(ctx, id, store.ReasonProvisionInterrupted, "")
}
