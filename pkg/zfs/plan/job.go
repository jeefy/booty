// Package plan renders ZFSJob actions and desired-state changes into the
// exact host commands booty-zfs-agent runs. The same rendering backs
// status.renderedCli and Booty's /api/zfs/preview, so what a user
// confirms is what runs. Rendering is pure: it validates parameters and
// never touches the host.
package plan

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// Progress is how a running plan reports progress.
type Progress int

// Progress kinds.
const (
	// ProgressNone: no progress beyond the phase.
	ProgressNone Progress = iota
	// ProgressScan polls the pool's scrub/resilver after the steps ran.
	ProgressScan
	// ProgressSMART polls the disk's SMART self-test after the steps ran.
	ProgressSMART
	// ProgressTimed derives progress from Plan.Duration while a step runs.
	ProgressTimed
)

// KeyPurpose says which key a step's stdin carries.
type KeyPurpose string

// Key purposes.
const (
	KeyCurrent KeyPurpose = "current"
	KeyNew     KeyPurpose = "new"
)

// Step is one host command.
type Step struct {
	Argv []string
	// Key, when set, is fed on stdin (resolved by the agent; never on the
	// command line or in the rendered CLI).
	Key *KeyInput
	// AllowFail lets the plan continue when the step fails.
	AllowFail bool
}

// KeyInput describes the key material a step reads from stdin.
type KeyInput struct {
	Purpose    KeyPurpose
	Encryption zfsv1.Encryption
}

// Plan is a rendered operation.
type Plan struct {
	Steps []Step
	// Destructive operations need spec.confirm == ConfirmName.
	Destructive bool
	Progress    Progress
	// Duration is the expected run time for ProgressTimed.
	Duration time.Duration
	// Notes are rendered as comments after the commands.
	Notes []string
	// NewDevices are devices the plan writes ZFS labels to (guardrails).
	NewDevices []string
	// GrowsData marks plans that add data to the pool (capacity check).
	GrowsData bool
}

// Target is the resolved object a job acts on.
type Target struct {
	Kind string
	// Name is the host-level name: pool name, dataset path or the
	// device's /dev/disk/by-id path.
	Name string
	// Pool is the pool of a ZFSDataset target (or the pool itself).
	Pool string
	// Mountpoint of a dataset (fioBenchmark).
	Mountpoint string
	// Encryption is the dataset's spec.encryption.
	Encryption *zfsv1.Encryption
}

// ConfirmName is what spec.confirm must equal for a destructive action:
// the pool name, the dataset path, or the device's by-id base name.
func (t Target) ConfirmName() string {
	if t.Kind == "ZFSBlockDevice" {
		return filepath.Base(t.Name)
	}
	return t.Name
}

// CLI renders the plan as shell lines. Stdin keys show as a redirect from
// a placeholder that names the key's source.
func (p Plan) CLI() string {
	var lines []string
	for _, s := range p.Steps {
		l := Quote(s.Argv)
		if s.Key != nil {
			l += " < " + keyLabel(*s.Key)
		}
		if s.AllowFail {
			l += " || true"
		}
		lines = append(lines, l)
	}
	for _, n := range p.Notes {
		lines = append(lines, "# "+n)
	}
	return strings.Join(lines, "\n")
}

func keyLabel(k KeyInput) string {
	e := k.Encryption
	ref := e.KeyRef
	switch e.KeyProvider {
	case "kubernetes-secret", "passphrase":
		if ref != nil {
			return fmt.Sprintf("<%s key from Secret %s/%s[%s]>", k.Purpose, ref.SecretNamespace, ref.SecretName, ref.SecretKey)
		}
	case "tpm2":
		if k.Purpose == KeyNew {
			return "<new random key, sealed with clevis tpm2>"
		}
		return "<key unsealed with clevis tpm2>"
	case "tang-clevis":
		if k.Purpose == KeyNew {
			return "<new random key, sealed with clevis tang>"
		}
		return "<key unsealed with clevis tang>"
	}
	return "<" + string(k.Purpose) + " key>"
}

var safeArg = regexp.MustCompile(`^[A-Za-z0-9_./:=@,+%-]+$`)

// Quote joins argv with POSIX single quoting where needed.
func Quote(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if safeArg.MatchString(a) {
			out[i] = a
		} else {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}

// Destructive lists the actions that always need typed confirmation;
// pool.checkpoint (op=discard) and disk.burnIn (not readonly) depend on
// parameters.
var Destructive = []zfsv1.JobAction{
	"pool.replace", "pool.raidzExpand", "pool.upgrade", "pool.export",
	"disk.wipe", "dataset.rollback", "dataset.rotateKey",
}

// Actions is every supported action.
var Actions = []zfsv1.JobAction{
	"pool.scrub", "pool.trim", "pool.replace", "pool.raidzExpand", "pool.checkpoint", "pool.upgrade", "pool.import", "pool.export",
	"disk.locateLed", "disk.wipe", "disk.burnIn", "disk.smartTest",
	"dataset.unlock", "dataset.rotateKey", "dataset.rollback", "dataset.clone", "dataset.fioBenchmark",
}

// KindOf is the targetRef kind an action needs.
func KindOf(a zfsv1.JobAction) string {
	switch {
	case strings.HasPrefix(string(a), "pool."):
		return "ZFSPool"
	case strings.HasPrefix(string(a), "disk."):
		return "ZFSBlockDevice"
	case strings.HasPrefix(string(a), "dataset."):
		return "ZFSDataset"
	}
	return ""
}

var (
	snapName    = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)
	datasetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]*[A-Za-z0-9_.:-]$|^[A-Za-z0-9]$`)
	vdevName    = regexp.MustCompile(`^(raidz[123]?|draid[123]?)[-:A-Za-z0-9]*$`)
	sizeArg     = regexp.MustCompile(`^[0-9]+[KMGTkmgt]?$`)
)

// params validates p against the allowed names and returns a getter.
func params(p map[string]string, allowed ...string) (func(string, string) string, error) {
	for k := range p {
		if !slices.Contains(allowed, k) {
			return nil, fmt.Errorf("unknown parameter %q (allowed: %s)", k, strings.Join(allowed, ", "))
		}
	}
	return func(k, def string) string {
		if v, ok := p[k]; ok && v != "" {
			return v
		}
		return def
	}, nil
}

func oneOf(name, v string, allowed ...string) error {
	if !slices.Contains(allowed, v) {
		return fmt.Errorf("parameter %s=%q: must be one of %s", name, v, strings.Join(allowed, ", "))
	}
	return nil
}

func devicePath(name, v string) error {
	if v == "" {
		return fmt.Errorf("parameter %s is required", name)
	}
	if !filepath.IsAbs(v) || filepath.Clean(v) != v || strings.ContainsAny(v, " \t\n") {
		return fmt.Errorf("parameter %s=%q: must be an absolute, clean device path", name, v)
	}
	return nil
}

func boolParam(name, v string) (bool, error) {
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("parameter %s=%q: not a boolean", name, v)
	}
	return b, nil
}

// Job renders a ZFSJob's action against its resolved target.
func Job(spec zfsv1.ZFSJobSpec, t Target) (Plan, error) {
	if !slices.Contains(Actions, spec.Action) {
		return Plan{}, fmt.Errorf("unsupported action %q", spec.Action)
	}
	if want := KindOf(spec.Action); spec.TargetRef.Kind != want || t.Kind != want {
		return Plan{}, fmt.Errorf("action %s needs a %s target, not %s", spec.Action, want, spec.TargetRef.Kind)
	}
	if t.Name == "" {
		return Plan{}, fmt.Errorf("target has no host name")
	}
	p, err := render(spec.Action, spec.Parameters, t)
	if err != nil {
		return Plan{}, fmt.Errorf("%s: %w", spec.Action, err)
	}
	if slices.Contains(Destructive, spec.Action) {
		p.Destructive = true
	}
	return p, nil
}

func render(action zfsv1.JobAction, ps map[string]string, t Target) (Plan, error) {
	name := t.Name
	switch action {
	case "pool.scrub":
		get, err := params(ps, "op")
		if err != nil {
			return Plan{}, err
		}
		switch op := get("op", "start"); op {
		case "start":
			return Plan{Steps: []Step{{Argv: []string{"zpool", "scrub", name}}}, Progress: ProgressScan}, nil
		case "pause":
			return Plan{Steps: []Step{{Argv: []string{"zpool", "scrub", "-p", name}}}}, nil
		case "stop":
			return Plan{Steps: []Step{{Argv: []string{"zpool", "scrub", "-s", name}}}}, nil
		default:
			return Plan{}, oneOf("op", op, "start", "pause", "stop")
		}
	case "pool.trim":
		get, err := params(ps, "device")
		if err != nil {
			return Plan{}, err
		}
		argv := []string{"zpool", "trim", "-w", name}
		if d := get("device", ""); d != "" {
			if err := devicePath("device", d); err != nil {
				return Plan{}, err
			}
			argv = append(argv, d)
		}
		return Plan{Steps: []Step{{Argv: argv}}}, nil
	case "pool.replace":
		get, err := params(ps, "old", "new")
		if err != nil {
			return Plan{}, err
		}
		old, nw := get("old", ""), get("new", "")
		if old == "" {
			return Plan{}, fmt.Errorf("parameter old is required")
		}
		if strings.HasPrefix(old, "-") || strings.ContainsAny(old, " \t\n") {
			return Plan{}, fmt.Errorf("parameter old=%q: must be a device path, vdev name or GUID", old)
		}
		if err := devicePath("new", nw); err != nil {
			return Plan{}, err
		}
		return Plan{Steps: []Step{{Argv: []string{"zpool", "replace", name, old, nw}}}, Progress: ProgressScan, NewDevices: []string{nw}}, nil
	case "pool.raidzExpand":
		get, err := params(ps, "vdev", "device")
		if err != nil {
			return Plan{}, err
		}
		v, d := get("vdev", ""), get("device", "")
		if !vdevName.MatchString(v) {
			return Plan{}, fmt.Errorf("parameter vdev=%q: must name a raidz vdev, e.g. raidz1-0", v)
		}
		if err := devicePath("device", d); err != nil {
			return Plan{}, err
		}
		return Plan{Steps: []Step{{Argv: []string{"zpool", "attach", "-w", name, v, d}}}, NewDevices: []string{d},
			Notes: []string{"RAIDZ expansion cannot be undone; the vdev keeps its parity level"}}, nil
	case "pool.checkpoint":
		get, err := params(ps, "op")
		if err != nil {
			return Plan{}, err
		}
		switch op := get("op", "create"); op {
		case "create":
			return Plan{Steps: []Step{{Argv: []string{"zpool", "checkpoint", name}}}}, nil
		case "discard":
			return Plan{Steps: []Step{{Argv: []string{"zpool", "checkpoint", "-d", "-w", name}}}, Destructive: true}, nil
		default:
			return Plan{}, oneOf("op", op, "create", "discard")
		}
	case "pool.upgrade":
		if _, err := params(ps); err != nil {
			return Plan{}, err
		}
		return Plan{Steps: []Step{{Argv: []string{"zpool", "upgrade", name}}}, Notes: []string{"enabling new features is irreversible; older OpenZFS can no longer import the pool"}}, nil
	case "pool.import":
		get, err := params(ps, "dir", "readonly")
		if err != nil {
			return Plan{}, err
		}
		argv := []string{"zpool", "import"}
		if d := get("dir", ""); d != "" {
			if err := devicePath("dir", d); err != nil {
				return Plan{}, err
			}
			argv = append(argv, "-d", d)
		}
		ro, err := boolParam("readonly", get("readonly", "false"))
		if err != nil {
			return Plan{}, err
		}
		if ro {
			argv = append(argv, "-o", "readonly=on")
		}
		return Plan{Steps: []Step{{Argv: append(argv, name)}}}, nil
	case "pool.export":
		if _, err := params(ps); err != nil {
			return Plan{}, err
		}
		return Plan{Steps: []Step{{Argv: []string{"zpool", "export", name}}}}, nil

	case "disk.locateLed":
		get, err := params(ps, "state")
		if err != nil {
			return Plan{}, err
		}
		switch st := get("state", "on"); st {
		case "on":
			return Plan{Steps: []Step{{Argv: []string{"ledctl", "locate=" + name}}}}, nil
		case "off":
			return Plan{Steps: []Step{{Argv: []string{"ledctl", "locate_off=" + name}}}}, nil
		default:
			return Plan{}, oneOf("state", st, "on", "off")
		}
	case "disk.wipe":
		get, err := params(ps, "mode")
		if err != nil {
			return Plan{}, err
		}
		steps := []Step{
			{Argv: []string{"zpool", "labelclear", "-f", name}, AllowFail: true},
			{Argv: []string{"wipefs", "-a", name}},
		}
		switch m := get("mode", "quick"); m {
		case "quick":
		case "discard":
			steps = append(steps, Step{Argv: []string{"blkdiscard", "-f", name}})
		default:
			return Plan{}, oneOf("mode", m, "quick", "discard")
		}
		return Plan{Steps: steps}, nil
	case "disk.burnIn":
		get, err := params(ps, "mode")
		if err != nil {
			return Plan{}, err
		}
		switch m := get("mode", "destructive"); m {
		case "destructive":
			return Plan{Steps: []Step{{Argv: []string{"badblocks", "-b", "4096", "-wsv", name}}}, Destructive: true,
				Notes: []string{"badblocks -w overwrites the whole disk four times; expect many hours per TB"}}, nil
		case "readonly":
			return Plan{Steps: []Step{{Argv: []string{"badblocks", "-b", "4096", "-sv", name}}}}, nil
		default:
			return Plan{}, oneOf("mode", m, "destructive", "readonly")
		}
	case "disk.smartTest":
		get, err := params(ps, "type")
		if err != nil {
			return Plan{}, err
		}
		ty := get("type", "short")
		if err := oneOf("type", ty, "short", "long", "conveyance"); err != nil {
			return Plan{}, err
		}
		return Plan{Steps: []Step{{Argv: []string{"smartctl", "-t", ty, name}}}, Progress: ProgressSMART}, nil

	case "dataset.unlock":
		get, err := params(ps, "mount")
		if err != nil {
			return Plan{}, err
		}
		e, err := encryption(t)
		if err != nil {
			return Plan{}, err
		}
		step := Step{Argv: []string{"zfs", "load-key", name}}
		if e.KeyProvider != "raw-keyfile" {
			step = Step{Argv: []string{"zfs", "load-key", "-L", "prompt", name}, Key: &KeyInput{Purpose: KeyCurrent, Encryption: e}}
		}
		steps := []Step{step}
		mount, err := boolParam("mount", get("mount", "true"))
		if err != nil {
			return Plan{}, err
		}
		if mount {
			steps = append(steps, Step{Argv: []string{"zfs", "mount", name}})
		}
		return Plan{Steps: steps}, nil
	case "dataset.rotateKey":
		get, err := params(ps, "secretName", "secretKey", "keyFilePath")
		if err != nil {
			return Plan{}, err
		}
		e, err := encryption(t)
		if err != nil {
			return Plan{}, err
		}
		next := e
		if e.KeyRef != nil {
			r := *e.KeyRef
			next.KeyRef = &r
		} else {
			next.KeyRef = &zfsv1.KeyRef{}
		}
		next.KeyRef.SecretName = get("secretName", next.KeyRef.SecretName)
		next.KeyRef.SecretKey = get("secretKey", next.KeyRef.SecretKey)
		next.KeyRef.KeyFilePath = get("keyFilePath", next.KeyRef.KeyFilePath)
		if err := ValidateEncryption(next); err != nil {
			return Plan{}, err
		}
		format, location := KeyFormat(next)
		argv := []string{"zfs", "change-key", "-o", "keyformat=" + format, "-o", "keylocation=" + location, name}
		p := Plan{}
		if next.KeyProvider == "raw-keyfile" {
			cur := ""
			if e.KeyRef != nil {
				cur = e.KeyRef.KeyFilePath
			}
			if next.KeyRef.KeyFilePath == cur {
				return Plan{}, fmt.Errorf("raw-keyfile rotation needs a new keyFilePath parameter")
			}
			p.Steps = []Step{{Argv: argv}}
		} else {
			p.Steps = []Step{{Argv: argv, Key: &KeyInput{Purpose: KeyNew, Encryption: next}}}
		}
		switch next.KeyProvider {
		case "tpm2", "tang-clevis":
			p.Notes = append(p.Notes, "the sealed new key is stored in "+JWEPendingProperty+" before change-key and moved to "+JWEProperty+" after it succeeds")
		default:
			p.Notes = append(p.Notes, "update the ZFSDataset's spec.encryption.keyRef to the new key after this job succeeds")
		}
		return p, nil
	case "dataset.rollback":
		get, err := params(ps, "snapshot", "recursive")
		if err != nil {
			return Plan{}, err
		}
		s := get("snapshot", "")
		if !snapName.MatchString(s) {
			return Plan{}, fmt.Errorf("parameter snapshot=%q: must be a snapshot name (the part after @)", s)
		}
		rec, err := boolParam("recursive", get("recursive", "false"))
		if err != nil {
			return Plan{}, err
		}
		argv := []string{"zfs", "rollback"}
		if rec {
			argv = append(argv, "-r")
		}
		return Plan{Steps: []Step{{Argv: append(argv, name+"@"+s)}}, Notes: []string{"rollback discards every change made after the snapshot"}}, nil
	case "dataset.clone":
		get, err := params(ps, "snapshot", "target")
		if err != nil {
			return Plan{}, err
		}
		s, dst := get("snapshot", ""), get("target", "")
		if !snapName.MatchString(s) {
			return Plan{}, fmt.Errorf("parameter snapshot=%q: must be a snapshot name (the part after @)", s)
		}
		if !datasetName.MatchString(dst) || strings.Contains(dst, "//") || !strings.HasPrefix(dst, t.Pool+"/") {
			return Plan{}, fmt.Errorf("parameter target=%q: must be a dataset in pool %s", dst, t.Pool)
		}
		return Plan{Steps: []Step{{Argv: []string{"zfs", "clone", name + "@" + s, dst}}}, GrowsData: true}, nil
	case "dataset.fioBenchmark":
		get, err := params(ps, "rw", "bs", "size", "runtime")
		if err != nil {
			return Plan{}, err
		}
		rw := get("rw", "randrw")
		if err := oneOf("rw", rw, "read", "write", "randread", "randwrite", "rw", "randrw"); err != nil {
			return Plan{}, err
		}
		bs, size := get("bs", "4k"), get("size", "1G")
		if !sizeArg.MatchString(bs) || !sizeArg.MatchString(size) {
			return Plan{}, fmt.Errorf("parameters bs and size must be sizes like 4k or 1G")
		}
		rt, err := strconv.Atoi(get("runtime", "60"))
		if err != nil || rt < 1 || rt > 3600 {
			return Plan{}, fmt.Errorf("parameter runtime: 1..3600 seconds")
		}
		mp := t.Mountpoint
		if !filepath.IsAbs(mp) {
			return Plan{}, fmt.Errorf("dataset %s is not mounted (mountpoint %q)", name, mp)
		}
		argv := []string{"fio", "--name=booty-bench", "--filename=" + filepath.Join(mp, ".booty-fio-bench"),
			"--rw=" + rw, "--bs=" + bs, "--size=" + size, "--runtime=" + strconv.Itoa(rt), "--time_based",
			"--ioengine=psync", "--unlink=1", "--output-format=json"}
		return Plan{Steps: []Step{{Argv: argv}}, Progress: ProgressTimed, Duration: time.Duration(rt) * time.Second, GrowsData: true}, nil
	}
	return Plan{}, fmt.Errorf("unsupported action")
}

func encryption(t Target) (zfsv1.Encryption, error) {
	if t.Encryption == nil || !t.Encryption.Enabled {
		return zfsv1.Encryption{}, fmt.Errorf("dataset %s has no spec.encryption", t.Name)
	}
	if err := ValidateEncryption(*t.Encryption); err != nil {
		return zfsv1.Encryption{}, err
	}
	return *t.Encryption, nil
}
