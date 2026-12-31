package platform

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestLayoutPaths(t *testing.T) {
	for _, tc := range []struct {
		l    Layout
		want []string // name, k0s, booty, bootyctl, health script
	}{
		{UsrLocal, []string{"usr-local", "/usr/local/bin/k0s", "/usr/local/bin/booty", "/usr/local/bin/bootyctl", "/usr/local/lib/booty/node-health.sh"}},
		{VarLib, []string{"var-lib", "/var/lib/booty/bin/k0s", "/var/lib/booty/bin/booty", "/var/lib/booty/bin/bootyctl", "/var/lib/booty/libexec/node-health.sh"}},
	} {
		got := []string{tc.l.Name, tc.l.K0sBin(), tc.l.BootyBin(), tc.l.BootyctlBin(), tc.l.HealthScript}
		if !slices.Equal(got, tc.want) {
			t.Errorf("layout %s paths = %q, want %q", tc.l.Name, got, tc.want)
		}
	}
}

func TestDetectLayout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readOnly map[string]bool
		want     Layout
	}{
		{"writable", nil, UsrLocal},
		{"read-only bin dir", map[string]bool{"/usr/local/bin": true}, VarLib},
		{"read-only lib dir", map[string]bool{"/usr/local/lib/booty": true}, VarLib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			got := detectLayout(func(dir string) bool {
				asked = append(asked, dir)
				return tc.readOnly[dir]
			})
			if got != tc.want {
				t.Errorf("detectLayout = %+v, want %+v", got, tc.want)
			}
			if tc.readOnly == nil && !slices.Equal(asked, []string{"/usr/local/bin", "/usr/local/lib/booty"}) {
				t.Errorf("detectLayout probed %q, want both /usr/local/bin and /usr/local/lib/booty", asked)
			}
		})
	}
}

// stubReadOnlyMount swaps readOnlyMount, until t ends, for a stub that
// answers ro for every path. It returns the paths the stub was asked about.
func stubReadOnlyMount(t *testing.T, ro bool) *[]string {
	t.Helper()
	orig := readOnlyMount
	t.Cleanup(func() { readOnlyMount = orig })
	var asked []string
	readOnlyMount = func(path string) bool {
		asked = append(asked, path)
		return ro
	}
	return &asked
}

func TestOnReadOnlyFSChecksNearestExisting(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing", "child")
	for _, ro := range []bool{true, false} {
		t.Run(fmt.Sprintf("ro=%t", ro), func(t *testing.T) {
			asked := stubReadOnlyMount(t, ro)
			if got := OnReadOnlyFS(missing); got != ro {
				t.Errorf("OnReadOnlyFS(%s) = %t, want the mount check's %t", missing, got, ro)
			}
			if !slices.Equal(*asked, []string{dir}) {
				t.Errorf("OnReadOnlyFS(%s) checked mounts of %q, want only its nearest existing ancestor %s", missing, *asked, dir)
			}
		})
	}
}

func TestDetectLayoutChecksMounts(t *testing.T) {
	for _, tc := range []struct {
		ro   bool
		want Layout
	}{
		{true, VarLib},
		{false, UsrLocal},
	} {
		t.Run(fmt.Sprintf("ro=%t", tc.ro), func(t *testing.T) {
			asked := stubReadOnlyMount(t, tc.ro)
			if got := DetectLayout(); got != tc.want {
				t.Errorf("DetectLayout() = %+v, want %+v", got, tc.want)
			}
			if len(*asked) == 0 {
				t.Error("DetectLayout() never checked a mount")
			}
			want := []string{NearestExisting(UsrLocal.BinDir), NearestExisting(filepath.Dir(UsrLocal.HealthScript))}
			if !tc.ro && !slices.Equal(*asked, want) {
				t.Errorf("DetectLayout() checked mounts of %q, want %q", *asked, want)
			}
		})
	}
}

func TestNearestExisting(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link") // like Fedora CoreOS's /usr/local -> ../var/usrlocal
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, want string }{
		{root, root},
		{filepath.Join(root, "missing", "child"), root},
		{link, link},
		{filepath.Join(link, "missing"), link},
		{filepath.Join(dangling, "child"), root},
		{"/", "/"},
	} {
		if got := NearestExisting(tc.in); got != tc.want {
			t.Errorf("NearestExisting(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRenderersFallBackToUsrLocal(t *testing.T) {
	health, _ := RenderNodeHealthUnits("")
	for _, tc := range []struct{ name, got, want string }{
		{"SoloControllerUnit", SoloControllerUnit("", nil), "ExecStart=/usr/local/bin/k0s controller "},
		{"WorkerUnit", WorkerUnit("", nil), "ExecStart=/usr/local/bin/k0s worker "},
		{"RenderBootyService", RenderBootyService("", ""), "ExecStart=/usr/local/bin/booty\n"},
		{"RenderNodeHealthUnits", health, "/usr/local/lib/booty/node-health.sh\n"},
	} {
		if !strings.Contains(tc.got, tc.want) {
			t.Errorf("%s(\"\") lacks %q:\n%s", tc.name, tc.want, tc.got)
		}
	}
}

func TestRenderersUseVarLibPaths(t *testing.T) {
	health, _ := RenderNodeHealthUnits(VarLib.HealthScript)
	for _, tc := range []struct{ name, got, want string }{
		{"SoloControllerUnit", SoloControllerUnit(VarLib.K0sBin(), nil), "ExecStart=/var/lib/booty/bin/k0s controller "},
		{"WorkerUnit", WorkerUnit(VarLib.K0sBin(), nil), "ExecStart=/var/lib/booty/bin/k0s worker "},
		{"RenderBootyService", RenderBootyService(VarLib.BootyBin(), ""), "ExecStart=/var/lib/booty/bin/booty\n"},
		{"RenderNodeHealthUnits", health, "/var/lib/booty/libexec/node-health.sh\n"},
	} {
		if !strings.Contains(tc.got, tc.want) {
			t.Errorf("%s(VarLib) lacks %q:\n%s", tc.name, tc.want, tc.got)
		}
	}
}

func TestRenderJoinScriptLooksInVarLibBin(t *testing.T) {
	script := RenderJoinScript("http://192.168.50.10:8080")
	i := strings.Index(script, `PATH="${PATH}:/var/lib/booty/bin"`)
	j := strings.Index(script, "command -v bootyctl")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("join.sh must append /var/lib/booty/bin to PATH before looking for bootyctl:\n%s", script)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "join.sh")
	writeTestFile(t, scriptPath, script, 0o644)
	if out, err := exec.Command(bash, "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("bash -n join.sh: %v\n%s", err, out)
	}

	t.Run("execs bootyctl from PATH", func(t *testing.T) {
		bin := t.TempDir()
		writeTestFile(t, filepath.Join(bin, "bootyctl"), "#!/bin/sh\nprintf '%s\\n' \"$@\"\n", 0o755)
		cmd := exec.Command(bash, scriptPath, "--token", "tok", "--hostname", "node2")
		cmd.Env = []string{"PATH=" + bin}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("join.sh: %v\n%s", err, out)
		}
		if want := "join\nhttp://192.168.50.10:8080\n--token\ntok\n--hostname\nnode2\n"; string(out) != want {
			t.Errorf("bootyctl got args %q, want %q", out, want)
		}
	})

	t.Run("names /var/lib/booty/bin and hints a join.sh re-run when bootyctl is missing", func(t *testing.T) {
		if _, err := os.Stat("/var/lib/booty/bin/bootyctl"); err == nil {
			t.Skip("this host has /var/lib/booty/bin/bootyctl")
		}
		// The hint re-runs join.sh rather than "sudo bootyctl join": on a
		// read-only-/usr host bootyctl sits in /var/lib/booty/bin, which is
		// not on sudo's PATH, while join.sh looks there itself.
		const hint = "bootyctl not found in PATH or /var/lib/booty/bin; install bootyctl first and re-run:\n" +
			"  curl -fsSL http://192.168.50.10:8080/fleet/join.sh | sudo bash -s -- --token tok"
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"--token", "tok"}, hint + "\n"},
			{[]string{"--token", "tok", "--hostname", "node2"}, hint + " --hostname node2\n"},
		} {
			var stdout, stderr bytes.Buffer
			cmd := exec.Command(bash, append([]string{scriptPath}, tc.args...)...)
			cmd.Env = []string{"PATH=" + t.TempDir()}
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Errorf("join.sh %q: err=%v, want exit status 1", tc.args, err)
			}
			if stdout.Len() != 0 || stderr.String() != tc.want {
				t.Errorf("join.sh %q:\nstdout = %q\nstderr = %q\nwant stderr %q", tc.args, stdout.String(), stderr.String(), tc.want)
			}
		}
	})
}
