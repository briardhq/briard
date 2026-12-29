package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestPlaceWaitsForAFileHeldOpen holds a file under the directory open, as an antivirus reading it
// does. The plain rename is the control: Windows must refuse it, or the wait proves nothing.
func TestPlaceWaitsForAFileHeldOpen(t *testing.T) {
	dir := t.TempDir()
	tmp, dest := filepath.Join(dir, "tmp"), filepath.Join(dir, "dest")
	file := filepath.Join(tmp, "image")
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	hold := func() windows.Handle {
		p, err := windows.UTF16PtrFromString(file)
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.CreateFile(p, windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	h := hold()
	if err := os.Rename(tmp, dest); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("a rename with a file held open answered %v; want a refusal place tries again", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := place(ctx, tmp, dest); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("place, cancelled while it waited, answered %v; want the refusal", err)
	}

	time.AfterFunc(1200*time.Millisecond, func() { windows.CloseHandle(h) })
	if err := place(context.Background(), tmp, dest); err != nil {
		t.Fatalf("place gave up on a file let go after 1.2 s: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "image")); err != nil {
		t.Fatal(err)
	}
}
