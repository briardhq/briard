package outbox

import (
	"context"
	"fmt"
	"os"
	"syscall"
)

// Watch rings once for every batch of messages that arrive in dir, until ctx ends. A message
// arrives by its rename (Put), so the rename is the one event watched. ring must not block: a
// ring that finds one already waiting is that one.
func Watch(ctx context.Context, dir string, ring func()) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return fmt.Errorf("outbox: inotify: %w", err)
	}
	if _, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_MOVED_TO); err != nil {
		syscall.Close(fd)
		return fmt.Errorf("outbox: watch %s: %w", dir, err)
	}
	// Non-blocking, so the runtime's poller waits on it and a Close ends the Read.
	f := os.NewFile(uintptr(fd), "inotify")
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		f.Close()
	}()
	buf := make([]byte, 64<<10)
	for {
		if _, err := f.Read(buf); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("outbox: inotify: %w", err)
		}
		ring()
	}
}
