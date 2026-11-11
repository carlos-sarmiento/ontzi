package sshproxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/carlos-sarmiento/ontzi/internal/keys"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

type lookup struct {
	fp string
	c  *store.Container
}

func (l *lookup) ByAgentKey(_ context.Context, fp string) (*store.Container, error) {
	if l.fp == fp && l.c != nil {
		return l.c, nil
	}
	return nil, store.ErrNotFound
}

type paths struct{ dir string }

func (p paths) HopKeyPath(string) string      { return filepath.Join(p.dir, "hop") }
func (p paths) GuestHostKeyPub(string) string { return filepath.Join(p.dir, "guest.pub") }

// guest runs a minimal sshd that accepts only the hop key and answers
// "exec" requests by echoing the command and exiting 7.
func guest(t *testing.T, hop ssh.PublicKey, host ssh.Signer) net.Listener {
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		// The guest login is the regular user, never root (D-03).
		if c.User() != runtime.GuestUser {
			return nil, fmt.Errorf("upstream user %q, want %q", c.User(), runtime.GuestUser)
		}
		if string(k.Marshal()) == string(hop.Marshal()) {
			return nil, nil
		}
		return nil, io.EOF
	}}
	cfg.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, creqs, _ := nc.Accept()
					go func() {
						for r := range creqs {
							if r.Type == "exec" {
								r.Reply(true, nil)
								cmd := string(r.Payload[4:])
								ch.Write([]byte("ran " + cmd))
								ch.SendRequest("exit-status", false, ssh.Marshal(struct{ S uint32 }{7}))
								ch.Close()
							}
						}
					}()
				}
			}()
		}
	}()
	return l
}

func TestProxyRelaysExecAndRefusesUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	hop, _ := keys.Generate("hop")
	keys.WritePrivate(filepath.Join(dir, "hop"), hop)
	gh, _ := keys.Generate("guest")
	os.WriteFile(filepath.Join(dir, "guest.pub"), gh.AuthorizedKey, 0o600)
	gl := guest(t, hop.Public, gh.Signer)
	defer gl.Close()
	_, port, _ := net.SplitHostPort(gl.Addr().String())

	agent, _ := keys.Generate("agent")
	lk := &lookup{fp: agent.Fingerprint, c: &store.Container{ID: "ctr_x", IP: "127.0.0.1", State: store.StateRunning}}
	proxyKey, _ := keys.Generate("proxy")
	p := New(lk, paths{dir}, proxyKey.Signer, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.GuestPort = port
	pl, _ := net.Listen("tcp", "127.0.0.1:0")
	defer pl.Close()
	go p.Serve(pl)

	cc := &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(agent.Signer)}, HostKeyCallback: ssh.FixedHostKey(proxyKey.Public), Timeout: 5 * time.Second}
	client, err := ssh.Dial("tcp", pl.Addr().String(), cc)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := client.NewSession()
	out, err := sess.Output("make check")
	if string(out) != "ran make check" {
		t.Fatalf("output %q", out)
	}
	var ee *ssh.ExitError
	if err == nil || !asExit(err, &ee) || ee.ExitStatus() != 7 {
		t.Fatalf("exit: %v", err)
	}
	// CloseContainer drops the session.
	p.CloseContainer("ctr_x")
	if _, err := client.NewSession(); err == nil {
		t.Fatal("session survived CloseContainer")
	}
	// Unknown key refused.
	other, _ := keys.Generate("other")
	cc.Auth = []ssh.AuthMethod{ssh.PublicKeys(other.Signer)}
	if _, err := ssh.Dial("tcp", pl.Addr().String(), cc); err == nil {
		t.Fatal("unknown key accepted")
	}
	// Wrong guest host key: the proxy must not relay; the agent's
	// connection is closed before any command runs.
	bad, _ := keys.Generate("bad")
	os.WriteFile(filepath.Join(dir, "guest.pub"), bad.AuthorizedKey, 0o600)
	cc.Auth = []ssh.AuthMethod{ssh.PublicKeys(agent.Signer)}
	c2, err := ssh.Dial("tcp", pl.Addr().String(), cc)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	s2, err := c2.NewSession()
	if err == nil {
		if out, err := s2.Output("x"); err == nil || string(out) != "" {
			t.Fatalf("relayed to a guest with the wrong host key: %q", out)
		}
	}
}

func asExit(err error, target **ssh.ExitError) bool {
	e, ok := err.(*ssh.ExitError)
	*target = e
	return ok
}
