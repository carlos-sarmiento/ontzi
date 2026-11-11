package mcpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// SkillURI is the companion skill's resource URI (SEP-2640 skill://).
const SkillURI = "skill://ontzi/SKILL.md"

const skillDescription = "Lease a disposable build VM (Kata microVM with Docker and a 200 GiB /work disk) from Ontzi on the build host and use it over SSH for big jobs such as full test suites and heavy builds. Use when a job is too big for your own machine or needs Docker with real disk; not for ordinary builds."

//go:embed skills/ontzi/SKILL.md
var skill []byte

// maxSkillsListBody bounds the body read to recognise skills/list.
const maxSkillsListBody = 64 << 10

// addSkill registers the skill resource and advertises the extension.
func addSkill(srv *mcp.Server) {
	srv.AddResource(&mcp.Resource{URI: SkillURI, Name: "ontzi", MIMEType: "text/markdown", Description: skillDescription},
		func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			if req.Params.URI != SkillURI {
				return nil, mcp.ResourceNotFoundError(req.Params.URI)
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: SkillURI, MIMEType: "text/markdown", Text: string(skill)}}}, nil
		})
}

func skillsListResult() map[string]any {
	digest := sha256.Sum256(skill)
	return map[string]any{
		"resultType": "complete",
		"skills": []map[string]any{{
			"uri":         SkillURI,
			"frontmatter": map[string]any{"name": "ontzi", "description": skillDescription},
			"resources":   []map[string]any{{"uri": SkillURI, "digest": fmt.Sprintf("sha256:%x", digest), "size": len(skill)}},
		}},
	}
}

// withSkillsList answers the SEP-2640 skills/list method, which the SDK
// does not know, and passes every other request to next unchanged.
func withSkillsList(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxSkillsListBody+1))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		rest := r.Body
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), rest), rest}
		if len(body) > maxSkillsListBody {
			next.ServeHTTP(w, r)
			return
		}
		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
		}
		if json.Unmarshal(body, &msg) != nil || msg.Method != "skills/list" || msg.JSONRPC != "2.0" || len(msg.ID) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": skillsListResult()})
	})
}

// serverCapabilities advertises the skills extension; tools and resources
// are inferred from what is registered.
func serverCapabilities() *mcp.ServerCapabilities {
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension("io.modelcontextprotocol/skills", nil)
	return caps
}
