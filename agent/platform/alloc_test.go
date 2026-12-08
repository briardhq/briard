package platform

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The data volume is the one file in this product whose contents cannot be rebuilt from anywhere,
// so the allocator's two dangerous properties are asserted directly: it reserves what it says, and
// it never writes over something that is already there.

// Thick means the space is reserved, not merely declared. A sparse file passes a size check and
// fails months later as ENOSPC under a replicated filesystem, so the assertion is the blocks on
// disk, not the size. A move's copy is reserved by AllocateForCopy, without its zeros where that
// is possible, and is held to the same.
func TestAllocateThickReservesTheSpace(t *testing.T) {
	for name, alloc := range map[string]func(context.Context, string, int64) error{"AllocateThick": AllocateThick, "AllocateForCopy": AllocateForCopy} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.img")
			const size = 8 << 20 // 8 MiB: enough to be several blocks, small enough to be instant
			if err := alloc(t.Context(), path, size); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Size() != size {
				t.Errorf("size = %d, want %d", fi.Size(), size)
			}
			if perm := fi.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 { // no Unix modes on Windows
				t.Errorf("mode = %04o, want 0600 -- the household's app data is root's business", perm)
			}
			if blocks := allocatedBytes(t, path); blocks < size {
				t.Errorf("only %d bytes are actually allocated of %d -- the volume is SPARSE, which is the "+
					"state this function exists to prevent", blocks, size)
			}
		})
	}
}

// ⚠️ The destructive case: a data volume already there is never written over, and the guard must
// hold for "present but unstat-able" too, which is why the publish itself (a hard link) is the
// proof of absence rather than a check before it. Here the file is present and readable, the case
// a stat would catch; the link is what makes the unreadable one safe as well.
func TestAllocateThickNeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.img")
	body := []byte("a household's app data")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AllocateThick(t.Context(), path, 8<<20); err != nil {
		t.Fatalf("AllocateThick over an existing volume: %v, want it to leave the disk alone", err)
	}
	// Compared by size first. An overwrite makes this file the whole allocation, and a %q of eight
	// million zero bytes is a failure message nobody can read.
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != int64(len(body)) {
		t.Fatalf("the existing data volume was rewritten: %d bytes now, want its original %d (%v)",
			fi.Size(), len(body), err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(body) {
		t.Fatalf("the existing data volume's contents changed: %q (%v)", got, err)
	}
}

// An allocation interrupted where no error path runs (a watchdog, a power cut) must not leave a
// volume the next start takes as made: the short ".partial" is discarded and the volume made whole.
// Allocated at path itself instead, this is a short disk under the guest, with no error.
func TestAllocateThickDiscardsAnInterruptedAllocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.img")
	if err := os.WriteFile(path+".partial", make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	const size = 8 << 20
	if err := AllocateThick(t.Context(), path, size); err != nil {
		t.Fatalf("AllocateThick after an interrupted allocation: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != size {
		t.Fatalf("the volume is not %d bytes (%v) -- the interrupted allocation was published", size, err)
	}
	if _, err := os.Lstat(path + ".partial"); !os.IsNotExist(err) {
		t.Errorf("the allocation name is still there (%v)", err)
	}
}

// A publish interrupted between its link and its last step leaves the ".partial" as a second name
// of the finished volume. The next start drops the name and leaves the volume alone.
func TestAllocateThickDropsTheSecondNameOfAMadeVolume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.img")
	body := []byte("a household's app data")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, path+".partial"); err != nil {
		t.Fatal(err)
	}
	if err := AllocateThick(t.Context(), path, 8<<20); err != nil {
		t.Fatalf("AllocateThick: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(body) {
		t.Fatalf("the volume changed: %d bytes (%v)", len(got), err)
	}
	if _, err := os.Lstat(path + ".partial"); !os.IsNotExist(err) {
		t.Errorf("the second name is still there (%v)", err)
	}
}

// Growing is the one change a disk that exists may undergo, and it carries both properties above:
// the new range is reserved (blocks, not a size), and what was already in the file is untouched.
func TestExtendThickReservesTheNewRangeAndKeepsTheOld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.img")
	const before, after = 4 << 20, 12 << 20
	if err := AllocateThick(t.Context(), path, before); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("formatted, with the guest's storage in it")
	if _, err := f.WriteAt(body, 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := ExtendThick(path, after); err != nil {
		t.Fatalf("ExtendThick: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Size() != after {
		t.Errorf("size = %d, want %d", fi.Size(), after)
	}
	if got := allocatedBytes(t, path); got < after {
		t.Errorf("only %d of %d bytes are allocated -- the grown range is sparse, so the host was "+
			"not charged for it and the guest can still meet ENOSPC underneath it", got, after)
	}
	got := make([]byte, len(body))
	r, _ := os.Open(path)
	defer r.Close()
	if _, err := r.ReadAt(got, 0); err != nil || string(got) != string(body) {
		t.Errorf("the disk's existing contents changed: %q", got)
	}
}

// A grow never shrinks and never creates: a smaller target is a no-op, and a missing disk is an
// error rather than a fresh file.
func TestExtendThickNeverShrinksOrCreates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.img")
	if err := ExtendThick(path, 1<<20); err == nil {
		t.Error("ExtendThick created a disk that did not exist")
	}
	if err := AllocateThick(t.Context(), path, 8<<20); err != nil {
		t.Fatal(err)
	}
	if err := ExtendThick(path, 4<<20); err != nil {
		t.Fatalf("ExtendThick to a smaller size: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Size() != 8<<20 {
		t.Errorf("size = %d after a smaller target, want the original %d", fi.Size(), 8<<20)
	}
}

// allocatedBytes is what the filesystem has actually committed, which is the only way to tell a
// thick file from a sparse one of the same size.
func allocatedBytes(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return statBlocks(t, fi)
}
