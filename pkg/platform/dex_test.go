package platform

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const testHash = "$2y$10$abcdefghijklmnopqrstuuabcdefghijklmnopqrstuvwxyz01234"

func TestDexRenderAndValidate(t *testing.T) {
	st := State{Mode: ModeSolo}
	st.Networking.Exposure, st.Networking.Domain = ExposureCustom, "home.lan"
	st.Addons = DefaultAddonsConfig(ModeSolo)
	st.Addons.Initialized = true
	if _, ok := RenderAddonFiles("http://git/r.git", st)["argocd-apps/dex.yaml"]; ok {
		t.Fatal("dex rendered while disabled")
	}
	found := false
	for _, p := range DisabledAddonDeletePaths(st) {
		found = found || p == "dex/values.yaml"
	}
	if !found {
		t.Fatal("dex files not pruned when disabled")
	}
	st.Addons.Dex = DexConfig{Enabled: true, BootyURL: "https://booty.home.lan"}
	if err := validateDex(st.Addons.Dex); err == nil {
		t.Fatal("dex without users accepted")
	}
	st.Addons.Dex.AdminEmail, st.Addons.Dex.AdminPasswordHash = "a@b.c", "hunter2"
	if err := validateDex(st.Addons.Dex); err == nil {
		t.Fatal("plain password accepted")
	}
	st.Addons.Dex.AdminPasswordHash = testHash
	st.Addons.Dex.Connector = &DexConnector{Type: "github", ID: "github", Name: "GitHub", Config: map[string]string{"clientID": "x", "orgs": "o"}}
	if err := validateDex(st.Addons.Dex); err != nil {
		t.Fatal(err)
	}
	files := RenderAddonFiles("http://git/r.git", st)
	app, vals := string(files["argocd-apps/dex.yaml"]), string(files["dex/values.yaml"])
	for _, want := range []string{"chart: dex", "targetRevision: " + DexChartVersion, "charts.dexidp.io"} {
		if !strings.Contains(app, want) {
			t.Errorf("app missing %q:\n%s", want, app)
		}
	}
	for _, want := range []string{`issuer: "https://dex.home.lan"`, `"https://booty.home.lan/auth/callback"`, "id: bootyctl", "public: true", "device_code", testHash, "$DEX_CONNECTOR_CLIENT_SECRET", `clientID: "x"`} {
		if !strings.Contains(vals, want) {
			t.Errorf("values missing %q:\n%s", want, vals)
		}
	}
	if _, ok := files["envoy-gateway/routes/dex.yaml"]; !ok {
		t.Error("no dex route")
	}
	st.Addons.Dex.Connector.Config["clientSecret"] = "s"
	if err := validateDex(st.Addons.Dex); err == nil {
		t.Fatal("connector secret in config accepted")
	}
}

// TestDexHelmTemplate renders the pinned upstream chart with Booty's values
// and checks the keys Booty relies on: the env vars reach the Deployment and
// the Service the HTTPRoute targets exists on that port.
func TestDexHelmTemplate(t *testing.T) {
	st := State{Mode: ModeSolo}
	st.Networking.Exposure, st.Networking.Domain = ExposureCustom, "home.lan"
	st.Addons = DefaultAddonsConfig(ModeSolo)
	st.Addons.Dex = DexConfig{Enabled: true, BootyURL: "https://booty.home.lan", AdminEmail: "a@b.c", AdminPasswordHash: testHash}
	files := RenderAddonFiles("http://git/r.git", st)
	// Argo CD uses the Application name as the release name.
	docs := helmTemplate(t, "dex", "dex", "dex", "https://charts.dexidp.io", DexChartVersion, string(files["dex/values.yaml"]))
	name, port := routeBackend(t, files["envoy-gateway/routes/dex.yaml"])
	svc := findObject(docs, "Service", name)
	if svc == nil {
		t.Fatalf("chart renders no Service %q for the HTTPRoute", name)
	}
	if ports := servicePorts(svc); !slices.Contains(ports, port) {
		t.Fatalf("Service %s ports %v lack route port %d", name, ports, port)
	}
	dep := findObject(docs, "Deployment", "dex")
	if dep == nil {
		t.Fatal("no dex Deployment")
	}
	out, _ := yaml.Marshal(dep)
	for _, want := range []string{"BOOTY_OIDC_CLIENT_SECRET", DexClientSecretName, "DEX_CONNECTOR_CLIENT_SECRET"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("Deployment lacks %q (envVars key ignored?)", want)
		}
	}
	sec := findObject(docs, "Secret", "dex")
	if sec == nil {
		t.Fatal("no dex config Secret (config key ignored?)")
	}
}
