package guestagent

import (
	"fmt"
	"syscall"
)

// btrfsMagic is the filesystem type statfs reports for btrfs.
const btrfsMagic = 0x9123683e

// fsFree is the free bytes of the btrfs filesystem mounted at path. A path that is not on btrfs
// is refused: the data volume's directory with nothing mounted on it belongs to the filesystem
// under it, whose free space is not the volume's and must never be taken for it.
func fsFree(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	if uint32(st.Type) != btrfsMagic {
		return 0, fmt.Errorf("%s is not on btrfs (filesystem type %#x): the data volume is not mounted there", path, uint32(st.Type))
	}
	return int64(st.Bfree) * int64(st.Bsize), nil
}
