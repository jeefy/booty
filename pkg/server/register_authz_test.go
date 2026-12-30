package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/spf13/viper"
)

// TestRegisterBelowOperatorCreatesOnlyWorkers: a caller below operator
// (no credentials, role none, viewer) may add a new MAC only as a worker
// on the default template. Under a managed control plane a control-plane
// host's Ignition carries the cluster CA key, and an ignitionFile picks
// the template, so both need operator. Nothing is stored, the refusal is
// audited as denied, and invalid input still gets 400 first.
func TestRegisterBelowOperatorCreatesOnlyWorkers(t *testing.T) {
	e := newAuthEnv(t)
	callers := []struct{ name, token string }{
		{"anonymous", ""},
		{"role none", e.tokens[auth.RoleNone]},
		{"viewer", e.tokens[auth.RoleViewer]},
	}
	cases := []struct {
		name   string
		fields map[string]any
		want   int
		role   string // stored on 200
	}{
		{"no role", nil, 200, ""},
		{"worker", map[string]any{"role": "worker"}, 200, hardware.RoleWorker},
		{"padded worker", map[string]any{"role": " worker "}, 200, hardware.RoleWorker},
		{"control-plane", map[string]any{"role": "control-plane"}, 403, ""},
		{"padded control-plane", map[string]any{"role": "\tcontrol-plane "}, 403, ""},
		{"control-plane with ignitionFile", map[string]any{"role": "control-plane", "ignitionFile": "config/cp.yaml"}, 403, ""},
		{"ignitionFile", map[string]any{"ignitionFile": "config/n1.yaml"}, 403, ""},
		{"uncleaned ignitionFile", map[string]any{"ignitionFile": "./config//n1.yaml"}, 403, ""},
		{"worker with ignitionFile", map[string]any{"role": "worker", "ignitionFile": "config/n1.yaml"}, 403, ""},
		{"unknown role", map[string]any{"role": "Control-Plane"}, 400, ""},
		{"escaping ignitionFile", map[string]any{"ignitionFile": "../etc/passwd"}, 400, ""},
	}
	n := 0
	for _, c := range callers {
		for _, tc := range cases {
			n++
			mac := fmt.Sprintf("02:00:00:00:%02x:%02x", n/256, n%256)
			body := map[string]any{"mac": mac, "hostname": "self", "os": "flatcar"}
			for k, v := range tc.fields {
				body[k] = v
			}
			st, resp := e.do(t, "POST", "/register", c.token, body)
			if st != tc.want {
				t.Errorf("%s, %s: POST /register = %d %s, want %d", c.name, tc.name, st, resp, tc.want)
				continue
			}
			h, stored := hardware.Get(mac)
			switch {
			case st != 200 && stored:
				t.Errorf("%s, %s: refused with %d but stored %+v", c.name, tc.name, st, h)
			case st == 403 && !strings.Contains(resp, "requires the operator role"):
				t.Errorf("%s, %s: 403 body %s does not name the operator role", c.name, tc.name, resp)
			case st == 200 && (!stored || h.Role != tc.role || h.IgnitionFile != ""):
				t.Errorf("%s, %s: stored %+v (ok=%v), want role %q and no ignitionFile", c.name, tc.name, h, stored, tc.role)
			}
		}
	}
	// The fourth case (anonymous control-plane) used 02:00:00:00:00:04.
	if st, body := e.do(t, "GET", "/auth/audit?route=/register&result=denied", e.tokens[auth.RoleAdmin], nil); st != 200 || !strings.Contains(body, `"target":"mac=02:00:00:00:00:04","status":403,"result":"denied"`) {
		t.Errorf("audit of the refused control-plane registration = %d %s", st, body)
	}
}

// TestRegisterOperatorSetsRoleAndIgnitionFile: operators and admins, and
// every caller under --auth=none (admin), still register control-plane
// hosts with an ignitionFile and change existing ones.
func TestRegisterOperatorSetsRoleAndIgnitionFile(t *testing.T) {
	check := func(t *testing.T, name string, post func(body map[string]any) (int, string), mac string) {
		t.Helper()
		if st, resp := post(map[string]any{"mac": mac, "hostname": "cp", "os": "flatcar", "role": "worker"}); st != 200 {
			t.Fatalf("%s: create = %d %s", name, st, resp)
		}
		if h, ok := hardware.Get(mac); !ok || h.IsControlPlane() || h.IgnitionFile != "" {
			t.Fatalf("%s: created %+v (ok=%v)", name, h, ok)
		}
		body := map[string]any{"mac": mac, "hostname": "cp", "os": "flatcar", "role": "control-plane", "ignitionFile": "./config/cp.yaml"}
		if st, resp := post(body); st != 200 {
			t.Fatalf("%s: update = %d %s", name, st, resp)
		}
		if h, ok := hardware.Get(mac); !ok || !h.IsControlPlane() || h.IgnitionFile != "config/cp.yaml" {
			t.Fatalf("%s: stored %+v (ok=%v)", name, h, ok)
		}
	}
	e := newAuthEnv(t)
	for i, role := range []auth.Role{auth.RoleOperator, auth.RoleAdmin} {
		check(t, role.String(), func(b map[string]any) (int, string) { return e.do(t, "POST", "/register", e.tokens[role], b) }, fmt.Sprintf("02:00:00:00:01:%02x", i))
	}
	srv, _ := newTestServer(t)
	check(t, "--auth=none", func(b map[string]any) (int, string) {
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		r := do(t, "POST", srv.URL+"/register", string(raw))
		return r.status, r.body
	}, "02:00:00:00:01:10")
}

// TestAnonymousCannotSelfRegisterK0sController is the attack: under OIDC
// with a managed k0s control plane and --controlPlaneEndpoint set (what
// bootyctl up writes), a caller without credentials registers a new MAC
// as control-plane and fetches its Ignition, which carries the cluster
// CA key. The registration must be refused and the fetch find no host.
func TestAnonymousCannotSelfRegisterK0sController(t *testing.T) {
	e := newAuthEnv(t)
	installBluefinFixture(t, viper.GetString(config.DataDir))
	m := newK0sManager(t, "managed")
	setClusterManager(m)
	t.Cleanup(func() { setClusterManager(nil); setJoinMinter(nil) })
	caKey := k0s.PKIDir + "/ca.key"
	bluefinIgn := "/bluefin/" + strings.ReplaceAll(k0sBluefinCP, ":", "-") + "/bluefin-node.ign"
	flatcarIgn := "/ignition/builtin.json?mac=" + k0sFlatcarCP
	for _, c := range []struct {
		mac, os string
		paths   []string
	}{
		{k0sBluefinCP, "bluefin", []string{bluefinIgn, bluefinIgn + "?preview=1"}},
		{k0sFlatcarCP, "flatcar", []string{flatcarIgn, flatcarIgn + "&preview=1"}},
	} {
		host := map[string]any{"mac": c.mac, "hostname": "rogue", "os": c.os, "role": "control-plane"}
		if st, body := e.do(t, "POST", "/register", "", host); st != 403 {
			t.Errorf("anonymous %s control-plane registration = %d %s, want 403", c.os, st, body)
		}
		for _, path := range c.paths {
			if st, body := e.do(t, "GET", path, "", nil); st != 404 || strings.Contains(body, caKey) {
				t.Errorf("anonymous GET %s = %d, carries %s: %v", path, st, caKey, strings.Contains(body, caKey))
			}
		}
	}
	// The same host registered by an operator gets the CA key, so a 200
	// above would have been the leak.
	if st, body := e.do(t, "POST", "/register", e.tokens[auth.RoleOperator], map[string]any{"mac": k0sBluefinCP, "hostname": "cp", "os": "bluefin", "role": "control-plane"}); st != 200 {
		t.Fatalf("operator control-plane registration = %d %s", st, body)
	}
	if _, files, _ := bluefinNode(t, e.srv.URL, k0sBluefinCP, "?preview=1"); files[caKey].contents != string(m.PKI.CAKey()) {
		t.Fatal("the operator's control plane does not carry the CA key; the test proves nothing")
	}
}

// TestRegisterBadCredentialsAreNotOperator: /register takes an optional
// login, so a bad credential must never count as an operator. An expired
// operator token gets 401 from the middleware, and a forged session
// cookie counts as no login, so its control-plane registration gets 403.
// Neither stores anything.
func TestRegisterBadCredentialsAreNotOperator(t *testing.T) {
	e := newAuthEnv(t)
	expired := e.p.Sign(map[string]any{"iss": e.p.Issuer(), "sub": "ops", "aud": "booty", "email": "ops@x", "groups": []string{"ops"}, "iat": time.Now().Add(-2 * time.Hour).Unix(), "exp": time.Now().Add(-time.Hour).Unix()})
	if st, body := e.do(t, "POST", "/register", expired, map[string]any{"mac": "02:00:00:00:02:01", "hostname": "cp", "os": "flatcar", "role": "control-plane"}); st != 401 {
		t.Errorf("expired operator token: POST /register = %d %s, want 401", st, body)
	}
	req, err := http.NewRequest("POST", e.srv.URL+"/register", strings.NewReader(`{"mac":"02:00:00:00:02:02","hostname":"cp","os":"flatcar","role":"control-plane"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: "forged"})
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 403 || !strings.Contains(string(body), "requires the operator role") {
		t.Errorf("forged session cookie: POST /register = %d %s, want 403 naming the operator role", res.StatusCode, body)
	}
	for _, mac := range []string{"02:00:00:00:02:01", "02:00:00:00:02:02"} {
		if h, ok := hardware.Get(mac); ok {
			t.Errorf("a bad credential stored %+v", h)
		}
	}
}
