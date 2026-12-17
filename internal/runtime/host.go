package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	runtimeoptions "github.com/containerd/containerd/api/types/runtimeoptions/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	gocni "github.com/containerd/go-cni"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// Namespace is ontzi's containerd namespace.
const Namespace = "ontzi"

// KataRuntime is the containerd runtime name of the Kata shim.
const KataRuntime = "io.containerd.kata.v2"

// GuestDataDevice is the guest path of the container's disk.
const GuestDataDevice = "/dev/ontzi-data"

// GuestUser is the guest account the SSH proxy logs in as: a regular user
// with passwordless sudo and the docker group (guest image), so work in a
// VM runs as it would on a developer's machine, not as root.
const GuestUser = "build"

// GuestAuthorizedKeys is where the hop key's authorized_keys is mounted:
// outside any home directory, so the guest's sshd reads it for GuestUser
// (sshd_config AuthorizedKeysFile).
const GuestAuthorizedKeys = "/etc/ontzi/authorized_keys"

// HostPaths are the host locations RemoveLeftovers cleans (Gotchas Ledger).
type HostPaths struct {
	KataVM        string // /run/vc/vm
	KataSandboxes string // /run/vc/sbs
	KataShared    string // /run/kata-containers/shared/sandboxes
	TaskDir       string // /run/ontzi-containerd/io.containerd.runtime.v2.task/ontzi
	Cgroup        string // /sys/fs/cgroup/ontzi
	ShimSockets   string // /run/containerd/s
}

// DefaultHostPaths are the host's paths.
var DefaultHostPaths = HostPaths{
	KataVM:        "/run/vc/vm",
	KataSandboxes: "/run/vc/sbs",
	KataShared:    "/run/kata-containers/shared/sandboxes",
	TaskDir:       "/run/ontzi-containerd/io.containerd.runtime.v2.task/" + Namespace,
	Cgroup:        "/sys/fs/cgroup/ontzi",
	ShimSockets:   "/run/containerd/s",
}

// HostConfig configures Host.
type HostConfig struct {
	ContainerdSocket string
	KataConfig       string
	GuestImage       string
	CNIConfDir       string
	CNIBinDir        string
	Paths            HostPaths
}

// Host is the real runtime on the Ontzi host.
type Host struct {
	cfg    HostConfig
	client *containerd.Client
	cni    gocni.CNI
}

// NewHost connects to ontzi's containerd and loads the CNI network "ontzi"
// (cni_conf_dir/ontzi.conflist). It fails if containerd is down.
func NewHost(ctx context.Context, cfg HostConfig) (*Host, error) {
	client, err := containerd.New(cfg.ContainerdSocket, containerd.WithDefaultNamespace(Namespace), containerd.WithTimeout(10*time.Second))
	if err != nil {
		return nil, fmt.Errorf("runtime: containerd: %w", err)
	}
	cni, err := gocni.New(gocni.WithPluginDir([]string{cfg.CNIBinDir}), gocni.WithPluginConfDir(cfg.CNIConfDir),
		gocni.WithInterfacePrefix("eth"), gocni.WithMinNetworkCount(1))
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("runtime: cni: %w", err)
	}
	if err := cni.Load(gocni.WithConfListFile(filepath.Join(cfg.CNIConfDir, "ontzi.conflist"))); err != nil {
		client.Close()
		return nil, fmt.Errorf("runtime: cni load: %w", err)
	}
	h := &Host{cfg: cfg, client: client, cni: cni}
	if err := h.Ping(ctx); err != nil {
		client.Close()
		return nil, err
	}
	return h, nil
}

// Close closes the containerd connection.
func (h *Host) Close() error { return h.client.Close() }

func (h *Host) ns(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, Namespace)
}

// Ping checks containerd.
func (h *Host) Ping(ctx context.Context) error {
	ok, err := h.client.IsServing(ctx)
	if err != nil || !ok {
		return fmt.Errorf("runtime: containerd not serving: %v", err)
	}
	return nil
}

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// CreateDisk makes a sparse ext4 image.
func (h *Host) CreateDisk(ctx context.Context, path string, sizeGiB int) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(sizeGiB) << 30); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = run(ctx, "mkfs.ext4", "-q", "-F", "-E", "lazy_itable_init=1", path)
	return err
}

// AttachLoop attaches path to a free loop device.
func (h *Host) AttachLoop(ctx context.Context, path string) (string, error) {
	out, err := run(ctx, "losetup", "--find", "--show", path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// LoopDevices maps loop devices to backing files.
func (h *Host) LoopDevices(ctx context.Context) (map[string]string, error) {
	out, err := run(ctx, "losetup", "--list", "--noheadings", "--output", "NAME,BACK-FILE")
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 {
			m[f[0]] = strings.TrimSuffix(strings.Join(f[1:], " "), " (deleted)")
		}
	}
	return m, nil
}

// DetachLoop detaches every loop device backed by path.
func (h *Host) DetachLoop(ctx context.Context, path string) error {
	devs, err := h.LoopDevices(ctx)
	if err != nil {
		return err
	}
	for dev, back := range devs {
		if back == path {
			if _, err := run(ctx, "losetup", "--detach", dev); err != nil {
				return err
			}
		}
	}
	return nil
}

// MountRO mounts read-only without journal replay.
func (h *Host) MountRO(ctx context.Context, dev, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return syscall.Mount(dev, dir, "ext4", syscall.MS_RDONLY, "noload")
}

// MountRW mounts read-write.
func (h *Host) MountRW(ctx context.Context, dev, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return syscall.Mount(dev, dir, "ext4", 0, "")
}

// Unmount unmounts dir (idempotent).
func (h *Host) Unmount(ctx context.Context, dir string) error {
	err := syscall.Unmount(dir, 0)
	if err == nil || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT) {
		return nil
	}
	return err
}

// DiskAllocatedBytes is st_blocks*512.
func (h *Host) DiskAllocatedBytes(path string) (int64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, err
	}
	return st.Blocks * 512, nil
}

// FreeBytes is the available space of path's filesystem.
func (h *Host) FreeBytes(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * st.Bsize, nil
}

func netnsName(vmID string) string { return "ontzi-" + vmID }

// NetNSPath is the bind-mount path of a VM's namespace.
func NetNSPath(vmID string) string { return "/var/run/netns/" + netnsName(vmID) }

// SetupNetwork creates the namespace and runs CNI ADD.
func (h *Host) SetupNetwork(ctx context.Context, vmID string) (string, string, error) {
	path := NetNSPath(vmID)
	if _, err := os.Stat(path); err != nil {
		if _, err := run(ctx, "ip", "netns", "add", netnsName(vmID)); err != nil {
			return "", "", err
		}
	}
	res, err := h.cni.Setup(ctx, vmID, path)
	if err != nil {
		return "", "", fmt.Errorf("runtime: cni add: %w", err)
	}
	for _, iface := range res.Interfaces {
		for _, c := range iface.IPConfigs {
			if ip4 := c.IP.To4(); ip4 != nil {
				return ip4.String(), path, nil
			}
		}
	}
	return "", "", errors.New("runtime: cni add returned no IPv4 address")
}

// TeardownNetwork runs CNI DEL and deletes the namespace.
func (h *Host) TeardownNetwork(ctx context.Context, vmID string) error {
	path := NetNSPath(vmID)
	if _, err := os.Stat(path); err == nil {
		if err := h.cni.Remove(ctx, vmID, path); err != nil {
			return fmt.Errorf("runtime: cni del: %w", err)
		}
		if _, err := run(ctx, "ip", "netns", "delete", netnsName(vmID)); err != nil {
			return err
		}
	} else {
		// No namespace: release any IPAM lease CNI still holds for this ID.
		_ = h.cni.Remove(ctx, vmID, "")
	}
	return nil
}

// NetNamespaces lists VM IDs of ontzi-* namespaces.
func (h *Host) NetNamespaces(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir("/var/run/netns")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if id, ok := strings.CutPrefix(e.Name(), "ontzi-"); ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// SpecOpts builds the OCI spec options for a VM (exported for tests).
func SpecOpts(spec VMSpec, image containerd.Image) []oci.SpecOpts {
	mounts := []specs.Mount{
		{Destination: GuestAuthorizedKeys, Type: "bind", Source: spec.AuthorizedKeys, Options: []string{"rbind", "ro"}},
		{Destination: "/etc/ssh/ssh_host_ed25519_key", Type: "bind", Source: spec.HostKey, Options: []string{"rbind", "ro"}},
		{Destination: "/etc/resolv.conf", Type: "bind", Source: spec.ResolvConf, Options: []string{"rbind", "ro"}},
	}
	opts := []oci.SpecOpts{
		oci.WithImageConfig(image),
		oci.WithHostname(spec.VMID),
		oci.WithPrivileged,
		// The loop devices only; never oci.WithHostDevices, which would hand the
		// guest every host device.
		oci.WithDevices(spec.LoopDevice, GuestDataDevice, "rwm"),
		oci.WithMemoryLimit(uint64(spec.MemoryGiB) << 30),
		oci.WithCPUCFS(int64(spec.CPUs)*100000, 100000),
		oci.WithLinuxNamespace(specs.LinuxNamespace{Type: specs.NetworkNamespace, Path: spec.NetNSPath}),
	}
	// Each warm disk is its own block device, /dev/ontzi-disk-<slot>: the
	// guest entrypoint reads the list bound at GuestDisksFile to know which
	// device to mount where (docs/warm-disks.md).
	for _, d := range spec.Disks {
		opts = append(opts, oci.WithDevices(d.HostDevice, d.GuestDevice, "rwm"))
	}
	if spec.DisksList != "" {
		mounts = append(mounts, specs.Mount{Destination: GuestDisksFile, Type: "bind", Source: spec.DisksList, Options: []string{"rbind", "ro"}})
	}
	opts = append(opts, oci.WithMounts(mounts))
	return append(opts,
		oci.WithRlimit(&specs.POSIXRlimit{Type: "RLIMIT_NOFILE", Hard: 1048576, Soft: 1048576}),
		oci.WithRlimit(&specs.POSIXRlimit{Type: "RLIMIT_NPROC", Hard: ^uint64(0), Soft: ^uint64(0)}),
		// containerd's default spec sets no_new_privs, which every guest
		// process inherits, so GuestUser's sudo could never gain root (D-03).
		// The VM boundary, not this flag, is what isolates the host.
		withNewPrivileges)
}

func withNewPrivileges(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
	if s.Process == nil {
		s.Process = &specs.Process{}
	}
	s.Process.NoNewPrivileges = false
	return nil
}

// StartVM creates the containerd container and starts the task.
func (h *Host) StartVM(ctx context.Context, spec VMSpec) error {
	ctx = h.ns(ctx)
	image, err := h.client.GetImage(ctx, h.cfg.GuestImage)
	if err != nil {
		return fmt.Errorf("runtime: guest image: %w", err)
	}
	c, err := h.client.NewContainer(ctx, spec.VMID,
		containerd.WithImage(image),
		containerd.WithNewSnapshot(spec.VMID+"-snap", image),
		containerd.WithRuntime(KataRuntime, &runtimeoptions.Options{ConfigPath: h.cfg.KataConfig}),
		containerd.WithNewSpec(SpecOpts(spec, image)...),
	)
	if err != nil {
		return fmt.Errorf("runtime: new container: %w", err)
	}
	creator := cio.NullIO
	if spec.ConsoleLog != "" {
		// The guest entrypoint logs why it gave up (a disk that will not
		// mount, dockerd that never starts) to stderr; without this, a VM
		// that dies before sshd leaves nothing behind.
		creator = cio.LogFile(spec.ConsoleLog)
	}
	task, err := c.NewTask(ctx, creator)
	if err != nil {
		return fmt.Errorf("runtime: new task: %w", err)
	}
	if err := task.Start(ctx); err != nil {
		return fmt.Errorf("runtime: start: %w", err)
	}
	return nil
}

// StopVM kills and deletes the task and container.
func (h *Host) StopVM(ctx context.Context, vmID string, grace time.Duration) error {
	ctx = h.ns(ctx)
	c, err := h.client.LoadContainer(ctx, vmID)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if task, err := c.Task(ctx, nil); err == nil {
		exit, werr := task.Wait(ctx)
		if werr == nil {
			_ = task.Kill(ctx, syscall.SIGTERM)
			select {
			case <-exit:
			case <-time.After(grace):
				_ = task.Kill(ctx, syscall.SIGKILL, containerd.WithKillAll)
				select {
				case <-exit:
				case <-time.After(30 * time.Second):
				}
			}
		}
		if _, err := task.Delete(ctx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
			return fmt.Errorf("runtime: delete task: %w", err)
		}
	} else if !errdefs.IsNotFound(err) {
		return err
	}
	if err := c.Delete(ctx, containerd.WithSnapshotCleanup); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("runtime: delete container: %w", err)
	}
	return nil
}

// VMRunning reports whether the task is running.
func (h *Host) VMRunning(ctx context.Context, vmID string) (bool, error) {
	ctx = h.ns(ctx)
	c, err := h.client.LoadContainer(ctx, vmID)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	task, err := c.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	st, err := task.Status(ctx)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return st.Status == containerd.Running, nil
}

// VMs lists container IDs in the namespace.
func (h *Host) VMs(ctx context.Context) ([]string, error) {
	cs, err := h.client.Containers(h.ns(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.ID())
	}
	return out, nil
}

func mounted(dir string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return true // unknown: be safe
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) > 4 && (f[4] == dir || strings.HasPrefix(f[4], dir+"/")) {
			return true
		}
	}
	return false
}

// RemoveLeftovers removes a dead VM's per-ID state.
func (h *Host) RemoveLeftovers(ctx context.Context, vmID string) error {
	p := h.cfg.Paths
	var errs []error
	for _, dir := range []string{filepath.Join(p.KataVM, vmID), filepath.Join(p.KataSandboxes, vmID), filepath.Join(p.TaskDir, vmID)} {
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	shared := filepath.Join(p.KataShared, vmID)
	if !mounted(shared) {
		if err := os.RemoveAll(shared); err != nil {
			errs = append(errs, err)
		}
	}
	if err := os.Remove(filepath.Join(p.Cgroup, "kata_"+vmID)); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.EBUSY) {
		errs = append(errs, err)
	}
	if err := h.removeDeadShimSockets(vmID); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// removeDeadShimSockets removes this VM's shim sockets from the shared shim
// directory once nothing listens on them. The shim names its socket
// sha256(<containerd address>/<namespace>/<id>) (containerd pkg/shim
// CreateSocketAddress), plus a "/debug" variant.
func (h *Host) removeDeadShimSockets(vmID string) error {
	listening, err := listeningUnixSockets()
	if err != nil {
		return err
	}
	for _, name := range ShimSocketNames(h.cfg.ContainerdSocket, vmID) {
		path := filepath.Join(h.cfg.Paths.ShimSockets, name)
		if listening[path] {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ShimSocketNames are the socket file names the Kata shim uses for vmID.
func ShimSocketNames(containerdSocket, vmID string) []string {
	base := filepath.Join(containerdSocket, Namespace, vmID)
	a := sha256.Sum256([]byte(base))
	b := sha256.Sum256([]byte(filepath.Join(base, "debug")))
	return []string{hex.EncodeToString(a[:]), hex.EncodeToString(b[:])}
}

func listeningUnixSockets() (map[string]bool, error) {
	data, err := os.ReadFile("/proc/net/unix")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) >= 8 {
			out[f[7]] = true
		}
	}
	return out, nil
}

// PeakMemory reads memory.peak of kata_<vm id>.
func (h *Host) PeakMemory(vmID string) (int64, error) {
	data, err := os.ReadFile(filepath.Join(h.cfg.Paths.Cgroup, "kata_"+vmID, "memory.peak"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
}

// WaitSSH polls ip:22 every 500 ms, and gives up at once when the VM's
// task stops running (a guest that dies at boot must not cost the whole
// boot timeout).
func (h *Host) WaitSSH(ctx context.Context, vmID, ip string, timeout time.Duration) error {
	return WaitTCP(ctx, net.JoinHostPort(ip, "22"), timeout, func(ctx context.Context) error {
		running, err := h.VMRunning(ctx, vmID)
		if err != nil {
			return nil // unknown: keep waiting, the timeout still applies
		}
		if !running {
			return fmt.Errorf("runtime: VM %s stopped before sshd accepted", vmID)
		}
		return nil
	})
}

// WaitTCP polls addr every 500 ms until it accepts or timeout passes. A
// non-nil alive check runs after each refused dial; its error ends the wait.
func WaitTCP(ctx context.Context, addr string, timeout time.Duration, alive func(context.Context) error) error {
	deadline := time.Now().Add(timeout)
	for {
		d := net.Dialer{Timeout: time.Second}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			conn.Close()
			return nil
		}
		if alive != nil {
			if aerr := alive(ctx); aerr != nil {
				return aerr
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("runtime: %s not accepting after %s: %w", addr, timeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// PullImage pulls and unpacks the guest image.
func (h *Host) PullImage(ctx context.Context) error {
	_, err := h.client.Pull(h.ns(ctx), h.cfg.GuestImage, containerd.WithPullUnpack)
	if err != nil {
		return fmt.Errorf("runtime: pull %s: %w", h.cfg.GuestImage, err)
	}
	return nil
}

// EnableMemoryController writes +memory to the ontzi cgroup's
// subtree_control, creating the cgroup if missing (U3).
func EnableMemoryController(cgroup string) error {
	if err := os.MkdirAll(cgroup, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cgroup, "cgroup.subtree_control"), []byte("+memory"), 0)
}
