package shadow

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Isolation settings of every shadow run (spec §6.2).
const (
	// HTTPPort and TFTPPort are unprivileged, so the user namespace needs no
	// capability to bind them.
	HTTPPort = 18080
	TFTPPort = 16969
	// MemoryMax is the systemd scope limit and MemoryLimit the peak RSS the
	// memory check allows. 128 MiB is a tight bound, chosen so that a memory
	// regression in either binary fails the run rather than passing
	// unnoticed. MemorySwapMax=0 goes with MemoryMax: Kubernetes runs pods
	// without swap, so a pod past its limit is OOM-killed, while a scope
	// that may swap pages its excess out on a host with swap and keeps
	// running.
	MemoryMax   = "128M"
	MemoryLimit = 128 << 20
	// blackhole is a closed port: GitHub, Flatcar and Bluefin lookups fail
	// at once instead of reaching the internet.
	blackhole = "http://127.0.0.1:9"
)

// joinString is a fixed, never-valid join command for --kubeadmJoin=static.
var joinString = "kubeadm join 192.0.2.1:6443 --token shadow.0123456789abcdef --discovery-token-ca-cert-hash sha256:" + strings.Repeat("0", 64)

// Spec is one Booty process of the shadow run.
type Spec struct {
	// Name labels the log, the scope unit and the report.
	Name    string
	Binary  string
	DataDir string
	// PlatformOff passes --platform=off. Only #104 has the flag; v1.1.0
	// exits on an unknown flag.
	PlatformOff bool
	// Kubeconfig, when set, is passed as --kubeconfig (#104 only).
	Kubeconfig string
}

// Args are the Booty flags: the render settings, the same for every
// binary, then the isolation overrides (spec §6.2).
func (s Spec) Args() []string {
	args := []string{
		"--dataDir=" + s.DataDir,
		// The same render settings for every binary, so the responses
		// compare byte for byte.
		"--serverIP=192.168.1.10", "--serverHttpPort=80", "--profile=kubeadm-worker",
		"--k8sVersion=v1.34.3", "--cniVersion=v1.1.1", "--containerdDisk=/dev/sda",
		"--flatcarChannel=stable", "--coreOSChannel=none",
		"--sshAuthorizedKeysFile=" + filepath.Join(s.DataDir, "config", "authorized_keys"),
		// Changed for isolation.
		"--httpPort=" + strconv.Itoa(HTTPPort), "--tftpPort=" + strconv.Itoa(TFTPPort),
		"--autopilot=off", "--proxyDHCP=false",
		"--githubAPIURL=" + blackhole, "--githubDownloadURL=" + blackhole,
		"--updateSchedule=0 0 1 1 *", "--kubeadmJoin=static",
		"--joinString=" + joinString,
	}
	if s.PlatformOff {
		args = append(args, "--platform=off")
	}
	if s.Kubeconfig != "" {
		args = append(args, "--kubeconfig="+s.Kubeconfig)
	}
	return args
}

// Environ is the whole environment Booty gets (env -i).
func (s Spec) Environ() []string {
	return []string{"BOOTY_FLATCARURL=" + blackhole + "/%s/%s/%s"}
}

// Unit is the systemd scope name for a run named name.
func Unit(name string) string {
	return fmt.Sprintf("%s-shadow-%s-%d", labenv.Prefix, strings.ReplaceAll(name, ".", "-"), os.Getpid())
}

// ScopeArgs are the systemd-run arguments that start argv with only environ,
// inside the network and user namespace of holderPID, under MemoryMax with
// no swap, so a Booty past the limit is OOM-killed as in the pod. --collect
// unloads the scope also when it failed, as an OOM-killed one does.
// systemd-run, nsenter and env all exec, so the scope's main PID is Booty's.
func ScopeArgs(unit string, holderPID int, environ, argv []string) []string {
	args := []string{
		"--user", "--scope", "--quiet", "--collect", "--unit=" + unit,
		"-p", "MemoryMax=" + MemoryMax, "-p", "MemorySwapMax=0", "--",
		"nsenter", "--target", strconv.Itoa(holderPID), "--user", "--net", "--preserve-credentials", "--",
		"env", "-i",
	}
	args = append(args, environ...)
	return append(args, argv...)
}

// Netns is a user and network namespace with only loopback, held open by a
// sleeping process.
type Netns struct {
	env    labenv.Env
	holder *exec.Cmd
	done   chan struct{}
}

// NewNetns creates the namespace (unshare -rn) and brings loopback up.
func NewNetns(ctx context.Context, env labenv.Env) (*Netns, error) {
	holder := env.Command(context.Background(), "unshare", "--map-root-user", "--net", "sleep", "7200")
	if err := holder.Start(); err != nil {
		return nil, err
	}
	n := &Netns{env: env, holder: holder, done: make(chan struct{})}
	go func() {
		_ = holder.Wait()
		close(n.done)
	}()
	comm := fmt.Sprintf("/proc/%d/comm", holder.Process.Pid)
	err := labenv.Eventually(ctx, 10*time.Second, 50*time.Millisecond, func(context.Context) error {
		select {
		case <-n.done:
			return errors.New("unshare exited")
		default:
		}
		data, err := os.ReadFile(comm)
		if err != nil {
			return err
		}
		if c := strings.TrimSpace(string(data)); c != "sleep" {
			return fmt.Errorf("holder is still %s", c)
		}
		return nil
	})
	if err == nil {
		_, err = labenv.Output(n.Command(ctx, "ip", "link", "set", "lo", "up"))
	}
	if err != nil {
		n.Close()
		return nil, fmt.Errorf("network namespace: %w", err)
	}
	return n, nil
}

// PID is the holder's PID, the nsenter target.
func (n *Netns) PID() int { return n.holder.Process.Pid }

// Command runs name inside the namespace with the scrubbed environment.
func (n *Netns) Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	pre := []string{"--target", strconv.Itoa(n.PID()), "--user", "--net", "--preserve-credentials", "--", name}
	return n.env.Command(ctx, "nsenter", append(pre, args...)...)
}

// Close kills the holder. Processes still inside keep the namespace alive.
func (n *Netns) Close() {
	_ = n.holder.Process.Kill()
	<-n.done
}

// Booty is a running shadow Booty.
type Booty struct {
	Spec Spec
	ns   *Netns
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// StartBooty starts spec in ns under a systemd scope and writes its stdout
// and stderr to logPath.
func StartBooty(env labenv.Env, ns *Netns, spec Spec, logPath string) (*Booty, error) {
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	argv := append([]string{spec.Binary}, spec.Args()...)
	cmd := env.Command(context.Background(), "systemd-run", ScopeArgs(Unit(spec.Name), ns.PID(), spec.Environ(), argv)...)
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return nil, err
	}
	b := &Booty{Spec: spec, ns: ns, cmd: cmd, done: make(chan struct{})}
	go func() {
		b.err = cmd.Wait()
		_ = logf.Close()
		close(b.done)
	}()
	return b, nil
}

// Exited reports whether the process has ended.
func (b *Booty) Exited() bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

// WaitHealthy waits until /healthz answers 200 {"status":"ok"}. It returns
// at once when Booty exits.
func (b *Booty) WaitHealthy(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-b.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	err := labenv.Eventually(ctx, timeout, 500*time.Millisecond, func(ctx context.Context) error {
		r, err := b.Get(ctx, "/healthz")
		if err != nil {
			return err
		}
		var h struct {
			Status string `json:"status"`
		}
		if r.Status != 200 || json.Unmarshal(r.Body, &h) != nil || h.Status != "ok" {
			return fmt.Errorf("/healthz: %d %s", r.Status, bytes.TrimSpace(r.Body))
		}
		return nil
	})
	if b.Exited() {
		return fmt.Errorf("%s exited before it was healthy (%v); see its log", b.Spec.Name, b.err)
	}
	return err
}

// Get fetches req (path and query) over HTTP from inside the namespace.
func (b *Booty) Get(ctx context.Context, req string) (Response, error) {
	f, err := os.CreateTemp("", labenv.Prefix+"-shadow-body-*")
	if err != nil {
		return Response{}, err
	}
	_ = f.Close()
	defer func() { _ = os.Remove(f.Name()) }()
	u := fmt.Sprintf("http://127.0.0.1:%d%s", HTTPPort, req)
	out, err := labenv.Output(b.ns.Command(ctx, "curl", "-q", "-sS", "-g", "-o", f.Name(),
		"-w", "%{http_code} %{content_type}", "--max-time", "30", u))
	if err != nil {
		return Response{}, err
	}
	code, ct, err := parseCurlWrite(out)
	if err != nil {
		return Response{}, fmt.Errorf("GET %s: %w", req, err)
	}
	body, err := os.ReadFile(f.Name())
	if err != nil {
		return Response{}, err
	}
	return Response{Status: code, ContentType: ct, Body: body}, nil
}

// DataServed reports whether GET /data/<rel> returns the file.
func (b *Booty) DataServed(ctx context.Context, rel string) (bool, error) {
	r, err := b.Get(ctx, "/data/"+escapePath(rel))
	switch {
	case err != nil:
		return false, err
	case r.Status >= 200 && r.Status < 300:
		return true, nil
	case r.Status >= 400 && r.Status < 500:
		return false, nil
	}
	return false, fmt.Errorf("GET /data/%s: status %d", rel, r.Status)
}

// TFTPServed reports whether a TFTP read of rel returns the file.
func (b *Booty) TFTPServed(ctx context.Context, rel string) (bool, error) {
	u := fmt.Sprintf("tftp://127.0.0.1:%d/%s", TFTPPort, escapePath(rel))
	_, err := labenv.Output(b.ns.Command(ctx, "curl", "-q", "-sS", "-g", "-o", os.DevNull, "--max-time", "20", u))
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return false, err
		}
		code = ee.ExitCode()
	}
	served, cerr := tftpServed(code)
	if cerr != nil {
		return false, fmt.Errorf("TFTP %s: %w (%v)", rel, cerr, err)
	}
	return served, nil
}

// PeakRSS is the process's VmHWM so far, in bytes.
func (b *Booty) PeakRSS() (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", b.cmd.Process.Pid))
	if err != nil {
		return 0, err
	}
	return parseVmHWM(data)
}

// Stop sends SIGTERM and waits up to timeout, then kills. It fails when the
// process had already exited, which a healthy Booty never does.
func (b *Booty) Stop(timeout time.Duration) error {
	if b.Exited() {
		return fmt.Errorf("%s had already exited: %v", b.Spec.Name, b.err)
	}
	_ = b.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-b.done:
		return nil
	case <-time.After(timeout):
		_ = b.cmd.Process.Kill()
		<-b.done
		return fmt.Errorf("%s ignored SIGTERM for %s and was killed", b.Spec.Name, timeout)
	}
}

func escapePath(rel string) string {
	return (&url.URL{Path: rel}).EscapedPath()
}

// parseCurlWrite parses curl's -w "%{http_code} %{content_type}".
func parseCurlWrite(s string) (int, string, error) {
	codeStr, ct, ok := strings.Cut(s, " ")
	code, err := strconv.Atoi(codeStr)
	if !ok || err != nil || code < 100 {
		return 0, "", fmt.Errorf("no HTTP status in curl output %q", s)
	}
	return code, ct, nil
}

// tftpServed maps curl's exit code for a TFTP read: 0 is the file, 68 is
// "file not found" (Booty answers a denied path that way), and anything else
// (28 is a timeout) is no answer at all.
func tftpServed(code int) (bool, error) {
	switch code {
	case 0:
		return true, nil
	case 68:
		return false, nil
	}
	return false, fmt.Errorf("curl exit %d is neither served (0) nor not found (68)", code)
}

// parseVmHWM returns the VmHWM line of /proc/<pid>/status in bytes.
func parseVmHWM(status []byte) (uint64, error) {
	sc := bufio.NewScanner(bytes.NewReader(status))
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "VmHWM:")
		if !ok {
			continue
		}
		kb, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("VmHWM %q: %w", rest, err)
		}
		return kb * 1024, nil
	}
	return 0, errors.New("no VmHWM in /proc status")
}
