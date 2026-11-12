package lifecycle

import (
	"context"
	crand "crypto/rand"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/config"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

type alerts struct {
	mu   sync.Mutex
	list []string
}

func (a *alerts) Alert(_ context.Context, title, msg string) {
	a.mu.Lock()
	a.list = append(a.list, title+": "+msg)
	a.mu.Unlock()
}

func (a *alerts) has(sub string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

type closer struct {
	mu     sync.Mutex
	closed []string
}

func (c *closer) CloseContainer(id string) {
	c.mu.Lock()
	c.closed = append(c.closed, id)
	c.mu.Unlock()
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func d(v time.Duration) config.Duration { return config.Duration{Duration: v} }

func testConfig(dir string) *config.Config {
	return &config.Config{
		DataDir: dir, Nameservers: []string{"192.0.2.53"},
		Limits: config.Limits{
			SessionContainers: 8, MemoryPoolGiB: 64, VMBaseMiB: 512,
			DefaultMemoryGiB: 8, MaxMemoryGiB: 32, DefaultCPUs: 4, MaxCPUs: 16,
			DefaultLease: d(4 * time.Hour), MinLease: d(15 * time.Minute), MaxGrant: d(7 * 24 * time.Hour),
			DiskGiB: 200, DiskPoolGiB: 600, DiskFreeFloorGiB: 100, Grace: d(time.Hour),
			WarmPoolGiB: 300, DisksPerAgent: 4, DiskMaxGiB: 200, DisksPerContainer: 4,
			DiskIdle:     d(30 * 24 * time.Hour),
			BackupMaxGiB: 4, BackupPoolGiB: 200, BackupRetention: d(48 * time.Hour),
			TransferTTL: d(10 * time.Minute), ReconcileInterval: d(time.Minute),
			BootTimeout: d(2 * time.Minute), StopTimeout: d(30 * time.Second),
		},
	}
}

type env struct {
	m   *Manager
	rt  *fakeRuntime
	st  *store.Store
	clk *clock
	al  *alerts
	cl  *closer
	dir string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvTweak(t, nil)
}

// newEnvTweak is newEnv with the limits adjusted before the Manager is built.
func newEnvTweak(t *testing.T, tweak func(*config.Limits)) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ontzi.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clk := &clock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	st.SetClock(clk.now)
	rt := newFake()
	al := &alerts{}
	cfg := testConfig(dir)
	if tweak != nil {
		tweak(&cfg.Limits)
	}
	m := New(cfg, st, rt, al, slog.New(slog.NewTextHandler(io.Discard, nil)))
	cl := &closer{}
	m.SetSessionCloser(cl)
	if err := m.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	return &env{m: m, rt: rt, st: st, clk: clk, al: al, cl: cl, dir: dir}
}

func (e *env) caller(session string) Caller {
	return Caller{SessionID: session, Agent: "agent-a", GrantID: "g-" + session, GrantExpiresAt: e.clk.now().Add(24 * time.Hour)}
}

func (e *env) create(t *testing.T, c Caller) *Issued {
	t.Helper()
	req, err := e.m.Normalize(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	iss, err := e.m.Create(context.Background(), c, req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return iss
}

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err == nil {
		return ""
	}
	return "other:" + err.Error()
}

func TestCreateReleaseGraceDestroy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	iss := e.create(t, a)
	c, _ := e.st.Container(ctx, iss.ID)
	if c.State != store.StateRunning || c.AgentKeyFP == "" || c.VMID() != iss.ID+"-1" {
		t.Fatalf("after create: %+v", c)
	}
	spec := e.rt.started[0]
	if spec.LoopDevice == "" || spec.MemoryGiB != 8 || spec.CPUs != 4 {
		t.Fatalf("spec %+v", spec)
	}
	if b, _ := os.ReadFile(spec.ResolvConf); string(b) != "nameserver 192.0.2.53\n" {
		t.Fatalf("resolv.conf %q", b)
	}
	// The guest's sshd and resolver read the mounted files as the
	// unprivileged login user, so they must be world-readable. The hop
	// private key stays owner-only.
	for _, p := range []string{spec.AuthorizedKeys, spec.ResolvConf, e.m.GuestHostKeyPub(iss.ID)} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o644 {
			t.Fatalf("%s: mode %v err %v, want 0644", p, fi.Mode().Perm(), err)
		}
	}
	if fi, err := os.Stat(e.m.HopKeyPath(iss.ID)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("hop key mode %v err %v, want 0600", fi.Mode().Perm(), err)
	}
	// Key download: wrong session refused, right session gets it once.
	if _, err := e.m.TakeTransfer(ctx, "s2", "x", iss.Handle); code(err) != CodeNotFound {
		t.Fatalf("other session download: %v", err)
	}
	claim, err := e.m.TakeTransfer(ctx, "s1", "agent-a", iss.Handle)
	if err != nil || !strings.Contains(string(claim.Data), "OPENSSH PRIVATE KEY") {
		t.Fatalf("download: %v", err)
	}
	if err := claim.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.TakeTransfer(ctx, "s1", "agent-a", iss.Handle); code(err) != CodeNotFound {
		t.Fatal("second download allowed")
	}
	// Other session cannot release.
	if _, err := e.m.Release(ctx, e.caller("s2"), iss.ID); code(err) != CodeNotFound {
		t.Fatalf("other release: %v", err)
	}
	got, err := e.m.Release(ctx, a, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.StateStopped || got.StopReason != store.ReasonReleased || got.AgentKeyFP != "" || got.PeakMemBytes == 0 {
		t.Fatalf("after release: %+v", got)
	}
	if e.rt.vmCount() != 0 || len(e.cl.closed) != 1 {
		t.Fatalf("vm left or sessions not closed: vms=%d closed=%v", e.rt.vmCount(), e.cl.closed)
	}
	if _, err := e.m.Release(ctx, a, iss.ID); code(err) != CodeNotRunning {
		t.Fatalf("double release: %v", err)
	}
	// Grace passes: reconciler destroys.
	e.clk.add(61 * time.Minute)
	if err := e.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	got, _ = e.st.Container(ctx, iss.ID)
	if got.State != store.StateDestroyed {
		t.Fatalf("not destroyed: %s", got.State)
	}
	if e.rt.loopCount() != 0 {
		t.Fatal("loop device left")
	}
	if _, err := os.Stat(filepath.Join(e.dir, "containers", iss.ID)); !os.IsNotExist(err) {
		t.Fatal("container dir left")
	}
	trs, _ := e.st.AllTransfers(ctx)
	if len(trs) != 0 {
		t.Fatal("transfer left")
	}
	if list, _ := e.st.SessionContainers(ctx, "s1"); len(list) != 0 {
		t.Fatal("destroyed container listed")
	}
}

func TestAdmission(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	big := 32
	req, _ := e.m.Normalize(&big, nil, nil)
	if _, err := e.m.Create(ctx, a, req); err != nil {
		t.Fatal(err)
	}
	// 32.5 used; another 32 needs 65 > 64.
	if _, err := e.m.Create(ctx, e.caller("s2"), req); code(err) != CodeMemoryPoolFull {
		t.Fatalf("pool: %v", err)
	}
	one := 1
	small, _ := e.m.Normalize(&one, nil, nil)
	for i := 0; i < 7; i++ {
		if _, err := e.m.Create(ctx, a, small); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.m.Create(ctx, a, small); code(err) != CodeSessionLimit {
		t.Fatalf("session limit: %v", err)
	}
	bad := 0
	if _, err := e.m.Normalize(&bad, nil, nil); code(err) != CodeInvalidArgument {
		t.Fatal("memory 0 accepted")
	}
	short := 14
	if _, err := e.m.Normalize(nil, nil, &short); code(err) != CodeInvalidArgument {
		t.Fatal("14 minutes accepted")
	}
	ev, _ := e.st.Events(ctx, "")
	refused := 0
	for _, x := range ev {
		if x.Kind == "refused" {
			refused++
		}
	}
	if refused != 2 {
		t.Fatalf("refused events %d", refused)
	}
}

func TestLeaseClampedToGrant(t *testing.T) {
	e := newEnv(t)
	a := e.caller("s1")
	a.GrantExpiresAt = e.clk.now().Add(time.Hour)
	iss := e.create(t, a)
	if !iss.Clamped || !iss.LeaseEndsAt.Equal(a.GrantExpiresAt) {
		t.Fatalf("not clamped: %+v", iss)
	}
}

func TestBootFailureDestroys(t *testing.T) {
	e := newEnv(t)
	e.rt.failBoot = true
	req, _ := e.m.Normalize(nil, nil, nil)
	_, err := e.m.Create(context.Background(), e.caller("s1"), req)
	if code(err) != CodeProvisionFailed {
		t.Fatalf("got %v", err)
	}
	if e.rt.vmCount() != 0 || e.rt.loopCount() != 0 {
		t.Fatal("leftovers after failed boot")
	}
	rows, _ := e.st.ContainersIn(context.Background(), store.StateDestroyed)
	if len(rows) != 1 {
		t.Fatal("row not destroyed")
	}
}

func TestRevocationDuringProvisioning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	e.rt.onStart = func(runtime.VMSpec) {
		if err := e.m.RevokeGrant(ctx, a.GrantID); err != nil {
			t.Error(err)
		}
	}
	req, _ := e.m.Normalize(nil, nil, nil)
	_, err := e.m.Create(ctx, a, req)
	if code(err) != CodeGrantRevoked {
		t.Fatalf("got %v", err)
	}
	rows, _ := e.st.ContainersIn(ctx, store.StateDestroyed)
	if len(rows) != 1 || rows[0].AgentKeyFP != "" {
		t.Fatalf("rows %+v", rows)
	}
	if trs, _ := e.st.AllTransfers(ctx); len(trs) != 0 {
		t.Fatal("key issued despite revocation")
	}
}

func TestRevocationStopsRunning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	iss := e.create(t, a)
	c, _ := e.st.Container(ctx, iss.ID)
	fp := c.AgentKeyFP
	if err := e.m.RevokeGrant(ctx, a.GrantID); err != nil {
		t.Fatal(err)
	}
	// Synchronously: key refused (no running row with it) and sessions closed.
	if _, err := e.st.ByAgentKey(ctx, fp); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("key still valid right after revocation")
	}
	if len(e.cl.closed) == 0 {
		t.Fatal("sessions not closed")
	}
	e.m.Wait()
	c, _ = e.st.Container(ctx, iss.ID)
	if c.State != store.StateStopped || c.StopReason != store.ReasonGrantRevoked {
		t.Fatalf("after revoke: %s %s", c.State, c.StopReason)
	}
}

func TestTakeoverAndResume(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, b := e.caller("s1"), e.caller("s2")
	iss := e.create(t, a)
	if _, err := e.m.Takeover(ctx, b, iss.ID); code(err) != CodeNotStopped {
		t.Fatalf("takeover running: %v", err)
	}
	if _, err := e.m.Release(ctx, a, iss.ID); err != nil {
		t.Fatal(err)
	}
	c, err := e.m.Takeover(ctx, b, iss.ID)
	if err != nil || c.SessionID != "s2" || c.State != store.StateStopped {
		t.Fatalf("takeover: %v %+v", err, c)
	}
	if bk, _ := e.st.Backup(ctx, c.BackupID); bk == nil || bk.SessionID != "s2" {
		t.Fatal("backup not moved")
	}
	if list, _ := e.st.SessionContainers(ctx, "s1"); len(list) != 0 {
		t.Fatal("old session still lists container")
	}
	if _, err := e.m.Resume(ctx, a, iss.ID, time.Hour); code(err) != CodeNotFound {
		t.Fatalf("old session resume: %v", err)
	}
	res, err := e.m.Resume(ctx, b, iss.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, _ = e.st.Container(ctx, iss.ID)
	if res.ID != iss.ID || c.VMSeq != 2 || c.State != store.StateRunning || c.VMID() != iss.ID+"-2" {
		t.Fatalf("after resume: %+v", c)
	}
	// Same loop device reused.
	if e.rt.started[1].LoopDevice != e.rt.started[0].LoopDevice {
		t.Fatal("resume attached a new loop device")
	}
	// Grace over -> grace_over.
	if _, err := e.m.Release(ctx, b, iss.ID); err != nil {
		t.Fatal(err)
	}
	e.clk.add(2 * time.Hour)
	if _, err := e.m.Resume(ctx, b, iss.ID, time.Hour); code(err) != CodeGraceOver {
		t.Fatalf("late resume: %v", err)
	}
	if _, err := e.m.Takeover(ctx, a, iss.ID); code(err) != CodeGraceOver {
		t.Fatalf("late takeover: %v", err)
	}
}

func TestBackupRestore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	iss := e.create(t, a)
	disk := filepath.Join(e.dir, "containers", iss.ID, "disk.img")
	work := filepath.Join(diskFS(disk), "work", "sub")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := e.m.Release(ctx, a, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	bk, _ := e.st.Backup(ctx, c.BackupID)
	if bk.State != store.BackupAvailable || bk.SizeBytes == 0 {
		t.Fatalf("backup %+v", bk)
	}
	e.clk.add(61 * time.Minute)
	if err := e.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	req, _ := e.m.Normalize(nil, nil, nil)
	if _, err := e.m.Restore(ctx, e.caller("s2"), bk.ID, req); code(err) != CodeNotFound {
		t.Fatalf("other session restore: %v", err)
	}
	r, err := e.m.Restore(ctx, a, bk.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if r.ID == iss.ID {
		t.Fatal("restore reused the container id")
	}
	newDisk := filepath.Join(e.dir, "containers", r.ID, "disk.img")
	got, err := os.ReadFile(filepath.Join(diskFS(newDisk), "work", "sub", "f.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("restored file: %q %v", got, err)
	}
	// Expiry.
	e.clk.add(48 * time.Hour)
	if err := e.m.ExpireBackups(ctx); err != nil {
		t.Fatal(err)
	}
	bk, _ = e.st.Backup(ctx, bk.ID)
	if bk.State != store.BackupExpired {
		t.Fatalf("not expired: %s", bk.State)
	}
	if _, err := e.m.Restore(ctx, a, bk.ID, req); code(err) != CodeBackupUnavailable {
		t.Fatalf("restore expired: %v", err)
	}
}

func TestBackupOverLimitSkipped(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "work")
	os.MkdirAll(src, 0o755)
	// Incompressible data larger than the limit.
	buf := make([]byte, 4<<20)
	if _, err := crand.Read(buf); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "big"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.partial")
	_, err := writeArchive(src, dst, 1<<20)
	if !errors.Is(err, errOverLimit) {
		t.Fatalf("got %v", err)
	}
}

func TestLeaseAndGrantExpiry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	short := 15
	req, _ := e.m.Normalize(nil, nil, &short)
	iss, err := e.m.Create(ctx, a, req)
	if err != nil {
		t.Fatal(err)
	}
	e.clk.add(16 * time.Minute)
	e.m.Reconcile(ctx)
	e.m.Wait()
	c, _ := e.st.Container(ctx, iss.ID)
	if c.State != store.StateStopped || c.StopReason != store.ReasonLeaseExpired {
		t.Fatalf("%s %s", c.State, c.StopReason)
	}
}

func TestVMDeathAndOrphans(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	iss := e.create(t, e.caller("s1"))
	e.rt.StopVM(ctx, iss.ID+"-1", 0)
	// An orphan VM, namespace, loop and directory.
	e.rt.vms["ctr_orphan-1"] = true
	e.rt.netns["ctr_orphan-1"] = true
	od := filepath.Join(e.dir, "containers", "ctr_orphan")
	os.MkdirAll(od, 0o700)
	e.rt.loops["/dev/loop99"] = filepath.Join(od, "disk.img")
	e.m.Reconcile(ctx)
	e.m.Wait()
	c, _ := e.st.Container(ctx, iss.ID)
	if c.StopReason != store.ReasonVMDied {
		t.Fatalf("reason %s", c.StopReason)
	}
	if e.rt.vms["ctr_orphan-1"] || e.rt.netns["ctr_orphan-1"] || e.rt.loopCount() != 1 {
		t.Fatalf("orphans left: vms=%v ns=%v loops=%v", e.rt.vms, e.rt.netns, e.rt.loops)
	}
	if _, err := os.Stat(od); !os.IsNotExist(err) {
		t.Fatal("orphan dir left")
	}
	if !e.al.has("orphan") {
		t.Fatal("no orphan alert")
	}
}

func TestDiskPressure(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.create(t, e.caller("s1"))
	e.clk.add(time.Second)
	second := e.create(t, e.caller("s1"))
	e.rt.free = 50 << 30
	e.m.Reconcile(ctx)
	e.m.Wait()
	a, _ := e.st.Container(ctx, first.ID)
	b, _ := e.st.Container(ctx, second.ID)
	if a.State != store.StateRunning || b.StopReason != store.ReasonDiskPressure {
		t.Fatalf("first %s, second %s/%s", a.State, b.State, b.StopReason)
	}
	if !e.al.has("disk pressure") {
		t.Fatal("no alert")
	}
}

func TestExtend(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	iss := e.create(t, a)
	lease, clamped, err := e.m.Extend(ctx, a, iss.ID, 2*time.Hour)
	if err != nil || clamped || !lease.Equal(e.clk.now().Add(2*time.Hour)) {
		t.Fatalf("%v %v %v", lease, clamped, err)
	}
	if _, _, err := e.m.Extend(ctx, e.caller("s2"), iss.ID, time.Hour); code(err) != CodeNotFound {
		t.Fatal("other session extended")
	}
	_, clamped, _ = e.m.Extend(ctx, a, iss.ID, 48*time.Hour)
	if !clamped {
		t.Fatal("not clamped")
	}
}

// TestOrphanSweepKeepsToItsPrefix: ontzi-gate runs on the live host with the
// "gate_" prefix. The live service must not sweep the gate's VMs (it did,
// mid-check, on every reconciler tick), and the gate sweeps only its own.
func TestOrphanSweepKeepsToItsPrefix(t *testing.T) {
	ctx := context.Background()
	live := newEnv(t)
	live.rt.vms["gate_01abc-1"] = true
	live.rt.netns["gate_01abc-1"] = true
	live.rt.vms["ctr_01orphan-1"] = true
	live.m.Reconcile(ctx)
	live.m.Wait()
	if !live.rt.vms["gate_01abc-1"] || !live.rt.netns["gate_01abc-1"] {
		t.Fatal("the live sweep removed the gate's VM")
	}
	if live.rt.vms["ctr_01orphan-1"] {
		t.Fatal("the live sweep kept its own orphan")
	}

	gate := newEnv(t)
	gate.m.SetIDPrefix("gate_")
	iss := gate.create(t, gate.caller("s1"))
	if !strings.HasPrefix(iss.ID, "gate_") {
		t.Fatalf("gate container id %s", iss.ID)
	}
	gate.rt.vms["ctr_01live-1"] = true
	gate.rt.vms["gate_01orphan-1"] = true
	gate.m.Reconcile(ctx)
	gate.m.Wait()
	if !gate.rt.vms["ctr_01live-1"] {
		t.Fatal("the gate's sweep removed a live service VM")
	}
	if gate.rt.vms["gate_01orphan-1"] {
		t.Fatal("the gate's sweep kept its own orphan")
	}
}
