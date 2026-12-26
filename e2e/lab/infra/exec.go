package infra

import (
	"context"
	"os"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// virsh runs virsh against qemu:///system, which the user reaches through
// the libvirt group without sudo (spec §4.9).
func virsh(ctx context.Context, env labenv.Env, args ...string) (string, error) {
	return labenv.Output(env.Command(ctx, "virsh", append([]string{"-c", "qemu:///system"}, args...)...))
}

// sudo runs a root-only command through `sudo -n`.
func sudo(ctx context.Context, env labenv.Env, args ...string) (string, error) {
	return labenv.Output(env.Sudo(ctx, args...))
}

// containsLine reports whether one line of out, trimmed, equals want.
func containsLine(out, want string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}

// writeTemp writes content to a new file in the state root and returns its
// path. The caller removes it.
func writeTemp(st labenv.State, pattern, content string) (string, error) {
	if err := os.MkdirAll(st.Root, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(st.Root, pattern)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func removeQuietly(path string) { _ = os.Remove(path) }
