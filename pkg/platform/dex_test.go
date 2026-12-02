package platform

import (
	"strings"
	"testing"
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
