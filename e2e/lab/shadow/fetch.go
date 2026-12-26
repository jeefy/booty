// Package shadow is the non-test half of the production shadow run (spec
// §6): the read-only copy of the production data, the two Booty binaries it
// compares, the isolated runners and the comparisons TestShadow makes.
//
// Fetch is the only code in the lab that reaches production, and it only
// reads. The user names production in LAB_PROD_HOST (an ssh alias that is
// also the kube context name) and LAB_PROD_DATA (the data dir on that host).
// Fetch runs in the user's own environment, not labenv's scrubbed one,
// because it needs that ssh alias, the user's agent and the kube context.
// Nothing else in the lab may see them.
package shadow

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// Production inputs (spec §6.1). Booty's Deployment runs as SA
// kube-system/booty with the data dir mounted at /data/ and the ConfigMap
// ProdConfigMap mounted over /data/config/, as in examples/k8s.yaml.
const (
	ProdNamespace = "kube-system"
	ProdConfigMap = "booty-config"
)

// The variables `lab shadow fetch` reads, in the user's own environment, to
// learn where production is. The lab names no production host itself.
const (
	// EnvProdHost is the production host's ssh alias, also used as its kube
	// context name. It is the word the user types to confirm.
	EnvProdHost = "LAB_PROD_HOST"
	// EnvProdData is the absolute path of the production data dir on that
	// host.
	EnvProdData = "LAB_PROD_DATA"
)

// ProdTarget is the production host and data dir Fetch reads.
type ProdTarget struct {
	Host string // ssh alias and kube context name (EnvProdHost)
	Data string // absolute data dir path on Host (EnvProdData)
}

var (
	// prodHostRe is a plain ssh alias or host name: no user@, no port, no
	// path, and no leading '-' or '.', so it can be neither an option nor a
	// remote spec.
	prodHostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// prodDataRe keeps the path free of anything the remote shell that runs
	// du, or rsync's remote spec, would interpret.
	prodDataRe = regexp.MustCompile(`^(/[A-Za-z0-9._+@%,-]+)+$`)
)

// ProdTargetFromEnv reads EnvProdHost and EnvProdData with getenv and
// validates them. It refuses when either is unset, empty or malformed and
// names every variable it refuses.
func ProdTargetFromEnv(getenv func(string) string) (ProdTarget, error) {
	p := ProdTarget{Host: getenv(EnvProdHost), Data: getenv(EnvProdData)}
	return p, p.Validate()
}

// Validate refuses a target whose host is not a plain ssh alias or whose
// data dir is not an absolute, clean path of plain names, so nothing in it
// reaches ssh, rsync or kubectl as an option, a remote spec or shell syntax.
// It reports every problem at once.
func (p ProdTarget) Validate() error {
	var errs []error
	switch {
	case p.Host == "":
		errs = append(errs, fmt.Errorf("%s is not set; set it to the production host's ssh alias, which is also its kube context name", EnvProdHost))
	case !prodHostRe.MatchString(p.Host):
		errs = append(errs, fmt.Errorf(`%s=%q is not a plain ssh alias or host name: use letters, digits, ".", "_" and "-", starting with a letter or a digit`, EnvProdHost, p.Host))
	}
	switch {
	case p.Data == "":
		errs = append(errs, fmt.Errorf("%s is not set; set it to the absolute path of Booty's data dir on the production host", EnvProdData))
	case !filepath.IsAbs(p.Data) || filepath.Clean(p.Data) != p.Data || p.Data == "/":
		errs = append(errs, fmt.Errorf("%s=%q is not an absolute, clean path below / with no trailing slash", EnvProdData, p.Data))
	case !prodDataRe.MatchString(p.Data):
		errs = append(errs, fmt.Errorf("%s=%q has characters other than letters, digits and ._+@%%,- in its names", EnvProdData, p.Data))
	}
	return errors.Join(errs...)
}

// Source is the rsync-style host:path a fetch record names.
func (p ProdTarget) Source() string { return p.Host + ":" + p.Data }

// RequiredConfigKeys are the booty-config keys the prod pod reads, sorted.
var RequiredConfigKeys = []string{"authorized_keys", "ignition.yaml", "join.sh"}

// Dir is <state>/shadow, mode 0700. Everything the shadow run keeps lives here.
func Dir(st labenv.State) string { return st.Path("shadow") }

// ProdCopy is the read-only copy of the production data dir.
func ProdCopy(st labenv.State) string { return st.Path("shadow", "prod-data") }

// FetchRecordPath is where Fetch records what it copied.
func FetchRecordPath(st labenv.State) string { return st.Path("shadow", "fetch.json") }

// FetchRecord is fetch.json.
type FetchRecord struct {
	FetchedAt  time.Time `json:"fetchedAt"`
	Source     string    `json:"source"`
	Bytes      int64     `json:"bytes"`
	ConfigKeys []string  `json:"configKeys"`
}

// DuArgs measures the production data dir (spec §6.1 step 1). Booty's
// files are uid 65532 and mode 0600, so du runs under sudo -n on the
// production host and fails if sudo would prompt.
func (p ProdTarget) DuArgs() []string {
	return []string{"ssh", "-o", "BatchMode=yes", p.Host, "sudo", "-n", "du", "-sb", p.Data}
}

// RsyncArgs copies the production data dir into dest (spec §6.1 step 2).
// On the production host rsync only sends, under sudo -n. config/ is
// skipped because the pod sees the ConfigMap there, not the data dir. Owner
// and group are not kept: the copy belongs to the user, so the unprivileged
// runs can use it.
func (p ProdTarget) RsyncArgs(dest string) []string {
	return []string{"rsync", "-aH", "--no-owner", "--no-group", "--exclude=/config",
		"-e", "ssh -o BatchMode=yes", "--rsync-path=sudo -n rsync",
		p.Source() + "/", dest + "/"}
}

// KubectlArgs reads the booty-config ConfigMap (spec §6.1 step 3).
func (p ProdTarget) KubectlArgs() []string {
	return []string{"kubectl", "--context", p.Host, "-n", ProdNamespace, "get", "configmap", ProdConfigMap, "-o", "json"}
}

// ParseDu returns the byte count from `du -sb p.Data` output.
func (p ProdTarget) ParseDu(out string) (int64, error) {
	num, path, ok := strings.Cut(strings.TrimSpace(out), "\t")
	if !ok || path != p.Data {
		return 0, fmt.Errorf("unexpected du output %q", out)
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("unexpected du output %q", out)
	}
	return n, nil
}

var plainName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// ConfigFiles returns the data keys of `kubectl get configmap -o json`
// output as file contents. Every key must be a plain file name, binaryData
// is refused, and every RequiredConfigKeys entry must be present.
func ConfigFiles(cmJSON []byte) (map[string][]byte, error) {
	var cm struct {
		Data       map[string]string `json:"data"`
		BinaryData map[string]string `json:"binaryData"`
	}
	if err := json.Unmarshal(cmJSON, &cm); err != nil {
		return nil, fmt.Errorf("configmap %s: %w", ProdConfigMap, err)
	}
	if len(cm.BinaryData) > 0 {
		return nil, fmt.Errorf("configmap %s has binaryData, which the shadow run does not expect", ProdConfigMap)
	}
	files := make(map[string][]byte, len(cm.Data))
	for k, v := range cm.Data {
		if !plainName.MatchString(k) {
			return nil, fmt.Errorf("configmap %s: key %q is not a plain file name", ProdConfigMap, k)
		}
		files[k] = []byte(v)
	}
	for _, k := range RequiredConfigKeys {
		if _, ok := files[k]; !ok {
			return nil, fmt.Errorf("configmap %s: key %s is missing", ProdConfigMap, k)
		}
	}
	return files, nil
}

// Confirm says what Fetch is about to do and accepts only p.Host, typed on
// one line of in.
func (p ProdTarget) Confirm(in io.Reader, out io.Writer, dest string) error {
	_, _ = fmt.Fprintf(out, `This reads production, read-only:
  %s
  %s
  %s
and writes only %s (mode 0700, never committed).
Type %q to continue: `, strings.Join(p.DuArgs(), " "), labenv.ShellQuote(p.RsyncArgs(dest+".partial")...),
		strings.Join(p.KubectlArgs(), " "), dest, p.Host)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != p.Host {
		return errors.New("not confirmed; production was not contacted")
	}
	return nil
}

// NeedBytes is the free space Fetch requires for a copy of size bytes: the
// copy plus the two clones TestShadow holds at once, plus 1 GiB.
func NeedBytes(size int64) uint64 { return 3*uint64(size) + 1<<30 }

// Fetcher copies the production inputs into ProdCopy.
type Fetcher struct {
	// Prod is where production is. Fetch refuses a target that fails
	// Validate.
	Prod   ProdTarget
	Dest   string
	Record string
	In     io.Reader
	Out    io.Writer
	// Exec runs a command in the user's own environment and returns its
	// stdout; stderr goes to Out.
	Exec      func(ctx context.Context, args []string) (string, error)
	FreeBytes func(path string) (uint64, error)
	Now       func() time.Time
}

// NewFetcher returns a Fetcher for st that reads prod with the real
// commands.
func NewFetcher(st labenv.State, prod ProdTarget, in io.Reader, out io.Writer) *Fetcher {
	f := &Fetcher{Prod: prod, Dest: ProdCopy(st), Record: FetchRecordPath(st), In: in, Out: out, FreeBytes: freeBytes, Now: time.Now}
	f.Exec = func(ctx context.Context, args []string) (string, error) { return userCommand(ctx, args, f.Out) }
	return f
}

// userCommand runs args with the user's own environment (exec's default
// when Env is nil). Only Fetch uses it.
func userCommand(ctx context.Context, args []string, stderr io.Writer) (string, error) {
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w", labenv.ShellQuote(args...), err)
	}
	return stdout.String(), nil
}

func freeBytes(path string) (uint64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return 0, err
	}
	return s.Bavail * uint64(s.Bsize), nil
}

// Fetch asks for the typed confirmation, then measures, copies and records
// the production inputs. It refuses an invalid target before it prompts,
// refuses to overwrite an existing copy and leaves nothing behind when it
// fails.
func (f *Fetcher) Fetch(ctx context.Context) (FetchRecord, error) {
	if err := f.Prod.Validate(); err != nil {
		return FetchRecord{}, err
	}
	if _, err := os.Stat(f.Dest); err == nil {
		return FetchRecord{}, fmt.Errorf("%s already exists; run `hack/lab/lab shadow run` or delete it before fetching again", f.Dest)
	}
	if err := f.Prod.Confirm(f.In, f.Out, f.Dest); err != nil {
		return FetchRecord{}, err
	}
	parent := filepath.Dir(f.Dest)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return FetchRecord{}, err
	}
	out, err := f.Exec(ctx, f.Prod.DuArgs())
	if err != nil {
		return FetchRecord{}, err
	}
	size, err := f.Prod.ParseDu(out)
	if err != nil {
		return FetchRecord{}, err
	}
	free, err := f.FreeBytes(parent)
	if err != nil {
		return FetchRecord{}, err
	}
	if need := NeedBytes(size); free < need {
		return FetchRecord{}, fmt.Errorf("%s has %d bytes free; the copy of %d bytes and its clones need %d", parent, free, size, need)
	}
	partial := f.Dest + ".partial"
	if err := os.RemoveAll(partial); err != nil {
		return FetchRecord{}, err
	}
	if err := os.Mkdir(partial, 0o700); err != nil {
		return FetchRecord{}, err
	}
	rec, err := f.fill(ctx, partial, size)
	if err != nil {
		_ = os.RemoveAll(partial)
		return FetchRecord{}, err
	}
	if err := os.Rename(partial, f.Dest); err != nil {
		_ = os.RemoveAll(partial)
		return FetchRecord{}, err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return FetchRecord{}, err
	}
	if err := labenv.WriteFileAtomic(f.Record, append(data, '\n'), 0o600); err != nil {
		return FetchRecord{}, err
	}
	return rec, nil
}

func (f *Fetcher) fill(ctx context.Context, dir string, size int64) (FetchRecord, error) {
	if _, err := f.Exec(ctx, f.Prod.RsyncArgs(dir)); err != nil {
		return FetchRecord{}, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return FetchRecord{}, err
	}
	if _, err := os.Stat(filepath.Join(dir, "hardware.json")); err != nil {
		return FetchRecord{}, fmt.Errorf("the copy has no hardware.json: %w", err)
	}
	cm, err := f.Exec(ctx, f.Prod.KubectlArgs())
	if err != nil {
		return FetchRecord{}, err
	}
	files, err := ConfigFiles([]byte(cm))
	if err != nil {
		return FetchRecord{}, err
	}
	cfg := filepath.Join(dir, "config")
	if err := os.Mkdir(cfg, 0o700); err != nil {
		return FetchRecord{}, err
	}
	keys := make([]string, 0, len(files))
	for k, v := range files {
		if err := os.WriteFile(filepath.Join(cfg, k), v, 0o600); err != nil {
			return FetchRecord{}, err
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return FetchRecord{FetchedAt: f.Now().UTC(), Source: f.Prod.Source(), Bytes: size, ConfigKeys: keys}, nil
}
