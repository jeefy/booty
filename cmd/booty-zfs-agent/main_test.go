package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	zexec "github.com/jeefy/booty/pkg/zfs/exec"
)

func TestHealthAndReady(t *testing.T) {
	f := zexec.NewFakeRunner()
	srv := httptest.NewServer(newMux(f, time.Second))
	defer srv.Close()

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Errorf("healthz = %d", code)
	}
	f.Set("zfs version", nil, errors.New("nsenter: no such file"))
	if code, body := get("/readyz"); code != http.StatusServiceUnavailable || !strings.Contains(body, "nsenter") {
		t.Errorf("readyz unavailable = %d %q", code, body)
	}
	f.Set("zfs version", []byte("zfs-2.3.4-1\nzfs-kmod-2.3.4-1\n"), nil)
	if code, body := get("/readyz"); code != http.StatusOK || !strings.Contains(body, "zfs-2.3") {
		t.Errorf("readyz = %d %q", code, body)
	}
}

func TestNodeNameRequired(t *testing.T) {
	t.Setenv("NODE_NAME", "")
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--listen", "127.0.0.1:0"})
	cmd.SetErr(new(strings.Builder))
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "node-name") {
		t.Errorf("err = %v", err)
	}
}
