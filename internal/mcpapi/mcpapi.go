// Package mcpapi serves ontzi's MCP tools (go-sdk, streamable HTTP,
// stateless) behind the Nebartva middleware, plus the key download route.
package mcpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/carlos-sarmiento/ontzi/internal/auth"
	"github.com/carlos-sarmiento/ontzi/internal/lifecycle"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// Server holds what the tools need.
type Server struct {
	M       *lifecycle.Manager
	SSHHost string // public SSH host name
	SSHPort int
	// HostKey is the SSH proxy's public host key.
	HostKey   ssh.PublicKey
	PublicURL string // https://ontzi.example.com
	Version   string
	Log       *slog.Logger
	// IdentityFrom reads the verified caller (auth.From; tests replace it).
	IdentityFrom func(context.Context) (auth.Identity, bool)
}

const bigJobs = "Use only for big jobs (full test suites, heavy builds); build on your own machine by default. Request about 4 hours and extend while working."

// Handler is the /mcp handler (wrap it with the Nebartva middleware).
func (s *Server) Handler() http.Handler {
	return withSkillsList(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return s.server() },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
}

type sshInfo struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user"`
	// KnownHosts is the proxy's host key as a known_hosts line, so a
	// client with StrictHostKeyChecking=yes can pin it.
	KnownHosts string `json:"known_hosts"`
}

// IssuedOut is create, resume and restore's output.
type IssuedOut struct {
	ID          string       `json:"id"`
	SSH         sshInfo      `json:"ssh"`
	KeyDownload string       `json:"key_download"`
	LeaseEndsAt string       `json:"lease_ends_at"`
	Clamped     bool         `json:"clamped"`
	Disks       []issuedDisk `json:"disks,omitempty"`
}

// issuedDisk is one warm disk attached to a container, with the path the guest
// mounts it at.
type issuedDisk struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Mode      string `json:"mode"`
	MountPath string `json:"mount_path"`
	Version   int    `json:"version"`
	Slot      int    `json:"slot"`
}

// diskIn is one entry of create and restore's disks argument.
type diskIn struct {
	ID   string `json:"id" jsonschema:"warm disk id (dsk_...)"`
	Mode string `json:"mode" jsonschema:"fill, to fill it from this container, or copy, to attach a private clone of its sealed version"`
}

func diskSpecs(in []diskIn) []lifecycle.DiskSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]lifecycle.DiskSpec, 0, len(in))
	for _, d := range in {
		out = append(out, lifecycle.DiskSpec{ID: d.ID, Mode: d.Mode})
	}
	return out
}

type createIn struct {
	MemoryGiB       *int     `json:"memory_gib,omitempty" jsonschema:"VM memory in GiB, 1-32, default 8"`
	CPUs            *int     `json:"cpus,omitempty" jsonschema:"vCPUs, 1-16, default 4"`
	DurationMinutes *int     `json:"duration_minutes,omitempty" jsonschema:"lease length in minutes, at least 15, default 240; clamped to your grant"`
	Disks           []diskIn `json:"disks,omitempty" jsonschema:"warm disks to attach, at most 4 and at most one with mode fill"`
}

type idIn struct {
	ID string `json:"id" jsonschema:"container id (ctr_...)"`
}

type extendIn struct {
	ID              string `json:"id" jsonschema:"container id"`
	DurationMinutes *int   `json:"duration_minutes,omitempty" jsonschema:"new lease from now in minutes, at least 15, default 240"`
}

type restoreIn struct {
	BackupID        string   `json:"backup_id" jsonschema:"backup id (bak_...)"`
	MemoryGiB       *int     `json:"memory_gib,omitempty"`
	CPUs            *int     `json:"cpus,omitempty"`
	DurationMinutes *int     `json:"duration_minutes,omitempty"`
	Disks           []diskIn `json:"disks,omitempty" jsonschema:"warm disks to attach, as for create"`
}

type empty struct{}

func ts(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// errResult renders a tool error as {error, message}.
func errResult(code, msg string) *mcp.CallToolResult {
	b, _ := json.Marshal(map[string]string{"error": code, "message": msg})
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
}

func (s *Server) fail(tool string, err error) *mcp.CallToolResult {
	var le *lifecycle.Error
	if errors.As(err, &le) {
		return errResult(le.Code, le.Message)
	}
	s.Log.Error("tool failed", "tool", tool, "err", err)
	return errResult(lifecycle.CodeInternal, "internal error")
}

func (s *Server) caller(ctx context.Context) (lifecycle.Caller, bool) {
	id, ok := s.IdentityFrom(ctx)
	if !ok || id.GrantID == "" || id.GrantExpiresAt.IsZero() {
		return lifecycle.Caller{}, false
	}
	return lifecycle.Caller{SessionID: id.SessionID, Agent: id.Agent, GrantID: id.GrantID, GrantExpiresAt: id.GrantExpiresAt}, true
}

func (s *Server) issued(iss *lifecycle.Issued) IssuedOut {
	out := IssuedOut{
		ID:          iss.ID,
		SSH:         sshInfo{Host: s.SSHHost, Port: s.SSHPort, User: runtime.GuestUser, KnownHosts: s.knownHosts()},
		KeyDownload: KeyDownloadCommand(s.PublicURL, iss.Handle, iss.ID),
		LeaseEndsAt: iss.LeaseEndsAt.UTC().Format(time.RFC3339),
		Clamped:     iss.Clamped,
	}
	for _, d := range iss.Disks {
		out.Disks = append(out.Disks, issuedDisk{ID: d.ID, Name: d.Name, Mode: d.Mode,
			MountPath: d.MountPath, Version: d.Version, Slot: d.Slot})
	}
	return out
}

// KeyDownloadCommand is the shell command an agent runs to fetch a key once:
// a signed GET of /transfers/<handle> through nebartva-http's plain mode,
// which needs a regular body file (empty for a GET) and writes the response
// to stdout. The key lands at ~/.ssh/<id> with mode 600 (umask 077 before
// the file exists); a failed download leaves no partial key behind.
func KeyDownloadCommand(publicURL, handle, id string) string {
	return fmt.Sprintf("(umask 077 && mkdir -p ~/.ssh && e=$(mktemp) && "+
		"nebartva-http -service ontzi -method GET -url %s/transfers/%s -body-file \"$e\" > ~/.ssh/%s; "+
		"r=$?; rm -f \"$e\"; [ $r -eq 0 ] || rm -f ~/.ssh/%s; exit $r)",
		strings.TrimRight(publicURL, "/"), handle, id, id)
}

// AcceptStreamable lets an MCP client that sends no Accept header (or only
// */*), such as nebartva-http, reach the streamable handler, which requires
// both application/json and text/event-stream. It runs after Nebartva
// verification and changes only this unsigned header.
func AcceptStreamable(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := strings.TrimSpace(r.Header.Get("Accept")); a == "" || a == "*/*" {
			r.Header.Set("Accept", "application/json, text/event-stream")
		}
		next.ServeHTTP(w, r)
	})
}

// knownHosts renders the proxy's host key for [host]:port.
func (s *Server) knownHosts() string {
	if s.HostKey == nil {
		return ""
	}
	return knownhosts.Line([]string{knownhosts.Normalize(net.JoinHostPort(s.SSHHost, strconv.Itoa(s.SSHPort)))}, s.HostKey)
}

var noGrant = errResult(lifecycle.CodeInternal, "no verified session grant on this request")

func (s *Server) server() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "ontzi", Version: s.Version}, &mcp.ServerOptions{Instructions: "Ontzi leases disposable Kata microVM build containers with Docker, reached over SSH. Read the ontzi skill (" + SkillURI + ") before first use. " + bigJobs, Capabilities: serverCapabilities()})
	addSkill(srv)
	mcp.AddTool(srv, &mcp.Tool{Name: "create", Description: "Create a build container (a Kata microVM with Docker, /work on a 200 GiB disk) and get its SSH details and a one-time key download command (valid 10 minutes). Needs a session-scope ontzi.use grant (finite, at most 7 days). " + bigJobs},
		func(ctx context.Context, _ *mcp.CallToolRequest, in createIn) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			req, err := s.M.Normalize(in.MemoryGiB, in.CPUs, in.DurationMinutes)
			if err != nil {
				return s.fail("create", err), nil, nil
			}
			req.Disks = diskSpecs(in.Disks)
			iss, err := s.M.Create(ctx, c, req)
			if err != nil {
				return s.fail("create", err), nil, nil
			}
			return nil, s.issued(iss), nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "extend", Description: "Set a running container's lease to now + duration_minutes (clamped to your grant's expiry)."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in extendIn) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			d, err := s.M.NormalizeDuration(in.DurationMinutes)
			if err != nil {
				return s.fail("extend", err), nil, nil
			}
			lease, clamped, err := s.M.Extend(ctx, c, in.ID, d)
			if err != nil {
				return s.fail("extend", err), nil, nil
			}
			return nil, map[string]any{"lease_ends_at": lease.UTC().Format(time.RFC3339), "clamped": clamped}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "release", Description: "Stop a running container now. Its /work is backed up (up to 4 GiB, kept 48 h) and it can be resumed for 1 hour."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			row, err := s.M.Release(ctx, c, in.ID)
			if err != nil {
				return s.fail("release", err), nil, nil
			}
			return nil, map[string]any{"state": row.State, "grace_ends_at": ts(row.GraceEndsAt)}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "resume", Description: "Boot a stopped container again (within 1 hour of stopping) on its same disk, with a new key."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in extendIn) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			d, err := s.M.NormalizeDuration(in.DurationMinutes)
			if err != nil {
				return s.fail("resume", err), nil, nil
			}
			iss, err := s.M.Resume(ctx, c, in.ID, d)
			if err != nil {
				return s.fail("resume", err), nil, nil
			}
			return nil, s.issued(iss), nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "restore", Description: "Create a new container whose /work is unpacked from one of your backups."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in restoreIn) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			req, err := s.M.Normalize(in.MemoryGiB, in.CPUs, in.DurationMinutes)
			if err != nil {
				return s.fail("restore", err), nil, nil
			}
			req.Disks = diskSpecs(in.Disks)
			iss, err := s.M.Restore(ctx, c, in.BackupID, req)
			if err != nil {
				return s.fail("restore", err), nil, nil
			}
			return nil, s.issued(iss), nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "takeover", Description: "Claim another session's stopped container (within its grace hour) for this session; then call resume. Needs a session-scope ontzi.takeover grant (never standing)."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
			id, ok := s.IdentityFrom(ctx)
			if !ok || id.Capability != auth.CapTakeover || id.GrantExpiresAt.IsZero() {
				return errResult(lifecycle.CodeTakeoverGrantRequired, "takeover needs a session-scope ontzi.takeover grant"), nil, nil
			}
			c := lifecycle.Caller{SessionID: id.SessionID, Agent: id.Agent, GrantID: id.GrantID, GrantExpiresAt: id.GrantExpiresAt}
			row, err := s.M.Takeover(ctx, c, in.ID)
			if err != nil {
				return s.fail("takeover", err), nil, nil
			}
			return nil, map[string]any{"id": row.ID, "state": row.State, "grace_ends_at": ts(row.GraceEndsAt), "backup_id": row.BackupID}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "list", Description: "List this session's containers and backups."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			out, err := s.list(ctx, c.SessionID)
			if err != nil {
				return s.fail("list", err), nil, nil
			}
			return nil, out, nil
		})

	// Warm disks (docs/warm-disks.md). They belong to the verified agent
	// identity rather than to a session, so every session of that agent fills
	// them and attaches copies of them.
	mcp.AddTool(srv, &mcp.Tool{Name: "disk_create", Description: "Create a warm disk: an ext4 image you own, that one container fills once and any later container can then attach read-write as its own clone. Errors: invalid_argument, disk_exists, disk_limit, warm_pool_full."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in diskCreateIn) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			d, err := s.M.CreateDisk(ctx, c, in.Name, in.SizeGiB, in.MountPath)
			if err != nil {
				return s.fail("disk_create", err), nil, nil
			}
			return nil, diskOut(d), nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "disk_list", Description: "List your warm disks with their state (empty, filling or ready) and sealed version."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			ds, err := s.M.ListDisks(ctx, c)
			if err != nil {
				return s.fail("disk_list", err), nil, nil
			}
			out := make([]diskJSON, 0, len(ds))
			for _, d := range ds {
				out = append(out, diskOut(d))
			}
			return nil, map[string]any{"disks": out}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "disk_delete", Description: "Delete a warm disk and its images; copies already taken are unaffected. A disk whose fill is in flight is busy. Errors: not_found, disk_busy."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
			c, ok := s.caller(ctx)
			if !ok {
				return noGrant, nil, nil
			}
			if err := s.M.DeleteDisk(ctx, c, in.ID); err != nil {
				return s.fail("disk_delete", err), nil, nil
			}
			return nil, map[string]any{"id": in.ID, "state": "deleted"}, nil
		})
	return srv
}

// diskCreateIn is disk_create's input.
type diskCreateIn struct {
	Name      string `json:"name" jsonschema:"disk name, unique per agent"`
	SizeGiB   int    `json:"size_gib" jsonschema:"capacity in GiB, 1 to limits.disk_max_bytes (200 by default)"`
	MountPath string `json:"mount_path" jsonschema:"absolute path the guest mounts the disk at; never /, /data, /work, nor under /proc, /sys, /dev, /run, /etc, /usr or /boot"`
}

// diskJSON is one warm disk in a tool result.
type diskJSON struct {
	ID                 string  `json:"id"`
	Name               string  `json:"name"`
	SizeGiB            int     `json:"size_gib"`
	MountPath          string  `json:"mount_path"`
	State              string  `json:"state"`
	Version            int     `json:"version"`
	CreatedAt          string  `json:"created_at"`
	SealedAt           *string `json:"sealed_at,omitempty"`
	LastUsedAt         *string `json:"last_used_at,omitempty"`
	FillingContainerID string  `json:"filling_container_id,omitempty"`
}

func diskOut(d *store.Disk) diskJSON {
	out := diskJSON{ID: d.ID, Name: d.Name, SizeGiB: d.SizeGiB, MountPath: d.MountPath,
		State: d.State, Version: d.Version, CreatedAt: *ts(&d.CreatedAt),
		FillingContainerID: d.FillingContainerID}
	out.SealedAt = ts(d.SealedAt)
	out.LastUsedAt = ts(d.LastUsedAt)
	return out
}

func (s *Server) list(ctx context.Context, session string) (map[string]any, error) {
	st := s.M.Store()
	cs, err := st.SessionContainers(ctx, session)
	if err != nil {
		return nil, err
	}
	bs, err := st.SessionBackups(ctx, session)
	if err != nil {
		return nil, err
	}
	containers := make([]map[string]any, 0, len(cs))
	for _, c := range cs {
		containers = append(containers, map[string]any{
			"id": c.ID, "state": c.State, "memory_gib": c.MemoryGiB, "cpus": c.CPUs,
			"created_at": ts(&c.CreatedAt), "lease_ends_at": ts(&c.LeaseEndsAt), "grant_expires_at": ts(&c.GrantExpiresAt),
			"stopped_at": ts(c.StoppedAt), "grace_ends_at": ts(c.GraceEndsAt), "stop_reason": c.StopReason,
			"backup_id": c.BackupID, "peak_mem_bytes": c.PeakMemBytes,
		})
	}
	backups := make([]map[string]any, 0, len(bs))
	for _, b := range bs {
		backups = append(backups, map[string]any{
			"id": b.ID, "container_id": b.ContainerID, "state": b.State, "size_bytes": b.SizeBytes,
			"created_at": ts(&b.CreatedAt), "expires_at": ts(b.ExpiresAt), "skip_reason": b.SkipReason,
		})
	}
	return map[string]any{"containers": containers, "backups": backups}, nil
}

// TransferHandler serves GET /transfers/<handle> (behind the middleware).
func (s *Server) TransferHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id, ok := s.IdentityFrom(r.Context())
		handle := strings.TrimPrefix(r.URL.Path, "/transfers/")
		if !ok || handle == "" || strings.Contains(handle, "/") {
			http.NotFound(w, r)
			return
		}
		claim, err := s.M.TakeTransfer(r.Context(), id.SessionID, id.Agent, handle)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		if _, err := w.Write(claim.Data); err != nil {
			claim.Release() // not delivered: keep it for a retry until expiry
			return
		}
		if err := claim.Confirm(r.Context()); err != nil {
			s.Log.Error("transfer confirm", "err", err)
		}
	})
}

var _ = store.StateRunning
