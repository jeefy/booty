package labenv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// allowedEnv are the only variables a lab command inherits from the harness
// (spec §4.9). Everything else, in particular KUBECONFIG, BOOTY_*,
// KUBERNETES_*, SSH_AUTH_SOCK, GH_TOKEN and GITHUB_TOKEN, is dropped.
var allowedEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "XDG_RUNTIME_DIR"}

// Env runs workstation commands with a scrubbed environment.
type Env struct {
	State State
	// Extra is added after the allow-list and wins over it.
	Extra map[string]string
}

// NewEnv returns an Env for st with no extra variables.
func NewEnv(st State) Env { return Env{State: st} }

// Environ returns the allow-listed variables of the harness process, then
// KUBECONFIG=/dev/null (so no kube client falls back to the user's
// ~/.kube/config through the kept HOME), then Extra, sorted.
func (e Env) Environ() []string {
	vars := map[string]string{}
	for _, k := range allowedEnv {
		if v, ok := os.LookupEnv(k); ok {
			vars[k] = v
		}
	}
	vars["KUBECONFIG"] = os.DevNull
	for k, v := range e.Extra {
		vars[k] = v
	}
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// Command builds an unstarted command with the scrubbed environment. A bare
// name is resolved against the scrubbed PATH. When ctx ends the child gets
// SIGTERM, and 15s later Go stops waiting for it.
func (e Env) Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	env := e.Environ()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	if !strings.Contains(name, "/") {
		path, err := lookPath(name, envValue(env, "PATH"))
		if err == nil {
			cmd.Path = path
		}
		cmd.Err = err
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second
	return cmd
}

// Sudo is Command for `sudo -n -- args...`. Only the root-only operations
// in spec §4.9 may use it.
func (e Env) Sudo(ctx context.Context, args ...string) *exec.Cmd {
	return e.Command(ctx, "sudo", append([]string{"-n", "--"}, args...)...)
}

// Output runs cmd, capturing stdout and stderr (it overwrites cmd.Stdout and
// cmd.Stderr). On failure the error names the command line, wraps the
// *exec.ExitError and ends with the trimmed tail of stderr.
func Output(cmd *exec.Cmd) (string, error) {
	stdout, stderr, err := capture(cmd)
	if err != nil {
		return stdout, fmt.Errorf("%s: %w%s", describe(cmd.Args), err, stderrTail(stderr))
	}
	return stdout, nil
}

func capture(cmd *exec.Cmd) (stdout, stderr string, err error) {
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

const maxStderr = 4 << 10

func stderrTail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > maxStderr {
		s = "..." + s[len(s)-maxStderr:]
	}
	return ": " + s
}

func describe(args []string) string {
	s := ShellQuote(args...)
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

func lookPath(file, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, file)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+:,./-]+$`)

// ShellQuote quotes each argument for a POSIX shell and joins them with
// spaces. Arguments made only of safe characters are left bare.
func ShellQuote(args ...string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if shellSafe.MatchString(a) {
			quoted[i] = a
			continue
		}
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// WriteFileAtomic writes data to a temporary file next to path and renames
// it over path, so readers never see a partial file.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
