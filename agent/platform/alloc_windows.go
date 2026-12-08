package platform

import (
	"path/filepath"
	"strings"

	"context"
	"golang.org/x/sys/windows"
	"io"
	"os"
)

// allocate reserves the bytes of f from `from` up to `size`: the Windows arm, and deliberately the
// slow one.
//
// SetEndOfFile alone reserves the clusters with no privilege, and reads past the file's valid-data
// length return zeros, but the saving is only deferred: NTFS keeps that length, and a write past it
// zero-fills the gap first, synchronously, inside qemu's write. That is the first bring-up's mkfs,
// which scatters its backup superblocks over the whole state disk, and on the data volume a stall
// as long as the gap whenever the filesystem allocates further out, under a running app. Moving the
// length up front (SetFileValidData) needs SE_MANAGE_VOLUME_NAME because it exposes whatever was
// previously on the disk; a briard host is somebody's desktop, and that trade is not worth making.
//
// So this writes the zeros once, before the guest exists: the answer the Linux arm falls back to on
// a filesystem without fallocate. A first install calls it beside its download, where nothing
// waits on it (earlyFill, in agent/host); at the agent's own first start, the household does.
func allocate(ctx context.Context, f *os.File, from, size int64) error {
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.CopyN(f, zeroReader{ctx}, size-from); err != nil {
		return err
	}
	return f.Sync()
}

// setNoCOW is the Windows arm of SetNoCOW: NTFS does not copy on write, so there is nothing to set.
func setNoCOW(string) error { return nil }

// diskCache is `writeback` on Windows, because the Linux answer does not open: with cache.direct on
// (`none`, `directsync`) the Windows qemu reads the image unbuffered and refuses a good qcow2 as
// "not in qcow2 format" (measured on the shipped bundle). Guest flushes are honoured in writeback
// too, so what this costs is the host's second copy of the bytes, not durability.
const diskCache = "writeback"

// RemoteFS reports whether path is on a network share (a UNC path, or a drive Windows says is
// remote): a disk there stalls the VM whenever the network does. false when it cannot be read.
func RemoteFS(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	vol := filepath.VolumeName(path)
	if vol == "" {
		return false
	}
	root, err := windows.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(root) == windows.DRIVE_REMOTE
}
