package bootstrap

import (
	"errors"
	"io"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/platform"
)

func TestInstallCAScript(t *testing.T) {
	pem := "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	got := InstallCAScript(pem)
	want := "set -euo pipefail\nprintf '%s' '" + pem + "' > " + PlatformCAPath + "\nupdate-ca-trust\n"
	if got != want {
		t.Errorf("InstallCAScript =\n%s\nwant\n%s", got, want)
	}
}

func TestBackupsScript(t *testing.T) {
	m := infra.MinIO{Endpoint: "http://10.77.0.1:19000", Bucket: "velero", AccessKey: "booty-lab-0a1b2c3d", SecretKey: "s3cr3t", Region: "us-east-1"}
	got := BackupsScript(m)
	want := "set -euo pipefail\nIFS= read -r BOOTY_BACKUP_SECRET_KEY\nexport BOOTY_BACKUP_SECRET_KEY\n" +
		"BOOTY_TOKEN_CACHE=/root/.config/booty-lab/tokens.json " + labenv.RemoteBootyctl + " --server http://10.77.0.11:8080 platform backups --enable" +
		" --provider s3 --bucket velero --region us-east-1 --endpoint http://10.77.0.1:19000 --access-key booty-lab-0a1b2c3d\n"
	if got != want {
		t.Errorf("BackupsScript =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, m.SecretKey) {
		t.Error("the secret key must come from stdin, not the script")
	}
}

func TestJoinScript(t *testing.T) {
	got := JoinScript("http://10.77.0.11:8080")
	want := "set -euo pipefail\nIFS= read -r token\n" + labenv.RemoteBootyctl + ` join http://10.77.0.11:8080 --token "$token"` + "\n"
	if got != want {
		t.Errorf("JoinScript =\n%s\nwant\n%s", got, want)
	}
}

func TestApplyScript(t *testing.T) {
	got := ApplyScript("kind: Namespace\n")
	want := platform.VarLib.K0sBin() + " kubectl apply -f - <<'BOOTY_LAB_EOF'\nkind: Namespace\nBOOTY_LAB_EOF\n"
	if got != want {
		t.Errorf("ApplyScript =\n%s\nwant\n%s", got, want)
	}
}

// docs decodes a multi-document manifest.
func docs(t *testing.T, manifest string) []map[string]any {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	var out []map[string]any
	for {
		var d map[string]any
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, manifest)
		}
		out = append(out, d)
	}
}

func TestVeleroManifests(t *testing.T) {
	objs := docs(t, VeleroTestObjects("restored-1"))
	if len(objs) != 2 || objs[0]["kind"] != "Namespace" || objs[1]["kind"] != "ConfigMap" {
		t.Fatalf("VeleroTestObjects = %v", objs)
	}
	if data := objs[1]["data"].(map[string]any); data["value"] != "restored-1" {
		t.Errorf("ConfigMap data = %v", data)
	}
	b := docs(t, VeleroBackup("lab-t1-1", VeleroTestNamespace))
	if len(b) != 1 || b[0]["kind"] != "Backup" || b[0]["apiVersion"] != "velero.io/v1" {
		t.Fatalf("VeleroBackup = %v", b)
	}
	spec := b[0]["spec"].(map[string]any)
	if spec["storageLocation"] != "default" || spec["includedNamespaces"].([]any)[0] != VeleroTestNamespace {
		t.Errorf("Backup spec = %v", spec)
	}
	r := docs(t, VeleroRestore("lab-t1-1-restore", "lab-t1-1"))
	if len(r) != 1 || r[0]["kind"] != "Restore" || r[0]["spec"].(map[string]any)["backupName"] != "lab-t1-1" {
		t.Errorf("VeleroRestore = %v", r)
	}
	if !strings.Contains(VeleroBackup("x", VeleroTestNamespace), "  namespace: velero\n") {
		t.Error("the Backup must live in the velero namespace")
	}
}

func TestVeleroFSBObjects(t *testing.T) {
	objs := docs(t, VeleroFSBObjects())
	if len(objs) != 3 || objs[0]["kind"] != "Namespace" || objs[1]["kind"] != "PersistentVolumeClaim" || objs[2]["kind"] != "Pod" {
		t.Fatalf("VeleroFSBObjects = %v", objs)
	}
	for _, o := range objs[1:] {
		if ns := o["metadata"].(map[string]any)["namespace"]; ns != VeleroFSBNamespace {
			t.Errorf("%s in namespace %v, want %s", o["kind"], ns, VeleroFSBNamespace)
		}
	}
	if _, ok := objs[1]["spec"].(map[string]any)["storageClassName"]; ok {
		t.Error("the claim must use the default StorageClass, local-path")
	}
	spec := objs[2]["spec"].(map[string]any)
	ctr := spec["containers"].([]any)[0].(map[string]any)
	claim := spec["volumes"].([]any)[0].(map[string]any)["persistentVolumeClaim"].(map[string]any)
	mount := ctr["volumeMounts"].([]any)[0].(map[string]any)
	if ctr["image"] != platform.LocalPathHelperImage || claim["claimName"] != "data" || mount["mountPath"] != VeleroFSBDir {
		t.Errorf("VeleroFSBObjects pod spec = %v", spec)
	}
	b := docs(t, VeleroBackup("lab-fsb-1", VeleroFSBNamespace))
	if ns := b[0]["spec"].(map[string]any)["includedNamespaces"].([]any)[0]; ns != VeleroFSBNamespace {
		t.Errorf("VeleroBackup includes %v, want %s", ns, VeleroFSBNamespace)
	}
}

func TestPullPod(t *testing.T) {
	objs := docs(t, PullPod("lab-spegel-pull-1", "node1", platform.LocalPathHelperImage))
	if len(objs) != 1 || objs[0]["kind"] != "Pod" {
		t.Fatalf("PullPod = %v", objs)
	}
	spec := objs[0]["spec"].(map[string]any)
	ctr := spec["containers"].([]any)[0].(map[string]any)
	if spec["nodeName"] != "node1" || spec["restartPolicy"] != "Never" ||
		ctr["image"] != platform.LocalPathHelperImage || ctr["imagePullPolicy"] != "Always" {
		t.Errorf("PullPod spec = %v", spec)
	}
}

func TestVeleroDone(t *testing.T) {
	for _, p := range []string{"", "New", "InProgress", "Finalizing"} {
		if done, err := VeleroDone("Backup", "b", p); done || err != nil {
			t.Errorf("%q: done=%t err=%v", p, done, err)
		}
	}
	if done, err := VeleroDone("Backup", "b", "Completed"); !done || err != nil {
		t.Errorf("Completed: done=%t err=%v", done, err)
	}
	for _, p := range []string{"Failed", "PartiallyFailed", "FailedValidation"} {
		done, err := VeleroDone("Restore", "r", p)
		if !done || err == nil || err.Error() != "Restore r ended "+p {
			t.Errorf("%q: done=%t err=%v", p, done, err)
		}
	}
}
