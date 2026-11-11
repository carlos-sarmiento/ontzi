// Package keys generates and stores ontzi's ed25519 keys: agent keys
// (private half delivered once), per-container hop keys, per-container guest
// host keys and the proxy host key. Private keys are written with mode 0600
// and never logged.
package keys

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
)

// Pair is a generated key pair in OpenSSH encodings.
type Pair struct {
	PrivatePEM    []byte // OpenSSH private key (PEM)
	AuthorizedKey []byte // "ssh-ed25519 AAAA...\n"
	Fingerprint   string // SHA256:...
	Signer        ssh.Signer
	Public        ssh.PublicKey
}

// Generate makes a new ed25519 pair. comment goes into the private key only.
func Generate(comment string) (*Pair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return &Pair{
		PrivatePEM:    pem.EncodeToMemory(block),
		AuthorizedKey: ssh.MarshalAuthorizedKey(sshPub),
		Fingerprint:   ssh.FingerprintSHA256(sshPub),
		Signer:        signer,
		Public:        sshPub,
	}, nil
}

// WritePrivate writes the private key to path with mode 0600, failing if the
// file already exists.
func WritePrivate(path string, p *Pair) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(p.PrivatePEM); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// ReplacePrivate writes the private key to path (mode 0600), replacing any
// existing file atomically.
func ReplacePrivate(path string, p *Pair) error {
	tmp := path + ".tmp"
	os.Remove(tmp)
	if err := WritePrivate(tmp, p); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadSigner reads a private key file.
func LoadSigner(path string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(data)
}

// LoadOrCreate reads the key at path or, if absent, generates and writes one.
func LoadOrCreate(path, comment string) (ssh.Signer, error) {
	s, err := LoadSigner(path)
	if err == nil {
		return s, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("keys: %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	p, err := Generate(comment)
	if err != nil {
		return nil, err
	}
	if err := WritePrivate(path, p); err != nil {
		return nil, err
	}
	return p.Signer, nil
}

// LoadPublic reads an authorized_keys-format public key file (first key).
func LoadPublic(path string) (ssh.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(data)
	return pub, err
}
