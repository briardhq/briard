package main

import "syscall"

// detached starts a child in a session of its own, so nothing that ends this process's session
// reaches it.
func detached() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
