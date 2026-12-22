package platform

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runNodeHealth runs the rendered node-health script under bash with a
// PATH holding only bash, uname, cat, printf and two fakes: a systemctl
// that prints failedOutput, and a curl that saves the JSON it would POST.
// awk and paste are deliberately absent. It returns the saved JSON.
func runNodeHealth(t *testing.T, failedOutput string) []byte {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"bash", "uname", "cat", "printf"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("%s not installed: %v", tool, err)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(bin, "systemctl"), "#!"+bash+"\nprintf '%s' \"$FAKE_FAILED\"\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "curl"), "#!"+bash+`
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "-d" ]]; then
    printf '%s' "$2" > "$PAYLOAD_FILE"
  fi
  shift
done
`, 0o755)

	script := filepath.Join(dir, "node-health.sh")
	writeTestFile(t, script, RenderNodeHealthScript("http://192.168.50.10:8080", "aa:bb:cc:dd:ee:02", "node2"), 0o644)
	payload := filepath.Join(dir, "payload.json")
	cmd := exec.Command(bash, script)
	cmd.Env = []string{"PATH=" + bin, "FAKE_FAILED=" + failedOutput, "PAYLOAD_FILE=" + payload}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node-health.sh: %v\n%s", err, out)
	}
	data, err := os.ReadFile(payload)
	if err != nil {
		t.Fatalf("curl was not called with -d: %v", err)
	}
	return data
}

func TestNodeHealthReportsFailedUnitsWithoutAwk(t *testing.T) {
	// systemctl --failed --no-legend --plain output, ending in a blank line.
	failed := "nfs-server.service loaded failed failed NFS server and services\n" +
		`systemd-fsck@dev-disk-by\x2dlabel-data.service loaded failed failed File System Check` + "\n\n"
	data := runNodeHealth(t, failed)
	var got struct {
		Hostname    string   `json:"hostname"`
		Kernel      string   `json:"kernel"`
		FailedUnits []string `json:"failedUnits"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("payload is not JSON: %v\n%s", err, data)
	}
	want := []string{"nfs-server.service", `systemd-fsck@dev-disk-by\x2dlabel-data.service`}
	if !slices.Equal(got.FailedUnits, want) {
		t.Errorf("failedUnits = %q, want %q (payload %s)", got.FailedUnits, want, data)
	}
	if got.Hostname != "node2" || got.Kernel == "" {
		t.Errorf("hostname/kernel = %q/%q, want node2/<uname -r>", got.Hostname, got.Kernel)
	}
}

func TestNodeHealthReportsNoFailedUnits(t *testing.T) {
	data := runNodeHealth(t, "")
	var got struct {
		FailedUnits json.RawMessage `json:"failedUnits"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("payload is not JSON: %v\n%s", err, data)
	}
	if string(got.FailedUnits) != "[]" {
		t.Errorf("failedUnits = %s, want []", got.FailedUnits)
	}
}

func TestNodeHealthUnitRunsScriptThroughBash(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"", "ExecStart=/bin/bash /usr/local/lib/booty/node-health.sh\n"},
		{VarLib.HealthScript, "ExecStart=/bin/bash /var/lib/booty/libexec/node-health.sh\n"},
	} {
		svc, _ := RenderNodeHealthUnits(tc.path)
		if !strings.Contains(svc, tc.want) {
			t.Errorf("RenderNodeHealthUnits(%q) lacks %q:\n%s", tc.path, tc.want, svc)
		}
	}
}
