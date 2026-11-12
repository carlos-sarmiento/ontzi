package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The clone and extent ioctls are not exported by x/sys/unix, so they are
// spelled out here (docs/warm-disks.md: clone with FICLONE, count a copy by
// the extents FIEMAP does not flag shared).
const (
	// ficloneIoctl is FS_IOC_FICLONE, _IOW(0x94, 9, int).
	ficloneIoctl = 0x40049409
	// fiemapIoctl is FS_IOC_FIEMAP, _IOWR('f', 11, struct fiemap). It is in
	// the 'f' group, not FICLONE's 0x94: the wrong group gets ENOTTY, and
	// UnsharedBytes would silently count every copy at its allocated size.
	fiemapIoctl = 0xc020660b

	fiemapExtentLast   = 0x0001
	fiemapExtentShared = 0x2000

	// fiemapExtentsPerCall bounds one FIEMAP buffer.
	fiemapExtentsPerCall = 256
)

// fiemap is struct fiemap; fiemapExtent is struct fiemap_extent. They are
// laid out as the kernel expects so one buffer can be handed to the ioctl.
type fiemap struct {
	Start         uint64
	Length        uint64
	Flags         uint32
	MappedExtents uint32
	ExtentCount   uint32
	Reserved      uint32
}

type fiemapExtent struct {
	Logical   uint64
	Physical  uint64
	Length    uint64
	Reserved1 uint64
	Reserved2 uint64
	Flags     uint32
	Reserved  [3]uint32
}

type fiemapBuf struct {
	hdr fiemap
	ext [fiemapExtentsPerCall]fiemapExtent
}

// CloneFile makes dst a copy of src. FICLONE is instant on XFS with reflink
// and shares every extent; a filesystem that refuses it (EOPNOTSUPP, EINVAL,
// EXDEV) gets a sparse copy instead, whose holes stay holes. dst must not
// exist: a caller that retries names a fresh path or removes it first.
func (h *Host) CloneFile(ctx context.Context, src, dst string) (bool, error) {
	s, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer s.Close()
	d, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	ok := false
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, d.Fd(), ficloneIoctl, uintptr(s.Fd()))
	if errno == 0 {
		ok = true
	} else if !errors.Is(errno, unix.EOPNOTSUPP) && !errors.Is(errno, unix.ENOTSUP) && !errors.Is(errno, unix.EINVAL) && !errors.Is(errno, unix.EXDEV) && !errors.Is(errno, unix.EPERM) {
		d.Close()
		os.Remove(dst)
		return false, errno
	} else if err := ctx.Err(); err != nil {
		d.Close()
		os.Remove(dst)
		return false, err
	} else if err := sparseCopy(s, d); err != nil {
		d.Close()
		os.Remove(dst)
		return false, err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return ok, err
	}
	return ok, d.Close()
}

// sparseCopy copies src to dst a data extent at a time, so unwritten regions
// stay holes and dst keeps the shape of a thin-provisioned image.
func sparseCopy(s *os.File, d *os.File) error {
	size, err := s.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if err := d.Truncate(size); err != nil {
		return err
	}
	if _, err := s.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var off int64
	for off < size {
		data, err := unix.Seek(int(s.Fd()), off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return nil // no more data: the rest of the file is a hole
		}
		if err != nil {
			return err
		}
		hole, err := unix.Seek(int(s.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		if hole > size || hole <= data {
			hole = size
		}
		if _, err := s.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := d.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(d, s, hole-data); err != nil {
			return err
		}
		off = hole
	}
	return nil
}

// UnsharedBytes sums the extents FIEMAP does not flag FIEMAP_EXTENT_SHARED,
// which is what a copy costs the container disk pool: near nothing until its
// VM writes. A filesystem without FIEMAP reports the allocated size, so the
// count never under-reports.
func (h *Host) UnsharedBytes(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := unsharedBytes(f)
	if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM) {
		return h.DiskAllocatedBytes(path)
	}
	if err != nil {
		return 0, err
	}
	return n, nil
}

func unsharedBytes(f *os.File) (int64, error) {
	var (
		total int64
		start uint64
	)
	for {
		var buf fiemapBuf
		buf.hdr = fiemap{Start: start, Length: ^uint64(0), ExtentCount: fiemapExtentsPerCall}
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), fiemapIoctl, uintptr(unsafe.Pointer(&buf.hdr)))
		if errno != 0 {
			return 0, errno
		}
		n := int(buf.hdr.MappedExtents)
		if n == 0 {
			return total, nil
		}
		if n > fiemapExtentsPerCall {
			n = fiemapExtentsPerCall
		}
		for i := 0; i < n; i++ {
			ext := buf.ext[i]
			if ext.Flags&fiemapExtentShared == 0 {
				total += int64(ext.Length)
			}
			start = ext.Logical + ext.Length
		}
		if buf.ext[n-1].Flags&fiemapExtentLast != 0 {
			return total, nil
		}
	}
}

// Fsck replays a working image's journal and repairs what it can (e2fsck -p)
// before a fill is sealed. Exit 0 (clean) and 1 (errors corrected) are both
// success; anything else means the image cannot be trusted and the fill is
// discarded instead.
func (h *Host) Fsck(ctx context.Context, path string) error {
	cmd := exec.CommandContext(ctx, "e2fsck", "-p", path)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err == nil {
		return nil
	}
	// -p exits 1 when it corrected something: the journal was replayed and the
	// image is as good as a clean one. Any other status means it cannot be
	// trusted, and the caller discards the fill instead.
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return nil
	}
	return fmt.Errorf("e2fsck -p %s: %v: %s", path, err, strings.TrimSpace(errb.String()))
}
