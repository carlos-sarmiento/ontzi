// Package sshproxy is ontzi's SSH front door on port 422. It authenticates
// agents by public key against running containers and relays every channel
// and global request to the guest's sshd with the container's hop key,
// accepting only the container's generated guest host key.
package sshproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/carlos-sarmiento/ontzi/internal/keys"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// Lookup resolves an agent key fingerprint to a running container.
type Lookup interface {
	ByAgentKey(ctx context.Context, fp string) (*store.Container, error)
}

// Paths gives a container's hop key and guest host public key.
type Paths interface {
	HopKeyPath(id string) string
	GuestHostKeyPub(id string) string
}

// Proxy is the SSH server.
type Proxy struct {
	lookup  Lookup
	paths   Paths
	hostKey ssh.Signer
	log     *slog.Logger
	// GuestPort is the guest sshd port (22; tests override).
	GuestPort string

	mu       sync.Mutex
	sessions map[string]map[*ssh.ServerConn]struct{}
}

// New builds a proxy.
func New(lookup Lookup, paths Paths, hostKey ssh.Signer, log *slog.Logger) *Proxy {
	return &Proxy{lookup: lookup, paths: paths, hostKey: hostKey, log: log, GuestPort: "22", sessions: map[string]map[*ssh.ServerConn]struct{}{}}
}

const permContainer = "ontzi-container"

func (p *Proxy) config() *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, err := p.lookup.ByAgentKey(ctx, ssh.FingerprintSHA256(key))
			if err != nil {
				return nil, errors.New("unknown key")
			}
			return &ssh.Permissions{Extensions: map[string]string{permContainer: c.ID, "ip": c.IP}}, nil
		},
		ServerVersion: "SSH-2.0-ontzi",
	}
	cfg.AddHostKey(p.hostKey)
	return cfg
}

// Serve accepts connections on l until it is closed.
func (p *Proxy) Serve(l net.Listener) error {
	cfg := p.config()
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go p.handle(conn, cfg)
	}
}

// CloseContainer closes every live session to the container.
func (p *Proxy) CloseContainer(id string) {
	p.mu.Lock()
	conns := p.sessions[id]
	delete(p.sessions, id)
	p.mu.Unlock()
	for c := range conns {
		c.Close()
	}
}

func (p *Proxy) track(id string, c *ssh.ServerConn) func() {
	p.mu.Lock()
	if p.sessions[id] == nil {
		p.sessions[id] = map[*ssh.ServerConn]struct{}{}
	}
	p.sessions[id][c] = struct{}{}
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.sessions[id], c)
		if len(p.sessions[id]) == 0 {
			delete(p.sessions, id)
		}
		p.mu.Unlock()
	}
}

// still reports whether the agent key still maps to the container (closes
// the race between authentication and a concurrent stop).
func (p *Proxy) still(key ssh.PublicKey, id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := p.lookup.ByAgentKey(ctx, ssh.FingerprintSHA256(key))
	return err == nil && c.ID == id
}

func (p *Proxy) handle(raw net.Conn, cfg *ssh.ServerConfig) {
	raw.SetDeadline(time.Now().Add(30 * time.Second))
	var authed ssh.PublicKey
	inner := *cfg
	inner.PublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		perm, err := cfg.PublicKeyCallback(meta, key)
		if err == nil {
			authed = key
		}
		return perm, err
	}
	sconn, chans, reqs, err := ssh.NewServerConn(raw, &inner)
	if err != nil {
		raw.Close()
		return
	}
	raw.SetDeadline(time.Time{})
	id := sconn.Permissions.Extensions[permContainer]
	ip := sconn.Permissions.Extensions["ip"]
	untrack := p.track(id, sconn)
	defer untrack()
	defer sconn.Close()
	// A stop that ran between auth and track would have missed this conn.
	if !p.still(authed, id) {
		return
	}
	upstream, err := p.dialGuest(id, ip)
	if err != nil {
		p.log.Warn("guest dial failed", "container", id, "err", err)
		return
	}
	defer upstream.Close()
	p.log.Info("ssh session", "container", id, "remote", sconn.RemoteAddr().String())
	Relay(sconn, chans, reqs, upstream)
}

// dialGuest connects to the guest with the hop key, accepting only its
// generated host key.
func (p *Proxy) dialGuest(id, ip string) (*ssh.Client, error) {
	signer, err := keys.LoadSigner(p.paths.HopKeyPath(id))
	if err != nil {
		return nil, fmt.Errorf("hop key: %w", err)
	}
	hostPub, err := keys.LoadPublic(p.paths.GuestHostKeyPub(id))
	if err != nil {
		return nil, fmt.Errorf("guest host key: %w", err)
	}
	return ssh.Dial("tcp", net.JoinHostPort(ip, p.GuestPort), GuestClientConfig(signer, hostPub))
}

// GuestClientConfig is the upstream client config: runtime.GuestUser, the
// hop key, exactly the guest's ed25519 host key.
func GuestClientConfig(hop ssh.Signer, hostKey ssh.PublicKey) *ssh.ClientConfig {
	want := hostKey.Marshal()
	return &ssh.ClientConfig{
		User:              runtime.GuestUser,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(hop)},
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if !bytes.Equal(key.Marshal(), want) {
				return errors.New("guest host key mismatch")
			}
			return nil
		},
		Timeout: 10 * time.Second,
	}
}

// Relay copies channels, channel requests and global requests between the
// agent's server connection and the upstream client connection until either
// side closes.
func Relay(down *ssh.ServerConn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, up *ssh.Client) {
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }
	// Agent -> guest: new channels.
	go func() {
		for nc := range chans {
			go relayChannel(nc, up.Conn)
		}
		finish()
	}()
	// Agent -> guest: global requests (tcpip-forward and cancel).
	go func() {
		for r := range reqs {
			ok, payload, err := up.SendRequest(r.Type, r.WantReply, r.Payload)
			if err != nil {
				ok = false
			}
			if r.WantReply {
				r.Reply(ok, payload)
			}
		}
		finish()
	}()
	// Guest -> agent: channels the guest opens (forwarded-tcpip, x11, auth agent).
	go func() {
		for _, t := range []string{"forwarded-tcpip", "forwarded-streamlocal@openssh.com", "auth-agent@openssh.com", "x11"} {
			ch := up.HandleChannelOpen(t)
			if ch == nil {
				continue
			}
			go func(ch <-chan ssh.NewChannel) {
				for nc := range ch {
					go relayChannel(nc, down.Conn)
				}
			}(ch)
		}
	}()
	go func() {
		up.Wait()
		finish()
	}()
	go func() {
		down.Wait()
		finish()
	}()
	<-done
}

// relayChannel opens the same channel on the other side and pipes it.
func relayChannel(nc ssh.NewChannel, other ssh.Conn) {
	oc, oreqs, err := other.OpenChannel(nc.ChannelType(), nc.ExtraData())
	if err != nil {
		var oerr *ssh.OpenChannelError
		if errors.As(err, &oerr) {
			nc.Reject(oerr.Reason, oerr.Message)
		} else {
			nc.Reject(ssh.ConnectionFailed, err.Error())
		}
		return
	}
	ic, ireqs, err := nc.Accept()
	if err != nil {
		oc.Close()
		return
	}
	pipe(ic, ireqs, oc, oreqs)
}

// pipe copies data, stderr, requests, EOF and close both ways. Each
// direction copies stdout and stderr to EOF, half-closes the other side,
// and forwards requests; when one side's channel closes (its request stream
// ends) the other side is closed after that side's output is drained.
func pipe(a ssh.Channel, areqs <-chan *ssh.Request, b ssh.Channel, breqs <-chan *ssh.Request) {
	// A request from one side is forwarded and its reply sent back while
	// that side's mutex is held; closing that side takes the mutex, so a
	// reply in flight (for example to a fast exec whose guest side already
	// closed) is delivered before the channel closes.
	var aMu, bMu sync.Mutex
	closeA := func() { aMu.Lock(); a.Close(); aMu.Unlock() }
	closeB := func() { bMu.Lock(); b.Close(); bMu.Unlock() }
	direction := func(dst, src ssh.Channel, reqs <-chan *ssh.Request, srcMu *sync.Mutex, closeDst func()) chan struct{} {
		copied := make(chan struct{})
		go func() {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); io.Copy(dst, src) }()
			go func() { defer wg.Done(); io.Copy(dst.Stderr(), src.Stderr()) }()
			wg.Wait()
			dst.CloseWrite()
			close(copied)
		}()
		closed := make(chan struct{})
		go func() {
			for r := range reqs {
				srcMu.Lock()
				ok, err := dst.SendRequest(r.Type, r.WantReply, r.Payload)
				if err != nil {
					ok = false
				}
				if r.WantReply {
					r.Reply(ok, nil)
				}
				srcMu.Unlock()
			}
			// src closed: its data is buffered; drain it before closing dst.
			<-copied
			closeDst()
			close(closed)
		}()
		return closed
	}
	aClosed := direction(b, a, areqs, &aMu, closeB)
	bClosed := direction(a, b, breqs, &bMu, closeA)
	select {
	case <-aClosed:
		closeB()
	case <-bClosed:
		closeA()
	}
	<-aClosed
	<-bClosed
}
