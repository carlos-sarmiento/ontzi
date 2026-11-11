package mcpapi

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/carlos-sarmiento/ontzi/internal/keys"
	"github.com/carlos-sarmiento/ontzi/internal/lifecycle"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
)

// The create output's known_hosts line pins the proxy's key for exactly
// [host]:port, so a strict client accepts that key there and nothing else.
func TestIssuedKnownHostsPinsProxyKey(t *testing.T) {
	proxy, err := keys.Generate("ontzi-proxy")
	if err != nil {
		t.Fatal(err)
	}
	other, err := keys.Generate("other")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{SSHHost: "ontzi.example.com", SSHPort: 422, PublicURL: "https://ontzi.example.com", HostKey: proxy.Signer.PublicKey()}
	out := s.issued(&lifecycle.Issued{ID: "ctr_x", Handle: "h", LeaseEndsAt: time.Now()})
	if out.SSH.User != runtime.GuestUser || out.SSH.User == "root" {
		t.Fatalf("ssh.user %q, want %q", out.SSH.User, runtime.GuestUser)
	}
	if !strings.HasPrefix(out.SSH.KnownHosts, "[ontzi.example.com]:422 ssh-ed25519 ") {
		t.Fatalf("known_hosts %q", out.SSH.KnownHosts)
	}
	f := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(f, []byte(out.SSH.KnownHosts+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cb, err := knownhosts.New(f)
	if err != nil {
		t.Fatal(err)
	}
	addr := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 422}
	if err := cb("ontzi.example.com:422", addr, proxy.Signer.PublicKey()); err != nil {
		t.Fatalf("proxy key refused: %v", err)
	}
	if err := cb("ontzi.example.com:422", addr, other.Signer.PublicKey()); err == nil {
		t.Fatal("another key accepted")
	}
	if err := cb("ontzi.example.com:22", addr, proxy.Signer.PublicKey()); err == nil {
		t.Fatal("pin leaked to port 22")
	}
}
