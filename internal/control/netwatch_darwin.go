//go:build darwin

package control

import (
	"context"
	"os"
	"syscall"
	"time"
)

func platformNetworkEvents(ctx context.Context) <-chan struct{} {
	fd, err := syscall.Socket(syscall.AF_ROUTE, syscall.SOCK_RAW, 0)
	if err != nil {
		return nil
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil
	}
	f := os.NewFile(uintptr(fd), "af_route")
	if f == nil {
		_ = syscall.Close(fd)
		return nil
	}

	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		defer f.Close()

		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				_ = f.SetReadDeadline(time.Now())
				_ = f.Close()
			case <-done:
			}
		}()

		buf := make([]byte, 4096)
		for {
			if ctx.Err() != nil {
				return
			}
			if _, err := f.Read(buf); err != nil {
				return
			}
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}()
	return ch
}
