package telemetry

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestExportsMetricsAndLogs runs against a fake OTLP/HTTP receiver.
func TestExportsMetricsAndLogs(t *testing.T) {
	var mu sync.Mutex
	paths := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		paths[r.URL.Path]++
		mu.Unlock()
	}))
	defer srv.Close()
	ctx := context.Background()
	tel, err := New(ctx, srv.URL+"/", "test", "host", time.Hour, func(context.Context) (Snapshot, error) {
		return Snapshot{ByState: map[string]int{"running": 2}, AllocatedMiB: 1024, PoolMiB: 65536}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slog.New(tel.Handler).Warn("alert", "title", "ontzi disk pressure")
	tel.Alert(ctx, "ontzi disk pressure")
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if paths["/v1/metrics"] == 0 || paths["/v1/logs"] == 0 {
		t.Fatalf("exports %v", paths)
	}
}

func TestRejectsBadEndpoint(t *testing.T) {
	for _, e := range []string{"", "127.0.0.1:4318", "ftp://x:1", "http://x:1/v1/metrics"} {
		if _, err := New(context.Background(), e, "v", "h", time.Minute, nil); err == nil {
			t.Fatalf("%q accepted", e)
		}
	}
}

func TestTeeWritesBoth(t *testing.T) {
	var a, b countHandler
	slog.New(Tee{&a, &b}).With("k", "v").Info("x")
	if a.n != 1 || b.n != 1 {
		t.Fatalf("%d %d", a.n, b.n)
	}
}

type countHandler struct{ n int }

func (h *countHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (h *countHandler) Handle(context.Context, slog.Record) error { h.n++; return nil }
func (h *countHandler) WithAttrs([]slog.Attr) slog.Handler        { return h }
func (h *countHandler) WithGroup(string) slog.Handler             { return h }
