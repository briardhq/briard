//go:build !windows

package main

import (
	"fmt"
	"os"
)

// Linux gives the guest macvtap children; there is nothing here to run.
func main() {
	fmt.Fprintln(os.Stderr, "briard-ndis runs on Windows only")
	os.Exit(1)
}
