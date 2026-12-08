package platform

import (
	"context"
	"io"
	"os"
	"syscall"
	"unsafe"
)

// allocate reserves the bytes of f from `from` up to `size`: the Linux arm of the one seam in
// alloc.go.
//
// fallocate(2) is the fast path: it reserves extents in the filesystem's allocator and writes no
// data, so a 4 GiB volume costs milliseconds. Filesystems without it (older ext, several network
// ones) say so with ENOTSUP/EOPNOTSUPP rather than lying, and the fallback writes the bytes: slow
// and correct.
//
// ⚠️ The fallback must actually write. Truncate would return instantly and leave a sparse file,
// precisely the state AllocateThick exists to prevent: the space unreserved, and the failure
// arriving later, under a replicated filesystem, as ENOSPC mid-write.
func allocate(ctx context.Context, f *os.File, from, size int64) error {
	err := syscall.Fallocate(int(f.Fd()), 0, from, size-from)
	if err == nil {
		return nil
	}
	if err != syscall.ENOTSUP && err != syscall.EOPNOTSUPP {
		return err
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.CopyN(f, zeroReader{ctx}, size-from); err != nil {
		return err
	}
	return f.Sync()
}

// reserveForCopy is allocate: fallocate reserves without writing and its extents read as zeros,
// so nothing is exposed and the copy may skip what it knows is zero (copyTargetIsZero).
func reserveForCopy(ctx context.Context, f *os.File, size int64) error {
	return allocate(ctx, f, 0, size)
}

// copyTargetIsZero is what a disk's copy is told of the file reserveForCopy made: it reads as
// zeros, so QEMU writes nothing to make it so and skips what the disk holds as zeros.
const copyTargetIsZero = true

// beforeCopyOpen has nothing to prepare: fallocate needs no privilege.
func beforeCopyOpen() {}

// The flag bits of FS_IOC_GETFLAGS / FS_IOC_SETFLAGS (linux/fs.h), for the one flag we set.
const (
	fsIocGetFlags = 0x80086601
	fsIocSetFlags = 0x40086602
	fsNoCOWFlag   = 0x00800000
)

// setNoCOW marks dir NOCOW (`chattr +C`) where the filesystem has the flag, so the disks created
// in it afterwards inherit it. The Linux arm; see SetNoCOW. A filesystem without the flag (ext4,
// XFS: they never copy on write) answers ENOTTY/EOPNOTSUPP/EINVAL, which is not an error here.
func setNoCOW(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	var flags int32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, d.Fd(), fsIocGetFlags, uintptr(unsafe.Pointer(&flags))); e != 0 {
		return ignoreNoFlags(e)
	}
	if flags&fsNoCOWFlag != 0 {
		return nil
	}
	flags |= fsNoCOWFlag
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, d.Fd(), fsIocSetFlags, uintptr(unsafe.Pointer(&flags))); e != 0 {
		return ignoreNoFlags(e)
	}
	return nil
}

func ignoreNoFlags(e syscall.Errno) error {
	if e == syscall.ENOTTY || e == syscall.EOPNOTSUPP || e == syscall.EINVAL {
		return nil
	}
	return e
}

// diskCache is every guest disk's qemu cache mode. `none` is O_DIRECT: the guest keeps a page cache
// of its own, so the host's would be a second copy of the same bytes, paid out of RAM a small board
// does not have, and guest flushes are honoured either way.
const diskCache = "none"

// RemoteFS reports whether path is on a network filesystem (NFS, SMB, Ceph, AFS): a disk there
// stalls the VM whenever the network does. false when it cannot be read: the caller refuses on a
// positive answer only.
func RemoteFS(path string) bool {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil {
		return false
	}
	switch uint32(s.Type) {
	case 0x6969, 0x517B, 0xFF534D42, 0xFE534D42, 0x00C36400, 0x5346414F:
		return true
	}
	return false
}
