package infra

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestNodeRegistration(t *testing.T) {
	data, err := json.Marshal(NodeRegistration(labenv.Node1))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"mac":         "52:54:00:77:00:11",
		"hostname":    "node1",
		"os":          "bluefin",
		"installDisk": "/dev/vda",
		"doInstall":   true,
		"extensions":  []any{"zfs"},
	}
	for k, v := range want {
		if g, _ := json.Marshal(got[k]); string(g) != mustJSON(t, v) {
			t.Errorf("%s = %s, want %s", k, g, mustJSON(t, v))
		}
	}
	for _, k := range []string{"ignitionFile", "mode", "stateDisk", "targetVersion"} {
		if _, ok := got[k]; ok {
			t.Errorf("registration sets %s", k)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRegisterAndGetHost(t *testing.T) {
	var registered string
	// known holds the registered MACs; unregistered lists the MAC of each
	// /unregister call. Like Booty, /unregister answers 200 for a known
	// MAC and 404 for any other.
	known := map[string]bool{}
	var unregistered []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MAC string `json:"mac"`
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/register":
			body, _ := io.ReadAll(r.Body)
			registered = string(body)
			if json.Unmarshal(body, &req) == nil {
				known[req.MAC] = true
			}
			_, _ = io.WriteString(w, `{"status":"ok"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/unregister" && json.NewDecoder(r.Body).Decode(&req) == nil:
			unregistered = append(unregistered, req.MAC)
			if !known[req.MAC] {
				http.Error(w, `{"error":"host not registered"}`, http.StatusNotFound)
				return
			}
			delete(known, req.MAC)
			_, _ = io.WriteString(w, `{"status":"ok"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/hosts" && r.URL.Query().Get("mac") == "52:54:00:77:00:99":
			_, _ = io.WriteString(w, `{"mac":"52:54:00:77:00:99","os":"bluefin","mode":"diskless","netbootPlatform":"efi","netbootVersion":"26.12.4748"}`)
		default:
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	old := LabBootyURL
	LabBootyURL = srv.URL
	defer func() { LabBootyURL = old }()

	ctx := context.Background()
	if err := RegisterNode(ctx, ScratchMachine); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(registered, `"mac":"52:54:00:77:00:99"`) || !strings.Contains(registered, `"extensions":["zfs"]`) {
		t.Errorf("registered %s", registered)
	}
	if err := Unregister(ctx, ScratchMachine.MAC); err != nil {
		t.Errorf("unregistering a registered MAC: %v", err)
	}
	if err := Unregister(ctx, ScratchMachine.MAC); err != nil {
		t.Errorf("unregistering an unknown MAC: %v", err)
	}
	if want := []string{ScratchMachine.MAC, ScratchMachine.MAC}; !slices.Equal(unregistered, want) {
		t.Errorf("unregistered %q, want %q", unregistered, want)
	}
	h, err := GetHost(ctx, ScratchMachine.MAC)
	if err != nil {
		t.Fatal(err)
	}
	if h.NetbootPlatform != "efi" || h.Mode != "diskless" || h.NetbootVersion != "26.12.4748" {
		t.Errorf("host %+v", h)
	}
	if _, err := GetHost(ctx, "52:54:00:77:00:98"); err == nil || !strings.Contains(err.Error(), "400 Bad Request") {
		t.Errorf("unknown host: %v", err)
	}
}
