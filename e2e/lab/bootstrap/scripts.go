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
// (cmd/bootyctl/platform.go newPlatformBackupsCmd), so it is never on a
// command line.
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

// SpegelHostsFile is the mirror config Spegel writes for docker.io on each
// node, in /etc/containerd/certs.d: the directory the chart mounts and the
// one Booty's containerd drop-in sets as config_path. Phase 0 writes the same
// file first (infra.ProvisionNode points docker.io at the lab cache), and
// Spegel, with prependExisting, puts its own hosts in front of the lab
// cache's, so the file exists whether or not Spegel wrote to it. Only
// Spegel's own host entry, http://<node IP>:platform.DefaultSpegelHostPort,
// shows that it did.
const SpegelHostsFile = "/etc/containerd/certs.d/docker.io/hosts.toml"

// PullPod returns a pod in namespace default, bound to node, that pulls
// image even when the node has it (imagePullPolicy Always), then exits.
func PullPod(name, node, image string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: default
spec:
  nodeName: %s
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
  - name: pull
    image: %s
    imagePullPolicy: Always
    command: ["true"]
`, name, node, image)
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

// VeleroFSBNamespace holds the claim phase1/velero-fsb backs up with
// Velero's file-system backup, deletes and restores.
const VeleroFSBNamespace = "lab-velero-fsb"

// VeleroFSBDir is where the pod of VeleroFSBObjects mounts the claim.
const VeleroFSBDir = "/data"

// VeleroFSBObjects returns VeleroFSBNamespace, a claim "data" on the
// default StorageClass (local-path), and a pod "holder" that mounts it at
// VeleroFSBDir and sleeps, so the harness writes the marker with kubectl
// exec and a restored pod does not write it again.
func VeleroFSBObjects() string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
  namespace: %[1]s
spec:
  accessModes:
  - ReadWriteOnce
  resources:
    requests:
      storage: 64Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: holder
  namespace: %[1]s
spec:
  terminationGracePeriodSeconds: 1
  containers:
  - name: holder
    image: %[2]s
    command: ["sleep", "86400"]
    volumeMounts:
    - name: data
      mountPath: %[3]s
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: data
`, VeleroFSBNamespace, platform.LocalPathHelperImage, VeleroFSBDir)
}

// VeleroBackup returns a velero.io/v1 Backup of namespace to the
// BackupStorageLocation "default" Booty renders
// (pkg/platform/addons_templates.go renderVeleroValues).
func VeleroBackup(name, namespace string) string {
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
`, name, namespace)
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
