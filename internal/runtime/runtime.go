// Package runtime drives the host side of a container: its disk image and
// loop device, network namespace and CNI, and the Kata VM through ontzi's
// containerd. Everything here runs only on the build host as root.
package runtime

import (
	"context"
	"fmt"
	"time"
)

// GuestDisksFile is where a container's warm-disk list is bound read-only: one
// line per disk, device and mount path, tab separated. The guest entrypoint
// mounts each listed device after its /data binds and before dockerd.
const GuestDisksFile = "/etc/ontzi/disks"

// GuestDiskDevice is the guest device name of a container's warm-disk slot.
func GuestDiskDevice(slot int) string { return fmt.Sprintf("/dev/ontzi-disk-%d", slot) }

// GuestDisk is one warm disk attached to a VM as its own block device.
type GuestDisk struct {
	HostDevice  string // host loop device backing the image
	GuestDevice string // /dev/ontzi-disk-<slot>
	MountPath   string // where the guest entrypoint mounts it
}

// VMSpec is what create step 5 needs to start one VM.
type VMSpec struct {
	VMID           string // <container id>-<vm_seq>
	MemoryGiB      int
	CPUs           int
	LoopDevice     string      // host loop device, attached as /dev/ontzi-data
	NetNSPath      string      // /var/run/netns/ontzi-<vm id>
	AuthorizedKeys string      // host path, bind-mounted ro at GuestAuthorizedKeys
	HostKey        string      // host path, bind-mounted ro at /etc/ssh/ssh_host_ed25519_key
	ResolvConf     string      // host path, bind-mounted ro at /etc/resolv.conf
	Disks          []GuestDisk // warm disks, in slot order
	DisksList      string      // host path, bind-mounted ro at GuestDisksFile
	ConsoleLog     string      // host path the guest's stdout and stderr append to; "" discards them
}

// Runtime is the host interface the lifecycle uses. The containerd
// implementation is Host; tests use a fake.
type Runtime interface {
	// CreateDisk makes a sparse ext4 image of sizeGiB at path.
	CreateDisk(ctx context.Context, path string, sizeGiB int) error
	// AttachLoop attaches path to a free loop device and returns it.
	AttachLoop(ctx context.Context, path string) (string, error)
	// DetachLoop detaches every loop device backed by path (idempotent).
	DetachLoop(ctx context.Context, path string) error
	// LoopDevices maps each attached loop device to its backing file.
	LoopDevices(ctx context.Context) (map[string]string, error)
	// MountRO mounts dev read-only (noload) at dir; MountRW read-write.
	MountRO(ctx context.Context, dev, dir string) error
	MountRW(ctx context.Context, dev, dir string) error
	Unmount(ctx context.Context, dir string) error
	// DiskAllocatedBytes is the allocated (du) size of a file.
	DiskAllocatedBytes(path string) (int64, error)
	// UnsharedBytes is the bytes of path that FIEMAP does not flag shared: a
	// fresh copy of a large sealed image counts near 0 and grows with what its
	// VM writes. It is what copies count against the container disk pool by.
	UnsharedBytes(path string) (int64, error)
	// CloneFile makes dst a copy of src, preferring an instant reflink
	// (ioctl FICLONE). reflink is false when the filesystem refused it and a
	// sparse copy was made instead.
	CloneFile(ctx context.Context, src, dst string) (reflink bool, err error)
	// Fsck replays an image's journal and fixes what it can (e2fsck -p).
	// Exit 0 (clean) and 1 (errors corrected) are success; anything else is
	// an error, and the fill must then be discarded.
	Fsck(ctx context.Context, path string) error
	// FreeBytes is the free space of the filesystem holding path.
	FreeBytes(path string) (int64, error)

	// SetupNetwork creates netns ontzi-<vm id>, runs CNI ADD and returns the IP.
	SetupNetwork(ctx context.Context, vmID string) (ip string, netnsPath string, err error)
	// TeardownNetwork runs CNI DEL and deletes the namespace (idempotent).
	TeardownNetwork(ctx context.Context, vmID string) error
	// NetNamespaces lists the VM IDs of existing ontzi-* namespaces.
	NetNamespaces(ctx context.Context) ([]string, error)

	// StartVM creates the containerd container and starts its task.
	StartVM(ctx context.Context, spec VMSpec) error
	// StopVM kills the task (SIGTERM, then SIGKILL after grace), deletes the
	// task and container (idempotent).
	StopVM(ctx context.Context, vmID string, grace time.Duration) error
	// VMRunning reports whether the VM's task is running.
	VMRunning(ctx context.Context, vmID string) (bool, error)
	// VMs lists every containerd container ID in ontzi's namespace.
	VMs(ctx context.Context) ([]string, error)
	// RemoveLeftovers removes the VM's Kata state, task dir, empty cgroup
	// and dead shim socket (idempotent; skips a mounted sandbox dir).
	RemoveLeftovers(ctx context.Context, vmID string) error
	// PeakMemory reads the VM's QEMU cgroup memory.peak (0 if absent).
	PeakMemory(vmID string) (int64, error)
	// WaitSSH waits until ip:22 accepts TCP, the VM's task stops running,
	// or the timeout ends.
	WaitSSH(ctx context.Context, vmID, ip string, timeout time.Duration) error
	// PullImage pulls the guest image into ontzi's namespace.
	PullImage(ctx context.Context) error
	// Ping checks containerd.
	Ping(ctx context.Context) error
}
