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
