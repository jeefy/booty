package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/cluster"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cluster/pki"
	"github.com/jeefy/booty/pkg/cluster/token"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/jeefy/booty/pkg/server"
	"github.com/spf13/viper"
)

func startTestBootyServer(t *testing.T, mode platform.Mode) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set(config.DataDir, dir)
	viper.Set(config.HardwareMap, "hardware.json")
	viper.Set(config.ServerIP, "192.168.50.10")
	viper.Set(config.HttpPort, 8080)
	viper.Set(config.ServerHttpPort, 8080)
	viper.Set(config.K0sVersion, k0s.DefaultVersion)

	if err := hardware.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hardware.Close() })

	ca, err := pki.LoadOrCreate(filepath.Join(dir, "cluster", "pki"))
	if err != nil {
		t.Fatal(err)
	}
	toks, err := token.Open(filepath.Join(dir, "cluster", "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	cm := &cluster.Manager{
		Settings: cluster.Settings{
			Distribution: cluster.K0s,
			ControlPlane: cluster.Managed,
			Endpoint:     "192.168.50.10",
			K0sVersion:   k0s.DefaultVersion,
		},
		PKI:    ca,
		Tokens: toks,
	}
	pm, err := platform.Open(filepath.Join(dir, config.PlatformDir), mode, "192.168.50.10")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.NewHandler(server.Options{Cluster: cm, Platform: pm}))
	t.Cleanup(srv.Close)
	return srv
}

func runCLI(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

func TestBootyctlStatusKubeconfigAndPromote(t *testing.T) {
	srv := startTestBootyServer(t, platform.ModeSolo)

	// status in solo mode
	out, err := runCLI(t, "", "--server", srv.URL, "status")
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Mode:        solo") {
		t.Fatalf("expected solo mode in status output:\n%s", out)
	}

	// kubeconfig works
	kc, err := runCLI(t, "", "--server", srv.URL, "kubeconfig")
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	if !strings.Contains(kc, "https://192.168.50.10:6443") {
		t.Fatalf("unexpected kubeconfig:\n%s", kc)
	}

	// fleet token fails in solo mode
	if _, err := runCLI(t, "", "--server", srv.URL, "fleet", "token"); err == nil {
		t.Fatal("expected fleet token to fail in solo mode")
	}

	// fleet promote cancelled when user doesn't type 'yes'
	out, err = runCLI(t, "no\n", "--server", srv.URL, "fleet", "promote")
	if err == nil || !strings.Contains(out, "ONE-WAY and IRREVERSIBLE") {
		t.Fatalf("expected cancellation with warning, got err=%v out=%s", err, out)
	}

	// fleet promote confirmed via --yes succeeds and prints join command
	out, err = runCLI(t, "", "--server", srv.URL, "fleet", "promote", "--yes")
	if err != nil {
		t.Fatalf("promote --yes: %v\n%s", err, out)
	}
	if !strings.Contains(out, "sudo bootyctl join") {
		t.Fatalf("expected join command in promote output:\n%s", out)
	}

	// fleet token now succeeds in fleet mode
	out, err = runCLI(t, "", "--server", srv.URL, "fleet", "token", "--ttl", "12h")
	if err != nil {
		t.Fatalf("fleet token: %v\n%s", err, out)
	}
	if !strings.Contains(out, "btj_") {
		t.Fatalf("expected btj_ token:\n%s", out)
	}
}

func TestUpDryRun(t *testing.T) {
	stubUpEnvFile(t, "")
	out, err := runCLI(t, "", "up", "--dry-run", "--endpoint", "192.168.50.10")
	if err != nil {
		t.Fatalf("up --dry-run: %v\n%s", err, out)
	}
	if strings.Contains(out, "--single") {
		t.Fatalf("up --dry-run must NOT use k0s --single:\n%s", out)
	}
	for _, want := range []string{"BOOTY_PLATFORM=solo", "BOOTY_CNI=cilium", "--enable-worker --no-taints"} {
		if !strings.Contains(out, want) {
			t.Errorf("up --dry-run missing %q:\n%s", want, out)
		}
	}
}

func TestDownloadVerified(t *testing.T) {
	payload := []byte("verified-k0s-payload")
	sum := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dst := filepath.Join(t.TempDir(), "k0s")
	if err := downloadVerified(context.Background(), srv.URL, dst, "deadbeef", 0o755); err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if err := downloadVerified(context.Background(), srv.URL, dst, wantHex, 0o755); err != nil {
		t.Fatalf("downloadVerified valid: %v", err)
	}
}
