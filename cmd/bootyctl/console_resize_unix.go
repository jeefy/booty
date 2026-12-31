//go:build !windows

package main

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"
)

// watchResize forwards terminal size changes (SIGWINCH) until stop.
func watchResize(fd int, send func(cols, rows int)) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ch:
				if c, r, err := term.GetSize(fd); err == nil {
					send(c, r)
				}
			}
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}
