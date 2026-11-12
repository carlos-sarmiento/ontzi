package config

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestParseDuration(t *testing.T) {
	for _, c := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"500ms", 500 * time.Millisecond, true},
		{"30s", 30 * time.Second, true},
		{"15m", 15 * time.Minute, true},
		{"48h", 48 * time.Hour, true},
		{"7d", 7 * 24 * time.Hour, true},
		{"0s", 0, true},
		{"1h30m", 0, false},
		{"1.5h", 0, false},
		{"4H", 0, false},
		{" 4h", 0, false},
		{"4", 0, false},
		{"04h", 0, false},
		{"-1h", 0, false},
		{"", 0, false},
		{"99999999999999d", 0, false},
	} {
		got, err := parseDuration(c.in)
		if (err == nil) != c.ok || (c.ok && got != c.want) {
			t.Errorf("parseDuration(%q) = %v, %v; want %v ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

// limitsDoc is a valid limits block; each case below changes one line.
const limitsDoc = `session_containers: 8
memory_pool_bytes: 68719476736
vm_base_bytes: 536870912
default_memory_bytes: 8589934592
max_memory_bytes: 34359738368
default_cpus: 4
max_cpus: 16
default_lease: 4h
min_lease: 15m
max_grant: 7d
disk_bytes: 214748364800
disk_pool_bytes: 644245094400
disk_free_floor_bytes: 107374182400
warm_pool_bytes: 322122547200
disks_per_agent: 4
disk_max_bytes: 214748364800
disks_per_container: 4
disk_idle: 30d
grace: 1h
backup_max_bytes: 4294967296
backup_pool_bytes: 214748364800
backup_retention: 48h
transfer_ttl: 10m
reconcile_interval: 60s
boot_timeout: 120s
stop_timeout: 30s
`

func decodeLimits(doc string) (Limits, error) {
	dec := yaml.NewDecoder(bytes.NewReader([]byte(doc)))
	dec.KnownFields(true)
	var l Limits
	if err := dec.Decode(&l); err != nil {
		return l, err
	}
	return l, l.validate()
}

func TestLimitsDecode(t *testing.T) {
	l, err := decodeLimits(limitsDoc)
	if err != nil {
		t.Fatal(err)
	}
	want := Limits{
		SessionContainers: 8, MemoryPoolGiB: 64, VMBaseMiB: 512, DefaultMemoryGiB: 8, MaxMemoryGiB: 32,
		DefaultCPUs: 4, MaxCPUs: 16,
		DefaultLease: Duration{4 * time.Hour}, MinLease: Duration{15 * time.Minute}, MaxGrant: Duration{168 * time.Hour},
		DiskGiB: 200, DiskPoolGiB: 600, DiskFreeFloorGiB: 100, Grace: Duration{time.Hour},
		WarmPoolGiB: 300, DisksPerAgent: 4, DiskMaxGiB: 200, DisksPerContainer: 4,
		DiskIdle:     Duration{30 * 24 * time.Hour},
		BackupMaxGiB: 4, BackupPoolGiB: 200, BackupRetention: Duration{48 * time.Hour},
		TransferTTL: Duration{10 * time.Minute}, ReconcileInterval: Duration{time.Minute},
		BootTimeout: Duration{2 * time.Minute}, StopTimeout: Duration{30 * time.Second},
	}
	if l != want {
		t.Fatalf("got %+v\nwant %+v", l, want)
	}

	for _, c := range []struct{ name, from, to, errHas string }{
		{"partial GiB", "disk_bytes: 214748364800", "disk_bytes: 214748364801", "disk_bytes"},
		{"partial MiB", "vm_base_bytes: 536870912", "vm_base_bytes: 536870000", "vm_base_bytes"},
		{"zero size", "memory_pool_bytes: 68719476736", "memory_pool_bytes: 0", "memory_pool_bytes"},
		{"bare seconds", "grace: 1h", "grace: 3600", "grace"},
		{"compound", "grace: 1h", "grace: 1h30m", "grace"},
		{"zero duration", "stop_timeout: 30s", "stop_timeout: 0s", "stop_timeout"},
		{"seconds key", "grace: 1h", "grace_seconds: 3600", "grace_seconds"},
		{"old GiB key", "disk_bytes: 214748364800", "disk_gib: 200", "disk_gib"},
		{"default over max", "default_cpus: 4", "default_cpus: 32", "default_cpus"},
		{"lease below min", "default_lease: 4h", "default_lease: 10m", "default_lease"},
		{"memory over pool", "max_memory_bytes: 34359738368", "max_memory_bytes: 137438953472", "max_memory_bytes"},
		{"warm pool zero", "warm_pool_bytes: 322122547200", "warm_pool_bytes: 0", "warm_pool_bytes"},
		{"warm pool partial GiB", "warm_pool_bytes: 322122547200", "warm_pool_bytes: 322122547201", "warm_pool_bytes"},
		{"disk max partial GiB", "disk_max_bytes: 214748364800", "disk_max_bytes: 214748364801", "disk_max_bytes"},
		{"disk idle bare", "disk_idle: 30d", "disk_idle: 2592000", "disk_idle"},
		{"disk idle zero", "disk_idle: 30d", "disk_idle: 0d", "disk_idle"},
		{"disks per agent zero", "disks_per_agent: 4", "disks_per_agent: 0", "disks_per_agent"},
		{"disks per container zero", "disks_per_container: 4", "disks_per_container: 0", "disks_per_container"},
		{"disk over warm pool", "warm_pool_bytes: 322122547200", "warm_pool_bytes: 107374182400", "warm_pool_bytes"},
		{"old warm GiB key", "warm_pool_bytes: 322122547200", "warm_pool_gib: 300", "warm_pool_gib"},
	} {
		doc := strings.Replace(limitsDoc, c.from, c.to, 1)
		if doc == limitsDoc {
			t.Fatalf("%s: case did not apply", c.name)
		}
		if _, err := decodeLimits(doc); err == nil || !strings.Contains(err.Error(), c.errHas) {
			t.Errorf("%s: err = %v, want mention of %s", c.name, err, c.errHas)
		}
	}
}
