package bootstrap

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/platform"
)

// InstallCAScript writes the platform CA PEM to PlatformCAPath and rebuilds
// the node's trust store, so the node trusts Booty's own ingress
// certificates (spec §5.2 phase 1).
func InstallCAScript(pem string) string {
	return "set -euo pipefail\nprintf '%s' " + labenv.ShellQuote(pem) + " > " + PlatformCAPath + "\nupdate-ca-trust\n"
}

// BackupsScript runs `bootyctl platform backups --enable` against the lab
// MinIO. The secret key comes from the script's stdin (one line ending in a
// newline) and reaches bootyctl as BOOTY_BACKUP_SECRET_KEY
// (cmd/bootyctl/platform.go:338-344), so it is never on a command line.
func BackupsScript(m infra.MinIO) string {
	cmd := labenv.ShellQuote(labenv.RemoteBootyctl, "--server", labenv.Node1Booty, "platform", "backups", "--enable",
		"--provider", "s3", "--bucket", m.Bucket, "--region", m.Region, "--endpoint", m.Endpoint, "--access-key", m.AccessKey)
	return "set -euo pipefail\nIFS= read -r BOOTY_BACKUP_SECRET_KEY\nexport BOOTY_BACKUP_SECRET_KEY\n" +
		"BOOTY_TOKEN_CACHE=" + labenv.ShellQuote(labenv.RemoteTokenCache) + " " + cmd + "\n"
}

// JoinScript runs `bootyctl join <bootyURL> --token <token>` with the token
// read from the script's stdin (one line ending in a newline), so it is not
// in the script the harness logs.
func JoinScript(bootyURL string) string {
	return "set -euo pipefail\nIFS= read -r token\n" + labenv.ShellQuote(labenv.RemoteBootyctl, "join", bootyURL) + ` --token "$token"` + "\n"
}

// ApplyScript pipes manifest into `k0s kubectl apply -f -` on node1. It
// runs the k0s `bootyctl up` installs on the lab's Bluefin Server nodes,
// platform.VarLib.K0sBin(), the binary Remote.Kubectl runs.
func ApplyScript(manifest string) string {
	if !strings.HasSuffix(manifest, "\n") {
		manifest += "\n"
	}
	return labenv.ShellQuote(platform.VarLib.K0sBin(), "kubectl", "apply", "-f", "-") + " <<'BOOTY_LAB_EOF'\n" + manifest + "BOOTY_LAB_EOF\n"
}

// VeleroTestNamespace holds the object phase 1 backs up, deletes and restores.
const VeleroTestNamespace = "lab-velero"

// VeleroTestObjects returns the test namespace and a ConfigMap lab-data
// whose key "value" holds value.
func VeleroTestObjects(value string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: lab-data
  namespace: %[1]s
data:
  value: %[2]s
`, VeleroTestNamespace, strconv.Quote(value))
}

// VeleroBackup returns a velero.io/v1 Backup of VeleroTestNamespace to the
// BackupStorageLocation "default" Booty renders
// (pkg/platform/addons_templates.go:205-256).
func VeleroBackup(name string) string {
	return fmt.Sprintf(`apiVersion: velero.io/v1
kind: Backup
metadata:
  name: %s
  namespace: velero
spec:
  includedNamespaces:
  - %s
  storageLocation: default
  ttl: 24h0m0s
`, name, VeleroTestNamespace)
}

// VeleroRestore returns a velero.io/v1 Restore of backup.
func VeleroRestore(name, backup string) string {
	return fmt.Sprintf(`apiVersion: velero.io/v1
kind: Restore
metadata:
  name: %s
  namespace: velero
spec:
  backupName: %s
`, name, backup)
}

// VeleroDone judges a Backup's or Restore's status.phase: done is true once
// the phase is final, and err is set when it is final but not Completed.
func VeleroDone(kind, name, phase string) (done bool, err error) {
	switch phase {
	case "Completed":
		return true, nil
	case "Failed", "PartiallyFailed", "FailedValidation":
		return true, fmt.Errorf("%s %s ended %s", kind, name, phase)
	}
	return false, nil
}
