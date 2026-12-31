package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// stubUpEnvFile points bootyctl up at a booty.env in a temp dir that holds
// content ("" leaves it missing) and returns its path.
func stubUpEnvFile(t *testing.T, content string) string {
	t.Helper()
	old := upEnvFile
	t.Cleanup(func() { upEnvFile = old })
	upEnvFile = filepath.Join(t.TempDir(), "booty.env")
	if content != "" {
		if err := os.WriteFile(upEnvFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return upEnvFile
}

func TestUpDryRunMergesBootyEnv(t *testing.T) {
	const existing = "# Managed by bootyctl up — edit carefully or reconfigure via bootyctl.\n" +
		"# my note\n" +
		"BOOTY_HTTPPORT=9090\n" +
		"BOOTY_CNI=calico\n" +
		"BOOTY_CONTROLPLANEENDPOINT=192.168.50.9\n" +
		"BOOTY_FLATCARCHANNEL=stable\n" +
		"BOOTY_OIDCISSUER=https://dex.home.lan\n"
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"no flags keep booty.env", nil, []string{
			"  endpoint:   192.168.50.9\n  cni:        calico\n",
			platform.BootyEnvHeader + "\n# my note\nBOOTY_HTTPPORT=9090\nBOOTY_CNI=calico\nBOOTY_CONTROLPLANEENDPOINT=192.168.50.9\n" +
				"BOOTY_FLATCARCHANNEL=stable\nBOOTY_OIDCISSUER=https://dex.home.lan\nBOOTY_DATADIR=/var/lib/booty\nBOOTY_SERVERIP=192.168.50.9\n",
		}},
		{"flags win", []string{"--endpoint", "192.168.50.10", "--http-port", "8081"}, []string{
			"  endpoint:   192.168.50.10\n  cni:        calico\n",
			platform.BootyEnvHeader + "\n# my note\nBOOTY_HTTPPORT=8081\nBOOTY_CNI=calico\nBOOTY_CONTROLPLANEENDPOINT=192.168.50.10\n" +
				"BOOTY_FLATCARCHANNEL=stable\nBOOTY_OIDCISSUER=https://dex.home.lan\nBOOTY_DATADIR=/var/lib/booty\nBOOTY_SERVERIP=192.168.50.10\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubHostChecks(t, platform.UsrLocal, false, nil)
			file := stubUpEnvFile(t, existing)
			out, err := runCLI(t, "", append([]string{"up", "--dry-run"}, tc.args...)...)
			if err != nil {
				t.Fatalf("up --dry-run: %v\n%s", err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("up --dry-run lacks %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "edit carefully") {
				t.Errorf("up --dry-run kept the old header:\n%s", out)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != existing {
				t.Errorf("the dry run changed %s: %q, %v", file, got, err)
			}
		})
	}
}

func TestUpSeededK0sVersionNamesBootyEnv(t *testing.T) {
	stubHostChecks(t, platform.UsrLocal, false, nil)
	file := stubUpEnvFile(t, "BOOTY_K0SVERSION=v0.0.1\n")
	out, err := runCLI(t, "", "up", "--dry-run")
	if err == nil || !strings.Contains(err.Error(), file+": BOOTY_K0SVERSION: ") {
		t.Fatalf("up --dry-run with a bad seeded k0s version: %v\n%s", err, out)
	}
}

func TestUpUnreadableBootyEnv(t *testing.T) {
	stubHostChecks(t, platform.UsrLocal, false, nil)
	upEnvFile = t.TempDir() // a directory: reading it fails
	out, err := runCLI(t, "", "up", "--dry-run")
	if err != nil {
		t.Fatalf("up --dry-run: %v\n%s", err, out)
	}
	warn, _, _ := strings.Cut(out, "\n")
	if !strings.HasPrefix(warn, "  WARN: ") || strings.Count(warn, upEnvFile) != 1 {
		t.Errorf("up --dry-run's first line is %q, want an indented WARN naming %s once", warn, upEnvFile)
	}
	out, err = runCLI(t, "", "up")
	if err == nil || strings.Count(err.Error(), upEnvFile) != 1 {
		t.Fatalf("up: %v, want an error naming %s once\n%s", err, upEnvFile, out)
	}
}

func TestUpBootyEnvPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 0 file")
	}
	stubHostChecks(t, platform.UsrLocal, false, nil)
	file := stubUpEnvFile(t, "BOOTY_CNI=calico\n")
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "", "up")
	if err == nil || !strings.Contains(err.Error(), "re-run with sudo") || strings.Count(err.Error(), file) != 1 {
		t.Fatalf("up: %v, want the sudo hint naming %s once\n%s", err, file, out)
	}
}

func TestUpBadHTTPPort(t *testing.T) {
	stubHostChecks(t, platform.UsrLocal, false, nil)
	stubUpEnvFile(t, "BOOTY_HTTPPORT=abc\n")
	out, err := runCLI(t, "", "up", "--dry-run")
	if err == nil || !strings.Contains(err.Error(), "BOOTY_HTTPPORT=abc is not a port") {
		t.Fatalf("up --dry-run with BOOTY_HTTPPORT=abc: %v\n%s", err, out)
	}
}

func TestUpSeedsDataDirAndK0sVersion(t *testing.T) {
	stubHostChecks(t, platform.UsrLocal, false, nil)
	stubUpEnvFile(t, "BOOTY_DATADIR=/srv/booty\nBOOTY_K0SVERSION=v1.36.1+k0s.0\n")
	out, err := runCLI(t, "", "up", "--dry-run")
	if err != nil {
		t.Fatalf("up --dry-run: %v\n%s", err, out)
	}
	for _, want := range []string{"  dataDir:    /srv/booty\n", "  k0sVersion: v1.36.1+k0s.0\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("up --dry-run lacks %q:\n%s", want, out)
		}
	}
}
