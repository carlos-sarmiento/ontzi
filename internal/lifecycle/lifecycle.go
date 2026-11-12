// Package lifecycle is ontzi's container state machine: create, stop,
// destroy, takeover, resume and restore, following the implementation plan's
// step lists. It owns the per-container directories under data_dir.
package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/carlos-sarmiento/ontzi/internal/config"
	"github.com/carlos-sarmiento/ontzi/internal/keys"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// Error is a tool error with a machine-readable code.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Error codes (exhaustive across tools).
const (
	CodeSessionLimit          = "session_limit"
	CodeMemoryPoolFull        = "memory_pool_full"
	CodeDiskPoolFull          = "disk_pool_full"
	CodeInvalidArgument       = "invalid_argument"
	CodeProvisionFailed       = "provision_failed"
	CodeGrantRevoked          = "grant_revoked"
	CodeNotFound              = "not_found"
	CodeNotRunning            = "not_running"
	CodeNotStopped            = "not_stopped"
	CodeGraceOver             = "grace_over"
	CodeBackupUnavailable     = "backup_unavailable"
	CodeTakeoverGrantRequired = "takeover_grant_required"
	CodeDiskBusy              = "disk_busy"
	CodeDiskNotReady          = "disk_not_ready"
	CodeDiskExists            = "disk_exists"
	CodeDiskLimit             = "disk_limit"
	CodeWarmPoolFull          = "warm_pool_full"
	CodeInternal              = "internal"
)

// Caller is the verified identity and grant of one tool call.
type Caller struct {
	SessionID      string
	Agent          string
	GrantID        string
	GrantExpiresAt time.Time
}

// AlertTitles is every title Notifier.Alert is called with. The service
// exports a counter per title from startup, so a first alert after a restart
// still shows as an increase; a test keeps the list in step with the code.
var AlertTitles = []string{
	"ontzi backup failed",
	"ontzi could not seal a warm disk",
	"ontzi could not rename a sealed warm disk",
	"ontzi destroy failed",
	"ontzi container disk pool full",
	"ontzi disk pressure",
	"ontzi memory pool above 90%",
	"ontzi removed an orphan",
	"ontzi: containerd unavailable",
}

// Notifier raises operator alerts (the service logs and counts them). It
// must not block for long.
type Notifier interface {
	Alert(ctx context.Context, title, message string)
}

// SessionCloser closes live proxy sessions of a container.
type SessionCloser interface {
	CloseContainer(containerID string)
}

// Manager runs the lifecycle.
type Manager struct {
	cfg            *config.Config
	st             *store.Store
	rt             runtime.Runtime
	notify         Notifier
	closer         SessionCloser
	log            *slog.Logger
	locks          sync.Map // container id -> *sync.Mutex
	transferMu     sync.Mutex
	transferClaims map[string]chan struct{} // handle -> closed when its claim ends
	destroyAlerted sync.Map                 // container id -> struct{}: destroy failure alerted
	poolAlerted    atomic.Bool              // container disk pool full alerted, until it drops below
	// diskMu orders rule 3's orphan sweep against every change that makes a
	// warm-disk image file legitimate (claim, seal, discard, delete, create),
	// so the sweep never reads rows older than the files it lists.
	diskMu sync.Mutex
	// idPrefix starts every container ID this Manager makes, and is the only
	// prefix its orphan sweep removes. ontzi-gate shares the host (and
	// ontzi-containerd's namespace) with the live service, so it uses its
	// own prefix, or the service's sweep kills the gate's VMs mid-check.
	idPrefix string
	dataDir  string
	// stopWG tracks background stops (revocation hook, reconciler).
	stopWG       sync.WaitGroup
	leftoverDirs []string
}

// New builds a manager. closer may be set later with SetSessionCloser.
func New(cfg *config.Config, st *store.Store, rt runtime.Runtime, notify Notifier, log *slog.Logger) *Manager {
	return &Manager{cfg: cfg, st: st, rt: rt, notify: notify, log: log, dataDir: cfg.DataDir, idPrefix: ContainerIDPrefix}
}

// SetSessionCloser wires the SSH proxy.
func (m *Manager) SetSessionCloser(c SessionCloser) { m.closer = c }

// Store exposes the store (MCP list, reconciler).
func (m *Manager) Store() *store.Store { return m.st }

// Wait blocks until background stops finish (tests, shutdown).
func (m *Manager) Wait() { m.stopWG.Wait() }

func (m *Manager) lock(id string) func() {
	v, _ := m.locks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Paths under data_dir.
func (m *Manager) containerDir(id string) string { return filepath.Join(m.dataDir, "containers", id) }
func (m *Manager) diskPath(id string) string     { return filepath.Join(m.containerDir(id), "disk.img") }
func (m *Manager) transfersDir() string          { return filepath.Join(m.dataDir, "transfers") }
func (m *Manager) backupsDir() string            { return filepath.Join(m.dataDir, "backups") }

// ContainersDir is data_dir/containers.
func (m *Manager) ContainersDir() string { return filepath.Join(m.dataDir, "containers") }

// HopKeyPath is the container's hop private key.
func (m *Manager) HopKeyPath(id string) string {
	return filepath.Join(m.containerDir(id), "hop_ed25519")
}

// GuestHostKeyPub is the container's guest host public key.
func (m *Manager) GuestHostKeyPub(id string) string {
	return filepath.Join(m.containerDir(id), "ssh_host_ed25519_key.pub")
}

// EnsureDirs creates the data directories (mode 0700).
func (m *Manager) EnsureDirs() error {
	for _, d := range []string{m.dataDir, m.ContainersDir(), m.disksDir(), m.transfersDir(), m.backupsDir(), filepath.Join(m.dataDir, "state")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) now() time.Time { return m.st.Now() }

// clampLease returns now+duration clamped to the grant expiry.
func clampLease(now time.Time, d time.Duration, grantExp time.Time) (time.Time, bool) {
	end := now.Add(d)
	if end.After(grantExp) {
		return grantExp, true
	}
	return end, false
}

// CreateRequest is create's input after defaults.
type CreateRequest struct {
	MemoryGiB       int
	CPUs            int
	DurationMinutes int
	// Disks are the warm disks to attach, at most limits.disks_per_container
	// of them and at most one fill (docs/warm-disks.md).
	Disks []DiskSpec
}

// Issued is create/resume/restore's output.
type Issued struct {
	ID          string
	Handle      string
	LeaseEndsAt time.Time
	Clamped     bool
	// Disks is every warm disk attached, each with the path the guest mounts
	// it at.
	Disks []DiskOutcome
}

// Normalize applies defaults and validates ranges.
func (m *Manager) Normalize(memory, cpus, minutes *int) (CreateRequest, error) {
	l := m.cfg.Limits
	r := CreateRequest{MemoryGiB: l.DefaultMemoryGiB, CPUs: l.DefaultCPUs, DurationMinutes: int(l.DefaultLease.Minutes())}
	if memory != nil {
		r.MemoryGiB = *memory
	}
	if cpus != nil {
		r.CPUs = *cpus
	}
	if minutes != nil {
		r.DurationMinutes = *minutes
	}
	switch {
	case r.MemoryGiB < 1 || r.MemoryGiB > l.MaxMemoryGiB:
		return r, errf(CodeInvalidArgument, "memory_gib must be 1-%d", l.MaxMemoryGiB)
	case r.CPUs < 1 || r.CPUs > l.MaxCPUs:
		return r, errf(CodeInvalidArgument, "cpus must be 1-%d", l.MaxCPUs)
	case time.Duration(r.DurationMinutes)*time.Minute < l.MinLease.Duration:
		return r, errf(CodeInvalidArgument, "duration_minutes must be at least %d", int(l.MinLease.Minutes()))
	}
	return r, nil
}

// NormalizeDuration validates a lease duration.
func (m *Manager) NormalizeDuration(minutes *int) (time.Duration, error) {
	d := m.cfg.Limits.DefaultLease.Duration
	if minutes != nil {
		d = time.Duration(*minutes) * time.Minute
	}
	if d < m.cfg.Limits.MinLease.Duration {
		return 0, errf(CodeInvalidArgument, "duration_minutes must be at least %d", int(m.cfg.Limits.MinLease.Minutes()))
	}
	return d, nil
}

// admit is create step 1. checkDisk is false for resume.
func (m *Manager) admit(t *store.Tx, caller Caller, memoryGiB int, checkDisk bool) error {
	l := m.cfg.Limits
	a, err := t.Admission(caller.SessionID, l.VMBaseMiB)
	if err != nil {
		return err
	}
	if a.SessionActive >= l.SessionContainers {
		return errf(CodeSessionLimit, "this session already has %d live containers", a.SessionActive)
	}
	if a.AllocatedMiB+int64(memoryGiB)*1024+int64(l.VMBaseMiB) > int64(l.MemoryPoolGiB)*1024 {
		return errf(CodeMemoryPoolFull, "the %d GiB memory pool cannot fit %d GiB more", l.MemoryPoolGiB, memoryGiB)
	}
	if checkDisk {
		used, err := m.liveDiskBytes(t)
		if err != nil {
			return err
		}
		if used >= int64(l.DiskPoolGiB)<<30 {
			return errf(CodeDiskPoolFull, "the %d GiB container disk pool is full", l.DiskPoolGiB)
		}
	}
	return nil
}

// liveDiskBytes sums the allocated size of every non-destroyed container's disk.
func (m *Manager) liveDiskBytes(t *store.Tx) (int64, error) {
	ids, err := t.LiveContainerIDs()
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, id := range ids {
		n, err := m.rt.DiskAllocatedBytes(m.diskPath(id))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		sum += n
		rows, err := t.ContainerDisks(id)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			if r.Mode != store.DiskModeCopy {
				continue
			}
			n, err := m.rt.UnsharedBytes(m.copyPath(id, r.Slot))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
			sum += n
		}
	}
	return sum, nil
}

func (m *Manager) refuse(ctx context.Context, caller Caller, containerID string, e *Error) error {
	_ = m.st.LogEvent(ctx, store.Event{SessionID: caller.SessionID, Agent: caller.Agent, ContainerID: containerID, Kind: "refused", Detail: map[string]any{"error": e.Code}})
	return e
}

func newID(prefix string) string {
	return prefix + strings.ToLower(ulid.Make().String())
}

func newHandle() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Create runs create steps 1-7.
func (m *Manager) Create(ctx context.Context, caller Caller, req CreateRequest) (*Issued, error) {
	return m.provisionNew(ctx, caller, req, "create", nil)
}

// provisionNew is create, and restore when backup is set.
func (m *Manager) provisionNew(ctx context.Context, caller Caller, req CreateRequest, kind string, backup *store.Backup) (*Issued, error) {
	now := m.now()
	lease, clamped := clampLease(now, time.Duration(req.DurationMinutes)*time.Minute, caller.GrantExpiresAt)
	id := newID(m.idPrefix)
	// Lock before the row exists: the reconciler treats an unlocked
	// provisioning row as left over by a restart.
	unlock := m.lock(id)
	defer unlock()
	c := &store.Container{
		ID: id, SessionID: caller.SessionID, Agent: caller.Agent, GrantID: caller.GrantID,
		GrantExpiresAt: caller.GrantExpiresAt, State: store.StateProvisioning, MemoryGiB: req.MemoryGiB,
		CPUs: req.CPUs, CreatedAt: now, LeaseEndsAt: lease, VMSeq: 1,
	}
	var refusal *Error
	var want []diskAttach
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		if err := m.admit(t, caller, req.MemoryGiB, true); err != nil {
			var e *Error
			if errors.As(err, &e) {
				refusal = e
				return nil
			}
			return err
		}
		// Step 1 also checks every disk asked for: ownership by this agent, the
		// state its mode needs, and room in the warm pool for a working image.
		a, err := m.checkDisks(t, caller, req.Disks)
		if err != nil {
			var e *Error
			if errors.As(err, &e) {
				refusal = e
				return nil
			}
			return err
		}
		want = a
		return t.InsertContainer(c)
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return nil, m.refuse(ctx, caller, "", refusal)
	}

	fail := func(cause error) (*Issued, error) {
		m.log.Error("provision failed", "container", id, "err", cause)
		m.destroyLocked(ctx, c.ID)
		var e *Error
		if errors.As(cause, &e) {
			// A refusal the destroy steps just discarded (disk_busy) is the
			// caller's error, not a provision failure.
			return nil, e
		}
		return nil, errf(CodeProvisionFailed, "the container could not be provisioned")
	}
	// Step 3: disk.
	if err := os.MkdirAll(m.containerDir(id), 0o700); err != nil {
		return fail(err)
	}
	if err := m.rt.CreateDisk(ctx, m.diskPath(id), m.cfg.Limits.DiskGiB); err != nil {
		return fail(err)
	}
	loop, err := m.rt.AttachLoop(ctx, m.diskPath(id))
	if err != nil {
		return fail(err)
	}
	if backup != nil {
		if err := m.unpackBackup(ctx, id, loop, backup); err != nil {
			return fail(err)
		}
	}
	// Warm disks (docs/warm-disks.md): the fill claim comes first, in its own
	// transaction, so the orphan sweep never sees an unnamed working image;
	// then the images are made. Any failure runs the destroy steps, which
	// discard the fill under the seal's WHERE and so leave another create's
	// fill alone.
	if err := m.claimFills(ctx, caller, id, want); err != nil {
		return fail(err)
	}
	if err := m.cloneCopies(ctx, caller, id, want); err != nil {
		return fail(err)
	}
	return m.bootAndIssue(ctx, caller, c, store.StateProvisioning, loop, kind, clamped, true, map[string]any{"memory_gib": req.MemoryGiB, "cpus": req.CPUs})
}

// bootAndIssue runs steps 4-7 for the row's current VM ID.
// bootAndIssue boots one VM for a container and issues its key. attachFills
// says whether this boot claimed the container's fills: create and restore pass
// true, resume false, because a fill ends with the VM that claimed it.
func (m *Manager) bootAndIssue(ctx context.Context, caller Caller, c *store.Container, _ string, loop, kind string, clamped bool, attachFills bool, detail map[string]any) (*Issued, error) {
	id := c.ID
	fail := func(cause error) (*Issued, error) {
		m.log.Error("provision failed", "container", id, "vm", c.VMID(), "err", cause, "console", consoleTail(filepath.Join(m.containerDir(id), "console.log")))
		m.destroyLocked(ctx, id)
		return nil, errf(CodeProvisionFailed, "the container could not be provisioned")
	}
	// Step 4: hop key and guest host key (regenerated on resume).
	hop, err := keys.Generate("ontzi-hop-" + id)
	if err != nil {
		return fail(err)
	}
	if err := keys.ReplacePrivate(m.HopKeyPath(id), hop); err != nil {
		return fail(err)
	}
	if err := writeFile(filepath.Join(m.containerDir(id), "authorized_keys"), hop.AuthorizedKey); err != nil {
		return fail(err)
	}
	hostKey, err := keys.Generate("ontzi-guest-" + id)
	if err != nil {
		return fail(err)
	}
	if err := keys.ReplacePrivate(filepath.Join(m.containerDir(id), "ssh_host_ed25519_key"), hostKey); err != nil {
		return fail(err)
	}
	if err := writeFile(m.GuestHostKeyPub(id), hostKey.AuthorizedKey); err != nil {
		return fail(err)
	}
	resolv := filepath.Join(m.containerDir(id), "resolv.conf")
	var rb strings.Builder
	for _, ns := range m.cfg.Nameservers {
		rb.WriteString("nameserver " + ns + "\n")
	}
	if err := writeFile(resolv, []byte(rb.String())); err != nil {
		return fail(err)
	}
	// Step 5: network and VM.
	vmID := c.VMID()
	ip, netns, err := m.rt.SetupNetwork(ctx, vmID)
	if err != nil {
		return fail(err)
	}
	c.IP, c.HopPubkey = ip, strings.TrimSpace(string(hop.AuthorizedKey))
	if err := m.st.Tx(ctx, func(t *store.Tx) error {
		cur, err := t.Container(id)
		if err != nil {
			return err
		}
		cur.IP, cur.HopPubkey = c.IP, c.HopPubkey
		return t.UpdateContainer(cur, cur.State)
	}); err != nil && !errors.Is(err, store.ErrConflict) {
		return fail(err)
	}
	// Warm disks the container still owns: every copy, and the fill only while
	// it is open (a resume reattaches copies and no fill).
	guestDisks, outcomes, err := m.attachContainerDisks(ctx, id, attachFills)
	if err != nil {
		return fail(err)
	}
	spec := runtime.VMSpec{
		VMID: vmID, MemoryGiB: c.MemoryGiB, CPUs: c.CPUs, LoopDevice: loop, NetNSPath: netns,
		AuthorizedKeys: filepath.Join(m.containerDir(id), "authorized_keys"),
		HostKey:        filepath.Join(m.containerDir(id), "ssh_host_ed25519_key"),
		ResolvConf:     resolv,
		Disks:          guestDisks,
		ConsoleLog:     filepath.Join(m.containerDir(id), "console.log"),
	}
	if len(guestDisks) > 0 {
		spec.DisksList = m.disksListFile(id)
	}
	if err := m.rt.StartVM(ctx, spec); err != nil {
		return fail(err)
	}
	// Step 6: wait for sshd.
	if err := m.rt.WaitSSH(ctx, vmID, ip, m.cfg.Limits.BootTimeout.Duration); err != nil {
		return fail(err)
	}
	// Step 7: issue the key unless the grant was revoked meanwhile.
	agent, err := keys.Generate("ontzi-" + id)
	if err != nil {
		return fail(err)
	}
	handle, err := newHandle()
	if err != nil {
		return fail(err)
	}
	tpath := filepath.Join(m.transfersDir(), handle)
	var revoked bool
	var lease time.Time
	err = m.st.Tx(ctx, func(t *store.Tx) error {
		cur, err := t.Container(id)
		if err != nil {
			return err
		}
		gone, err := t.GrantRevoked(cur.GrantID)
		if err != nil {
			return err
		}
		if gone || cur.State != store.StateProvisioning {
			revoked = true
			return nil
		}
		if err := keys.WritePrivate(tpath, agent); err != nil {
			return err
		}
		cur.State, cur.AgentKeyFP = store.StateRunning, agent.Fingerprint
		cur.StopReason, cur.StoppedAt, cur.GraceEndsAt = "", nil, nil
		if err := t.UpdateContainer(cur, store.StateProvisioning); err != nil {
			return err
		}
		if err := t.InsertTransfer(store.Transfer{Handle: handle, SessionID: cur.SessionID, ContainerID: id, ExpiresAt: m.now().Add(m.cfg.Limits.TransferTTL.Duration), Path: tpath}); err != nil {
			return err
		}
		ev := store.Event{SessionID: cur.SessionID, Agent: caller.Agent, ContainerID: id, Kind: kind, Detail: detail}
		if err := t.LogEvent(ev); err != nil {
			return err
		}
		lease = cur.LeaseEndsAt
		return t.LogEvent(store.Event{SessionID: cur.SessionID, Agent: caller.Agent, ContainerID: id, Kind: "key_issued", Detail: map[string]any{"fingerprint": agent.Fingerprint, "vm_seq": cur.VMSeq}})
	})
	if err != nil {
		os.Remove(tpath)
		return fail(err)
	}
	if revoked {
		m.destroyLocked(ctx, id)
		_ = m.st.LogEvent(ctx, store.Event{SessionID: caller.SessionID, Agent: caller.Agent, ContainerID: id, Kind: "grant_revoked", Detail: map[string]any{"grant_id": caller.GrantID, "during": "provisioning"}})
		return nil, errf(CodeGrantRevoked, "the grant was revoked while the container was being provisioned")
	}
	return &Issued{ID: id, Handle: handle, LeaseEndsAt: lease, Clamped: clamped, Disks: outcomes}, nil
}

// writeFile atomically writes a file the guest reads through a read-only bind
// mount. Every caller writes public data (the hop public key, the guest host
// public key, resolv.conf), and the guest reads these as the unprivileged
// login user: sshd opens AuthorizedKeysFile after dropping to that user, and
// the resolver runs in the user's own processes. The mode is set explicitly
// so the process umask cannot narrow it. Private keys never go through here;
// they use keys.ReplacePrivate (0600).
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, guestReadableMode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, guestReadableMode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// guestReadableMode lets the guest's non-root login user read a mounted file.
const guestReadableMode = 0o644

// Extend sets lease_ends_at = now + duration, clamped to the grant.
func (m *Manager) Extend(ctx context.Context, caller Caller, id string, d time.Duration) (time.Time, bool, error) {
	unlock := m.lock(id)
	defer unlock()
	var lease time.Time
	var clamped bool
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		c, err := t.Container(id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (c.SessionID != caller.SessionID || c.State == store.StateDestroyed)) {
			return errf(CodeNotFound, "no such container")
		}
		if err != nil {
			return err
		}
		if c.State != store.StateRunning {
			return errf(CodeNotRunning, "the container is %s", c.State)
		}
		// The caller's fresh grant replaces the stored one.
		c.GrantID, c.GrantExpiresAt = caller.GrantID, caller.GrantExpiresAt
		lease, clamped = clampLease(m.now(), d, caller.GrantExpiresAt)
		c.LeaseEndsAt = lease
		if err := t.UpdateContainer(c, store.StateRunning); err != nil {
			return err
		}
		return t.LogEvent(store.Event{SessionID: caller.SessionID, Agent: caller.Agent, ContainerID: id, Kind: "extend", Detail: map[string]any{"lease_ends_at": lease.Format(time.RFC3339), "clamped": clamped}})
	})
	return lease, clamped, err
}

// Release stops a running container (reason released) and waits for it.
func (m *Manager) Release(ctx context.Context, caller Caller, id string) (*store.Container, error) {
	c, err := m.st.OwnedContainer(ctx, id, caller.SessionID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errf(CodeNotFound, "no such container")
	}
	if err != nil {
		return nil, err
	}
	if c.State != store.StateRunning {
		return nil, errf(CodeNotRunning, "the container is %s", c.State)
	}
	if err := m.Stop(ctx, id, store.ReasonReleased, caller.Agent); err != nil {
		return nil, err
	}
	return m.st.Container(ctx, id)
}

// StopAsync starts a stop in the background (revocation hook, reconciler).
func (m *Manager) StopAsync(id, reason, agent string) {
	m.stopWG.Add(1)
	go func() {
		defer m.stopWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if err := m.Stop(ctx, id, reason, agent); err != nil {
			m.log.Error("stop failed", "container", id, "reason", reason, "err", err)
		}
	}()
}

// MarkStopping runs stop step 1 synchronously; it returns false if the row
// was not running. Revocation uses it so the key is refused at once.
func (m *Manager) MarkStopping(ctx context.Context, id, reason string) (bool, error) {
	var marked bool
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		c, err := t.Container(id)
		if err != nil {
			return err
		}
		if c.State != store.StateRunning {
			return nil
		}
		c.State, c.AgentKeyFP, c.StopReason = store.StateStopping, "", reason
		if err := t.UpdateContainer(c, store.StateRunning); err != nil {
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
		marked = true
		return nil
	})
	if marked && m.closer != nil {
		m.closer.CloseContainer(id)
	}
	return marked, err
}

// Stop runs stop steps 1-5. A row already stopping (marked by MarkStopping
// or a crash) is finished.
func (m *Manager) Stop(ctx context.Context, id, reason, agent string) error {
	if _, err := m.MarkStopping(ctx, id, reason); err != nil {
		return err
	}
	unlock := m.lock(id)
	defer unlock()
	c, err := m.st.Container(ctx, id)
	if err != nil {
		return err
	}
	if c.State != store.StateStopping {
		return nil // someone else finished it
	}
	if c.StopReason != "" {
		reason = c.StopReason
	}
	vmID := c.VMID()
	// Step 2: peak memory, before the cgroup goes away.
	if peak, err := m.rt.PeakMemory(vmID); err == nil && peak > c.PeakMemBytes {
		c.PeakMemBytes = peak
	}
	// Step 3: VM teardown.
	if err := m.teardownVM(ctx, vmID); err != nil {
		m.log.Error("vm teardown incomplete; reconciler will retry", "container", id, "vm", vmID, "err", err)
	}
	// Warm disks: the fill ends now that the VM is gone. It comes after the
	// teardown, which may have SIGKILLed the task after 30 s, so the guest may
	// never have unmounted the file system.
	m.endFills(ctx, c, reason)
	// Step 4: backup.
	backupID := m.takeBackup(ctx, c)
	// Step 5.
	return m.st.Tx(ctx, func(t *store.Tx) error {
		cur, err := t.Container(id)
		if err != nil {
			return err
		}
		now := m.now()
		grace := now.Add(m.cfg.Limits.Grace.Duration)
		cur.State, cur.StoppedAt, cur.GraceEndsAt, cur.StopReason = store.StateStopped, &now, &grace, reason
		cur.PeakMemBytes = c.PeakMemBytes
		if backupID != "" {
			cur.BackupID = backupID
		}
		if err := t.UpdateContainer(cur, store.StateStopping); err != nil {
			return err
		}
		return t.LogEvent(store.Event{SessionID: cur.SessionID, Agent: agent, ContainerID: id, Kind: "stop", Detail: map[string]any{"reason": reason, "peak_mem_bytes": cur.PeakMemBytes, "backup_id": backupID}})
	})
}

// teardownVM is stop step 3 for one VM ID.
func (m *Manager) teardownVM(ctx context.Context, vmID string) error {
	var errs []error
	if err := m.rt.StopVM(ctx, vmID, m.cfg.Limits.StopTimeout.Duration); err != nil {
		errs = append(errs, err)
	}
	if err := m.rt.TeardownNetwork(ctx, vmID); err != nil {
		errs = append(errs, err)
	}
	if err := m.rt.RemoveLeftovers(ctx, vmID); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Destroy runs the destroy steps (idempotent) and marks the row destroyed.
func (m *Manager) Destroy(ctx context.Context, id string) {
	unlock := m.lock(id)
	defer unlock()
	m.destroyLocked(ctx, id)
}

// destroyFailed alerts once per container (per process) when a destroy step
// that blocks completion fails; the reconciler keeps retrying.
func (m *Manager) destroyFailed(ctx context.Context, id, step string, err error) {
	if _, seen := m.destroyAlerted.LoadOrStore(id, struct{}{}); seen {
		return
	}
	m.notify.Alert(ctx, "ontzi destroy failed", fmt.Sprintf("Destroying %s failed at %s: %v. The reconciler retries every pass.", id, step, err))
}

func (m *Manager) destroyLocked(ctx context.Context, id string) {
	c, err := m.st.Container(ctx, id)
	if err != nil {
		m.log.Error("destroy: read row", "container", id, "err", err)
		return
	}
	if c.State == store.StateDestroyed {
		return
	}
	if err := m.teardownVM(ctx, c.VMID()); err != nil {
		m.log.Error("destroy: vm teardown", "container", id, "err", err)
	}
	if err := m.rt.Unmount(ctx, filepath.Join(m.containerDir(id), "mnt")); err != nil {
		m.log.Error("destroy: unmount", "container", id, "err", err)
	}
	if err := m.rt.DetachLoop(ctx, m.diskPath(id)); err != nil {
		m.log.Error("destroy: detach loop; reconciler will retry", "container", id, "err", err)
		m.destroyFailed(ctx, id, "detach loop", err)
		return
	}
	// Warm disks: copies are the container's own images and go with it; an
	// open fill is discarded, never sealed (a failed create destroys itself).
	if err := m.destroyDisks(ctx, c); err != nil {
		m.log.Error("destroy: warm disks; reconciler will retry", "container", id, "err", err)
		m.destroyFailed(ctx, id, "warm disks", err)
		return
	}
	if err := os.RemoveAll(m.containerDir(id)); err != nil {
		m.log.Error("destroy: remove dir; reconciler will retry", "container", id, "err", err)
		m.destroyFailed(ctx, id, "remove directory", err)
		return
	}
	err = m.st.Tx(ctx, func(t *store.Tx) error {
		cur, err := t.Container(id)
		if err != nil {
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
		from := cur.State
		if from == store.StateRunning {
			// Never skip stopping: running -> stopping -> destroyed.
			cur.State = store.StateStopping
			if err := t.UpdateContainer(cur, from); err != nil {
				return err
			}
			from = store.StateStopping
		}
		cur.State, cur.AgentKeyFP = store.StateDestroyed, ""
		if err := t.UpdateContainer(cur, from); err != nil {
			return err
		}
		return t.LogEvent(store.Event{SessionID: cur.SessionID, Agent: cur.Agent, ContainerID: id, Kind: "destroy"})
	})
	if err != nil {
		m.log.Error("destroy: mark destroyed", "container", id, "err", err)
		m.destroyFailed(ctx, id, "mark destroyed", err)
		return
	}
	m.destroyAlerted.Delete(id)
}

// Takeover moves a stopped container to the caller's session.
func (m *Manager) Takeover(ctx context.Context, caller Caller, id string) (*store.Container, error) {
	unlock := m.lock(id)
	defer unlock()
	var out *store.Container
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		c, err := t.Container(id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && c.State == store.StateDestroyed) {
			return errf(CodeNotFound, "no such container")
		}
		if err != nil {
			return err
		}
		if c.State != store.StateStopped {
			return errf(CodeNotStopped, "the container is %s", c.State)
		}
		if c.GraceEndsAt == nil || !m.now().Before(*c.GraceEndsAt) {
			return errf(CodeGraceOver, "the container's grace period has ended")
		}
		if c.SessionID == caller.SessionID {
			out = c
			return nil
		}
		from := c.SessionID
		c.SessionID, c.GrantID, c.GrantExpiresAt = caller.SessionID, caller.GrantID, caller.GrantExpiresAt
		if err := t.UpdateContainer(c, store.StateStopped); err != nil {
			return err
		}
		if c.BackupID != "" {
			b, err := t.Backup(c.BackupID)
			if err == nil {
				b.SessionID = caller.SessionID
				if err := t.UpdateBackup(b); err != nil {
					return err
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		out = c
		return t.LogEvent(store.Event{SessionID: caller.SessionID, Agent: caller.Agent, ContainerID: id, Kind: "takeover", Detail: map[string]any{"from_session": from, "to_session": caller.SessionID}})
	})
	return out, err
}

// Resume boots a new VM for a stopped container within grace.
func (m *Manager) Resume(ctx context.Context, caller Caller, id string, d time.Duration) (*Issued, error) {
	unlock := m.lock(id)
	defer unlock()
	// A fill never survives the stop that ended it, so the only way a fill row
	// can still be open here is a stop whose DetachLoop failed and left it for
	// reconciler rule 2. Close it before anything is flipped, so a refusal needs
	// no rollback, and only once the row has been checked, so no one can reach
	// into another agent's container. The lock makes the check and the cleanup
	// atomic with respect to every other path that moves this container.
	if cur, err := m.st.Container(ctx, id); err == nil && cur.SessionID == caller.SessionID && cur.State == store.StateStopped {
		if err := m.closeStaleFills(ctx, cur); err != nil {
			m.log.Error("resume: warm disk fill still attached", "container", id, "err", err)
			var e *Error
			if !errors.As(err, &e) {
				e = errf(CodeProvisionFailed, "the container could not be provisioned")
			}
			return nil, m.refuse(ctx, caller, id, e)
		}
	}
	var c *store.Container
	var refusal *Error
	var clamped bool
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		cur, err := t.Container(id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (cur.SessionID != caller.SessionID || cur.State == store.StateDestroyed)) {
			return errf(CodeNotFound, "no such container")
		}
		if err != nil {
			return err
		}
		if cur.State != store.StateStopped {
			return errf(CodeNotStopped, "the container is %s", cur.State)
		}
		if cur.GraceEndsAt == nil || !m.now().Before(*cur.GraceEndsAt) {
			return errf(CodeGraceOver, "the container's grace period has ended")
		}
		if err := m.admit(t, caller, cur.MemoryGiB, false); err != nil {
			var e *Error
			if errors.As(err, &e) {
				refusal = e
				return nil
			}
			return err
		}
		cur.State = store.StateProvisioning
		cur.VMSeq++
		cur.GrantID, cur.GrantExpiresAt = caller.GrantID, caller.GrantExpiresAt
		cur.LeaseEndsAt, clamped = clampLease(m.now(), d, caller.GrantExpiresAt)
		cur.IP, cur.AgentKeyFP = "", ""
		if err := t.UpdateContainer(cur, store.StateStopped); err != nil {
			return err
		}
		c = cur
		return nil
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return nil, m.refuse(ctx, caller, id, refusal)
	}
	loop, err := m.loopFor(ctx, id)
	if err != nil {
		m.log.Error("resume: loop device", "container", id, "err", err)
		m.destroyLocked(ctx, id)
		return nil, errf(CodeProvisionFailed, "the container could not be provisioned")
	}
	return m.bootAndIssue(ctx, caller, c, store.StateProvisioning, loop, "resume", clamped, false, map[string]any{"vm_seq": c.VMSeq})
}

// loopFor returns the loop device attached to the container's disk,
// attaching one if none is (e.g. after a host reboot).
func (m *Manager) loopFor(ctx context.Context, id string) (string, error) {
	return m.loopForPath(ctx, m.diskPath(id))
}

// loopForPath returns the loop device attached to an image, attaching one if
// none is.
func (m *Manager) loopForPath(ctx context.Context, path string) (string, error) {
	devs, err := m.rt.LoopDevices(ctx)
	if err != nil {
		return "", err
	}
	for dev, back := range devs {
		if back == path {
			return dev, nil
		}
	}
	return m.rt.AttachLoop(ctx, path)
}

// Restore creates a new container from an available backup.
func (m *Manager) Restore(ctx context.Context, caller Caller, backupID string, req CreateRequest) (*Issued, error) {
	b, err := m.st.Backup(ctx, backupID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && b.SessionID != caller.SessionID) {
		return nil, errf(CodeNotFound, "no such backup")
	}
	if err != nil {
		return nil, err
	}
	if b.State != store.BackupAvailable {
		return nil, errf(CodeBackupUnavailable, "the backup is %s", b.State)
	}
	return m.provisionNew(ctx, caller, req, "restore", b)
}

// TakeTransfer authorizes and consumes a key download: the handle must
// exist, belong to session and be unexpired. It returns a claim holding
// the key bytes; Confirm deletes the file and row once they were delivered.
//
// It claims the handle: until the claim is confirmed or released, another
// download of the same handle waits for it, then finds the key gone (or
// takes it, if the first was not delivered). The caller must end the claim
// with Confirm or Release; both are idempotent.
func (m *Manager) TakeTransfer(ctx context.Context, session, agent, handle string) (*TransferClaim, error) {
	done, err := m.claimTransfer(ctx, handle)
	if err != nil {
		return nil, err
	}
	c := &TransferClaim{m: m, handle: handle, session: session, agent: agent, done: done}
	tr, err := m.takeTransfer(ctx, session, handle)
	if err != nil {
		c.Release()
		return nil, err
	}
	c.Data, c.path, c.containerID = tr.data, tr.path, tr.containerID
	return c, nil
}

// claimTransfer waits until no claim holds handle, then holds it.
func (m *Manager) claimTransfer(ctx context.Context, handle string) (chan struct{}, error) {
	for {
		m.transferMu.Lock()
		if m.transferClaims == nil {
			m.transferClaims = map[string]chan struct{}{}
		}
		held, busy := m.transferClaims[handle]
		if !busy {
			done := make(chan struct{})
			m.transferClaims[handle] = done
			m.transferMu.Unlock()
			return done, nil
		}
		m.transferMu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, errf(CodeNotFound, "no such key download")
		}
	}
}

// TransferClaim is one exclusive download of a key.
type TransferClaim struct {
	Data []byte

	m               *Manager
	handle, session string
	agent, path     string
	containerID     string
	done            chan struct{}
	once            sync.Once
}

// Release ends a claim whose key was not delivered; the handle stays valid
// until it expires.
func (c *TransferClaim) Release() {
	c.once.Do(c.unclaim)
}

// Confirm deletes the delivered key and ends the claim. It runs without the
// request's cancellation (the key was already written to the client), and
// removes the key file before the claim ends even if the database update
// fails, so a waiting download can't hand the key out again.
func (c *TransferClaim) Confirm(ctx context.Context) error {
	var err error
	c.once.Do(func() {
		defer c.unclaim()
		ctx := context.WithoutCancel(ctx)
		os.Remove(c.path)
		err = c.m.st.Tx(ctx, func(t *store.Tx) error {
			if err := t.DeleteTransfer(c.handle); err != nil {
				return err
			}
			return t.LogEvent(store.Event{SessionID: c.session, Agent: c.agent, ContainerID: c.containerID, Kind: "key_downloaded"})
		})
	})
	return err
}

func (c *TransferClaim) unclaim() {
	c.m.transferMu.Lock()
	if c.m.transferClaims[c.handle] == c.done {
		delete(c.m.transferClaims, c.handle)
	}
	c.m.transferMu.Unlock()
	close(c.done)
}

type takenTransfer struct {
	data              []byte
	path, containerID string
}

func (m *Manager) takeTransfer(ctx context.Context, session, handle string) (*takenTransfer, error) {
	tr, err := m.st.Transfer(ctx, handle)
	if err != nil || tr.SessionID != session || !m.now().Before(tr.ExpiresAt) {
		return nil, errf(CodeNotFound, "no such key download")
	}
	data, err := os.ReadFile(tr.Path)
	if err != nil {
		return nil, errf(CodeNotFound, "no such key download")
	}
	return &takenTransfer{data: data, path: tr.Path, containerID: tr.ContainerID}, nil
}

// RevokeGrant is the revocation hook body.
func (m *Manager) RevokeGrant(ctx context.Context, grantID string) error {
	var affected []*store.Container
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		if err := t.RevokeGrant(grantID); err != nil {
			return err
		}
		return t.LogEvent(store.Event{SessionID: "", Agent: "", ContainerID: "", Kind: "grant_revoked", Detail: map[string]any{"grant_id": grantID}})
	})
	if err != nil {
		return err
	}
	rows, err := m.st.RevokedGrantContainers(ctx)
	if err != nil {
		m.log.Error("revocation: list rows; reconciler will retry", "err", err)
		return nil
	}
	for _, c := range rows {
		if c.GrantID == grantID {
			affected = append(affected, c)
		}
	}
	for _, c := range affected {
		m.handleRevoked(ctx, c)
	}
	return nil
}

// handleRevoked stops a running row or marks a provisioning row stopping.
func (m *Manager) handleRevoked(ctx context.Context, c *store.Container) {
	switch c.State {
	case store.StateRunning:
		if _, err := m.MarkStopping(ctx, c.ID, store.ReasonGrantRevoked); err != nil {
			m.log.Error("revocation: mark stopping", "container", c.ID, "err", err)
		}
		m.StopAsync(c.ID, store.ReasonGrantRevoked, "")
	case store.StateProvisioning:
		_ = m.st.Tx(ctx, func(t *store.Tx) error {
			cur, err := t.Container(c.ID)
			if err != nil || cur.State != store.StateProvisioning {
				return err
			}
			cur.State, cur.StopReason = store.StateStopping, store.ReasonGrantRevoked
			return t.UpdateContainer(cur, store.StateProvisioning)
		})
	}
}

// consoleTail is the end of a VM's console log, for the provision-failed log
// line: the container dir, and the log with it, is gone once destroy runs.
func consoleTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	const max = 4096
	if len(b) > max {
		b = b[len(b)-max:]
	}
	return strings.TrimSpace(string(b))
}

// ContainerIDPrefix starts the live service's container IDs.
const ContainerIDPrefix = "ctr_"

// SetIDPrefix gives this Manager's containers a prefix other than
// ContainerIDPrefix, so its VMs are invisible to the live service's orphan
// sweep and the live service's to its own. Only ontzi-gate calls it, before
// any container exists; the prefix must end in "_" and is not ContainerIDPrefix.
func (m *Manager) SetIDPrefix(p string) {
	m.idPrefix = p
}
