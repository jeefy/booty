package platform

import (
	"context"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/fleet/fleettest"
)

// dexFleetClientGroups is the groups claim the bundled Dex puts in the
// tokens of Booty's flightctl client.
func dexFleetClientGroups(t *testing.T, st State) []string {
	t.Helper()
	var v struct {
		Config struct {
			StaticClients []struct {
				ID                      string `yaml:"id"`
				ClientCredentialsClaims struct {
					Groups []string `yaml:"groups"`
				} `yaml:"clientCredentialsClaims"`
			} `yaml:"staticClients"`
		} `yaml:"config"`
	}
	if err := yaml.Unmarshal(RenderAddonFiles("http://git/r.git", st)["dex/values.yaml"], &v); err != nil {
		t.Fatal(err)
	}
	for _, c := range v.Config.StaticClients {
		if c.ID == st.FleetClientID() {
			return c.ClientCredentialsClaims.Groups
		}
	}
	t.Fatalf("dex/values.yaml has no static client %q", st.FleetClientID())
	return nil
}

// TestDexFleetClientGrantsOrgAdmin checks F16: with the groups the bundled
// Dex gives Booty's identity, Flight Control 1.4.1's roles (as the fake
// enforces them) allow every write Booty makes.
func TestDexFleetClientGrantsOrgAdmin(t *testing.T) {
	groups := dexFleetClientGroups(t, fleetState())
	fk := fleettest.New()
	defer fk.Close()
	fk.Groups = groups
	fk.AddER("dev1", nil, time.Now())
	fk.AddER("dev2", nil, time.Now())
	fk.AddDevice("ws1", nil, "Online", time.Now())
	fk.AddDevice("ws2", nil, "Online", time.Now())
	c, err := fleet.New(fk.Config())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.ApproveEnrollmentRequest(ctx, "dev1", fleet.Approval{Approved: true}); err != nil {
		t.Errorf("approve with groups %q: %v", groups, err)
	}
	if _, err := c.DenyEnrollmentRequest(ctx, "dev2", "denied by admin via Booty", time.Now()); err != nil {
		t.Errorf("deny with groups %q: %v", groups, err)
	}
	if _, err := c.CreateEnrollmentBundle(ctx, fleet.BundleOptions{TTL: time.Hour}); err != nil {
		t.Errorf("enrollment bundle with groups %q: %v", groups, err)
	}
	if _, err := c.ResumeDevice(ctx, "ws1"); err != nil {
		t.Errorf("resume with groups %q: %v", groups, err)
	}
	if _, err := c.DecommissionDevice(ctx, "ws2", "Unenroll"); err != nil {
		t.Errorf("decommission with groups %q: %v", groups, err)
	}
}
