package mcpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The command runs a fake nebartva-http and must call its plain mode with
// a regular empty body file, write stdout to ~/.ssh/<id> with mode 600, and
// leave no key behind when the download fails.
func TestKeyDownloadCommand(t *testing.T) {
	cmd := KeyDownloadCommand("https://ontzi.example/", "h1", "ctr_x")
	if !strings.Contains(cmd, "-url https://ontzi.example/transfers/h1 ") {
		t.Fatalf("url not normalized: %s", cmd)
	}
	for _, tc := range []struct {
		name   string
		fake   string
		wantRC int
		want   string
	}{
		{"ok", "[ \"$7\" = -body-file ] && [ -f \"$8\" ] && [ ! -s \"$8\" ] && [ \"$1 $2 $3 $4 $5 $6\" = \"-service ontzi -method GET -url https://ontzi.example/transfers/h1\" ] && printf KEY", 0, "KEY"},
		{"fail", "printf PART; exit 1", 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			bin := filepath.Join(home, "bin")
			os.MkdirAll(bin, 0o755)
			os.WriteFile(filepath.Join(bin, "nebartva-http"), []byte("#!/bin/sh\n"+tc.fake+"\n"), 0o755)
			c := exec.Command("bash", "-c", cmd)
			c.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
			out, err := c.CombinedOutput()
			rc := 0
			if ee, ok := err.(*exec.ExitError); ok {
				rc = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if rc != tc.wantRC {
				t.Fatalf("rc=%d want %d (%s)", rc, tc.wantRC, out)
			}
			key := filepath.Join(home, ".ssh", "ctr_x")
			fi, err := os.Stat(key)
			if tc.want == "" {
				if err == nil {
					t.Fatal("partial key left behind")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("key mode %o", fi.Mode().Perm())
			}
			if b, _ := os.ReadFile(key); string(b) != tc.want {
				t.Fatalf("key %q", b)
			}
		})
	}
}

func TestAcceptStreamable(t *testing.T) {
	for in, want := range map[string]string{
		"":                                    "application/json, text/event-stream",
		"*/*":                                 "application/json, text/event-stream",
		"application/json, text/event-stream": "application/json, text/event-stream",
		"application/json":                    "application/json",
	} {
		var got string
		h := AcceptStreamable(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("Accept") }))
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		if in != "" {
			r.Header.Set("Accept", in)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		if got != want {
			t.Errorf("Accept %q -> %q, want %q", in, got, want)
		}
	}
}
