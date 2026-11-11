package config

import (
	"os"
	"strings"
	"testing"
)

// valid is the repository example plus the Nebartva authority it leaves
// to the deployment.
func valid(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../docs/examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(string(b), "    service_id: ontzi\n", "    service_id: ontzi\n    authority_url: https://nebartva.example.com\n    service_token: not-a-real-token-only-for-config-tests\n    validation_token: not-a-real-validation-token-for-tests\n", 1)
}

func TestExampleParses(t *testing.T) {
	c, err := Parse([]byte(valid(t)))
	if err != nil {
		t.Fatal(err)
	}
	l := c.Limits
	if l.SessionContainers != 8 || l.MemoryPoolGiB != 64 || l.VMBaseMiB != 512 || l.DiskGiB != 200 ||
		l.Grace.Duration.Hours() != 1 || l.DefaultLease.Duration.Hours() != 4 || l.MaxGrant.Duration.Hours() != 168 {
		t.Fatalf("limits %+v", l)
	}
	if c.SSHHost != "ontzi-ssh.example.com" || c.PublicOrigin != "https://ontzi.example.com" {
		t.Fatalf("hosts %q %q", c.SSHHost, c.PublicOrigin)
	}
}

func TestParseFailsFast(t *testing.T) {
	base := valid(t)
	for name, mut := range map[string]func(string) string{
		"unknown key":      func(s string) string { return strings.Replace(s, "  data_dir:", "  surprise: 1\n  data_dir:", 1) },
		"missing data_dir": func(s string) string { return dropLine(s, "  data_dir:") },
		"relative data_dir": func(s string) string {
			return strings.Replace(s, "data_dir: /var/lib/ontzi", "data_dir: ontzi", 1)
		},
		"bad subnet":    func(s string) string { return strings.Replace(s, "10.88.0.0/16", "10.88.0.0/99", 1) },
		"no nebartva":   func(s string) string { return s[:strings.Index(s, "  nebartva:")] },
		"wrong service": func(s string) string { return strings.Replace(s, "service_id: ontzi", "service_id: other", 1) },
		"missing grace": func(s string) string { return dropLine(s, "    grace:") },
		"zero pool": func(s string) string {
			return strings.Replace(s, "memory_pool_bytes: 68719476736", "memory_pool_bytes: 0", 1)
		},
		"partial GiB": func(s string) string {
			return strings.Replace(s, "disk_bytes: 214748364800", "disk_bytes: 214748364801", 1)
		},
		"partial MiB": func(s string) string {
			return strings.Replace(s, "vm_base_bytes: 536870912", "vm_base_bytes: 536870000", 1)
		},
		"seconds key":  func(s string) string { return strings.Replace(s, "grace: 1h", "grace_seconds: 3600", 1) },
		"old size key": func(s string) string { return strings.Replace(s, "disk_bytes: 214748364800", "disk_gib: 200", 1) },
		"origin with path": func(s string) string {
			return strings.Replace(s, "public_origin: https://ontzi.example.com", "public_origin: https://ontzi.example.com/mcp", 1)
		},
		"origin not https": func(s string) string {
			return strings.Replace(s, "public_origin: https://ontzi.example.com", "public_origin: http://ontzi.example.com", 1)
		},
		"missing ssh_host": func(s string) string { return dropLine(s, "  ssh_host:") },
		"default over max": func(s string) string { return strings.Replace(s, "default_cpus: 4", "default_cpus: 64", 1) },
		"no ontzi block":   func(string) string { return "other: {}\n" },
	} {
		got := mut(base)
		if got == base {
			t.Fatalf("%s: mutation did not apply", name)
		}
		if _, err := Parse([]byte(got)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func dropLine(s, prefix string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
