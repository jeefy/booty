package exec

import (
	"context"
	"fmt"
	"io"
)

// SplitRunner runs the commands named in Paths from the agent's own image
// and every other command on the host. The agent image ships
// smartmontools, so SMART works on hosts that have no smartctl (Bluefin
// Server). The agent DaemonSet mounts the host's /dev at /dev, so
// /dev/disk/by-id links resolve in the container as they do on the host;
// smartctl only detects device types under /dev.
type SplitRunner struct {
	// Host runs every command not in Paths.
	Host Runner
	// Local runs commands in the agent's own container: HostRunner{}, with
	// no chroot and no nsenter.
	Local Runner
	// Paths maps a command name to the binary Local runs for it, e.g.
	// "smartctl" to "/usr/sbin/smartctl".
	Paths map[string]string
}

func (s SplitRunner) route(name string) (Runner, string) {
	if bin, ok := s.Paths[name]; ok {
		return s.Local, bin
	}
	return s.Host, name
}

// Run implements Runner.
func (s SplitRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r, bin := s.route(name)
	return r.Run(ctx, bin, args...)
}

// RunInput implements InputRunner.
func (s SplitRunner) RunInput(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	r, bin := s.route(name)
	ir, ok := r.(InputRunner)
	if !ok {
		return nil, fmt.Errorf("%s: runner %T cannot pass stdin", name, r)
	}
	return ir.RunInput(ctx, stdin, bin, args...)
}

// RunReader implements ReaderRunner.
func (s SplitRunner) RunReader(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	r, bin := s.route(name)
	rr, ok := r.(ReaderRunner)
	if !ok {
		return nil, fmt.Errorf("%s: runner %T cannot pass stdin", name, r)
	}
	return rr.RunReader(ctx, stdin, bin, args...)
}

// Stream implements Streamer.
func (s SplitRunner) Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
	r, bin := s.route(name)
	sr, ok := r.(Streamer)
	if !ok {
		return nil, fmt.Errorf("%s: runner %T cannot stream", name, r)
	}
	return sr.Stream(ctx, bin, args...)
}
