package store

import (
	"os"
	"path/filepath"
	"testing"
)

// A fresh data_dir has no state/ directory; Open must create it (0700)
// rather than fail with SQLITE_CANTOPEN.
func TestOpenCreatesStateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data", "state")
	st, err := Open(filepath.Join(dir, "ontzi.db"))
	if err != nil {
		t.Fatalf("Open on a missing directory: %v", err)
	}
	defer st.Close()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("state dir mode = %o, want 700", got)
	}
}
