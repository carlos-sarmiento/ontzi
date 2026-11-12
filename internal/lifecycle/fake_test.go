package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/carlos-sarmiento/ontzi/internal/runtime"
)

// fakeRuntime simulates the host: disks are directories standing in for the
// mounted filesystem, loop devices are names.
type fakeRuntime struct {
	mu         sync.Mutex
	loops      map[string]string // dev -> backing file
	mounts     map[string]string // dir -> dev
	vms        map[string]bool   // vm id -> running
	netns      map[string]bool
	started    []runtime.VMSpec
	nextLoop   int
	nextIP     int
	free       int64
	failBoot   bool
	failDetach error
	onStart    func(spec runtime.VMSpec) // runs inside StartVM
	// Warm disks. onCreateDisk blocks inside CreateDisk (a test claims the
	// disk there to make a concurrent fill lose its race); cloneSparse makes
	// every clone take the sparse-copy path; unshared overrides a file's
	// unshared byte count; fsckErr fails the next e2fsck.
	onCreateDisk  func(path string)
	cloneSparse   bool
	failDetachFor map[string]bool // paths whose detach fails
	clones        map[string]bool // dst -> reflinked
	unshared      map[string]int64
	unsharedCalls int
	fsckErr       error
	fscked        []string
}

func newFake() *fakeRuntime {
	return &fakeRuntime{loops: map[string]string{}, mounts: map[string]string{}, vms: map[string]bool{}, netns: map[string]bool{},
		clones: map[string]bool{}, unshared: map[string]int64{}, free: 1 << 50}
}

// diskFS is the directory standing in for a disk image's filesystem.
func diskFS(path string) string { return path + ".fs" }

func (f *fakeRuntime) CreateDisk(_ context.Context, path string, _ int) error {
	f.mu.Lock()
	hook := f.onCreateDisk
	f.mu.Unlock()
	if hook != nil {
		hook(path)
	}
	if err := os.WriteFile(path, []byte("disk"), 0o600); err != nil {
		return err
	}
	return os.MkdirAll(diskFS(path), 0o755)
}

func (f *fakeRuntime) AttachLoop(_ context.Context, path string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextLoop++
	dev := fmt.Sprintf("/dev/loop%d", f.nextLoop)
	f.loops[dev] = path
	return dev, nil
}

func (f *fakeRuntime) DetachLoop(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDetach != nil {
		return f.failDetach
	}
	if f.failDetachFor[path] {
		return fmt.Errorf("losetup -d %s: device busy", path)
	}
	for d, b := range f.loops {
		if b == path {
			delete(f.loops, d)
		}
	}
	return nil
}

func (f *fakeRuntime) LoopDevices(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.loops {
		out[k] = v
	}
	return out, nil
}

// mount makes dir a symlink to the backing directory.
func (f *fakeRuntime) mount(dev, dir string) error {
	f.mu.Lock()
	back := f.loops[dev]
	f.mu.Unlock()
	if back == "" {
		return fmt.Errorf("no loop %s", dev)
	}
	os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	f.mu.Lock()
	f.mounts[dir] = dev
	f.mu.Unlock()
	return os.Symlink(diskFS(back), dir)
}

func (f *fakeRuntime) MountRO(_ context.Context, dev, dir string) error { return f.mount(dev, dir) }
func (f *fakeRuntime) MountRW(_ context.Context, dev, dir string) error { return f.mount(dev, dir) }
func (f *fakeRuntime) Unmount(_ context.Context, dir string) error {
	f.mu.Lock()
	delete(f.mounts, dir)
	f.mu.Unlock()
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return os.Remove(dir)
	}
	return nil
}
func (f *fakeRuntime) DiskAllocatedBytes(path string) (int64, error) {
	if _, err := os.Stat(path); err != nil {
		return 0, err
	}
	return 1 << 20, nil
}
func (f *fakeRuntime) FreeBytes(string) (int64, error) { return f.free, nil }

// CloneFile copies the image and the directory that stands in for its
// filesystem. cloneSparse stands in for a filesystem that refuses FICLONE.
func (f *fakeRuntime) CloneFile(_ context.Context, src, dst string) (bool, error) {
	b, err := os.ReadFile(src)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		return false, err
	}
	if err := copyTree(diskFS(src), diskFS(dst)); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reflink := !f.cloneSparse
	f.clones[dst] = reflink
	return reflink, nil
}

// cloneResult reports whether dst was cloned by reflink (false: sparse copy).
func (f *fakeRuntime) cloneResult(dst string) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.clones[dst]
	return r, ok
}

// UnsharedBytes is the file's size, so a fresh copy of a small image counts
// near nothing; unshared overrides it (tests simulate a VM that wrote data).
func (f *fakeRuntime) UnsharedBytes(path string) (int64, error) {
	f.mu.Lock()
	f.unsharedCalls++
	ov, ok := f.unshared[path]
	f.mu.Unlock()
	if ok {
		return ov, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func (f *fakeRuntime) Fsck(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fscked = append(f.fscked, path)
	return f.fsckErr
}

// fsckPath reports whether e2fsck ran on path.
func (f *fakeRuntime) fsckPath(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.fscked {
		if p == path {
			return true
		}
	}
	return false
}

// copyTree copies a stand-in filesystem directory, if it exists.
func copyTree(src, dst string) error {
	entries, err := os.ReadDir(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeRuntime) SetupNetwork(_ context.Context, vmID string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.netns[vmID] = true
	f.nextIP++
	return fmt.Sprintf("10.88.0.%d", f.nextIP+1), "/var/run/netns/ontzi-" + vmID, nil
}
func (f *fakeRuntime) TeardownNetwork(_ context.Context, vmID string) error {
	f.mu.Lock()
	delete(f.netns, vmID)
	f.mu.Unlock()
	return nil
}
func (f *fakeRuntime) NetNamespaces(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.netns {
		out = append(out, k)
	}
	return out, nil
}
func (f *fakeRuntime) StartVM(_ context.Context, spec runtime.VMSpec) error {
	f.mu.Lock()
	if _, dup := f.vms[spec.VMID]; dup {
		f.mu.Unlock()
		return fmt.Errorf("vm %s exists", spec.VMID)
	}
	f.vms[spec.VMID] = true
	f.started = append(f.started, spec)
	hook := f.onStart
	f.mu.Unlock()
	if hook != nil {
		hook(spec)
	}
	return nil
}
func (f *fakeRuntime) StopVM(_ context.Context, vmID string, _ time.Duration) error {
	f.mu.Lock()
	delete(f.vms, vmID)
	f.mu.Unlock()
	return nil
}
func (f *fakeRuntime) VMRunning(_ context.Context, vmID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.vms[vmID], nil
}
func (f *fakeRuntime) VMs(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.vms {
		out = append(out, k)
	}
	return out, nil
}
func (f *fakeRuntime) RemoveLeftovers(context.Context, string) error { return nil }
func (f *fakeRuntime) PeakMemory(string) (int64, error)              { return 123 << 20, nil }
func (f *fakeRuntime) WaitSSH(context.Context, string, string, time.Duration) error {
	if f.failBoot {
		return fmt.Errorf("boot timeout")
	}
	return nil
}
func (f *fakeRuntime) PullImage(context.Context) error { return nil }
func (f *fakeRuntime) Ping(context.Context) error      { return nil }

func (f *fakeRuntime) vmCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.vms)
}

func (f *fakeRuntime) loopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.loops)
}
