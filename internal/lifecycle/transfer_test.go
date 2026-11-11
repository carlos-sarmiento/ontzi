package lifecycle

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concurrent downloads of one handle hand the key out exactly once.
func TestKeyDownloadClaimedOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	iss := e.create(t, e.caller("s1"))
	var got atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if c, err := e.m.TakeTransfer(ctx, "s1", "agent-a", iss.Handle); err == nil {
				got.Add(1)
				if err := c.Confirm(ctx); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	if n := got.Load(); n != 1 {
		t.Fatalf("key handed out %d times", n)
	}
}

// A claim that was not delivered is released and can be retried.
func TestKeyDownloadReleasedForRetry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	iss := e.create(t, e.caller("s1"))
	c, err := e.m.TakeTransfer(ctx, "s1", "agent-a", iss.Handle)
	if err != nil {
		t.Fatal(err)
	}
	c.Release()
	c.Release() // idempotent: a second Release must not unlock anything
	c2, err := e.m.TakeTransfer(ctx, "s1", "agent-a", iss.Handle)
	if err != nil {
		t.Fatalf("retry after an undelivered download: %v", err)
	}
	if err := c2.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	c2.Release() // after Confirm: a no-op, not a crash
	if _, err := e.m.TakeTransfer(ctx, "s1", "agent-a", iss.Handle); code(err) != CodeNotFound {
		t.Fatalf("download after confirm: %v", err)
	}
}

// Confirm with a cancelled request context (the client disconnected after
// the key was written) still consumes the key: a waiting download must not
// get it again.
func TestKeyDownloadConfirmIgnoresCancel(t *testing.T) {
	e := newEnv(t)
	iss := e.create(t, e.caller("s1"))
	reqCtx, cancel := context.WithCancel(context.Background())
	c, err := e.m.TakeTransfer(reqCtx, "s1", "agent-a", iss.Handle)
	if err != nil {
		t.Fatal(err)
	}
	waiter := make(chan error, 1)
	go func() {
		w, err := e.m.TakeTransfer(context.Background(), "s1", "agent-a", iss.Handle)
		if err == nil {
			w.Release()
		}
		waiter <- err
	}()
	cancel()
	if err := c.Confirm(reqCtx); err != nil {
		t.Fatalf("confirm after cancel: %v", err)
	}
	select {
	case err := <-waiter:
		if code(err) != CodeNotFound {
			t.Fatalf("waiting download after a cancelled confirm: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting download never finished")
	}
}

// A download that waits for a claim gives up when its own request ends.
func TestKeyDownloadWaitHonoursCancel(t *testing.T) {
	e := newEnv(t)
	iss := e.create(t, e.caller("s1"))
	c, err := e.m.TakeTransfer(context.Background(), "s1", "agent-a", iss.Handle)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := e.m.TakeTransfer(ctx, "s1", "agent-a", iss.Handle); code(err) != CodeNotFound {
		t.Fatalf("waiting download with an ended request: %v", err)
	}
}
