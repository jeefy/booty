package labenv

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeBin writes executable scripts into a fresh directory and returns it.
func fakeBin(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// fakePath puts dir in front of the test's PATH.
func fakePath(dir string) string {
	return dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

func TestEnvironScrubs(t *testing.T) {
	for k, v := range map[string]string{
		"KUBECONFIG":              "/home/me/.kube/prod",
		"BOOTY_TOKEN":             "secret",
		"BOOTY_SERVER":            "http://prod.example:8080",
		"KUBERNETES_SERVICE_HOST": "10.0.0.1",
		"SSH_AUTH_SOCK":           "/run/user/1000/agent",
		"GH_TOKEN":                "gh-secret",
		"GITHUB_TOKEN":            "gh-secret",
		// shadow fetch's production target, read only in the user's own
		// environment.
		"LAB_PROD_HOST": "prod.example",
		"LAB_PROD_DATA": "/srv/booty-data",
		"LANG":          "C.UTF-8",
	} {
		t.Setenv(k, v)
	}
	e := Env{Extra: map[string]string{"LAB_EXTRA": "1"}}
	out, err := Output(e.Command(context.Background(), "env"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
		got[k] = v
	}
	for _, k := range []string{"BOOTY_TOKEN", "BOOTY_SERVER", "KUBERNETES_SERVICE_HOST", "SSH_AUTH_SOCK", "GH_TOKEN", "GITHUB_TOKEN", "LAB_PROD_HOST", "LAB_PROD_DATA"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s leaked into the scrubbed environment", k)
		}
	}
	if got["KUBECONFIG"] != os.DevNull {
		t.Errorf("KUBECONFIG = %q, want %s", got["KUBECONFIG"], os.DevNull)
	}
	if got["LANG"] != "C.UTF-8" || got["LAB_EXTRA"] != "1" || got["PATH"] != os.Getenv("PATH") {
		t.Errorf("allow-listed or extra variables missing: %v", got)
	}
	if env := e.Environ(); !slices.IsSorted(env) {
		t.Errorf("Environ() is not sorted: %v", env)
	}
}

func TestCommandResolvesFromScrubbedPath(t *testing.T) {
	dir := fakeBin(t, map[string]string{"lab-fake-tool": "#!/bin/sh\necho fake \"$@\"\n"})
	e := Env{Extra: map[string]string{"PATH": fakePath(dir)}}
	cmd := e.Command(context.Background(), "lab-fake-tool", "a b")
	if cmd.Path != filepath.Join(dir, "lab-fake-tool") {
		t.Fatalf("Path = %q", cmd.Path)
	}
	if !slices.Equal(cmd.Args, []string{"lab-fake-tool", "a b"}) {
		t.Fatalf("Args = %q", cmd.Args)
	}
	if cmd.WaitDelay != 15*time.Second || cmd.Cancel == nil {
		t.Fatalf("WaitDelay = %s, Cancel set = %v", cmd.WaitDelay, cmd.Cancel != nil)
	}
	out, err := Output(cmd)
	if err != nil || out != "fake a b\n" {
		t.Fatalf("Output = %q, %v", out, err)
	}
	if err := e.Command(context.Background(), "lab-no-such-tool").Err; !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing tool: Err = %v, want exec.ErrNotFound", err)
	}
}

func TestCommandCancelSendsSIGTERM(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "got-term")
	dir := fakeBin(t, map[string]string{"lab-trap": "#!/bin/sh\ntrap 'echo term > \"$1\"; exit 0' TERM\necho ready\nwhile :; do sleep 0.05; done\n"})
	e := Env{Extra: map[string]string{"PATH": fakePath(dir)}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := e.Command(ctx, "lab-trap", marker)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("read %q, %v", line, err)
	}
	cancel()
	_ = cmd.Wait()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("child did not see SIGTERM: %v", err)
	}
}

func TestSudoArgv(t *testing.T) {
	cmd := NewEnv(State{Root: "/lab"}).Sudo(context.Background(), "nft", "list", "tables")
	if want := []string{"sudo", "-n", "--", "nft", "list", "tables"}; !slices.Equal(cmd.Args, want) {
		t.Fatalf("Args = %q, want %q", cmd.Args, want)
	}
}

func TestOutputError(t *testing.T) {
	out, err := Output(Env{}.Command(context.Background(), "sh", "-c", "echo out; echo bad thing >&2; exit 3"))
	if out != "out\n" {
		t.Fatalf("stdout = %q", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("err = %v, want exit status 3", err)
	}
	if !strings.Contains(err.Error(), "bad thing") || !strings.HasPrefix(err.Error(), "sh -c ") {
		t.Fatalf("err = %q, want the command line and stderr", err)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":         "''",
		"abc":      "abc",
		"/a/b-c.d": "/a/b-c.d",
		"a b":      "'a b'",
		"it's":     `'it'\''s'`,
		"a=b":      "'a=b'",
		"$HOME":    "'$HOME'",
		"x;rm -rf": "'x;rm -rf'",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %s, want %s", in, got, want)
		}
	}
	args := []string{"plain", "with space", "it's", "", "$(id)", "a\nb", `back\slash`, "*"}
	out, err := Output(Env{}.Command(context.Background(), "sh", "-c", `printf '%s\0' `+ShellQuote(args...)))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"); !slices.Equal(got, args) {
		t.Fatalf("round trip through sh = %q, want %q", got, args)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "values.json")
	for _, body := range []string{"one", "two"} {
		if err := WriteFileAtomic(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != body {
			t.Fatalf("read %q, %v", got, err)
		}
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", fi.Mode(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temp files left behind: %v %v", entries, err)
	}
}
