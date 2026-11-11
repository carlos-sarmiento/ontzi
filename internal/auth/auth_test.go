package auth

import (
	"context"
	"encoding/json"
	"testing"

	nr "github.com/carlos-sarmiento/nebartva/go/nebartvaresource"
)

func route(t *testing.T, body string) nr.Route {
	t.Helper()
	call := nr.ParseRPCCall([]byte(body))
	r, err := Route(nil, call)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRoute(t *testing.T) {
	for _, tc := range []struct {
		body, want string
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create","arguments":{}}}`, CapUse},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"resume","arguments":{"id":"ctr_x"}}}`, CapUse},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"takeover","arguments":{"id":"ctr_x"}}}`, CapTakeover},
		// A malformed call still needs a grant; it never falls through to discovery.
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, CapUse},
	} {
		r := route(t, tc.body)
		if r.Capability == nil || r.Capability.Type != tc.want {
			t.Fatalf("%s: capability %+v, want %s", tc.body, r.Capability, tc.want)
		}
		if !r.Policy.RequireSessionScope || !r.Policy.RefuseStanding || !r.SessionID {
			t.Fatalf("%s: policy %+v session %v", tc.body, r.Policy, r.SessionID)
		}
		if b, _ := json.Marshal(r.Capability.Payload); string(b) != "{}" {
			t.Fatalf("%s: payload %v, want {}", tc.body, r.Capability.Payload)
		}
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":1,"method":"skills/list"}`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
	} {
		r := route(t, body)
		if r.Capability != nil || r.Mode != nr.DiscoveryAuthenticate || !r.SessionID {
			t.Fatalf("%s: discovery route %+v", body, r)
		}
	}
}

func TestTransferRouteNeedsUse(t *testing.T) {
	r, err := TransferRoute(nil, nil)
	if err != nil || r.Capability == nil || r.Capability.Type != CapUse || !r.Policy.RequireSessionScope || !r.Policy.RefuseStanding {
		t.Fatalf("transfer route %+v %v", r, err)
	}
}

func TestValidationPolicyBuilds(t *testing.T) {
	if _, err := ValidationPolicy(); err != nil {
		t.Fatal(err)
	}
}

func TestRevocationHookPassesGrantID(t *testing.T) {
	var got string
	h := RevocationHook(func(_ context.Context, id string) error { got = id; return nil })
	if err := h(context.Background(), nr.RevocationNotice{GrantID: "g-1"}); err != nil || got != "g-1" {
		t.Fatalf("got %q %v", got, err)
	}
}
