// Package auth is ontzi's Nebartva policy: the ontzi.use and ontzi.takeover
// capabilities (session scope, finite, at most 7 days), the per-tool route
// resolver for /mcp, the validation table and the revocation hook.
package auth

import (
	"context"
	"net/http"
	"time"

	nr "github.com/carlos-sarmiento/nebartva/go/nebartvaresource"
)

const (
	ServiceID         = "ontzi"
	CapUse            = "ontzi.use"
	CapTakeover       = "ontzi.takeover"
	MaxTTL      int64 = 7 * 24 * 60 * 60
)

// Payload is the payload of both capabilities: empty.
func Payload() map[string]string { return map[string]string{} }

// Policy is every ontzi decision's policy: session-scoped grants only, never
// standing ones.
var Policy = nr.DecisionPolicy{RequireSessionScope: true, RefuseStanding: true}

// Capability returns the capability struct for a type.
func Capability(t string) nr.Capability { return nr.Capability{Type: t, Payload: Payload()} }

// Route returns the route for an MCP call: tools/call of takeover needs
// ontzi.takeover, every other tools/call ontzi.use, everything else
// (initialize, tools/list, ...) is discovery (identity only).
func Route(_ *http.Request, call *nr.RPCCall) (nr.Route, error) {
	if call == nil || call.Method != "tools/call" {
		return nr.Route{Mode: nr.DiscoveryAuthenticate, SessionID: true}, nil
	}
	t := CapUse
	if name, _, ok := call.ToolCall(); ok && name == "takeover" {
		t = CapTakeover
	}
	c := Capability(t)
	return nr.Route{Capability: &c, Policy: Policy, SessionID: true}, nil
}

// TransferRoute is the /transfers/ route: ontzi.use, session scope.
func TransferRoute(_ *http.Request, _ *nr.RPCCall) (nr.Route, error) {
	c := Capability(CapUse)
	return nr.Route{Capability: &c, Policy: Policy, SessionID: true}, nil
}

// ValidationPolicy validates grant requests for both capabilities.
func ValidationPolicy() (nr.ValidationPolicy, error) {
	presets := []nr.ApprovalOption{
		{Label: "4 hours", GrantOption: nr.FiniteOption(nr.ScopeSession, 4*3600)},
		{Label: "24 hours", GrantOption: nr.FiniteOption(nr.ScopeSession, 24*3600)},
		{Label: "7 days", GrantOption: nr.FiniteOption(nr.ScopeSession, MaxTTL)},
	}
	return nr.GrantTablePolicy(map[string]nr.GrantPolicy{
		CapUse: {
			Payload: Payload(), Title: "Use Ontzi build VMs",
			Summary: "Lease disposable Kata microVM build containers (with Docker) on the Ontzi host for this session, reachable over SSH. The session's VMs stop when the grant ends.",
			Scopes:  []string{nr.ScopeSession}, Standing: nr.StandingForbidden,
			MaxTTLSeconds: MaxTTL, ApprovalOptions: presets,
		},
		CapTakeover: {
			Payload: Payload(), Title: "Take over stopped Ontzi containers",
			Summary: "Let this session claim any stopped Ontzi container still in its grace period from another session, moving its disk and backup to this session.",
			Scopes:  []string{nr.ScopeSession}, Standing: nr.StandingForbidden,
			MaxTTLSeconds: MaxTTL, ApprovalOptions: presets,
		},
	})
}

// RevocationHook passes revoked grant IDs to revoke.
func RevocationHook(revoke func(ctx context.Context, grantID string) error) nr.RevocationHook {
	return func(ctx context.Context, n nr.RevocationNotice) error { return revoke(ctx, n.GrantID) }
}

// Identity is the verified caller of one request.
type Identity struct {
	SessionID      string
	Agent          string
	GrantID        string
	GrantExpiresAt time.Time
	Capability     string
}

// From reads the identity the middleware verified.
func From(ctx context.Context) (Identity, bool) {
	v, ok := nr.VerifiedFrom(ctx)
	if !ok {
		return Identity{}, false
	}
	id := Identity{SessionID: v.Principal.SessionID, Agent: v.Principal.AgentID}
	if a := v.Authorization; a != nil {
		id.GrantID, id.Capability = a.GrantID, a.Capability.Type
		if a.ExpiresAt != nil {
			id.GrantExpiresAt = *a.ExpiresAt
		}
	}
	return id, id.SessionID != ""
}
