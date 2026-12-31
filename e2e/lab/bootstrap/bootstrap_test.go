package bootstrap

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// fixture reads a phase 1 fixture.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", "phase1", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// strict decodes data into v and fails on fields v does not have.
func strict(t *testing.T, data []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("strict decode into %T: %v", v, err)
	}
}

func TestParseStatus(t *testing.T) {
	data := fixture(t, "status-ready.json")
	var s Status
	strict(t, data, &s) // the fixture matches the server's response type field for field
	got, err := ParseStatus(string(data) + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if got.State.Bootstrap.Phase != "ready" || got.State.GiteaDB != platform.GiteaDBSQLite || got.BootyURL != "http://10.77.0.11:8080" {
		t.Errorf("ParseStatus = phase %q giteaDB %q bootyURL %q", got.State.Bootstrap.Phase, got.State.GiteaDB, got.BootyURL)
	}
	if got.State.Addons.DNS.AdGuardSecondaryIP != AdGuardSecondaryIP {
		t.Errorf("adguardSecondaryIP = %q", got.State.Addons.DNS.AdGuardSecondaryIP)
	}
	if _, err := ParseStatus(`{"state":{"bootstrap":{"phase":"ready"},"later":true},"imageSource":"BOOTY_IMAGE"}`); err != nil {
		t.Errorf("unknown fields must not break ParseStatus: %v", err)
	}
	if _, err := ParseStatus("Error: connection refused"); err == nil || !strings.Contains(err.Error(), "platform status") {
		t.Errorf("ParseStatus(garbage) = %v", err)
	}
}

func TestBootstrapDone(t *testing.T) {
	var ready Status
	if err := json.Unmarshal(fixture(t, "status-ready.json"), &ready); err != nil {
		t.Fatal(err)
	}
	started := ready.State.Bootstrap.StartedAt
	if err := BootstrapDone(ready, ""); err != nil {
		t.Errorf("ready run: %v", err)
	}
	if err := BootstrapDone(ready, started); err == nil || !strings.Contains(err.Error(), "no new bootstrap has started") {
		t.Errorf("same startedAt as before = %v", err)
	}
	running := ready
	running.State.Bootstrap.Phase = "running"
	running.State.Bootstrap.StartedAt = "2026-12-21T11:00:00Z"
	running.State.Bootstrap.Steps = []platform.BootstrapStep{{Name: "cluster-ready", Status: "ready"}, {Name: "storage", Status: "running"}}
	if err := BootstrapDone(running, started); err == nil || err.Error() != "bootstrap is running (cluster-ready=ready storage=running)" {
		t.Errorf("running = %v", err)
	}
	failed := running
	failed.State.Bootstrap.Phase = "failed"
	failed.State.Bootstrap.LastError = "gitea-bootstrap: timed out"
	err := BootstrapDone(failed, started)
	if !errors.Is(err, ErrBootstrapFailed) || !strings.Contains(err.Error(), "gitea-bootstrap: timed out") {
		t.Errorf("failed = %v", err)
	}
}

func TestCheckGiteaDBRejected(t *testing.T) {
	headErr := errors.New(`node1 (10.77.0.11): remote command: exit status 1: Error: giteaDB cannot be changed after bootstrap has started (phase "ready"); migrate Gitea manually`)
	if err := CheckGiteaDBRejected(headErr, platform.GiteaDBSQLite); err != nil {
		t.Errorf("HEAD's post-bootstrap rejection: %v", err)
	}
	if err := CheckGiteaDBRejected(errors.New("Error: no SQLite to Postgres migration exists yet"), platform.GiteaDBSQLite); err != nil {
		t.Errorf("M0 rejection: %v", err)
	}
	cases := []struct {
		name string
		err  error
		db   platform.GiteaDB
		want string
	}{
		{"accepted", nil, platform.GiteaDBSQLite, "accepted --gitea-db postgres"},
		{"switched", nil, platform.GiteaDBPostgres, `giteaDB is "postgres" after the request`},
		{"saved but not applied", errors.New("settings saved, but not applied to the cluster: x"), platform.GiteaDBPostgres, `giteaDB is "postgres"`},
		{"wrong reason", errors.New("dial tcp 10.77.0.11:8080: connection refused"), platform.GiteaDBSQLite, "does not name the missing migration"},
	}
	for _, tc := range cases {
		if err := CheckGiteaDBRejected(tc.err, tc.db); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestCheckAdGuardVIPRejected(t *testing.T) {
	m0Err := errors.New(`node1 (10.77.0.11): remote command: exit status 1: Error: dns.adguardIP 10.77.0.200 is the ingress VIP, the first address of the MetalLB pool, which Envoy Gateway holds; pick another pool address`)
	if err := CheckAdGuardVIPRejected(m0Err, "", "10.77.0.200"); err != nil {
		t.Errorf("M0 rejection: %v", err)
	}
	cases := []struct {
		name, adguardIP string
		err             error
		want            string
	}{
		{"accepted", "10.77.0.200", nil, "dns.adguardIP is 10.77.0.200 after the request"},
		{"saved but not applied", "10.77.0.200", errors.New("Error: settings saved, but not applied to the cluster: x"), "dns.adguardIP is 10.77.0.200"},
		{"accepted, state not read back", "", nil, "accepted --adguard-ip 10.77.0.200"},
		{"wrong reason", "", errors.New("dial tcp 10.77.0.11:8080: connection refused"), "does not name the ingress VIP"},
	}
	for _, tc := range cases {
		if err := CheckAdGuardVIPRejected(tc.err, tc.adguardIP, "10.77.0.200"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestHasFlag(t *testing.T) {
	help := "Flags:\n      --cni string            CNI plugin (cilium, calico, flannel, none) (default \"cilium\")\n      --dry-run               Print rendered units\n  -h, --help                  help for up\n      --zfs-pool string       x\n"
	if HasFlag(help, "zfs") {
		t.Error("--zfs-pool must not count as --zfs")
	}
	if !HasFlag(help, "dry-run") || !HasFlag(help, "help") || !HasFlag(help, "cni") {
		t.Error("HasFlag missed a listed flag")
	}
	if !HasFlag(help+"      --zfs                   Label this node booty.dev/zfs=true\n", "zfs") {
		t.Error("HasFlag missed --zfs")
	}
}

func TestParseAddons(t *testing.T) {
	rows, err := ParseAddons(string(fixture(t, "addons.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 7 {
		t.Fatalf("rows = %d, want 7", len(rows))
	}
	if a := rows["adguard"]; a.State != "on" || a.Summary != "replicas=2 ip=10.77.0.201 rewrites=0" {
		t.Errorf("adguard = %+v", a)
	}
	if a := rows["backups"]; a.State != "off" || !strings.Contains(a.Summary, `daily="0 2 * * *"`) {
		t.Errorf("backups = %+v", a)
	}
	if a := rows["spegel"]; a.State != "on" || a.Summary != "ports=30020/30021 registries=4 (fleet only: deploys at fleet promote)" {
		t.Errorf("spegel = %+v", a)
	}
	if _, err := ParseAddons("Error: unauthorized\n"); err == nil {
		t.Error("ParseAddons accepted output without the header")
	}
}

func TestAddonProblems(t *testing.T) {
	rows, err := ParseAddons(string(fixture(t, "addons.txt")))
	if err != nil {
		t.Fatal(err)
	}
	want := []AddonWant{
		{Name: "kured", State: "on"},
		{Name: "adguard", State: "on", Contains: []string{"replicas=2", "ip=10.77.0.201"}},
		{Name: "backups", State: "on", Contains: []string{"bucket=velero", "creds=true"}},
		{Name: "storage", State: "off"},
		{Name: "fleet", State: "on"},
	}
	got := AddonProblems(rows, want)
	exp := []string{
		"backups: state off, want on",
		`backups: summary "provider=s3 bucket=<unset> creds=false daily=\"0 2 * * *\" weekly=\"0 3 * * 0\"" lacks "bucket=velero"`,
		`backups: summary "provider=s3 bucket=<unset> creds=false daily=\"0 2 * * *\" weekly=\"0 3 * * 0\"" lacks "creds=true"`,
		"fleet: missing",
	}
	if !slices.Equal(got, exp) {
		t.Errorf("AddonProblems =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(exp, "\n"))
	}
}

func TestParsePromote(t *testing.T) {
	u, tok, err := ParsePromote(string(fixture(t, "promote.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if u != "http://10.77.0.11:8080" || tok != "labtoken0123456789abcdef" {
		t.Errorf("ParsePromote = %q %q", u, tok)
	}
	_, _, err = ParsePromote("Promoted cluster \"homelab\" to fleet mode (endpoint=10.77.0.11).\n")
	if err == nil || strings.Contains(err.Error(), "Promoted") {
		t.Errorf("ParsePromote(no token) = %v; it must fail without echoing the output", err)
	}
}

func TestFilesWith(t *testing.T) {
	files := map[string][]byte{
		"renovate/cronjob.yaml": []byte("image: " + LatestImage + "\n"),
		"zfs/agent.yaml":        []byte("image: 10.77.0.1:5000/booty:abc\n"),
		"argocd/pr-gate.yaml":   []byte("image: " + LatestImage + "\n"),
	}
	if got := FilesWith(files, LatestImage); !slices.Equal(got, []string{"argocd/pr-gate.yaml", "renovate/cronjob.yaml"}) {
		t.Errorf("FilesWith = %v", got)
	}
}

func TestRecordedBootyImage(t *testing.T) {
	var s Status
	strict(t, fixture(t, "status-ready.json"), &s)
	prev := s.State.Bootstrap.BootyImage
	if prev == "" {
		t.Fatal("status-ready.json records no Booty image")
	}
	const image = "10.77.0.1:5000/booty:fedcba987654"
	if got, err := RecordedBootyImage(t.Context(), t.TempDir(), s.State, image); got != image || err != nil {
		t.Errorf("RecordedBootyImage(%s) = %q, %v", image, got, err)
	}
	// Without --booty-image the scratch run has no earlier record to reuse.
	if got, err := RecordedBootyImage(t.Context(), t.TempDir(), s.State, ""); got == prev || err != nil {
		t.Errorf("RecordedBootyImage(\"\") = %q, %v; want anything but the fixture's %s", got, err, prev)
	}
	noLB := s.State
	noLB.Networking.MetalLBPool = ""
	if got, err := RecordedBootyImage(t.Context(), t.TempDir(), noLB, image); err == nil {
		t.Errorf("RecordedBootyImage without a MetalLB pool = %q, want an error", got)
	}
}

func TestExpectedApps(t *testing.T) {
	var s Status
	if err := json.Unmarshal(fixture(t, "status-ready.json"), &s); err != nil {
		t.Fatal(err)
	}
	files, err := platform.RenderGitOpsRepo(platform.TemplateOptions{State: s.State, Repo: s.State.Bootstrap.Repo, BootyImage: s.State.Bootstrap.BootyImage, BootyURL: s.BootyURL})
	if err != nil {
		t.Fatal(err)
	}
	apps, err := ExpectedApps(files)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.IsSorted(apps) || len(slices.Compact(slices.Clone(apps))) != len(apps) {
		t.Errorf("ExpectedApps is not sorted and unique: %v", apps)
	}
	for _, name := range []string{"homelab-apps", "argocd", "gitea", "envoy-gateway", "cert-manager", "metallb", "monitoring", "coredns", "adguard", platform.ZFSAppName} {
		if !slices.Contains(apps, name) {
			t.Errorf("ExpectedApps lacks %s: %v", name, apps)
		}
	}
	// Spegel is enabled but renders only in fleet mode (#184).
	for _, name := range []string{"velero", "cloudnative-pg", "spegel"} {
		if slices.Contains(apps, name) {
			t.Errorf("ExpectedApps has %s, which this solo state does not render", name)
		}
	}
	fleet := s.State
	fleet.Mode = platform.ModeFleet
	files, err = platform.RenderGitOpsRepo(platform.TemplateOptions{State: fleet, Repo: fleet.Bootstrap.Repo, BootyImage: fleet.Bootstrap.BootyImage, BootyURL: s.BootyURL})
	if err != nil {
		t.Fatal(err)
	}
	if apps, err = ExpectedApps(files); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(apps, "spegel") {
		t.Errorf("fleet ExpectedApps lacks spegel: %v", apps)
	}
	if _, err := ExpectedApps(map[string][]byte{"argocd-apps/x.yaml": []byte("kind: [")}); err == nil {
		t.Error("ExpectedApps accepted broken YAML")
	}
}

func TestMigrationErrors(t *testing.T) {
	logs := "2026/12/21 10:00:00.1 [info] AdGuard Home, version v0.107.57\n" +
		"2026/12/21 10:00:00.2 [info] upgrade: schema 28 is current\n" +
		"2026/12/21 10:00:00.3 [error] upgrade: migrating schema 27 to 28: yaml: unmarshal errors\n" +
		"2026/12/21 10:00:00.4 [fatal] Migration failed\n"
	got := MigrationErrors(logs)
	if len(got) != 2 || !strings.Contains(got[0], "migrating schema 27") || !strings.Contains(got[1], "Migration failed") {
		t.Errorf("MigrationErrors = %q", got)
	}
	if got := MigrationErrors("2026/12/21 [info] go to http://127.0.0.1:3000\n"); len(got) != 0 {
		t.Errorf("clean log = %q", got)
	}
}

func TestSyncRan(t *testing.T) {
	if SyncRan(`{"level":"info","msg":"Starting adguardhome-sync"}` + "\n" + `{"level":"info","msg":"Start sync"}`) {
		t.Error("a started sync is not a finished one")
	}
	if !SyncRan(`2026-12-21T10:10:00Z	INFO	sync	Sync done	{"from":"http://adguard-http.adguard.svc.cluster.local:3000","duration":"812ms"}`) {
		t.Error("SyncRan missed Sync done")
	}
}
