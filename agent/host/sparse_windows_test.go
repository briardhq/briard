package host

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// sparse marks the file at path sparse. NTFS reserves a file's whole length unless it is, so a
// test's stand-in disk of several GiB would take them from the machine running the tests; a
// length set on a sparse file reserves nothing, as on the filesystems Linux runs on.
func sparse(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var n uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil); err != nil {
		t.Fatalf("marking %s sparse: %v", path, err)
	}
}
