package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/platform"
)

// tftpKey is --tftp's viper key, spelled out so the tests also run against
// a tree without config.TFTP.
const tftpKey = "tftp"

// freeUDPPort returns a UDP port that was free a moment ago.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// --tftp=false starts no TFTP server, so its port stays free.
func TestStartServersWithoutTFTP(t *testing.T) {
	dir := t.TempDir()
	setFlag(t, config.DataDir, dir)
	setFlag(t, config.HttpPort, 0)
	setFlag(t, config.ProxyDHCP, false)
	setFlag(t, tftpKey, false)
	port := freeUDPPort(t)
	setFlag(t, config.TFTPPort, port)
	pm, err := platform.Open(filepath.Join(dir, "platform"), platform.ModeOff, "")
	if err != nil {
		t.Fatal(err)
	}

	srv, err := startServers(t.Context(), &subsystems{platform: pm})
	if err != nil {
		t.Fatalf("startServers: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.http.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		if srv.tftp != nil {
			srv.tftp.Shutdown(time.Second)
		}
	})
	if srv.tftp != nil {
		t.Errorf("--tftp=false started a TFTP server on %v", srv.tftp.Addr())
	}
	c, err := net.ListenPacket("udp4", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("--tftp=false must leave UDP %d free: %v", port, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

// Shutdown with --tftp=false has no TFTP server to stop.
func TestWaitForShutdownWithoutTFTP(t *testing.T) {
	dir := t.TempDir()
	setFlag(t, config.DataDir, dir)
	setFlag(t, config.HardwareMap, "hardware.json")
	if err := hardware.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hardware.Close() })

	srv := &runningServers{http: &http.Server{}, errCh: make(chan error, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForShutdown(ctx, cancel, srv, &background{}); err != nil {
		t.Fatalf("clean shutdown without TFTP returned %v", err)
	}
}

// --proxyDHCP with --tftp=false points PXE clients at a TFTP server that
// is not there; Booty starts anyway and says so.
func TestStartupWarnsProxyDHCPWithoutTFTP(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const warning = "--proxyDHCP with --tftp=false"
	setFlag(t, config.ProxyDHCP, true)
	setFlag(t, tftpKey, false)
	logStartupSettings(startupSettings{})
	if !strings.Contains(buf.String(), warning) {
		t.Fatalf("no %q warning:\n%s", warning, buf.String())
	}

	buf.Reset()
	setFlag(t, tftpKey, true)
	logStartupSettings(startupSettings{})
	if strings.Contains(buf.String(), warning) {
		t.Fatalf("warned with TFTP on:\n%s", buf.String())
	}
}
