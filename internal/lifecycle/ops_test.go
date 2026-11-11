package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

func (a *alerts) count(sub string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, s := range a.list {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

// A failing destroy alerts once, keeps retrying, and finishes when the
// fault clears.
func TestDestroyFailureAlertsOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	iss := e.create(t, e.caller("s1"))
	if _, err := e.m.Release(ctx, e.caller("s1"), iss.ID); err != nil {
		t.Fatal(err)
	}
	e.rt.mu.Lock()
	e.rt.failDetach = errors.New("device busy")
	e.rt.mu.Unlock()
	e.clk.add(2 * time.Hour) // past grace
	for i := 0; i < 3; i++ {
		if err := e.m.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.al.count("ontzi destroy failed"); n != 1 {
		t.Fatalf("destroy failure alerts: %d, want 1 (%v)", n, e.al.list)
	}
	if c, _ := e.st.Container(ctx, iss.ID); c.State == store.StateDestroyed {
		t.Fatal("destroyed despite a failed detach")
	}
	e.rt.mu.Lock()
	e.rt.failDetach = nil
	e.rt.mu.Unlock()
	if err := e.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.st.Container(ctx, iss.ID); c.State != store.StateDestroyed {
		t.Fatalf("state %s after the fault cleared", c.State)
	}
}

// The audit query and the operator summary see lifecycle events and state.
func TestAuditQueryAndSummary(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.create(t, e.caller("s1"))
	e.create(t, e.caller("s2"))
	if _, err := e.m.Release(ctx, e.caller("s1"), a.ID); err != nil {
		t.Fatal(err)
	}
	evs, err := e.st.QueryEvents(ctx, store.EventFilter{ContainerID: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{}
	for _, ev := range evs {
		if ev.ContainerID != a.ID {
			t.Fatalf("filter leaked %s", ev.ContainerID)
		}
		kinds = append(kinds, ev.Kind)
	}
	got := strings.Join(kinds, ",")
	if !strings.HasPrefix(got, "create") || !strings.Contains(got, "stop") {
		t.Fatalf("events %s", got)
	}
	last, err := e.st.QueryEvents(ctx, store.EventFilter{SessionID: "s2", Limit: 1})
	if err != nil || len(last) != 1 || last[0].SessionID != "s2" {
		t.Fatalf("session filter/limit: %v %v", last, err)
	}
	sum, err := e.st.Summarize(ctx, 512)
	if err != nil {
		t.Fatal(err)
	}
	if sum.ByState[store.StateRunning] != 1 || sum.ByState[store.StateStopped] != 1 || sum.Sessions != 1 {
		t.Fatalf("summary %+v", sum)
	}
	if sum.AllocatedMiB != 8*1024+512 {
		t.Fatalf("allocated %d", sum.AllocatedMiB)
	}
}
