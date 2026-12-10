//go:build !linux

package main

import "syscall"

// detached is nothing off Linux, where no guest runs; the guest agent builds there only for
// the cross-build's sake.
func detached() *syscall.SysProcAttr { return nil }
