package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/platform"
)

// startStopServers runs startServers on free ports against a fresh data dir
// and stops the servers again. mode "" means no platform manager. seed, when
// set, prepares the data dir first. It returns the data dir.
func startStopServers(t *testing.T, mode platform.Mode, seed func(dataDir string)) string {
	t.Helper()
	config.LoadConfig()
	dir := t.TempDir()
	setFlag(t, config.DataDir, dir)
	setFlag(t, config.TFTPPort, 0)
	setFlag(t, config.HttpPort, 0)
	setFlag(t, config.ProxyDHCP, false)
	if seed != nil {
		seed(dir)
	}
	subs := &subsystems{}
	if mode != "" {
		pm, err := platform.Open(filepath.Join(dir, config.PlatformDir), mode, "")
		if err != nil {
			t.Fatal(err)
		}
		subs.platform = pm
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, err := startServers(ctx, subs)
	if err != nil {
		t.Fatal(err)
	}
	shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := srv.http.Shutdown(shutdownCtx); err != nil {
		t.Error(err)
	}
	if srv.tftp != nil {
		srv.tftp.Shutdown(5 * time.Second)
	}
	return dir
}

// TestStartServersNotifyToken covers S1 (#138): auth/notify.token is created
// only with the platform on. With --platform=off (and --auth=none) a start
// leaves no auth/ at all, and a token an earlier start left behind is kept
// as it is.
func TestStartServersNotifyToken(t *testing.T) {
	t.Run("platform off", func(t *testing.T) {
		dir := startStopServers(t, platform.ModeOff, nil)
		if _, err := os.Stat(filepath.Join(dir, config.AuthDir)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("auth/ exists after a start with --platform=off (stat err %v)", err)
		}
	})
	t.Run("no platform manager", func(t *testing.T) {
		dir := startStopServers(t, "", nil)
		if _, err := os.Stat(filepath.Join(dir, config.AuthDir)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("auth/ exists after a start without a platform manager (stat err %v)", err)
		}
	})
	t.Run("platform off keeps a stale token", func(t *testing.T) {
		stale := strings.Repeat("ab", 32) + "\n" // a token an earlier #104 start wrote
		dir := startStopServers(t, platform.ModeOff, func(d string) {
			if err := os.MkdirAll(filepath.Join(d, config.AuthDir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, config.AuthDir, "notify.token"), []byte(stale), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		got, err := os.ReadFile(filepath.Join(dir, config.AuthDir, "notify.token"))
		if err != nil || string(got) != stale {
			t.Errorf("stale notify.token = %q (err %v), want it kept as %q", got, err, stale)
		}
	})
	t.Run("platform solo", func(t *testing.T) {
		// Not through startServers: with a token and the platform on, it
		// starts reconcileNotifyToken, which reads viper on its own
		// goroutine after the test has restored its flags (a data race).
		dir := t.TempDir()
		setFlag(t, config.DataDir, dir)
		pm, err := platform.Open(filepath.Join(dir, config.PlatformDir), platform.ModeSolo, "")
		if err != nil {
			t.Fatal(err)
		}
		token, err := loadNotifyToken(pm)
		if err != nil {
			t.Fatalf("loadNotifyToken with --platform=solo: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, config.AuthDir, "notify.token"))
		if err != nil {
			t.Fatalf("notify.token with --platform=solo: %v", err)
		}
		if !regexp.MustCompile(`^[0-9a-f]{64}\n$`).Match(got) {
			t.Errorf("notify.token = %q, want 64 hex digits and a newline", got)
		}
		if string(got) != token+"\n" {
			t.Errorf("loadNotifyToken = %q, want the file's token %q", token, strings.TrimSuffix(string(got), "\n"))
		}
	})
}
