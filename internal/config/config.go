// Package config loads ontzi's configuration: one YAML file that the deployment
// installs before ontzi starts. Every key is required; there are no defaults
// in code, and any missing or invalid key stops startup.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/carlos-sarmiento/nebartva/go/nebartvaresource"
	"gopkg.in/yaml.v3"
)

// Config is the ontzi block of the configuration file.
type Config struct {
	ListenMCP        string   `yaml:"listen_mcp"`
	ListenSSH        string   `yaml:"listen_ssh"`
	SSHHost          string   `yaml:"ssh_host"`
	PublicOrigin     string   `yaml:"public_origin"`
	DataDir          string   `yaml:"data_dir"`
	KataConfig       string   `yaml:"kata_config"`
	ContainerdSocket string   `yaml:"containerd_socket"`
	GuestImage       string   `yaml:"guest_image"`
	CNISubnet        string   `yaml:"cni_subnet"`
	CNIConfDir       string   `yaml:"cni_conf_dir"`
	CNIBinDir        string   `yaml:"cni_bin_dir"`
	Nameservers      []string `yaml:"nameservers"`
	// OTLP is the host collector (Alloy) metrics and logs go to; alerts are
	// rules over them there.
	OTLP     OTLP                     `yaml:"otlp"`
	Limits   Limits                   `yaml:"limits"`
	Nebartva *nebartvaresource.Config `yaml:"nebartva"`
}

// OTLP is the OTLP/HTTP collector client. BaseURL is scheme, host and port;
// ontzi appends /v1/metrics and /v1/logs.
type OTLP struct {
	BaseURL string `yaml:"base_url"`
}

// Limits are the operator's limits, in the units the code uses.
// The file states them (sizes in bytes, durations as unit
// strings); see rawLimits.
type Limits struct {
	SessionContainers int      `yaml:"session_containers"`
	MemoryPoolGiB     int      `yaml:"memory_pool_gib"`
	VMBaseMiB         int      `yaml:"vm_base_mib"`
	DefaultMemoryGiB  int      `yaml:"default_memory_gib"`
	MaxMemoryGiB      int      `yaml:"max_memory_gib"`
	DefaultCPUs       int      `yaml:"default_cpus"`
	MaxCPUs           int      `yaml:"max_cpus"`
	DefaultLease      Duration `yaml:"default_lease"`
	MinLease          Duration `yaml:"min_lease"`
	MaxGrant          Duration `yaml:"max_grant"`
	DiskGiB           int      `yaml:"disk_gib"`
	DiskPoolGiB       int      `yaml:"disk_pool_gib"`
	DiskFreeFloorGiB  int      `yaml:"disk_free_floor_gib"`
	// Warm disks (docs/warm-disks.md): the warm pool has a budget of its own,
	// apart from the container disk pool, so a large cache cannot starve
	// containers.
	WarmPoolGiB       int      `yaml:"warm_pool_gib"`
	DisksPerAgent     int      `yaml:"disks_per_agent"`
	DiskMaxGiB        int      `yaml:"disk_max_gib"`
	DisksPerContainer int      `yaml:"disks_per_container"`
	DiskIdle          Duration `yaml:"disk_idle"`
	Grace             Duration `yaml:"grace"`
	BackupMaxGiB      int      `yaml:"backup_max_gib"`
	BackupPoolGiB     int      `yaml:"backup_pool_gib"`
	BackupRetention   Duration `yaml:"backup_retention"`
	TransferTTL       Duration `yaml:"transfer_ttl"`
	ReconcileInterval Duration `yaml:"reconcile_interval"`
	BootTimeout       Duration `yaml:"boot_timeout"`
	StopTimeout       Duration `yaml:"stop_timeout"`
}

// Duration wraps time.Duration for the limits.
type Duration struct{ time.Duration }

// rawLimits is the file's limits block : sizes are integer bytes
// (memory, disk and backup sizes whole GiB, the VM's base overhead whole MiB)
// and durations are unit strings such as "4h" (see parseDuration).
type rawLimits struct {
	SessionContainers  int    `yaml:"session_containers"`
	MemoryPoolBytes    int64  `yaml:"memory_pool_bytes"`
	VMBaseBytes        int64  `yaml:"vm_base_bytes"`
	DefaultMemoryBytes int64  `yaml:"default_memory_bytes"`
	MaxMemoryBytes     int64  `yaml:"max_memory_bytes"`
	DefaultCPUs        int    `yaml:"default_cpus"`
	MaxCPUs            int    `yaml:"max_cpus"`
	DefaultLease       string `yaml:"default_lease"`
	MinLease           string `yaml:"min_lease"`
	MaxGrant           string `yaml:"max_grant"`
	DiskBytes          int64  `yaml:"disk_bytes"`
	DiskPoolBytes      int64  `yaml:"disk_pool_bytes"`
	DiskFreeFloorBytes int64  `yaml:"disk_free_floor_bytes"`
	WarmPoolBytes      int64  `yaml:"warm_pool_bytes"`
	DisksPerAgent      int    `yaml:"disks_per_agent"`
	DiskMaxBytes       int64  `yaml:"disk_max_bytes"`
	DisksPerContainer  int    `yaml:"disks_per_container"`
	DiskIdle           string `yaml:"disk_idle"`
	Grace              string `yaml:"grace"`
	BackupMaxBytes     int64  `yaml:"backup_max_bytes"`
	BackupPoolBytes    int64  `yaml:"backup_pool_bytes"`
	BackupRetention    string `yaml:"backup_retention"`
	TransferTTL        string `yaml:"transfer_ttl"`
	ReconcileInterval  string `yaml:"reconcile_interval"`
	BootTimeout        string `yaml:"boot_timeout"`
	StopTimeout        string `yaml:"stop_timeout"`
}

// durationRE is the config duration: one non-negative integer and one unit.
var durationRE = regexp.MustCompile(`^(0|[1-9][0-9]*)(ms|s|m|h|d)$`)

// parseDuration parses a config duration; d is exactly 24 hours.
func parseDuration(s string) (time.Duration, error) {
	m := durationRE.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	unit := map[string]time.Duration{"ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
	if n > int64(math.MaxInt64/unit) {
		return 0, fmt.Errorf("duration %q overflows", s)
	}
	return time.Duration(n) * unit, nil
}

const (
	mib = int64(1) << 20
	gib = int64(1) << 30
)

// UnmarshalYAML decodes the limits block strictly (unknown keys fail, as in
// Parse) and converts it to Limits. Every value must be positive.
func (l *Limits) UnmarshalYAML(node *yaml.Node) error {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var r rawLimits
	if err := dec.Decode(&r); err != nil {
		return fmt.Errorf("limits: %w", err)
	}
	var errs []error
	size := func(key string, v, unit int64) int {
		if v <= 0 || v%unit != 0 {
			name := "GiB"
			if unit == mib {
				name = "MiB"
			}
			errs = append(errs, fmt.Errorf("limits.%s must be a positive whole number of %s in bytes", key, name))
			return 0
		}
		return int(v / unit)
	}
	dur := func(key, v string) Duration {
		d, err := parseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("limits.%s must be a positive duration such as 30s, 15m, 4h or 7d, got %q", key, v))
		}
		return Duration{d}
	}
	*l = Limits{
		SessionContainers: r.SessionContainers,
		MemoryPoolGiB:     size("memory_pool_bytes", r.MemoryPoolBytes, gib),
		VMBaseMiB:         size("vm_base_bytes", r.VMBaseBytes, mib),
		DefaultMemoryGiB:  size("default_memory_bytes", r.DefaultMemoryBytes, gib),
		MaxMemoryGiB:      size("max_memory_bytes", r.MaxMemoryBytes, gib),
		DefaultCPUs:       r.DefaultCPUs,
		MaxCPUs:           r.MaxCPUs,
		DefaultLease:      dur("default_lease", r.DefaultLease),
		MinLease:          dur("min_lease", r.MinLease),
		MaxGrant:          dur("max_grant", r.MaxGrant),
		DiskGiB:           size("disk_bytes", r.DiskBytes, gib),
		DiskPoolGiB:       size("disk_pool_bytes", r.DiskPoolBytes, gib),
		DiskFreeFloorGiB:  size("disk_free_floor_bytes", r.DiskFreeFloorBytes, gib),
		WarmPoolGiB:       size("warm_pool_bytes", r.WarmPoolBytes, gib),
		DisksPerAgent:     r.DisksPerAgent,
		DiskMaxGiB:        size("disk_max_bytes", r.DiskMaxBytes, gib),
		DisksPerContainer: r.DisksPerContainer,
		DiskIdle:          dur("disk_idle", r.DiskIdle),
		Grace:             dur("grace", r.Grace),
		BackupMaxGiB:      size("backup_max_bytes", r.BackupMaxBytes, gib),
		BackupPoolGiB:     size("backup_pool_bytes", r.BackupPoolBytes, gib),
		BackupRetention:   dur("backup_retention", r.BackupRetention),
		TransferTTL:       dur("transfer_ttl", r.TransferTTL),
		ReconcileInterval: dur("reconcile_interval", r.ReconcileInterval),
		BootTimeout:       dur("boot_timeout", r.BootTimeout),
		StopTimeout:       dur("stop_timeout", r.StopTimeout),
	}
	return errors.Join(errs...)
}

type file struct {
	Ontzi *Config `yaml:"ontzi"`
}

// Load reads and validates the file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse decodes and validates a configuration document. Unknown keys fail.
func Parse(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var f file
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if f.Ontzi == nil {
		return nil, errors.New("config: ontzi block is required")
	}
	if err := f.Ontzi.validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return f.Ontzi, nil
}

func (c *Config) validate() error {
	for _, kv := range []struct{ k, v string }{
		{"listen_mcp", c.ListenMCP}, {"listen_ssh", c.ListenSSH},
		{"ssh_host", c.SSHHost}, {"public_origin", c.PublicOrigin},
		{"data_dir", c.DataDir}, {"kata_config", c.KataConfig},
		{"containerd_socket", c.ContainerdSocket}, {"guest_image", c.GuestImage},
		{"cni_subnet", c.CNISubnet}, {"cni_conf_dir", c.CNIConfDir},
		{"cni_bin_dir", c.CNIBinDir}, {"otlp.base_url", c.OTLP.BaseURL},
	} {
		if kv.v == "" {
			return fmt.Errorf("%s is required", kv.k)
		}
	}
	for _, a := range []struct{ k, v string }{{"listen_mcp", c.ListenMCP}, {"listen_ssh", c.ListenSSH}} {
		if _, _, err := net.SplitHostPort(a.v); err != nil {
			return fmt.Errorf("%s: %v", a.k, err)
		}
	}
	for _, p := range []struct{ k, v string }{
		{"data_dir", c.DataDir}, {"kata_config", c.KataConfig},
		{"containerd_socket", c.ContainerdSocket}, {"cni_conf_dir", c.CNIConfDir}, {"cni_bin_dir", c.CNIBinDir},
	} {
		if !filepath.IsAbs(p.v) {
			return fmt.Errorf("%s must be an absolute path", p.k)
		}
	}
	if u, err := url.Parse(c.PublicOrigin); err != nil || u.Scheme != "https" || u.Host == "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("public_origin must be https://<host> with no path, got %q", c.PublicOrigin)
	}
	if _, err := netip.ParsePrefix(c.CNISubnet); err != nil {
		return fmt.Errorf("cni_subnet: %v", err)
	}
	if len(c.Nameservers) == 0 {
		return errors.New("nameservers is required")
	}
	for _, ns := range c.Nameservers {
		if _, err := netip.ParseAddr(ns); err != nil {
			return fmt.Errorf("nameservers: %q is not an IP address", ns)
		}
	}
	if c.Nebartva == nil {
		return errors.New("nebartva is required")
	}
	if c.Nebartva.ServiceID != "ontzi" {
		return fmt.Errorf("nebartva.service_id must be ontzi, got %q", c.Nebartva.ServiceID)
	}
	return c.Limits.validate()
}

func (l Limits) validate() error {
	ints := []struct {
		k string
		v int
	}{
		{"session_containers", l.SessionContainers}, {"memory_pool_bytes", l.MemoryPoolGiB},
		{"vm_base_bytes", l.VMBaseMiB}, {"default_memory_bytes", l.DefaultMemoryGiB},
		{"max_memory_bytes", l.MaxMemoryGiB}, {"default_cpus", l.DefaultCPUs}, {"max_cpus", l.MaxCPUs},
		{"disk_bytes", l.DiskGiB}, {"disk_pool_bytes", l.DiskPoolGiB}, {"disk_free_floor_bytes", l.DiskFreeFloorGiB},
		{"backup_max_bytes", l.BackupMaxGiB}, {"backup_pool_bytes", l.BackupPoolGiB},
		{"warm_pool_bytes", l.WarmPoolGiB}, {"disks_per_agent", l.DisksPerAgent},
		{"disk_max_bytes", l.DiskMaxGiB}, {"disks_per_container", l.DisksPerContainer},
	}
	for _, i := range ints {
		if i.v <= 0 {
			return fmt.Errorf("limits.%s must be positive", i.k)
		}
	}
	durs := []struct {
		k string
		v time.Duration
	}{
		{"default_lease", l.DefaultLease.Duration}, {"min_lease", l.MinLease.Duration},
		{"max_grant", l.MaxGrant.Duration}, {"grace", l.Grace.Duration},
		{"backup_retention", l.BackupRetention.Duration}, {"transfer_ttl", l.TransferTTL.Duration},
		{"reconcile_interval", l.ReconcileInterval.Duration}, {"boot_timeout", l.BootTimeout.Duration},
		{"stop_timeout", l.StopTimeout.Duration}, {"disk_idle", l.DiskIdle.Duration},
	}
	for _, d := range durs {
		if d.v <= 0 {
			return fmt.Errorf("limits.%s is required", d.k)
		}
	}
	switch {
	case l.DefaultMemoryGiB > l.MaxMemoryGiB:
		return errors.New("limits.default_memory_bytes exceeds max_memory_bytes")
	case l.DefaultCPUs > l.MaxCPUs:
		return errors.New("limits.default_cpus exceeds max_cpus")
	case l.DefaultLease.Duration < l.MinLease.Duration:
		return errors.New("limits.default_lease is below min_lease")
	case l.MaxMemoryGiB > l.MemoryPoolGiB:
		return errors.New("limits.max_memory_bytes exceeds memory_pool_bytes")
	case l.DiskMaxGiB > l.WarmPoolGiB:
		// A disk larger than the whole warm pool could never be filled: the
		// fill needs room for its working image next to the sealed version.
		return errors.New("limits.disk_max_bytes exceeds warm_pool_bytes")
	}
	return nil
}
