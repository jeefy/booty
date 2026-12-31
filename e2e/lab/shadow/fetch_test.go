package shadow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

const configMapFixture = "../testdata/shadow/configmap.json"

// The fixture must look exactly like `kubectl get configmap -o json`.
func TestConfigMapFixtureShape(t *testing.T) {
	data, err := os.ReadFile(configMapFixture)
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		APIVersion string            `json:"apiVersion"`
		Kind       string            `json:"kind"`
		Metadata   map[string]string `json:"metadata"`
		Data       map[string]string `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cm); err != nil {
		t.Fatal(err)
	}
	if cm.Kind != "ConfigMap" || cm.Metadata["name"] != ProdConfigMap || cm.Metadata["namespace"] != ProdNamespace {
		t.Fatalf("fixture is not %s/%s: %+v", ProdNamespace, ProdConfigMap, cm.Metadata)
	}
}

// testProd stands in for the production target the user names in
// LAB_PROD_HOST and LAB_PROD_DATA.
var testProd = ProdTarget{Host: "prod.example", Data: "/srv/booty-data"}

func TestProdTargetFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	got, err := ProdTargetFromEnv(env(map[string]string{EnvProdHost: "prod.example", EnvProdData: "/srv/booty-data"}))
	if err != nil || got != testProd {
		t.Fatalf("ProdTargetFromEnv = %+v, %v; want %+v", got, err, testProd)
	}
	// Unset and empty are both refused, and the error names exactly the
	// variables that are missing or malformed, all of them at once.
	for _, tc := range []struct {
		name    string
		env     map[string]string
		refused []string
	}{
		{"both unset", nil, []string{EnvProdHost, EnvProdData}},
		{"both empty", map[string]string{EnvProdHost: "", EnvProdData: ""}, []string{EnvProdHost, EnvProdData}},
		{"host unset", map[string]string{EnvProdData: "/srv/booty-data"}, []string{EnvProdHost}},
		{"host empty", map[string]string{EnvProdHost: "", EnvProdData: "/srv/booty-data"}, []string{EnvProdHost}},
		{"data unset", map[string]string{EnvProdHost: "prod.example"}, []string{EnvProdData}},
		{"data empty", map[string]string{EnvProdHost: "prod.example", EnvProdData: ""}, []string{EnvProdData}},
		{"host unset, data relative", map[string]string{EnvProdData: "srv/booty-data"}, []string{EnvProdHost, EnvProdData}},
	} {
		_, err := ProdTargetFromEnv(env(tc.env))
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
			continue
		}
		for _, v := range []string{EnvProdHost, EnvProdData} {
			if named := strings.Contains(err.Error(), v); named != slices.Contains(tc.refused, v) {
				t.Errorf("%s: error %q names %s = %v, want %v", tc.name, err, v, named, !named)
			}
		}
	}
}

func TestProdTargetValidate(t *testing.T) {
	for _, ok := range []ProdTarget{
		testProd,
		{Host: "backup-1", Data: "/tank/booty"},
		{Host: "nas_2.lan", Data: "/var/lib/booty-data"},
	} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	// Nothing that could reach ssh, rsync or kubectl as an option, a remote
	// spec or shell syntax on the far side is accepted.
	for _, host := range []string{"", "-oProxyCommand=touch /tmp/x", "-v", "prod example", " prod", "prod\n",
		"prod:22", "prod:/etc", "user/prod", "/prod", "user@prod", ".prod", "prod;id", "prod$(id)"} {
		err := ProdTarget{Host: host, Data: "/srv/booty-data"}.Validate()
		if err == nil || !strings.Contains(err.Error(), EnvProdHost) {
			t.Errorf("host %q: err = %v, want a refusal naming %s", host, err, EnvProdHost)
		}
	}
	for _, data := range []string{"", "srv/booty-data", "booty-data", "/", "/srv/booty-data/", "/srv/../booty-data",
		"/srv//booty-data", "/srv/./booty-data", "/srv/booty data", "/srv/booty-data\n", "/srv/booty-data;id",
		"/srv/$(id)", "/srv/a:b", "/srv/*", "/srv/'x'", "-/srv"} {
		err := ProdTarget{Host: "prod.example", Data: data}.Validate()
		if err == nil || !strings.Contains(err.Error(), EnvProdData) {
			t.Errorf("data %q: err = %v, want a refusal naming %s", data, err, EnvProdData)
		}
	}
	// One pass reports every problem.
	err := ProdTarget{Data: "srv/booty-data"}.Validate()
	if err == nil || !strings.Contains(err.Error(), EnvProdHost) || !strings.Contains(err.Error(), EnvProdData) {
		t.Errorf("no host and a relative data dir: err = %v, want a refusal naming %s and %s", err, EnvProdHost, EnvProdData)
	}
}

func TestConfirm(t *testing.T) {
	// The confirmation word is the configured host, so the user types the
	// name of the machine they are about to read.
	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"prod.example\n", true},
		{"  prod.example  \n", true},
		{"prod.example", true},
		{"yes\n", false},
		{"Prod.example\n", false},
		{"prod\n", false},
		{"/srv/booty-data\n", false},
		{"\n", false},
		{"", false},
	} {
		var out bytes.Buffer
		err := testProd.Confirm(strings.NewReader(tc.in), &out, "/x/prod-data")
		if (err == nil) != tc.ok {
			t.Errorf("Confirm(%q) = %v, want ok=%v", tc.in, err, tc.ok)
		}
		// The three commands appear in the forms docs/lab.md shows them in
		// (labtest's TestLabDocShadowFetch).
		for _, want := range []string{"/x/prod-data", "read-only", `Type "prod.example"`,
			strings.Join(testProd.DuArgs(), " "), labenv.ShellQuote(testProd.RsyncArgs("/x/prod-data.partial")...),
			strings.Join(testProd.KubectlArgs(), " ")} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("prompt does not say %q:\n%s", want, out.String())
			}
		}
	}
	other := ProdTarget{Host: "backup-1", Data: "/tank/booty"}
	if err := other.Confirm(strings.NewReader("prod.example\n"), io.Discard, "/x/prod-data"); err == nil {
		t.Error("backup-1 accepted prod.example as its confirmation")
	}
	if err := other.Confirm(strings.NewReader("backup-1\n"), io.Discard, "/x/prod-data"); err != nil {
		t.Errorf("backup-1 refused its own name: %v", err)
	}
}

func TestParseDu(t *testing.T) {
	n, err := testProd.ParseDu("123456789\t/srv/booty-data\n")
	if err != nil || n != 123456789 {
		t.Fatalf("ParseDu = %d, %v", n, err)
	}
	for _, bad := range []string{"", "sudo: a password is required\n", "-1\t/srv/booty-data\n", "12\t/other\n",
		"12 /srv/booty-data\n", "12\t/srv/booty-data/\n", "12\t/tank/booty\n"} {
		if _, err := testProd.ParseDu(bad); err == nil {
			t.Errorf("ParseDu(%q) accepted", bad)
		}
	}
}

func TestConfigFiles(t *testing.T) {
	data, err := os.ReadFile(configMapFixture)
	if err != nil {
		t.Fatal(err)
	}
	files, err := ConfigFiles(data)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, RequiredConfigKeys) {
		t.Fatalf("keys = %v, want %v", keys, RequiredConfigKeys)
	}
	if !strings.HasPrefix(string(files["join.sh"]), "#!/bin/sh\n") {
		t.Fatalf("join.sh = %q", files["join.sh"])
	}

	for name, doc := range map[string]string{
		"missing key": `{"data":{"authorized_keys":"k","ignition.yaml":"i"}}`,
		"binaryData":  `{"data":{"authorized_keys":"k","ignition.yaml":"i","join.sh":"j"},"binaryData":{"x":"AA=="}}`,
		"traversal":   `{"data":{"authorized_keys":"k","ignition.yaml":"i","join.sh":"j","../x":"y"}}`,
		"slash":       `{"data":{"authorized_keys":"k","ignition.yaml":"i","join.sh":"j","a/b":"y"}}`,
		"dot":         `{"data":{"authorized_keys":"k","ignition.yaml":"i","join.sh":"j",".":"y"}}`,
		"not json":    `sudo: a password is required`,
	} {
		if _, err := ConfigFiles([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestProductionCommandsOnlyRead(t *testing.T) {
	// The argv is built from the configured host and data dir and nothing
	// else, for any target.
	for _, tc := range []struct {
		prod   ProdTarget
		source string
		want   map[string][]string
	}{
		{testProd, "prod.example:/srv/booty-data", map[string][]string{
			"du":      {"ssh", "-o", "BatchMode=yes", "prod.example", "sudo", "-n", "du", "-sb", "/srv/booty-data"},
			"rsync":   {"rsync", "-aH", "--no-owner", "--no-group", "--exclude=/config", "-e", "ssh -o BatchMode=yes", "--rsync-path=sudo -n rsync", "prod.example:/srv/booty-data/", "/s/shadow/prod-data.partial/"},
			"kubectl": {"kubectl", "--context", "prod.example", "-n", "kube-system", "get", "configmap", "booty-config", "-o", "json"},
		}},
		{ProdTarget{Host: "backup-1", Data: "/tank/booty"}, "backup-1:/tank/booty", map[string][]string{
			"du":      {"ssh", "-o", "BatchMode=yes", "backup-1", "sudo", "-n", "du", "-sb", "/tank/booty"},
			"rsync":   {"rsync", "-aH", "--no-owner", "--no-group", "--exclude=/config", "-e", "ssh -o BatchMode=yes", "--rsync-path=sudo -n rsync", "backup-1:/tank/booty/", "/s/shadow/prod-data.partial/"},
			"kubectl": {"kubectl", "--context", "backup-1", "-n", "kube-system", "get", "configmap", "booty-config", "-o", "json"},
		}},
	} {
		got := map[string][]string{"du": tc.prod.DuArgs(), "rsync": tc.prod.RsyncArgs("/s/shadow/prod-data.partial"), "kubectl": tc.prod.KubectlArgs()}
		for k := range tc.want {
			if !slices.Equal(got[k], tc.want[k]) {
				t.Errorf("%s %s:\n got %q\nwant %q", tc.prod.Host, k, got[k], tc.want[k])
			}
		}
		if src := tc.prod.Source(); src != tc.source {
			t.Errorf("%s Source() = %q, want %q", tc.prod.Host, src, tc.source)
		}
	}
}

type fakeProd struct {
	calls  [][]string
	du     string
	cm     []byte
	failAt string
	// noHardware makes rsync succeed without copying hardware.json.
	noHardware bool
}

func (f *fakeProd) exec(_ context.Context, args []string) (string, error) {
	f.calls = append(f.calls, args)
	if args[0] == f.failAt {
		return "", errors.New("scripted failure")
	}
	switch args[0] {
	case "ssh":
		return f.du, nil
	case "rsync":
		dest := args[len(args)-1]
		if !f.noHardware {
			if err := os.WriteFile(filepath.Join(dest, "hardware.json"), []byte("{}\n"), 0o600); err != nil {
				return "", err
			}
		}
		if err := os.Chmod(dest, 0o755); err != nil {
			return "", err
		}
		return "", nil
	case "kubectl":
		return string(f.cm), nil
	}
	return "", errors.New("unexpected command")
}

func newTestFetcher(t *testing.T, input string, free uint64) (*Fetcher, *fakeProd, labenv.State) {
	t.Helper()
	cm, err := os.ReadFile(configMapFixture)
	if err != nil {
		t.Fatal(err)
	}
	st := labenv.State{Root: t.TempDir()}
	prod := &fakeProd{du: "4096\t/srv/booty-data\n", cm: cm}
	f := NewFetcher(st, testProd, strings.NewReader(input), &bytes.Buffer{})
	f.Exec = prod.exec
	f.FreeBytes = func(string) (uint64, error) { return free, nil }
	return f, prod, st
}

func TestFetch(t *testing.T) {
	f, prod, st := newTestFetcher(t, "prod.example\n", 1<<40)
	fetchedAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return fetchedAt }
	rec, err := f.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Fetch sends production exactly the three read commands that
	// TestProductionCommandsOnlyRead pins, in order, and nothing else.
	want := [][]string{testProd.DuArgs(), testProd.RsyncArgs(ProdCopy(st) + ".partial"), testProd.KubectlArgs()}
	if !slices.EqualFunc(prod.calls, want, slices.Equal[[]string]) {
		t.Fatalf("calls =\n%q\nwant\n%q", prod.calls, want)
	}
	dest := ProdCopy(st)
	fi, err := os.Stat(dest)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("copy: %v %v", fi, err)
	}
	if _, err := os.Stat(dest + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("partial copy left behind: %v", err)
	}
	for _, k := range RequiredConfigKeys {
		fi, err := os.Stat(filepath.Join(dest, "config", k))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("config/%s: %v %v", k, fi, err)
		}
	}
	if !rec.FetchedAt.Equal(fetchedAt) || rec.Bytes != 4096 || !slices.Equal(rec.ConfigKeys, RequiredConfigKeys) || rec.Source != "prod.example:/srv/booty-data" {
		t.Fatalf("record = %+v", rec)
	}
	data, err := os.ReadFile(FetchRecordPath(st))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk FetchRecord
	if err := json.Unmarshal(data, &onDisk); err != nil || !onDisk.FetchedAt.Equal(rec.FetchedAt) ||
		onDisk.Source != rec.Source || onDisk.Bytes != rec.Bytes || !slices.Equal(onDisk.ConfigKeys, rec.ConfigKeys) {
		t.Fatalf("fetch.json = %s (%v), want %+v", data, err, rec)
	}
}

// assertNoCopy fails if a failed Fetch left a copy, a partial copy or a
// fetch record behind.
func assertNoCopy(t *testing.T, st labenv.State) {
	t.Helper()
	for _, p := range []string{ProdCopy(st), ProdCopy(st) + ".partial", FetchRecordPath(st)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s left behind: %v", p, err)
		}
	}
}

func TestFetchRefusals(t *testing.T) {
	// A Fetcher without a valid target refuses before the prompt and before
	// any production command, and leaves the state dir alone.
	for name, prod := range map[string]ProdTarget{
		"no target":  {},
		"no host":    {Data: "/srv/booty-data"},
		"no data":    {Host: "prod.example"},
		"bad host":   {Host: "-oProxyCommand=touch /tmp/x", Data: "/srv/booty-data"},
		"bad data":   {Host: "prod.example", Data: "srv/booty-data/"},
		"remote dir": {Host: "prod.example:/etc", Data: "/srv/booty-data"},
	} {
		t.Run(name, func(t *testing.T) {
			f, prod0, st := newTestFetcher(t, "prod.example\n", 1<<40)
			f.Prod = prod
			var out bytes.Buffer
			f.Out = &out
			_, err := f.Fetch(context.Background())
			if err == nil || !strings.Contains(err.Error(), "LAB_PROD_") {
				t.Fatalf("err = %v, want a refusal naming the variable", err)
			}
			if len(prod0.calls) != 0 {
				t.Fatalf("contacted production: %q", prod0.calls)
			}
			if out.Len() != 0 {
				t.Fatalf("prompted before checking the target:\n%s", out.String())
			}
			if _, err := os.Stat(Dir(st)); !os.IsNotExist(err) {
				t.Fatalf("created %s: %v", Dir(st), err)
			}
		})
	}
	t.Run("no confirmation", func(t *testing.T) {
		f, prod, st := newTestFetcher(t, "y\n", 1<<40)
		if _, err := f.Fetch(context.Background()); err == nil {
			t.Fatal("fetched without the typed confirmation")
		}
		if len(prod.calls) != 0 {
			t.Fatalf("contacted production: %q", prod.calls)
		}
		if _, err := os.Stat(Dir(st)); !os.IsNotExist(err) {
			t.Fatalf("created %s: %v", Dir(st), err)
		}
	})
	t.Run("copy exists", func(t *testing.T) {
		f, prod, st := newTestFetcher(t, "prod.example\n", 1<<40)
		if err := os.MkdirAll(ProdCopy(st), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "already") {
			t.Fatalf("err = %v", err)
		}
		if len(prod.calls) != 0 {
			t.Fatalf("contacted production: %q", prod.calls)
		}
	})
	t.Run("no space", func(t *testing.T) {
		f, prod, st := newTestFetcher(t, "prod.example\n", 4096)
		if _, err := f.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "free") {
			t.Fatalf("err = %v", err)
		}
		if len(prod.calls) != 1 {
			t.Fatalf("calls after du = %q", prod.calls)
		}
		if _, err := os.Stat(ProdCopy(st) + ".partial"); !os.IsNotExist(err) {
			t.Fatalf("partial copy: %v", err)
		}
	})
	t.Run("space boundary", func(t *testing.T) {
		// du reports 4096 bytes, so Fetch needs 3x that plus 1 GiB free.
		const need = 3*4096 + 1<<30
		f, prod, st := newTestFetcher(t, "prod.example\n", need-1)
		if _, err := f.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "free") {
			t.Fatalf("%d bytes free: err = %v", uint64(need-1), err)
		}
		if len(prod.calls) != 1 {
			t.Fatalf("calls after du = %q", prod.calls)
		}
		assertNoCopy(t, st)
		f, _, _ = newTestFetcher(t, "prod.example\n", need)
		if _, err := f.Fetch(context.Background()); err != nil {
			t.Fatalf("%d bytes free: %v", uint64(need), err)
		}
	})
	t.Run("rsync fails", func(t *testing.T) {
		f, prod, st := newTestFetcher(t, "prod.example\n", 1<<40)
		prod.failAt = "rsync"
		if _, err := f.Fetch(context.Background()); err == nil {
			t.Fatal("no error")
		}
		if len(prod.calls) != 2 || prod.calls[1][0] != "rsync" {
			t.Fatalf("calls = %q", prod.calls)
		}
		assertNoCopy(t, st)
	})
	t.Run("no hardware.json", func(t *testing.T) {
		f, prod, st := newTestFetcher(t, "prod.example\n", 1<<40)
		prod.noHardware = true
		if _, err := f.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "hardware.json") {
			t.Fatalf("err = %v", err)
		}
		if len(prod.calls) != 2 {
			t.Fatalf("calls = %q", prod.calls)
		}
		assertNoCopy(t, st)
	})
	t.Run("kubectl fails", func(t *testing.T) {
		f, prod, st := newTestFetcher(t, "prod.example\n", 1<<40)
		prod.failAt = "kubectl"
		if _, err := f.Fetch(context.Background()); err == nil {
			t.Fatal("no error")
		}
		for _, p := range []string{ProdCopy(st), ProdCopy(st) + ".partial", FetchRecordPath(st)} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Errorf("%s left behind: %v", p, err)
			}
		}
	})
}
