package lifecycle

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// TestAlertTitlesListed: every m.notify.Alert title in the package is in
// AlertTitles, so its counter exists from startup (Grafana's increase() needs
// a zero sample before the first alert).
func TestAlertTitlesListed(t *testing.T) {
	re := regexp.MustCompile(`m\.notify\.Alert\(ctx, "([^"]+)"`)
	files, _ := filepath.Glob("*.go")
	seen := 0
	for _, f := range files {
		if filepath.Ext(f) == ".go" && len(f) > 8 && f[len(f)-8:] == "_test.go" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			seen++
			if !slices.Contains(AlertTitles, m[1]) {
				t.Errorf("%s: alert %q missing from AlertTitles", f, m[1])
			}
		}
	}
	if seen != len(AlertTitles) {
		t.Errorf("%d alert calls, %d titles listed", seen, len(AlertTitles))
	}
}
