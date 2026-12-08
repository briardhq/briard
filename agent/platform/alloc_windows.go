package platform

import (
	"path/filepath"
	"strings"
	"sync"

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

// reserveForCopy reserves the bytes of a disk's copy without writing them: the trade allocate
// refuses, made here because nothing reads the copy before QEMU has written every byte of it.
// SetFileValidData moves the file's valid-data length to its end, so the clusters are the file's
// and no write into them waits on NTFS zero-filling a gap; until the copy reaches them they read
// as whatever the drive last held there, which the guest never sees (it reads the old file until
// the switch, and a copy that does not finish is deleted) and which only SYSTEM and the
// Administrators can read meanwhile. Where it is refused (the agent's token without the
// privilege, a drive whose file system keeps no valid-data length), the zeros are written.
func reserveForCopy(ctx context.Context, f *os.File, size int64) error {
	if err := f.Truncate(size); err != nil {
		return err
	}
	if manageVolume() == nil && windows.SetFileValidData(windows.Handle(f.Fd()), size) == nil {
		return nil
	}
	return allocate(ctx, f, 0, size)
}

// copyTargetIsZero is what a disk's copy is told of the file reserveForCopy made: not zeros, so
// QEMU writes every byte of it, the zeros too, whatever it later learns to skip.
const copyTargetIsZero = false

// beforeCopyOpen is what reserveForCopy needs before the copy's file is opened: NTFS takes the
// privilege SetFileValidData asks for from the token as it was when the handle was opened, so a
// handle opened before it was enabled is refused (measured: each agent process's first copy
// wrote its zeros, and only that one).
func beforeCopyOpen() { _ = manageVolume() }

// manageVolume enables SE_MANAGE_VOLUME_NAME in the agent's token, once: SetFileValidData refuses
// without it, and LocalSystem holds it disabled. An error here only means the zeros get written.
var manageVolume = sync.OnceValue(func() error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr("SeManageVolumePrivilege"), &luid); err != nil {
		return err
	}
	tp := windows.Tokenprivileges{PrivilegeCount: 1}
	tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
	return windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil)
})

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
