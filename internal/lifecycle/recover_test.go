package lifecycle

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// crashDuringBoot starts op in a goroutine and blocks it inside StartVM, so
// the row stays provisioning with its VM, loop and dir in place. It returns a
// fresh Manager over the same store and runtime: a restarted ontzi that holds
// no locks.
func crashDuringBoot(t *testing.T, e *env, op func()) *Manager {
	t.Helper()
	reached := make(chan struct{})
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	e.rt.onStart = func(runtime.VMSpec) {
		e.rt.onStart = nil
		close(reached)
		<-block
	}
	go op()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("boot never reached")
	}
	m2 := New(e.m.cfg, e.st, e.rt, e.al, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m2.SetSessionCloser(e.cl)
	return m2
}

func provisioningRow(t *testing.T, e *env, session string) *store.Container {
	t.Helper()
	list, _ := e.st.SessionContainers(context.Background(), session)
	for _, c := range list {
		if c.State == store.StateProvisioning {
			return c
		}
	}
	t.Fatal("no provisioning row")
	return nil
}

func TestReconcileDestroysCreateLeftProvisioning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	req, _ := e.m.Normalize(nil, nil, nil)
	m2 := crashDuringBoot(t, e, func() { e.m.Create(ctx, a, req) })
	c := provisioningRow(t, e, "s1")
	if e.rt.vmCount() != 1 || e.rt.loopCount() != 1 {
		t.Fatalf("before: vms=%d loops=%d", e.rt.vmCount(), e.rt.loopCount())
	}
	if err := m2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := e.st.Container(ctx, c.ID)
	if got.State != store.StateDestroyed {
		t.Fatalf("state %s", got.State)
	}
	if e.rt.vmCount() != 0 || e.rt.loopCount() != 0 {
		t.Fatalf("after: vms=%d loops=%d", e.rt.vmCount(), e.rt.loopCount())
	}
	if _, err := os.Stat(m2.containerDir(c.ID)); !os.IsNotExist(err) {
		t.Fatalf("container dir left: %v", err)
	}
	// The session's slot is free again.
	if err := e.st.Tx(ctx, func(tx *store.Tx) error { return m2.admit(tx, a, 8, true) }); err != nil {
		t.Fatalf("admission after recovery: %v", err)
	}
}

func TestReconcileStopsResumeLeftProvisioning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	iss := e.create(t, a)
	if _, err := e.m.Release(ctx, a, iss.ID); err != nil {
		t.Fatal(err)
	}
	m2 := crashDuringBoot(t, e, func() { e.m.Resume(ctx, a, iss.ID, time.Hour) })
	c := provisioningRow(t, e, "s1")
	if c.VMSeq != 2 {
		t.Fatalf("vm seq %d", c.VMSeq)
	}
	if err := m2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := e.st.Container(ctx, iss.ID)
	if got.State != store.StateStopped || got.StopReason != store.ReasonProvisionInterrupted || got.GraceEndsAt == nil {
		t.Fatalf("after: %+v", got)
	}
	if e.rt.vmCount() != 0 {
		t.Fatalf("vm left running: %d", e.rt.vmCount())
	}
	if _, err := os.Stat(m2.diskPath(iss.ID)); err != nil {
		t.Fatalf("disk lost: %v", err)
	}
	var trs int
	e.st.Tx(ctx, func(tx *store.Tx) error {
		l, err := tx.ContainerTransfers(iss.ID)
		trs = len(l)
		return err
	})
	if trs != 0 {
		t.Fatalf("key transfer left: %d", trs)
	}
}

func TestReconcileLeavesInFlightProvisioningAlone(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.caller("s1")
	req, _ := e.m.Normalize(nil, nil, nil)
	crashDuringBoot(t, e, func() { e.m.Create(ctx, a, req) })
	c := provisioningRow(t, e, "s1")
	// Same manager: the create still holds its lock, so the pass must skip
	// the row rather than wait for it.
	done := make(chan error, 1)
	go func() { done <- e.m.Reconcile(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reconcile blocked on an in-flight create")
	}
	got, _ := e.st.Container(ctx, c.ID)
	if got.State != store.StateProvisioning {
		t.Fatalf("in-flight row touched: %s", got.State)
	}
}
