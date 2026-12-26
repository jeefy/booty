package labtest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDebugBundle(t *testing.T) {
	l := newTestLab(t, "")
	useFakeTools(t, l, "")
	trace := filepath.Join(l.Run.Dir, "playwright", "001-specs-login-spec-ts", "test-results", "login", "trace.zip")
	if err := os.MkdirAll(filepath.Dir(trace), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trace, []byte("zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(l.Run.Dir, "debug-phase3")
	err := l.DebugBundle(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "virsh-ws2.xml") {
		t.Fatalf("err = %v, want the failed ws2 dumpxml", err)
	}
	for file, want := range map[string]string{
		"lab-booty-journal.txt":    "journalctl -u booty-lab-booty.service --no-pager -o short-iso --since @",
		"node1-journal.txt":        "journalctl -u booty -u k0scontroller --no-pager -o short-iso --since @",
		"events.txt":               "/var/lib/booty/bin/k0s kubectl get events -A --sort-by .lastTimestamp",
		"argocd-applications.json": "/var/lib/booty/bin/k0s kubectl get applications.argoproj.io -A -o json",
		"platform-status.json":     "BOOTY_TOKEN_CACHE=/root/.config/booty-lab/tokens.json /var/lib/booty/bin/bootyctl --server http://10.77.0.11:8080 platform status --json",
		"virsh-node1.xml":          "-c qemu:///system dumpxml booty-lab-node1",
		"virsh-ws1.xml":            "dumpxml booty-lab-ws1",
		"playwright-traces.txt":    "playwright/001-specs-login-spec-ts/test-results/login/trace.zip",
		"errors.txt":               "failed to get domain 'booty-lab-ws2'",
	} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		if !strings.Contains(string(data), want) {
			t.Errorf("%s = %q, want it to contain %q", file, data, want)
		}
	}
}
