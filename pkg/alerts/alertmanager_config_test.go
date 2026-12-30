package alerts

import (
	"context"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/platform"
)

// TestRenderAlertmanagerConfigRoutes covers zero receivers and one. B15:
// with zero receivers, the AlertmanagerConfig must carry no `routes:`; an
// empty one decodes to null, which the API server rejects
// (spec.route.routes must be an array). With one receiver enabled, `routes:`
// must be a list with one route per receiver.
func TestRenderAlertmanagerConfigRoutes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		receivers []Receiver
	}{
		{name: "none"},
		{name: "one", receivers: []Receiver{{
			Name: "hook", Type: TypeWebhook, Enabled: true,
			Severities: []string{"critical"}, WebhookURL: "http://127.0.0.1/h",
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pm, err := platform.Open(dir, platform.ModeSolo, "192.168.50.10")
			if err != nil {
				t.Fatal(err)
			}
			mgr, err := Open(dir, pm)
			if err != nil {
				t.Fatal(err)
			}
			wantRoutes := []string{}
			for _, r := range tc.receivers {
				saved, err := mgr.UpsertReceiver(context.Background(), nil, r)
				if err != nil {
					t.Fatal(err)
				}
				wantRoutes = append(wantRoutes, "rec-"+saved.ID)
			}
			manifest, _ := mgr.RenderAlertmanagerConfig()
			var doc struct {
				Spec struct {
					Route     map[string]any `yaml:"route"`
					Receivers []struct {
						Name string `yaml:"name"`
					} `yaml:"receivers"`
				} `yaml:"spec"`
			}
			if err := yaml.Unmarshal(manifest, &doc); err != nil {
				t.Fatalf("%v\n%s", err, manifest)
			}
			gotRoutes := []string{}
			if routes, ok := doc.Spec.Route["routes"]; ok {
				list, isList := routes.([]any)
				if !isList {
					t.Fatalf("spec.route.routes = %#v, want it absent or a list:\n%s", routes, manifest)
				}
				for _, e := range list {
					route, _ := e.(map[string]any)
					name, _ := route["receiver"].(string)
					gotRoutes = append(gotRoutes, name)
				}
			}
			if !slices.Equal(gotRoutes, wantRoutes) {
				t.Errorf("spec.route.routes receivers = %q, want %q:\n%s", gotRoutes, wantRoutes, manifest)
			}
			gotReceivers := []string{}
			for _, r := range doc.Spec.Receivers {
				gotReceivers = append(gotReceivers, r.Name)
			}
			wantReceivers := append([]string{"booty-default"}, wantRoutes...)
			if !slices.Equal(gotReceivers, wantReceivers) {
				t.Errorf("spec.receivers = %q, want %q:\n%s", gotReceivers, wantReceivers, manifest)
			}
		})
	}
}
