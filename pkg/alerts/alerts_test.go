package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/cluster/k8s/fake"
	"github.com/jeefy/booty/pkg/platform"
)

func TestReceiverRedactionDispatchAndZeroSecretAlertmanagerConfig(t *testing.T) {
	_, k8sClient, _ := fake.New(t)
	dir := t.TempDir()
	pm, err := platform.Open(dir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}

	var discordBody map[string]any
	discordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&discordBody)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer discordSrv.Close()

	mgr, err := Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}

	webhookSecret := discordSrv.URL + "/api/webhooks/12345/super-secret-token"
	saved, err := mgr.UpsertReceiver(context.Background(), k8sClient, Receiver{
		Name:       "Homelab Discord",
		Type:       TypeDiscord,
		Enabled:    true,
		Severities: []string{"critical", "warning", "info"},
		WebhookURL: webhookSecret,
	})
	if err != nil {
		t.Fatalf("UpsertReceiver: %v", err)
	}
	if saved.WebhookURL != "" || !saved.HasSecret {
		t.Fatalf("expected redacted receiver, got %+v", saved)
	}

	// Render AlertmanagerConfig and verify zero secret material leaks into YAML.
	yamlOut, secData := mgr.RenderAlertmanagerConfig()
	if strings.Contains(string(yamlOut), "super-secret-token") {
		t.Fatalf("webhook secret leaked into AlertmanagerConfig YAML:\n%s", yamlOut)
	}
	if !strings.Contains(string(yamlOut), AlertSecretName) {
		t.Fatalf("AlertmanagerConfig should reference Secret %s", AlertSecretName)
	}
	if string(secData[saved.ID+"-discord-url"]) != webhookSecret {
		t.Fatalf("secretData missing expected discord webhook URL")
	}

	// Send test alert and confirm Discord embed arrived.
	sent, err := mgr.SendTest(context.Background(), saved.ID)
	if err != nil || sent != 1 {
		t.Fatalf("SendTest = %d, %v", sent, err)
	}
	if discordBody["username"] != "Booty Homelab" {
		t.Fatalf("unexpected discord payload: %+v", discordBody)
	}

	// Verify secret was synced into K8s Secret monitoring/booty-alert-secrets.
	sec, err := k8sClient.GetSecret(context.Background(), AlertSecretNamespace, AlertSecretName)
	if err != nil || string(sec.Data[saved.ID+"-discord-url"]) != webhookSecret {
		t.Fatalf("K8s alert secret mismatch: %+v, %v", sec, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDispatcherAllProviders(t *testing.T) {
	var (
		gotSlack   map[string]any
		gotWebhook Alert
		ntfyHdr    http.Header
		ntfyBody   string
		ntfyStatus = http.StatusOK
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/slack":
			_ = json.NewDecoder(r.Body).Decode(&gotSlack)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/webhook":
			_ = json.NewDecoder(r.Body).Decode(&gotWebhook)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/webhook-fail":
			w.WriteHeader(http.StatusBadGateway)
		case strings.HasPrefix(r.URL.Path, "/ntfy/"):
			ntfyHdr = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			ntfyBody = string(raw)
			w.WriteHeader(ntfyStatus)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	var (
		mailAddr string
		mailFrom string
		mailTo   []string
		mailMsg  string
	)
	d := &Dispatcher{
		SendMail: func(addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
			mailAddr = addr
			mailFrom = from
			mailTo = to
			mailMsg = string(msg)
			return nil
		},
	}

	alert := Alert{
		Name:        "NodeNotReady",
		Severity:    "critical",
		State:       "firing",
		Summary:     "node worker-1 is NotReady",
		Description: "kubelet stopped posting status",
		Labels:      map[string]string{"node": "worker-1"},
		URL:         "https://booty.local/hosts",
	}

	// Discord (firing + resolved color paths)
	if err := d.Send(context.Background(), Receiver{Type: TypeDiscord, WebhookURL: srv.URL + "/discord"}, alert); err != nil {
		t.Fatalf("discord send: %v", err)
	}
	if severityColor("critical", "resolved") != 0x22c55e || severityColor("warning", "firing") != 0xf59e0b || severityColor("info", "firing") != 0x3b82f6 {
		t.Fatalf("unexpected severity colors")
	}

	// Slack
	if err := d.Send(context.Background(), Receiver{Type: TypeSlack, WebhookURL: srv.URL + "/slack", Channel: "#homelab"}, alert); err != nil {
		t.Fatalf("slack send: %v", err)
	}
	if gotSlack["channel"] != "#homelab" || !strings.Contains(gotSlack["text"].(string), "NodeNotReady") {
		t.Fatalf("unexpected slack payload: %+v", gotSlack)
	}

	// ntfy (critical, warning, info, and HTTP 500 error)
	if err := d.Send(context.Background(), Receiver{Type: TypeNtfy, ServerURL: srv.URL + "/ntfy", Topic: "homelab", Token: "tk_1"}, alert); err != nil {
		t.Fatalf("ntfy critical: %v", err)
	}
	if ntfyHdr.Get("Priority") != "urgent" || ntfyHdr.Get("Authorization") != "Bearer tk_1" || ntfyHdr.Get("Click") != alert.URL || !strings.Contains(ntfyBody, "kubelet") {
		t.Fatalf("unexpected ntfy headers/body: hdr=%+v body=%q", ntfyHdr, ntfyBody)
	}
	_ = d.Send(context.Background(), Receiver{Type: TypeNtfy, ServerURL: srv.URL + "/ntfy", Topic: "homelab"}, Alert{Name: "Warn", Severity: "warning", Summary: "w"})
	if ntfyHdr.Get("Priority") != "high" {
		t.Fatalf("expected high priority for warning, got %q", ntfyHdr.Get("Priority"))
	}
	_ = d.Send(context.Background(), Receiver{Type: TypeNtfy, ServerURL: srv.URL + "/ntfy", Topic: "homelab"}, Alert{Name: "Info", Severity: "info", Summary: "i"})
	if ntfyHdr.Get("Priority") != "default" {
		t.Fatalf("expected default priority for info, got %q", ntfyHdr.Get("Priority"))
	}
	ntfyStatus = http.StatusInternalServerError
	if err := d.Send(context.Background(), Receiver{Type: TypeNtfy, ServerURL: srv.URL + "/ntfy", Topic: "homelab"}, alert); err == nil {
		t.Fatalf("expected ntfy 500 error")
	}

	// Pushover via intercepted HTTPClient
	var pushoverForm string
	pushoverStatus := http.StatusOK
	pushDisp := &Dispatcher{
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				pushoverForm = string(raw)
				return &http.Response{
					StatusCode: pushoverStatus,
					Body:       io.NopCloser(strings.NewReader(`{"status":1}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	if err := pushDisp.Send(context.Background(), Receiver{Type: TypePushover, Token: "app-tok", UserKey: "usr-key"}, alert); err != nil {
		t.Fatalf("pushover send: %v", err)
	}
	if !strings.Contains(pushoverForm, "token=app-tok") || !strings.Contains(pushoverForm, "priority=1") {
		t.Fatalf("unexpected pushover form: %q", pushoverForm)
	}
	pushoverStatus = http.StatusBadRequest
	if err := pushDisp.Send(context.Background(), Receiver{Type: TypePushover, Token: "app-tok", UserKey: "usr-key"}, alert); err == nil {
		t.Fatalf("expected pushover 400 error")
	}

	// Email (SMTP stub)
	if err := d.Send(context.Background(), Receiver{
		Type:         TypeEmail,
		SMTPHost:     "smtp.example.com",
		SMTPUsername: "booty",
		SMTPPassword: "pw",
		From:         "booty@example.com",
		To:           "ops@example.com,admin@example.com",
	}, alert); err != nil {
		t.Fatalf("email send: %v", err)
	}
	if mailAddr != "smtp.example.com:587" || mailFrom != "booty@example.com" || len(mailTo) != 2 || !strings.Contains(mailMsg, "NodeNotReady") {
		t.Fatalf("unexpected email args: addr=%s from=%s to=%v", mailAddr, mailFrom, mailTo)
	}

	// Generic webhook + error path + unsupported type
	if err := d.Send(context.Background(), Receiver{Type: TypeWebhook, WebhookURL: srv.URL + "/webhook"}, alert); err != nil {
		t.Fatalf("webhook send: %v", err)
	}
	if gotWebhook.Name != "NodeNotReady" {
		t.Fatalf("unexpected webhook alert: %+v", gotWebhook)
	}
	if err := d.Send(context.Background(), Receiver{Type: TypeWebhook, WebhookURL: srv.URL + "/webhook-fail"}, alert); err == nil {
		t.Fatalf("expected webhook 502 error")
	}
	if err := d.Send(context.Background(), Receiver{Type: "carrier-pigeon"}, alert); err == nil {
		t.Fatalf("expected unsupported type error")
	}
}

func TestManagerLifecycleValidationRulesAndPrometheusSync(t *testing.T) {
	_, k8sClient, _ := fake.New(t)
	dir := t.TempDir()
	pm, err := platform.Open(dir, platform.ModeSolo, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.UpdateConfig(func(st *platform.State) error {
		st.Monitoring = platform.MonitoringPrometheus
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pm.SaveGiteaToken("tok-alerts"); err != nil {
		t.Fatal(err)
	}

	var giteaCommitted bool
	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/contents"):
			giteaCommitted = true
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "deadbeef"}})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer giteaSrv.Close()

	var hits int
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hookSrv.Close()

	mgr, err := Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}
	mgr.GiteaURL = giteaSrv.URL

	// Validation errors for each receiver type.
	invalid := []Receiver{
		{Type: TypeDiscord, WebhookURL: "http://x"},
		{Name: "d", Type: TypeDiscord},
		{Name: "n", Type: TypeNtfy},
		{Name: "p", Type: TypePushover, Token: "only-tok"},
		{Name: "e", Type: TypeEmail, SMTPHost: "h"},
		{Name: "u", Type: "unknown"},
	}
	for _, bad := range invalid {
		if _, err := mgr.UpsertReceiver(context.Background(), k8sClient, bad); err == nil {
			t.Fatalf("expected validation error for %+v", bad)
		}
	}

	// Create all remaining receiver types so RenderAlertmanagerConfig covers every branch.
	allRecs := []Receiver{
		{Name: "r-discord", Type: TypeDiscord, Enabled: true, Severities: []string{"critical", "warning"}, WebhookURL: hookSrv.URL + "/d"},
		{Name: "r-slack", Type: TypeSlack, Enabled: true, Severities: []string{"critical"}, WebhookURL: hookSrv.URL + "/s", Channel: "#ops"},
		{Name: "r-ntfy", Type: TypeNtfy, Enabled: true, ServerURL: hookSrv.URL + "/n", Topic: "alerts", Token: "ntfy-secret"},
		{Name: "r-pushover", Type: TypePushover, Enabled: false, Token: "po-tok", UserKey: "po-usr"},
		{Name: "r-email", Type: TypeEmail, Enabled: false, SMTPHost: "smtp.local", SMTPUsername: "u", SMTPPassword: "smtp-secret-password", From: "a@b", To: "c@d"},
		{Name: "r-hook", Type: TypeWebhook, Enabled: true, Severities: []string{"all"}, WebhookURL: hookSrv.URL + "/w"},
	}
	var ids []string
	for _, r := range allRecs {
		saved, err := mgr.UpsertReceiver(context.Background(), k8sClient, r)
		if err != nil {
			t.Fatalf("UpsertReceiver(%s): %v", r.Name, err)
		}
		ids = append(ids, saved.ID)
	}
	if !giteaCommitted {
		t.Fatalf("expected SyncAlertmanager to commit AlertmanagerConfig in Prometheus mode")
	}

	// Enable pushover & email temporarily to test RenderAlertmanagerConfig across all 6 types.
	for _, idx := range []int{3, 4} {
		orig, _ := mgr.GetReceiver(ids[idx])
		orig.Enabled = true
		// Leave secrets blank to also test secret-preservation on update.
		orig.Token = ""
		orig.UserKey = ""
		orig.SMTPPassword = ""
		if _, err := mgr.UpsertReceiver(context.Background(), k8sClient, orig); err != nil {
			t.Fatalf("update preserving secret (%s): %v", orig.Name, err)
		}
	}
	yamlOut, secData := mgr.RenderAlertmanagerConfig()
	yamlStr := string(yamlOut)
	for _, leak := range []string{"po-tok", "po-usr", "smtp-secret-password", "ntfy-secret"} {
		if strings.Contains(yamlStr, leak) {
			t.Fatalf("secret %q leaked into AlertmanagerConfig YAML", leak)
		}
	}
	for _, section := range []string{"discordConfigs:", "slackConfigs:", "pushoverConfigs:", "emailConfigs:", "webhookConfigs:"} {
		if !strings.Contains(yamlStr, section) {
			t.Fatalf("AlertmanagerConfig missing %s", section)
		}
	}
	if len(secData) < 6 {
		t.Fatalf("expected secretData for all receivers, got %d keys", len(secData))
	}

	// Disable pushover & email again so SendTest only hits HTTP loopback receivers.
	for _, idx := range []int{3, 4} {
		orig, _ := mgr.GetReceiver(ids[idx])
		orig.Enabled = false
		_, _ = mgr.UpsertReceiver(context.Background(), k8sClient, orig)
	}

	// SendTest with empty ID must reach ALL enabled receivers (4) even when severities exclude "info".
	hits = 0
	sent, err := mgr.SendTest(context.Background(), "")
	if err != nil || sent != 4 || hits != 4 {
		t.Fatalf("SendTest('') = sent:%d hits:%d err:%v (want 4)", sent, hits, err)
	}
	if _, err := mgr.SendTest(context.Background(), "nonexistent"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist for missing receiver, got %v", err)
	}

	// Notify respects severity filtering: "warning" hits discord, ntfy (empty=all), webhook ("all"), NOT slack ("critical" only).
	hits = 0
	nSent, nErrs := mgr.Notify(context.Background(), Alert{Name: "DiskHigh", Severity: "warning", Summary: "85%"})
	if len(nErrs) != 0 || nSent != 3 || hits != 3 {
		t.Fatalf("Notify(warning) = sent:%d hits:%d errs:%v (want 3)", nSent, hits, nErrs)
	}

	// Rule packs & DeleteReceiver + reload persistence.
	packs := mgr.ListRulePacks()
	if len(packs) == 0 {
		t.Fatalf("expected default rule packs")
	}
	rp, err := mgr.SetRulePack(packs[0].ID, false)
	if err != nil || rp.Enabled {
		t.Fatalf("SetRulePack: %+v, %v", rp, err)
	}
	if _, err := mgr.SetRulePack("does-not-exist", true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist for unknown rule pack, got %v", err)
	}
	if err := mgr.DeleteReceiver(context.Background(), k8sClient, ids[0]); err != nil {
		t.Fatalf("DeleteReceiver: %v", err)
	}
	if err := mgr.DeleteReceiver(context.Background(), k8sClient, "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist on missing DeleteReceiver, got %v", err)
	}

	reloaded, err := Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.ListReceivers()) != len(allRecs)-1 {
		t.Fatalf("expected %d receivers after reload, got %d", len(allRecs)-1, len(reloaded.ListReceivers()))
	}

	// Ntfy in Prometheus mode routes via Booty's /alerts/webhook/<id> bridge stored in Secret when BootyURL is set.
	mgr.BootyURL = "http://192.168.50.10:8080"
	cfgYAML, bridgeSecrets := mgr.RenderAlertmanagerConfig()
	if !strings.Contains(string(cfgYAML), "-ntfy-bridge-url") {
		t.Fatalf("expected ntfy receiver to reference -ntfy-bridge-url secret:\n%s", string(cfgYAML))
	}
	foundBridge := false
	for k, v := range bridgeSecrets {
		if strings.HasSuffix(k, "-ntfy-bridge-url") && strings.HasPrefix(string(v), "http://192.168.50.10:8080/alerts/webhook/") {
			foundBridge = true
		}
	}
	if !foundBridge {
		t.Fatalf("expected Booty webhook bridge URL in secretData, got keys: %v", bridgeSecrets)
	}

	// Reject invalid receiver IDs, severities, and SMTP CRLF header injection.
	for _, bad := range []Receiver{
		{ID: "../bad", Name: "x", Type: TypeWebhook, WebhookURL: "http://127.0.0.1/h"},
		{Name: "x", Type: TypeWebhook, WebhookURL: "http://127.0.0.1/h", Severities: []string{"critical\nevil"}},
		{Name: "mail", Type: TypeEmail, SMTPHost: "smtp.local", From: "a@b\r\nBcc: evil@x", To: "c@d"},
	} {
		if _, err := mgr.UpsertReceiver(context.Background(), k8sClient, bad); err == nil {
			t.Fatalf("expected validation rejection for %+v", bad)
		}
	}

	// Deleting all remaining receivers deletes monitoring/booty-alert-secrets in K8s.
	for _, r := range mgr.ListReceivers() {
		if err := mgr.DeleteReceiver(context.Background(), k8sClient, r.ID); err != nil {
			t.Fatalf("DeleteReceiver(%s): %v", r.ID, err)
		}
	}
	if _, err := k8sClient.GetSecret(context.Background(), "monitoring", AlertSecretName); err == nil {
		t.Fatalf("expected %s Secret to be deleted once all receivers are removed", AlertSecretName)
	}
	for _, p := range reloaded.ListRulePacks() {
		if p.ID == packs[0].ID && p.Enabled {
			t.Fatalf("expected rule pack %s to stay disabled across reload", p.ID)
		}
	}
}

// A pack saved in alert-rules.json before the catalog text changed must load
// the current Name, Description and Path, and keep only its saved Enabled.
func TestOpenKeepsOnlyEnabledFromSavedRulePack(t *testing.T) {
	dir := t.TempDir()
	pm, err := platform.Open(dir, platform.ModeSolo, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	saved := []RulePack{{
		ID:          "workloads",
		Name:        "Workloads & Certificates",
		Description: "CrashLooping pods, unavailable deployments, failed CronJobs, and expiring TLS certificates.",
		Enabled:     false,
		Path:        "monitoring/rules/workloads.yaml",
	}}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, RulePacksFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := Open(dir, pm)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]RulePack{}
	for _, def := range DefaultRulePacks() {
		want[def.ID] = def
	}
	workloads := want["workloads"]
	if workloads.Name != "Workloads" {
		t.Fatalf("default workloads pack Name = %q, want %q", workloads.Name, "Workloads")
	}
	workloads.Enabled = false
	want["workloads"] = workloads
	got := mgr.ListRulePacks()
	if len(got) != len(want) {
		t.Fatalf("ListRulePacks() = %+v, want %d packs", got, len(want))
	}
	for _, p := range got {
		if p != want[p.ID] {
			t.Errorf("rule pack %s = %+v, want %+v", p.ID, p, want[p.ID])
		}
	}
}
