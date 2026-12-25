package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// ShutdownTimeout bounds how long Checkpoint waits for each running domain
// to power off. Running past it fails the checkpoint (spec §4.8).
const ShutdownTimeout = 5 * time.Minute

// swtpmDir is where libvirt keeps each domain's swtpm state, as
// <swtpmDir>/<uuid>. Tests point it at a temporary directory.
var swtpmDir = "/var/lib/libvirt/swtpm"

// stateItems are the state-root entries a checkpoint copies besides the
// VMs: the lab Booty's data dir, the registry and MinIO volumes, the suite's
// shared values, and the MinIO credentials that match the MinIO volume.
var stateItems = []string{"booty-data", "services", "values.json", "minio.json"}

// Manifest describes a checkpoint. Running lists the domains that were
// running when it was taken; Checkpoint fills it in.
type Manifest struct {
	Phase     int               `json:"phase"`
	PRSHA     string            `json:"prSHA"`
	LabSHA    string            `json:"labSHA"`
	Bluefin   string            `json:"bluefin"`
	Images    map[string]string `json:"images"`
	Running   []string          `json:"running"`
	CreatedAt time.Time         `json:"createdAt"`
}

func manifestPath(dir string) string { return filepath.Join(dir, "manifest.json") }

// copyTree copies src to dst, which must not exist, sharing blocks
// (reflink) where the filesystem allows it.
func copyTree(ctx context.Context, env labenv.Env, src, dst string) error {
	_, err := labenv.Output(env.Command(ctx, "cp", "-R", "--reflink=auto", "--preserve=mode,timestamps,links", "--no-target-directory", src, dst))
	return err
}

// copyIfExists copies src to dst when src exists.
func copyIfExists(ctx context.Context, env labenv.Env, src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return copyTree(ctx, env, src, dst)
}

// shutdownAll shuts the domains down in parallel.
func shutdownAll(ctx context.Context, env labenv.Env, doms []string, timeout time.Duration) error {
	errs := make([]error, len(doms))
	var wg sync.WaitGroup
	for i, d := range doms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = Shutdown(ctx, env, d, timeout)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// saveTPM writes the domain's swtpm state, if it has any, to file as a tar
// archive that keeps owners and SELinux labels. Reading libvirt's swtpm
// directory needs root (spec §4.9); the archive itself belongs
// to the user, so Prune can delete it. labenv.Output captures the
// command's stdout itself, so the archive comes back as its result; the
// state is a few files of some kilobytes.
func saveTPM(ctx context.Context, env labenv.Env, domain, file string) error {
	uuid, err := virsh(ctx, env, "domuuid", domain)
	if err != nil {
		return err
	}
	archive, err := labenv.Output(env.Sudo(ctx, "sh", "-c", `test ! -d "$1" || exec tar --selinux --xattrs -C "$1" -cf - .`, "sh",
		filepath.Join(swtpmDir, strings.TrimSpace(uuid))))
	if err != nil {
		return fmt.Errorf("save swtpm state of %s: %w", domain, err)
	}
	if archive == "" {
		return nil // no swtpm state
	}
	return os.WriteFile(file, []byte(archive), 0o644)
}

// restoreTPM replaces the domain's swtpm state with the archive file.
func restoreTPM(ctx context.Context, env labenv.Env, domain, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	uuid, err := virsh(ctx, env, "domuuid", domain)
	if err != nil {
		return err
	}
	cmd := env.Sudo(ctx, "sh", "-c", `rm -rf "$1" && mkdir -p "$1" && exec tar --selinux --xattrs --same-owner -C "$1" -xpf -`, "sh",
		filepath.Join(swtpmDir, strings.TrimSpace(uuid)))
	cmd.Stdin = f
	if _, err := labenv.Output(cmd); err != nil {
		return fmt.Errorf("restore swtpm state of %s: %w", domain, err)
	}
	return nil
}

// Checkpoint shuts down every running lab domain (failing, never
// destroying, when one outlasts ShutdownTimeout), then copies each lab
// domain's inactive XML, its State.VMDir (disks and NVRAM) and its swtpm
// state, plus the stateItems, into State.CheckpointDir(man.Phase), and
// writes manifest.json there. Copies are reflinks where the filesystem
// allows. The domains stay shut off; StartRunning restarts them. The lab
// Booty and the services keep running: with every VM off nothing writes
// to their data.
func Checkpoint(ctx context.Context, env labenv.Env, man Manifest) error {
	st := env.State
	doms, err := Domains(ctx, env)
	if err != nil {
		return err
	}
	man.Running = []string{}
	for _, d := range doms {
		state, err := DomainState(ctx, env, d)
		if err != nil {
			return err
		}
		if state != StateShutOff {
			man.Running = append(man.Running, d)
		}
	}
	if err := shutdownAll(ctx, env, man.Running, ShutdownTimeout); err != nil {
		return fmt.Errorf("checkpoint phase %d: %w", man.Phase, err)
	}

	final := st.CheckpointDir(man.Phase)
	tmp := final + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(tmp, "vms"), 0o755); err != nil {
		return err
	}
	for _, d := range doms {
		doc, err := virsh(ctx, env, "dumpxml", "--inactive", d)
		if err != nil {
			return err
		}
		base := filepath.Join(tmp, "vms", shortName(d))
		if err := os.WriteFile(base+".xml", []byte(doc), 0o644); err != nil {
			return err
		}
		if err := copyIfExists(ctx, env, st.VMDir(shortName(d)), base); err != nil {
			return err
		}
		if err := saveTPM(ctx, env, d, base+".tpm.tar"); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(tmp, "state"), 0o755); err != nil {
		return err
	}
	for _, item := range stateItems {
		if err := copyIfExists(ctx, env, st.Path(item), filepath.Join(tmp, "state", item)); err != nil {
			return err
		}
	}
	man.CreatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(manifestPath(tmp), append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(final); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

// LoadManifest reads the manifest of the checkpoint for phase.
func LoadManifest(st labenv.State, phase int) (Manifest, error) {
	var man Manifest
	path := manifestPath(st.CheckpointDir(phase))
	data, err := os.ReadFile(path)
	if err != nil {
		return man, fmt.Errorf("checkpoint phase %d: %w", phase, err)
	}
	if err := json.Unmarshal(data, &man); err != nil {
		return man, fmt.Errorf("%s: %w", path, err)
	}
	return man, nil
}

// RestoreFiles puts the checkpoint for phase back: it destroys and
// undefines every lab domain, replaces State's vms directory and the
// stateItems with the checkpoint's copies, redefines the saved domains and
// restores their swtpm state. It starts nothing. The caller stops the lab
// Booty and the services before, because their data is replaced, and
// starts them again before StartRunning.
func RestoreFiles(ctx context.Context, env labenv.Env, phase int) (Manifest, error) {
	st := env.State
	man, err := LoadManifest(st, phase)
	if err != nil {
		return man, err
	}
	dir := st.CheckpointDir(phase)
	doms, err := Domains(ctx, env)
	if err != nil {
		return man, err
	}
	for _, d := range doms {
		if err := Destroy(ctx, env, d); err != nil {
			return man, err
		}
		if err := Undefine(ctx, env, d); err != nil {
			return man, err
		}
	}
	if err := os.RemoveAll(st.Path("vms")); err != nil {
		return man, err
	}
	if err := os.MkdirAll(st.Path("vms"), 0o755); err != nil {
		return man, err
	}
	saved, err := filepath.Glob(filepath.Join(dir, "vms", "*.xml"))
	if err != nil {
		return man, err
	}
	for _, doc := range saved {
		name := strings.TrimSuffix(filepath.Base(doc), ".xml")
		base := strings.TrimSuffix(doc, ".xml")
		if err := copyIfExists(ctx, env, base, st.VMDir(name)); err != nil {
			return man, err
		}
		if _, err := virsh(ctx, env, "define", doc); err != nil {
			return man, err
		}
		if _, err := os.Stat(base + ".tpm.tar"); err == nil {
			if err := restoreTPM(ctx, env, labenv.Prefix+"-"+name, base+".tpm.tar"); err != nil {
				return man, err
			}
		}
	}
	for _, item := range stateItems {
		if err := os.RemoveAll(st.Path(item)); err != nil {
			return man, err
		}
		if err := copyIfExists(ctx, env, filepath.Join(dir, "state", item), st.Path(item)); err != nil {
			return man, err
		}
	}
	return man, nil
}

// StartRunning starts the domains the manifest lists as running.
func StartRunning(ctx context.Context, env labenv.Env, man Manifest) error {
	for _, d := range man.Running {
		if err := Start(ctx, env, d); err != nil {
			return err
		}
	}
	return nil
}

// Restore is RestoreFiles followed by StartRunning, for callers whose lab
// Booty and services are already stopped and need no restart in between.
// `lab run --from` restarts them between the two steps instead.
func Restore(ctx context.Context, env labenv.Env, phase int) (Manifest, error) {
	man, err := RestoreFiles(ctx, env, phase)
	if err != nil {
		return man, err
	}
	return man, StartRunning(ctx, env, man)
}

var checkpointName = regexp.MustCompile(`^phase(\d+)$`)

// ListCheckpoints returns the manifests of all complete checkpoints,
// ordered by phase.
func ListCheckpoints(st labenv.State) ([]Manifest, error) {
	entries, err := os.ReadDir(st.Path("checkpoints"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var mans []Manifest
	for _, e := range entries {
		if !e.IsDir() || !checkpointName.MatchString(e.Name()) {
			continue
		}
		data, err := os.ReadFile(manifestPath(filepath.Join(st.Path("checkpoints"), e.Name())))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var man Manifest
		if err := json.Unmarshal(data, &man); err != nil {
			return nil, fmt.Errorf("checkpoint %s: %w", e.Name(), err)
		}
		mans = append(mans, man)
	}
	slices.SortFunc(mans, func(a, b Manifest) int { return a.Phase - b.Phase })
	return mans, nil
}

// Prune deletes all but the keep newest checkpoints (by CreatedAt), and
// any unfinished one.
func Prune(st labenv.State, keep int) error {
	if keep < 0 {
		return fmt.Errorf("keep must not be negative, got %d", keep)
	}
	stale, err := filepath.Glob(filepath.Join(st.Path("checkpoints"), "phase*.tmp"))
	if err != nil {
		return err
	}
	for _, dir := range stale {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	mans, err := ListCheckpoints(st)
	if err != nil {
		return err
	}
	slices.SortFunc(mans, func(a, b Manifest) int { return b.CreatedAt.Compare(a.CreatedAt) })
	for _, man := range mans[min(keep, len(mans)):] {
		if err := os.RemoveAll(st.CheckpointDir(man.Phase)); err != nil {
			return err
		}
	}
	return nil
}
