//go:build !windows

package host

import "testing"

// sparse is the Windows arm's (sparse_windows_test.go): a length set on a file reserves nothing
// on the filesystems the tests run on elsewhere.
func sparse(*testing.T, string) {}
