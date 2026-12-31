package labenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// remoteK0s is where `bootyctl up` installs k0s on the lab's Bluefin Server
// nodes (pkg/platform VarLib.K0sBin).
const remoteK0s = "/var/lib/booty/bin/k0s"

// sshPollInterval is how often WaitSSH retries.
var sshPollInterval = 5 * time.Second

// Remote runs commands on one lab machine over SSH with the lab key.
type Remote struct {
	Env     Env
	Machine Machine
	User    string
}

// Remote returns a Remote for m that logs in as root.
func (e Env) Remote(m Machine) Remote {
	return Remote{Env: e, Machine: m, User: "root"}
}

func (r Remote) sshOptions() []string {
	return []string{
		"-F", os.DevNull,
		"-i", r.Env.State.SSHKey(),
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
		"-o", "UserKnownHostsFile=" + r.Env.State.KnownHosts(),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=10",
	}
}

func (r Remote) target() string { return r.User + "@" + r.Machine.IP }

// Command returns the unstarted `ssh … -- bash -c <quoted script>` command,
// for callers that stream its output.
func (r Remote) Command(ctx context.Context, script string) *exec.Cmd {
	args := append(r.sshOptions(), r.target(), "--", "bash", "-c", ShellQuote(script))
	return r.Env.Command(ctx, "ssh", args...)
}

// Run runs script with bash on the machine and returns its stdout. The error
// names the machine and carries the exit status and stderr, not the script.
func (r Remote) Run(ctx context.Context, script string) (string, error) {
	stdout, stderr, err := capture(r.Command(ctx, script))
	if err != nil {
		return stdout, fmt.Errorf("%s (%s): remote command: %w%s", r.Machine.Name, r.Machine.IP, err, stderrTail(stderr))
	}
	return stdout, nil
}

// RunJSON runs script and decodes its stdout into v.
func (r Remote) RunJSON(ctx context.Context, script string, v any) error {
	out, err := r.Run(ctx, script)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("%s: decode JSON: %w (output: %.200s)", r.Machine.Name, err, out)
	}
	return nil
}

// CopyTo copies a local file to the machine with scp, then sets its mode.
func (r Remote) CopyTo(ctx context.Context, local, remote string, mode os.FileMode) error {
	args := append(r.sshOptions(), "-q", "--", local, r.target()+":"+remote)
	if _, err := Output(r.Env.Command(ctx, "scp", args...)); err != nil {
		return fmt.Errorf("%s: copy %s to %s: %w", r.Machine.Name, local, remote, err)
	}
	_, err := r.Run(ctx, fmt.Sprintf("chmod %o %s", mode.Perm(), ShellQuote(remote)))
	return err
}

// CopyFrom copies a file from the machine to local with scp.
func (r Remote) CopyFrom(ctx context.Context, remote, local string) error {
	args := append(r.sshOptions(), "-q", "--", r.target()+":"+remote, local)
	if _, err := Output(r.Env.Command(ctx, "scp", args...)); err != nil {
		return fmt.Errorf("%s: copy %s to %s: %w", r.Machine.Name, remote, local, err)
	}
	return nil
}

// WaitSSH polls until `true` runs on the machine or timeout passes.
func (r Remote) WaitSSH(ctx context.Context, timeout time.Duration) error {
	return Eventually(ctx, timeout, sshPollInterval, func(ctx context.Context) error {
		_, err := r.Run(ctx, "true")
		return err
	})
}

// Bootyctl runs `BOOTY_TOKEN_CACHE=RemoteTokenCache RemoteBootyctl --server
// Node1Booty args…` on node1 and returns stdout.
func (r Remote) Bootyctl(ctx context.Context, args ...string) (string, error) {
	if r.Machine.Name != Node1.Name {
		return "", fmt.Errorf("bootyctl runs on %s only, not %s", Node1.Name, r.Machine.Name)
	}
	cmd := append([]string{RemoteBootyctl, "--server", Node1Booty}, args...)
	return r.Run(ctx, "BOOTY_TOKEN_CACHE="+ShellQuote(RemoteTokenCache)+" "+ShellQuote(cmd...))
}

// Kubectl runs `k0s kubectl args…` on node1 and returns stdout.
func (r Remote) Kubectl(ctx context.Context, args ...string) (string, error) {
	if r.Machine.Name != Node1.Name {
		return "", fmt.Errorf("kubectl runs on %s only, not %s", Node1.Name, r.Machine.Name)
	}
	return r.Run(ctx, ShellQuote(append([]string{remoteK0s, "kubectl"}, args...)...))
}

// EnsureSSHKey creates the lab's ed25519 key pair with ssh-keygen if it does
// not exist yet. It refuses to touch a half-present pair.
func (s State) EnsureSSHKey(ctx context.Context) error {
	key := s.SSHKey()
	haveKey, err := exists(key)
	if err != nil {
		return err
	}
	havePub, err := exists(key + ".pub")
	if err != nil {
		return err
	}
	switch {
	case haveKey && havePub:
		return nil
	case haveKey || havePub:
		return fmt.Errorf("ssh key pair %s is incomplete; delete %s and %s.pub to regenerate", key, key, key)
	}
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		return err
	}
	_, err = Output(NewEnv(s).Command(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", Prefix, "-f", key))
	return err
}

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
