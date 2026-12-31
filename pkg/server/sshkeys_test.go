package server

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/spf13/viper"

	"github.com/jeefy/booty/pkg/config"
)

// TestSSHKeysFromEnvStayWhole: a BOOTY_SSHAUTHORIZEDKEYS value (viper
// hands it over as one string) gives one authorized key per comma- or
// newline-separated entry, in the builtin fragment and in the Bluefin node
// config (P7).
func TestSSHKeysFromEnvStayWhole(t *testing.T) {
	srv, dir := newTestServer(t)
	installBluefinFixture(t, dir)
	want := []string{"ssh-ed25519 AAAAone lab@ws1", "ssh-ed25519 AAAAtwo lab@ws2"}
	viper.Set(config.SSHAuthorizedKeys, want[0]+","+want[1])
	t.Cleanup(func() { viper.Set(config.SSHAuthorizedKeys, []string{}) })
	register(t, srv.URL, `{"mac":"aa:bb:cc:dd:ee:01","hostname":"n1","os":"flatcar"}`)
	register(t, srv.URL, `{"mac":"`+bluefinMAC+`","hostname":"srv1","os":"bluefin"}`)

	r := do(t, http.MethodGet, srv.URL+"/ignition/builtin.json?mac=aa:bb:cc:dd:ee:01", "")
	if r.status != http.StatusOK {
		t.Fatalf("builtin: %+v", r)
	}
	var builtin struct {
		Passwd struct {
			Users []struct {
				Name              string   `json:"name"`
				SSHAuthorizedKeys []string `json:"sshAuthorizedKeys"`
			} `json:"users"`
		} `json:"passwd"`
	}
	if err := json.Unmarshal([]byte(r.body), &builtin); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range builtin.Passwd.Users {
		if u.Name == "core" {
			got = append(got, u.SSHAuthorizedKeys...)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("builtin fragment core keys = %q, want %q", got, want)
	}

	cfg, _, _ := bluefinNode(t, srv.URL, bluefinMAC, "")
	got = nil
	for _, u := range cfg.Passwd.Users {
		if u.Name != "core" {
			continue
		}
		for _, k := range u.SSHAuthorizedKeys {
			got = append(got, string(k))
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bluefin core keys = %q, want %q", got, want)
	}
}
