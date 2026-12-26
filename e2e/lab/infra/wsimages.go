package infra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// WSTags are the workstation image tags, each a stage of
// hack/lab/ws/Containerfile (spec §4.6): v2 changes only a marker file,
// v3-bad adds a greenboot required check that always fails.
var WSTags = []string{"v1", "v2", "v3-bad"}

// WSRepository is the workstation image in the lab registry.
const WSRepository = labenv.RegistryAddr + "/booty-lab-ws"

// WSImage is the lab registry reference of one of WSTags.
func WSImage(tag string) string { return WSRepository + ":" + tag }

// WSBaseImage is the bootc-image-builder disk of v1 that ws1's and ws2's
// root disks overlay.
func WSBaseImage(st labenv.State) string { return st.Path("images", "ws-v1.qcow2") }

// WSBaseKey is the vm.Manifest.Images key under which a checkpoint records
// WSBaseStamp, the v1 its ws1 and ws2 disks overlay.
const WSBaseKey = "ws-v1.qcow2"

// WSBaseStamp is the v1 digest ws-v1.qcow2 was built from (its .digest
// stamp), or "" when there is no stamp.
func WSBaseStamp(st labenv.State) (string, error) {
	data, err := os.ReadFile(WSBaseImage(st) + ".digest")
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

// CheckWSBase refuses a checkpoint whose ws1/ws2 disks (wsDisks) overlay
// another ws-v1.qcow2 than the current one. A checkpoint copies the
// overlays but not the base, and a fresh `up` rebuilds the base when v1
// changes; an overlay is only valid on the exact base it was created on.
func CheckWSBase(phase int, wsDisks bool, saved, current string) error {
	if !wsDisks || saved == current {
		return nil
	}
	return fmt.Errorf("checkpoint phase %d holds ws1/ws2 disks that overlay ws-v1.qcow2 of v1 %q, but the current base is of v1 %q; run `hack/lab/lab run --fresh`", phase, saved, current)
}

// CheckpointWSBase is CheckWSBase for the checkpoint of phase, whose
// manifest recorded images.
func CheckpointWSBase(st labenv.State, phase int, images map[string]string) error {
	wsDisks := false
	for _, m := range []labenv.Machine{labenv.WS1, labenv.WS2} {
		if _, err := os.Stat(filepath.Join(st.CheckpointDir(phase), "vms", m.Name)); err == nil {
			wsDisks = true
		}
	}
	current, err := WSBaseStamp(st)
	if err != nil {
		return err
	}
	return CheckWSBase(phase, wsDisks, images[WSBaseKey], current)
}

// WSTextfileDir is node_exporter's textfile collector directory in the
// image. booty_bootc_staged_failed lands there, and phase 7 writes its
// test metrics there.
const WSTextfileDir = "/var/lib/node_exporter/textfile_collector"

// wsBuildArgKeys are the versions.env pins the Containerfile takes as build
// args. OTELCOL_IMAGE is not in labenv.RequiredVersionKeys, so
// BuildWorkstationImages checks these itself instead of letting
// Versions.Get panic.
var wsBuildArgKeys = []string{"WS_BASE_IMAGE", "OTELCOL_IMAGE", "FLIGHTCTL_AGENT_VERSION"}

// containersStorage is root's podman storage, which bootc-image-builder
// reads the freshly built v1 from.
const containersStorage = "/var/lib/containers/storage"

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// wsPins fails, naming every missing key, unless the build args and
// BIB_IMAGE are set.
func wsPins(v labenv.Versions) error {
	var missing []string
	for _, k := range append([]string{"BIB_IMAGE"}, wsBuildArgKeys...) {
		if v[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("hack/lab/versions.env lacks %s", strings.Join(missing, ", "))
	}
	return nil
}

// wsBuildArgs is the rootful `podman build` of one tag. labDir is the
// "lab" build context with ca.crt and authorized_keys.
func wsBuildArgs(v labenv.Versions, labDir, wsDir, tag string) []string {
	args := []string{"podman", "build", "--target", tag, "--build-context", "lab=" + labDir}
	for _, k := range wsBuildArgKeys {
		args = append(args, "--build-arg", k+"="+v[k])
	}
	return append(args, "--tag", WSImage(tag), wsDir)
}

// bibArgs is the rootful bootc-image-builder run that turns v1 into
// <out>/qcow2/disk.qcow2. bluefin ships no bootc install config, so the
// root filesystem type must be given.
func bibArgs(v labenv.Versions, out, config string, uid, gid int) []string {
	return []string{"podman", "run", "--rm", "--privileged", "--pull=missing",
		"--security-opt", "label=type:unconfined_t",
		"-v", containersStorage + ":" + containersStorage,
		"-v", out + ":/output",
		"-v", config + ":/config.toml:ro",
		v["BIB_IMAGE"],
		"--type", "qcow2", "--rootfs", "xfs", "--config", "/config.toml",
		"--chown", strconv.Itoa(uid) + ":" + strconv.Itoa(gid),
		WSImage("v1")}
}

// wsRootMinGiB is the root filesystem size BIB makes: the workstations'
// 64 GiB disk less room for the EFI and /boot partitions, so the overlay
// is never smaller than the disk it overlays.
var wsRootMinGiB = labenv.WS1.RootGiB - 4

// renderBIBConfig renders hack/lab/ws/bib-config.toml.tmpl.
func renderBIBConfig(tmpl string, rootMinGiB int) (string, error) {
	t, err := template.New("bib-config").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	err = t.Execute(&b, map[string]int{"RootMinGiB": rootMinGiB})
	return b.String(), err
}

// parseDigest checks a `podman push --digestfile` file.
func parseDigest(data []byte) (string, error) {
	d := strings.TrimSpace(string(data))
	if !digestRe.MatchString(d) {
		return "", fmt.Errorf("push digest %q is not sha256:<64 hex>", d)
	}
	return d, nil
}

// rebuildBase decides whether ws-v1.qcow2 is (re)built. A missing base is
// built unless workstation disks still overlay it; a base from another v1
// is replaced only while no workstation disk overlays it, because an
// overlay is only valid on the exact base it was created on.
func rebuildBase(haveBase bool, stamp, v1Digest string, overlaid bool) (bool, error) {
	switch {
	case !haveBase && overlaid:
		return false, errors.New("ws1/ws2 disks overlay a missing ws-v1.qcow2; run `hack/lab/lab down` first")
	case !haveBase:
		return true, nil
	default:
		return stamp != v1Digest && !overlaid, nil
	}
}

// checkBaseSize fails when the disk's virtual size (from `qemu-img info
// --output=json`) exceeds the workstations' root disk.
func checkBaseSize(info []byte, maxGiB int) error {
	var doc struct {
		VirtualSize int64 `json:"virtual-size"`
	}
	if err := json.Unmarshal(info, &doc); err != nil {
		return fmt.Errorf("qemu-img info: %w", err)
	}
	if doc.VirtualSize <= 0 || doc.VirtualSize > int64(maxGiB)<<30 {
		return fmt.Errorf("ws-v1.qcow2 is %d bytes; want 1..%d GiB", doc.VirtualSize, maxGiB)
	}
	return nil
}

// BuildWorkstationImages builds v1, v2 and v3-bad from hack/lab/ws with
// rootful podman (spec §4.9), with the lab CA and the lab SSH
// public key in the "lab" build context, pushes them to the lab registry
// and returns tag -> manifest digest. It then makes sure
// <state>/images/ws-v1.qcow2 is a bootc-image-builder disk of v1 (see
// rebuildBase); <state>/images/ws-v1.qcow2.digest records which v1.
func BuildWorkstationImages(ctx context.Context, env labenv.Env, v labenv.Versions, ca CA) (map[string]string, error) {
	if err := wsPins(v); err != nil {
		return nil, err
	}
	repo, err := labenv.RepoRoot()
	if err != nil {
		return nil, err
	}
	st := env.State
	images := st.Path("images")
	labDir := filepath.Join(images, "ws-lab")
	if err := os.MkdirAll(labDir, 0o755); err != nil {
		return nil, err
	}
	pub, err := os.ReadFile(st.SSHKey() + ".pub")
	if err != nil {
		return nil, err
	}
	if err := labenv.WriteFileAtomic(filepath.Join(labDir, "ca.crt"), ca.CertPEM, 0o644); err != nil {
		return nil, err
	}
	if err := labenv.WriteFileAtomic(filepath.Join(labDir, "authorized_keys"), pub, 0o644); err != nil {
		return nil, err
	}
	certDir, err := pushCertDir(st)
	if err != nil {
		return nil, err
	}
	wsDir := filepath.Join(repo, "hack", "lab", "ws")
	digests := map[string]string{}
	for _, tag := range WSTags {
		if _, err := sudo(ctx, env, wsBuildArgs(v, labDir, wsDir, tag)...); err != nil {
			return digests, fmt.Errorf("build %s: %w", WSImage(tag), err)
		}
		d, err := pushWS(ctx, env, images, certDir, tag)
		if err != nil {
			return digests, err
		}
		digests[tag] = d
	}
	return digests, ensureBaseImage(ctx, env, v, filepath.Join(wsDir, "bib-config.toml.tmpl"), digests["v1"])
}

// pushWS pushes one tag through the lab CA and returns its digest.
func pushWS(ctx context.Context, env labenv.Env, dir, certDir, tag string) (string, error) {
	f, err := os.CreateTemp(dir, ".digest-*")
	if err != nil {
		return "", err
	}
	_ = f.Close()
	defer removeQuietly(f.Name())
	if _, err := sudo(ctx, env, "podman", "push", "--cert-dir", certDir, "--digestfile", f.Name(), WSImage(tag)); err != nil {
		return "", fmt.Errorf("push %s: %w", WSImage(tag), err)
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		return "", err
	}
	return parseDigest(data)
}

// ensureBaseImage runs bootc-image-builder when rebuildBase says so.
func ensureBaseImage(ctx context.Context, env labenv.Env, v labenv.Versions, tmplPath, v1Digest string) error {
	st := env.State
	base := WSBaseImage(st)
	stampPath := base + ".digest"
	stamp, err := os.ReadFile(stampPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, baseErr := os.Stat(base)
	if baseErr != nil && !errors.Is(baseErr, fs.ErrNotExist) {
		return baseErr
	}
	overlaid := false
	for _, m := range []labenv.Machine{labenv.WS1, labenv.WS2} {
		if _, err := os.Stat(st.VMDir(m.Name)); err == nil {
			overlaid = true
		}
	}
	rebuild, err := rebuildBase(baseErr == nil, strings.TrimSpace(string(stamp)), v1Digest, overlaid)
	if err != nil || !rebuild {
		return err
	}
	tmpl, err := os.ReadFile(tmplPath)
	if err != nil {
		return err
	}
	config, err := renderBIBConfig(string(tmpl), wsRootMinGiB)
	if err != nil {
		return err
	}
	images := filepath.Dir(base)
	configPath := filepath.Join(images, "bib-config.toml")
	if err := labenv.WriteFileAtomic(configPath, []byte(config), 0o644); err != nil {
		return err
	}
	out := filepath.Join(images, "bib")
	if err := os.RemoveAll(out); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := os.Remove(stampPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := sudo(ctx, env, bibArgs(v, out, configPath, os.Getuid(), os.Getgid())...); err != nil {
		return fmt.Errorf("bootc-image-builder: %w", err)
	}
	disk := filepath.Join(out, "qcow2", "disk.qcow2")
	info, err := labenv.Output(env.Command(ctx, "qemu-img", "info", "--output=json", disk))
	if err != nil {
		return err
	}
	if err := checkBaseSize([]byte(info), labenv.WS1.RootGiB); err != nil {
		return err
	}
	if err := os.Chmod(disk, 0o644); err != nil {
		return err
	}
	if err := os.Rename(disk, base); err != nil {
		return err
	}
	if err := os.RemoveAll(out); err != nil {
		return err
	}
	return labenv.WriteFileAtomic(stampPath, []byte(v1Digest+"\n"), 0o644)
}
