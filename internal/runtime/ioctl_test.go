package runtime

import (
	"testing"
	"unsafe"
)

// ioc is the kernel's _IOC encoding (asm-generic/ioctl.h).
func ioc(dir, typ, nr, size uintptr) uintptr {
	return dir<<30 | size<<16 | typ<<8 | nr
}

const (
	iocWrite = 1
	iocRead  = 2
)

// TestIoctlNumbers derives FICLONE and FS_IOC_FIEMAP from their definitions
// in linux/fs.h, so a wrong group or struct size cannot hide behind the
// ENOTTY fallback in UnsharedBytes (it once did: 0x94 instead of 'f').
func TestIoctlNumbers(t *testing.T) {
	if got, want := uintptr(ficloneIoctl), ioc(iocWrite, 0x94, 9, unsafe.Sizeof(int32(0))); got != want {
		t.Errorf("FICLONE = %#x, want %#x", got, want)
	}
	if got, want := uintptr(fiemapIoctl), ioc(iocRead|iocWrite, 'f', 11, unsafe.Sizeof(fiemap{})); got != want {
		t.Errorf("FS_IOC_FIEMAP = %#x, want %#x", got, want)
	}
	if s := unsafe.Sizeof(fiemapExtent{}); s != 56 {
		t.Errorf("struct fiemap_extent is %d bytes, want 56", s)
	}
}
