package keys

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateWriteLoad(t *testing.T) {
	p, err := Generate("test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.Fingerprint, "SHA256:") || !strings.HasPrefix(string(p.AuthorizedKey), "ssh-ed25519 ") {
		t.Fatalf("bad encodings: %s %s", p.Fingerprint, p.AuthorizedKey)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "k")
	if err := WritePrivate(path, p); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if err := WritePrivate(path, p); err == nil {
		t.Fatal("WritePrivate overwrote an existing key")
	}
	s, err := LoadSigner(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(s.PublicKey().Marshal()) != string(p.Public.Marshal()) {
		t.Fatal("loaded key differs")
	}
}

func TestLoadOrCreateIsStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "host")
	a, err := LoadOrCreate(path, "h")
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreate(path, "h")
	if err != nil {
		t.Fatal(err)
	}
	if string(a.PublicKey().Marshal()) != string(b.PublicKey().Marshal()) {
		t.Fatal("LoadOrCreate regenerated an existing key")
	}
}
