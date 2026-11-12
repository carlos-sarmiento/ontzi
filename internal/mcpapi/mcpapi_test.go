package mcpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/auth"
	"github.com/carlos-sarmiento/ontzi/internal/lifecycle"
)

func rpc(t *testing.T, h http.Handler, ctxID *auth.Identity, method string, params any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: status %d body %q", method, rec.Code, rec.Body.String())
	}
	return out
}

func TestToolsListAndErrorShape(t *testing.T) {
	id := &auth.Identity{SessionID: "s1", Agent: "agent-a", GrantID: "g1", GrantExpiresAt: time.Now().Add(time.Hour), Capability: auth.CapUse}
	s := &Server{Version: "test", Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityFrom: func(context.Context) (auth.Identity, bool) { return *id, true }}
	h := s.Handler()
	out := rpc(t, h, id, "tools/list", map[string]any{})
	res, _ := out["result"].(map[string]any)
	tools, _ := res["tools"].([]any)
	names := []string{}
	for _, x := range tools {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	want := "create,disk_create,disk_delete,disk_list,extend,list,release,restore,resume,takeover"
	if got := strings.Join(names, ","); got != want {
		t.Fatalf("tools = %v, want %s", names, want)
	}
	// takeover with an ontzi.use grant -> takeover_grant_required.
	out = rpc(t, h, id, "tools/call", map[string]any{"name": "takeover", "arguments": map[string]any{"id": "ctr_x"}})
	res, _ = out["result"].(map[string]any)
	if res["isError"] != true {
		t.Fatalf("takeover result %v", out)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	var e map[string]string
	json.Unmarshal([]byte(text), &e)
	if e["error"] != lifecycle.CodeTakeoverGrantRequired || e["message"] == "" {
		t.Fatalf("error shape %q", text)
	}
}
