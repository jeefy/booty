package infra

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func wsDirT(t *testing.T) string {
	t.Helper()
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(repo, "hack", "lab", "ws")
}

func readT(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var wsTestVersions = labenv.Versions{
	"WS_BASE_IMAGE":           "ghcr.io/ublue-os/bluefin:stable@sha256:aa",
	"OTELCOL_IMAGE":           "docker.io/otel/opentelemetry-collector-contrib:0.167.0@sha256:bb",
	"FLIGHTCTL_AGENT_VERSION": "1.4.2",
	"BIB_IMAGE":               "quay.io/centos-bootc/bootc-image-builder:latest@sha256:cc",
}

// ws1 and ws2 get the nodes' systemd-coredump cap from their first boot:
// the image ships it.
func TestWSImageCapsCoredumps(t *testing.T) {
	got := readT(t, filepath.Join(wsDirT(t), "files", "etc", "systemd", "coredump.conf.d", "50-lab-cap.conf"))
	if got != wantCoredumpCap {
		t.Errorf("the workstation image's coredump drop-in is\n%s\nwant\n%s", got, wantCoredumpCap)
	}
}

func TestWSNames(t *testing.T) {
	if got := WSImage("v3-bad"); got != "10.77.0.1:5000/booty-lab-ws:v3-bad" {
		t.Errorf("WSImage = %s", got)
	}
	if got := WSBaseImage(labenv.State{Root: "/s"}); got != "/s/images/ws-v1.qcow2" {
		t.Errorf("WSBaseImage = %s", got)
	}
	if !slices.Equal(WSTags, []string{"v1", "v2", "v3-bad"}) {
		t.Errorf("WSTags = %v", WSTags)
	}
}

func TestWSPins(t *testing.T) {
	if err := wsPins(wsTestVersions); err != nil {
		t.Errorf("full pins: %v", err)
	}
	err := wsPins(labenv.Versions{"WS_BASE_IMAGE": "x"})
	if err == nil {
		t.Fatal("missing pins accepted")
	}
	for _, k := range []string{"BIB_IMAGE", "OTELCOL_IMAGE", "FLIGHTCTL_AGENT_VERSION"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("error %q does not name %s", err, k)
		}
	}
	if strings.Contains(err.Error(), "WS_BASE_IMAGE") {
		t.Errorf("error %q names a present key", err)
	}
}

func TestWSBuildArgs(t *testing.T) {
	got := wsBuildArgs(wsTestVersions, "/s/images/ws-lab", "/r/hack/lab/ws", "v2")
	want := []string{"podman", "build", "--target", "v2", "--build-context", "lab=/s/images/ws-lab",
		"--build-arg", "WS_BASE_IMAGE=ghcr.io/ublue-os/bluefin:stable@sha256:aa",
		"--build-arg", "OTELCOL_IMAGE=docker.io/otel/opentelemetry-collector-contrib:0.167.0@sha256:bb",
		"--build-arg", "FLIGHTCTL_AGENT_VERSION=1.4.2",
		"--tag", "10.77.0.1:5000/booty-lab-ws:v2", "/r/hack/lab/ws"}
	if !slices.Equal(got, want) {
		t.Errorf("wsBuildArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestBIBArgs(t *testing.T) {
	got := bibArgs(wsTestVersions, "/s/images/bib", "/s/images/bib-config.toml", 1000, 1001)
	want := []string{"podman", "run", "--rm", "--privileged", "--pull=missing",
		"--security-opt", "label=type:unconfined_t",
		"-v", "/var/lib/containers/storage:/var/lib/containers/storage",
		"-v", "/s/images/bib:/output",
		"-v", "/s/images/bib-config.toml:/config.toml:ro",
		"quay.io/centos-bootc/bootc-image-builder:latest@sha256:cc",
		"--type", "qcow2", "--rootfs", "xfs", "--config", "/config.toml",
		"--chown", "1000:1001", "10.77.0.1:5000/booty-lab-ws:v1"}
	if !slices.Equal(got, want) {
		t.Errorf("bibArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestRenderBIBConfig(t *testing.T) {
	if wsRootMinGiB != 60 {
		t.Errorf("wsRootMinGiB = %d, want 60 (64 GiB disk less 4)", wsRootMinGiB)
	}
	got, err := renderBIBConfig(readT(t, filepath.Join(wsDirT(t), "bib-config.toml.tmpl")), wsRootMinGiB)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`[[customizations.filesystem]]`, `mountpoint = "/"`, `minsize = "60 GiB"`} {
		if !containsLine(got, line) {
			t.Errorf("bib config lacks %s:\n%s", line, got)
		}
	}
	if _, err := renderBIBConfig("{{.Nope}}", 1); err == nil {
		t.Error("unknown template key accepted")
	}
}

func TestParseDigest(t *testing.T) {
	good := "sha256:" + strings.Repeat("ab", 32)
	if got, err := parseDigest([]byte(good + "\n")); err != nil || got != good {
		t.Errorf("parseDigest(good) = %q, %v", got, err)
	}
	for _, bad := range []string{"", "sha256:abc", "sha512:" + strings.Repeat("ab", 32), strings.Repeat("ab", 32)} {
		if _, err := parseDigest([]byte(bad)); err == nil {
			t.Errorf("parseDigest(%q) accepted", bad)
		}
	}
}

func TestRebuildBase(t *testing.T) {
	for _, tc := range []struct {
		name           string
		have, overlaid bool
		stamp          string
		want, wantErr  bool
	}{
		{"missing", false, false, "", true, false},
		{"missing under overlays", false, true, "", false, true},
		{"current", true, false, "sha256:1", false, false},
		{"current under overlays", true, true, "sha256:1", false, false},
		{"stale", true, false, "sha256:0", true, false},
		{"no stamp", true, false, "", true, false},
		{"stale under overlays is kept", true, true, "sha256:0", false, false},
	} {
		got, err := rebuildBase(tc.have, tc.stamp, "sha256:1", tc.overlaid)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%s: rebuildBase = %v, %v; want %v, error %v", tc.name, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestCheckBaseSize(t *testing.T) {
	for _, tc := range []struct {
		info string
		ok   bool
	}{
		{`{"virtual-size": 66035122176, "format": "qcow2"}`, true},
		{`{"virtual-size": 68719476736}`, true},
		{`{"virtual-size": 68719476737}`, false},
		{`{"virtual-size": 0}`, false},
		{`not json`, false},
	} {
		if err := checkBaseSize([]byte(tc.info), 64); (err == nil) != tc.ok {
			t.Errorf("checkBaseSize(%s) = %v, want ok=%v", tc.info, err, tc.ok)
		}
	}
}

func TestCheckWSBase(t *testing.T) {
	for _, tc := range []struct {
		name           string
		wsDisks        bool
		saved, current string
		ok             bool
	}{
		{"same base", true, "sha256:1", "sha256:1", true},
		{"rebuilt base", true, "sha256:0", "sha256:1", false},
		{"no stamp saved", true, "", "sha256:1", false},
		{"no ws disks yet", false, "sha256:0", "sha256:1", true},
	} {
		err := CheckWSBase(7, tc.wsDisks, tc.saved, tc.current)
		if (err == nil) != tc.ok {
			t.Errorf("%s: CheckWSBase = %v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && (!strings.Contains(err.Error(), "phase 7") || !strings.Contains(err.Error(), "run --fresh")) {
			t.Errorf("%s: error %q names neither the phase nor the way out", tc.name, err)
		}
	}
}

func TestCheckpointWSBase(t *testing.T) {
	st := labenv.State{Root: t.TempDir()}
	if got, err := WSBaseStamp(st); got != "" || err != nil {
		t.Fatalf("WSBaseStamp without a stamp = %q, %v", got, err)
	}
	if err := os.MkdirAll(st.Path("images"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(WSBaseImage(st)+".digest", []byte("sha256:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := WSBaseStamp(st); got != "sha256:1" || err != nil {
		t.Fatalf("WSBaseStamp = %q, %v", got, err)
	}
	stale := map[string]string{WSBaseKey: "sha256:0"}
	if err := CheckpointWSBase(st, 5, stale); err != nil {
		t.Errorf("checkpoint without ws disks refused: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(st.CheckpointDir(6), "vms", "ws2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckpointWSBase(st, 6, stale); err == nil {
		t.Error("ws2 disks on a rebuilt base accepted")
	}
	if err := CheckpointWSBase(st, 6, map[string]string{WSBaseKey: "sha256:1"}); err != nil {
		t.Errorf("ws2 disks on the current base refused: %v", err)
	}
}

// TestContainerfileMatchesBuild keeps the Containerfile's stages and ARGs in
// step with WSTags and wsBuildArgKeys.
func TestContainerfileMatchesBuild(t *testing.T) {
	cf := readT(t, filepath.Join(wsDirT(t), "Containerfile"))
	stages := regexp.MustCompile(`(?m)^FROM \S+ AS (\S+)$`).FindAllStringSubmatch(cf, -1)
	var names []string
	for _, s := range stages {
		names = append(names, s[1])
	}
	for _, tag := range WSTags {
		if !slices.Contains(names, tag) {
			t.Errorf("Containerfile has no stage %s (stages %v)", tag, names)
		}
	}
	var args []string
	for _, m := range regexp.MustCompile(`(?m)^ARG (\S+)$`).FindAllStringSubmatch(cf, -1) {
		args = append(args, m[1])
	}
	slices.Sort(args)
	want := slices.Clone(wsBuildArgKeys)
	slices.Sort(want)
	if !slices.Equal(args, want) {
		t.Errorf("Containerfile ARGs %v, want %v", args, want)
	}
}

// TestImageTelemetryContract pins what docs/fleet.md ("Workstation
// telemetry") and phase 7 need from the image: node_exporter on
// 127.0.0.1:9101 with the textfile collector at WSTextfileDir.
func TestImageTelemetryContract(t *testing.T) {
	dir := wsDirT(t)
	ne := readT(t, filepath.Join(dir, "files", "etc", "default", "prometheus-node-exporter"))
	for _, flag := range []string{"--web.listen-address=127.0.0.1:9101", "--collector.textfile.directory=" + WSTextfileDir} {
		if !strings.Contains(ne, flag) {
			t.Errorf("node_exporter ARGS lack %s", flag)
		}
	}
	tmpfiles := readT(t, filepath.Join(dir, "files", "usr", "lib", "tmpfiles.d", "booty-lab.conf"))
	if !containsLine(tmpfiles, "d "+WSTextfileDir+" 0755 root root -") {
		t.Errorf("tmpfiles.d does not create %s", WSTextfileDir)
	}
	if !strings.Contains(readT(t, filepath.Join(dir, "files", "usr", "libexec", "booty-lab", "bootc-status")), "booty_bootc_staged_failed") {
		t.Error("bootc-status does not write booty_bootc_staged_failed")
	}
	bad := readT(t, filepath.Join(dir, "v3-bad", "usr", "lib", "greenboot", "check", "required.d", "90-booty-lab-v3-bad.sh"))
	if !containsLine(bad, "exit 1") {
		t.Error("the v3-bad greenboot check does not fail")
	}
}

func TestVersionsPinWSImages(t *testing.T) {
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	v, err := labenv.LoadVersions(filepath.Join(repo, "hack", "lab", "versions.env"))
	if err != nil {
		t.Fatal(err)
	}
	if err := wsPins(v); err != nil {
		t.Error(err)
	}
}
