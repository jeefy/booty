package labenv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeSSH records its argv (NUL-separated) and then, depending on
// FAKE_SSH_MODE, exits 0 ("log"), runs the remote command locally ("exec")
// or fails like an unreachable host ("down").
const fakeSSH = `#!/bin/sh
printf '%s\0' "$@" > "$FAKE_SSH_LOG"
case "$FAKE_SSH_MODE" in
down) echo "ssh: connect to host 10.77.0.11 port 22: Connection refused" >&2; exit 255 ;;
exec) ;;
*) exit 0 ;;
esac
while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
exec sh -c "$*"
`

const fakeSCP = `#!/bin/sh
printf '%s\0' "$@" > "$FAKE_SCP_LOG"
`

type fakeRemote struct {
	Remote
	sshLog, scpLog string
}

func newFakeRemote(t *testing.T, m Machine, mode string) fakeRemote {
	t.Helper()
	dir := fakeBin(t, map[string]string{"ssh": fakeSSH, "scp": fakeSCP})
	logs := t.TempDir()
	f := fakeRemote{sshLog: filepath.Join(logs, "ssh"), scpLog: filepath.Join(logs, "scp")}
	e := Env{State: State{Root: "/lab"}, Extra: map[string]string{
		"PATH":          fakePath(dir),
		"FAKE_SSH_LOG":  f.sshLog,
		"FAKE_SCP_LOG":  f.scpLog,
		"FAKE_SSH_MODE": mode,
	}}
	f.Remote = e.Remote(m)
	return f
}

func readArgs(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
}

var wantSSHOpts = []string{
	"-F", "/dev/null",
	"-i", "/lab/ssh/id_ed25519",
	"-o", "IdentitiesOnly=yes",
	"-o", "BatchMode=yes",
	"-o", "UserKnownHostsFile=/lab/ssh/known_hosts",
	"-o", "StrictHostKeyChecking=accept-new",
	"-o", "ConnectTimeout=10",
}

func TestRemoteCommandArgv(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/run/user/1000/agent")
	r := NewEnv(State{Root: "/lab"}).Remote(Node1)
	if r.User != "root" {
		t.Fatalf("User = %q", r.User)
	}
	cmd := r.Command(context.Background(), "echo 'hi there'")
	want := append(append([]string{"ssh"}, wantSSHOpts...), "root@10.77.0.11", "--", "bash", "-c", `'echo '\''hi there'\'''`)
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("Args =\n%q\nwant\n%q", cmd.Args, want)
	}
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "SSH_AUTH_SOCK=") {
			t.Fatal("SSH_AUTH_SOCK reached ssh")
		}
	}
}

func TestRemoteRun(t *testing.T) {
	r := newFakeRemote(t, Node1, "exec")
	out, err := r.Run(context.Background(), "echo out; echo err >&2")
	if err != nil || out != "out\n" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	if got := readArgs(t, r.sshLog); got[len(got)-1] != "'echo out; echo err >&2'" {
		t.Fatalf("remote command = %q", got[len(got)-1])
	}
	_, err = r.Run(context.Background(), "echo boom >&2; exit 3")
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"node1 (10.77.0.11)", "exit status 3", "boom"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q does not contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "echo boom") {
		t.Errorf("err %q leaks the script", err)
	}
}

func TestRemoteRunJSON(t *testing.T) {
	r := newFakeRemote(t, Node1, "exec")
	var v struct{ A int }
	if err := r.RunJSON(context.Background(), `echo '{"A": 7}'`, &v); err != nil || v.A != 7 {
		t.Fatalf("RunJSON = %+v, %v", v, err)
	}
	if err := r.RunJSON(context.Background(), "echo not-json", &v); err == nil || !strings.Contains(err.Error(), "not-json") {
		t.Fatalf("RunJSON of bad output = %v", err)
	}
}

func TestRemoteBootyctlAndKubectl(t *testing.T) {
	r := newFakeRemote(t, Node1, "log")
	if _, err := r.Bootyctl(context.Background(), "zfs", "job", "create", "--reason", "lab test"); err != nil {
		t.Fatal(err)
	}
	got := readArgs(t, r.sshLog)
	script := "BOOTY_TOKEN_CACHE=/root/.config/booty-lab/tokens.json /var/lib/booty/bin/bootyctl --server http://10.77.0.11:8080 zfs job create --reason 'lab test'"
	if got[len(got)-1] != ShellQuote(script) {
		t.Fatalf("bootyctl remote command = %s, want %s", got[len(got)-1], ShellQuote(script))
	}
	if _, err := r.Kubectl(context.Background(), "get", "nodes", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	got = readArgs(t, r.sshLog)
	if want := ShellQuote("/var/lib/booty/bin/k0s kubectl get nodes -o json"); got[len(got)-1] != want {
		t.Fatalf("kubectl remote command = %s, want %s", got[len(got)-1], want)
	}
	n2 := newFakeRemote(t, Node2, "log")
	if _, err := n2.Bootyctl(context.Background(), "hosts"); err == nil || !strings.Contains(err.Error(), "node1") {
		t.Fatalf("Bootyctl on node2 = %v, want a node1-only error", err)
	}
	if _, err := n2.Kubectl(context.Background(), "get", "nodes"); err == nil {
		t.Fatal("Kubectl on node2 should fail")
	}
}

func TestRemoteCopy(t *testing.T) {
	r := newFakeRemote(t, Node2, "log")
	if err := r.CopyTo(context.Background(), "/tmp/ca.crt", "/etc/pki/ca-trust/source/anchors/booty-lab.crt", 0o644); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(wantSSHOpts), "-q", "--", "/tmp/ca.crt", "root@10.77.0.12:/etc/pki/ca-trust/source/anchors/booty-lab.crt")
	if got := readArgs(t, r.scpLog); !slices.Equal(got, want) {
		t.Fatalf("scp args =\n%q\nwant\n%q", got, want)
	}
	if got := readArgs(t, r.sshLog); got[len(got)-1] != "'chmod 644 /etc/pki/ca-trust/source/anchors/booty-lab.crt'" {
		t.Fatalf("chmod command = %q", got[len(got)-1])
	}
	if err := r.CopyFrom(context.Background(), "/var/log/x.log", "/tmp/x.log"); err != nil {
		t.Fatal(err)
	}
	want = append(slices.Clone(wantSSHOpts), "-q", "--", "root@10.77.0.12:/var/log/x.log", "/tmp/x.log")
	if got := readArgs(t, r.scpLog); !slices.Equal(got, want) {
		t.Fatalf("scp args =\n%q\nwant\n%q", got, want)
	}
}

func TestWaitSSH(t *testing.T) {
	old := sshPollInterval
	sshPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { sshPollInterval = old })

	if err := newFakeRemote(t, Node1, "exec").WaitSSH(context.Background(), time.Second); err != nil {
		t.Fatalf("WaitSSH on a reachable host: %v", err)
	}
	err := newFakeRemote(t, Node1, "down").WaitSSH(context.Background(), 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out after") || !strings.Contains(err.Error(), "Connection refused") {
		t.Fatalf("WaitSSH on a down host = %v", err)
	}
}

func TestEnsureSSHKey(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	s := State{Root: t.TempDir()}
	if err := s.EnsureSSHKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	pub, err := os.ReadFile(s.SSHKey() + ".pub")
	if err != nil || !strings.HasPrefix(string(pub), "ssh-ed25519 ") {
		t.Fatalf("public key = %q, %v", pub, err)
	}
	if err := s.EnsureSSHKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(s.SSHKey() + ".pub")
	if string(again) != string(pub) {
		t.Fatal("EnsureSSHKey replaced an existing key")
	}
	if err := os.Remove(s.SSHKey() + ".pub"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureSSHKey(context.Background()); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("half a key pair: err = %v", err)
	}
}
