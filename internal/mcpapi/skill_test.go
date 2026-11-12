package mcpapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/carlos-sarmiento/ontzi/internal/auth"
)

func skillServer() (*Server, *auth.Identity) {
	id := &auth.Identity{SessionID: "s1", Agent: "agent-a", Capability: auth.CapUse, GrantExpiresAt: time.Now().Add(time.Hour)}
	return &Server{Version: "test", Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityFrom: func(context.Context) (auth.Identity, bool) { return *id, true }}, id
}

func TestSkillServed(t *testing.T) {
	s, id := skillServer()
	h := s.Handler()

	init := rpc(t, h, id, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}})
	caps := init["result"].(map[string]any)["capabilities"].(map[string]any)
	if _, ok := caps["extensions"].(map[string]any)["io.modelcontextprotocol/skills"]; !ok {
		t.Fatalf("skills extension not advertised: %v", caps)
	}
	if caps["tools"] == nil || caps["resources"] == nil {
		t.Fatalf("tools/resources not advertised: %v", caps)
	}

	list := rpc(t, h, id, "skills/list", map[string]any{})
	skills := list["result"].(map[string]any)["skills"].([]any)
	if len(skills) != 1 {
		t.Fatalf("skills %v", list)
	}
	sk := skills[0].(map[string]any)
	res := sk["resources"].([]any)[0].(map[string]any)

	read := rpc(t, h, id, "resources/read", map[string]any{"uri": SkillURI})
	contents := read["result"].(map[string]any)["contents"].([]any)
	text := contents[0].(map[string]any)["text"].(string)
	if fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text))) != res["digest"] || int(res["size"].(float64)) != len(text) {
		t.Fatal("digest or size does not match the served file")
	}

	// Frontmatter in the file agrees with the advertised metadata.
	parts := strings.SplitN(text, "---\n", 3)
	var fm struct{ Name, Description string }
	if len(parts) != 3 || yaml.Unmarshal([]byte(parts[1]), &fm) != nil {
		t.Fatal("no frontmatter")
	}
	adv := sk["frontmatter"].(map[string]any)
	if fm.Name != "ontzi" || adv["name"] != fm.Name || adv["description"] != fm.Description {
		t.Fatalf("frontmatter %+v vs advertised %v", fm, adv)
	}

	// Every tool the server exposes is named in the skill.
	tools := rpc(t, h, id, "tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
	for _, x := range tools {
		if name := x.(map[string]any)["name"].(string); !strings.Contains(text, "`"+name+"`") {
			t.Errorf("skill does not mention tool %s", name)
		}
	}

	// Unknown resources are refused.
	bad := rpc(t, h, id, "resources/read", map[string]any{"uri": "skill://ontzi/../../etc/passwd"})
	if bad["error"] == nil {
		t.Fatalf("unknown resource served: %v", bad)
	}
}

func TestSkillsListPassThroughKeepsBody(t *testing.T) {
	s, id := skillServer()
	h := s.Handler()
	// A large tools/list body still reaches the SDK intact.
	pad := strings.Repeat("x", maxSkillsListBody)
	out := rpc(t, h, id, "tools/list", map[string]any{"_meta": map[string]any{"pad": pad}})
	tools, _ := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 10 {
		t.Fatalf("large request lost: %v", out)
	}
	// An ordinary small call reaches the tool with its arguments.
	out = rpc(t, h, id, "tools/call", map[string]any{"name": "takeover", "arguments": map[string]any{"id": "ctr_x"}})
	res, _ := out["result"].(map[string]any)
	if res == nil || !strings.Contains(fmt.Sprint(res["content"]), "takeover_grant_required") {
		t.Fatalf("small call lost its body: %v", out)
	}
}
