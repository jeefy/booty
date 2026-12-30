package bootstrap

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"
)

// The Kubernetes and Argo CD samples below are trimmed `kubectl get -o json`
// output. The repo has no Go types for these objects, so the helpers decode
// them leniently and the samples keep only the fields they read.

const nodesJSON = `{"apiVersion":"v1","kind":"List","items":[
 {"metadata":{"name":"node1","labels":{"kubernetes.io/hostname":"node1","booty.dev/zfs":"true"}},
  "status":{"conditions":[{"type":"MemoryPressure","status":"False"},{"type":"Ready","status":"True"}]}},
 {"metadata":{"name":"node2","labels":{"kubernetes.io/hostname":"node2"}},
  "status":{"conditions":[{"type":"Ready","status":"False"}]}}]}`

func TestNodes(t *testing.T) {
	nodes, err := ParseNodes([]byte(nodesJSON))
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || !nodes[0].Ready || nodes[1].Ready || nodes[0].Labels["booty.dev/zfs"] != "true" {
		t.Fatalf("ParseNodes = %+v", nodes)
	}
	if got := NodeProblems(nodes, []string{"node1"}, ""); len(got) != 0 {
		t.Errorf("node1 only: %v", got)
	}
	got := NodeProblems(nodes, []string{"node1", "node2", "node3"}, "booty.dev/zfs")
	want := []string{"node2: not Ready", "node2: no label booty.dev/zfs=true", "node3: missing"}
	if !slices.Equal(got, want) {
		t.Errorf("NodeProblems = %q, want %q", got, want)
	}
	if _, err := ParseNodes([]byte("Error from server")); err == nil {
		t.Error("ParseNodes accepted garbage")
	}
}

const appsJSON = `{"apiVersion":"v1","kind":"List","items":[
 {"metadata":{"name":"spegel","namespace":"argocd"},"status":{"sync":{"status":"Synced"},"health":{"status":"Degraded"},"reconciledAt":"2026-12-21T10:20:00Z"}},
 {"metadata":{"name":"argocd","namespace":"argocd"},"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"},"reconciledAt":"2026-12-21T10:30:05Z"}},
 {"metadata":{"name":"gitea","namespace":"argocd"},"status":{"sync":{"status":"OutOfSync"},"health":{"status":"Progressing"},"reconciledAt":"2026-12-21T10:30:00Z"}},
 {"metadata":{"name":"extra","namespace":"argocd"},"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"}}}]}`

func TestApps(t *testing.T) {
	apps, err := ParseApps([]byte(appsJSON))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(apps))
	for i, a := range apps {
		names[i] = a.Name
	}
	if !slices.Equal(names, []string{"argocd", "extra", "gitea", "spegel"}) {
		t.Errorf("ParseApps names = %v (want sorted)", names)
	}
	all := AllNames([]string{"argocd", "cert-manager", "spegel"}, apps, "spegel")
	if !slices.Equal(all, []string{"argocd", "cert-manager", "extra", "gitea"}) {
		t.Errorf("AllNames = %v", all)
	}
	got := AppProblems(all, apps)
	want := []string{"cert-manager: missing", "gitea: OutOfSync/Progressing"}
	if !slices.Equal(got, want) {
		t.Errorf("AppProblems = %q, want %q", got, want)
	}
	if got := AppProblems([]string{"spegel"}, apps); !slices.Equal(got, []string{"spegel: Synced/Degraded"}) {
		t.Errorf("AppProblems(spegel) = %q", got)
	}
	since := time.Date(2026, 12, 21, 10, 30, 0, 0, time.UTC)
	if got := Stale(apps, since); !slices.Equal(got, []string{"extra", "spegel"}) {
		t.Errorf("Stale = %v", got)
	}
}

func TestGatewayAddresses(t *testing.T) {
	data := `{"kind":"Gateway","metadata":{"name":"homelab-gateway","namespace":"envoy-gateway-system"},
	 "status":{"addresses":[{"type":"IPAddress","value":"10.77.0.200"}],"conditions":[{"type":"Programmed","status":"True"}]}}`
	got, err := GatewayAddresses([]byte(data))
	if err != nil || !slices.Equal(got, []string{"10.77.0.200"}) {
		t.Errorf("GatewayAddresses = %v, %v", got, err)
	}
	got, err = GatewayAddresses([]byte(`{"kind":"Gateway","status":{}}`))
	if err != nil || len(got) != 0 {
		t.Errorf("no addresses = %v, %v", got, err)
	}
}

func TestIngressPool(t *testing.T) {
	data := `{"apiVersion":"metallb.io/v1beta1","kind":"IPAddressPool","metadata":{"name":"homelab-ingress","namespace":"metallb-system"},
	 "spec":{"addresses":["10.77.0.200/32"],"autoAssign":false,"avoidBuggyIPs":false}}`
	addrs, auto, err := IngressPool([]byte(data))
	if err != nil || !slices.Equal(addrs, []string{"10.77.0.200/32"}) || auto {
		t.Errorf("IngressPool = %v, %v, %v", addrs, auto, err)
	}
	// MetalLB defaults autoAssign to true, and a pool without the field is
	// open to every Service.
	addrs, auto, err = IngressPool([]byte(`{"kind":"IPAddressPool","spec":{"addresses":["10.77.0.200-10.77.0.220"]}}`))
	if err != nil || !slices.Equal(addrs, []string{"10.77.0.200-10.77.0.220"}) || !auto {
		t.Errorf("IngressPool without autoAssign = %v, %v, %v", addrs, auto, err)
	}
	if _, _, err := IngressPool([]byte(`{"kind":"Status","status":"Failure"}`)); err == nil || !strings.Contains(err.Error(), "want IPAddressPool") {
		t.Errorf("not a pool: %v", err)
	}
	if _, _, err := IngressPool([]byte(`Error from server (NotFound)`)); err == nil {
		t.Error("kubectl error text decoded as a pool")
	}
}

func TestLBHolders(t *testing.T) {
	data := `{"kind":"List","items":[
	 {"metadata":{"name":"envoy-envoy-gateway-system-homelab-gateway-3a1b","namespace":"envoy-gateway-system"},"spec":{"type":"LoadBalancer"},"status":{"loadBalancer":{"ingress":[{"ip":"10.77.0.200","ipMode":"VIP"}]}}},
	 {"metadata":{"name":"adguard-dns","namespace":"adguard"},"spec":{"type":"LoadBalancer","loadBalancerIP":"10.77.0.201"},"status":{"loadBalancer":{"ingress":[{"ip":"10.77.0.201"}]}}},
	 {"metadata":{"name":"kubernetes","namespace":"default"},"spec":{"type":"ClusterIP"},"status":{"loadBalancer":{}}}]}`
	got, err := LBHolders([]byte(data), "10.77.0.200")
	if err != nil || !slices.Equal(got, []string{"envoy-gateway-system/envoy-envoy-gateway-system-homelab-gateway-3a1b"}) {
		t.Errorf("LBHolders(.200) = %v, %v", got, err)
	}
	got, err = LBHolders([]byte(data), "10.77.0.210")
	if err != nil || len(got) != 0 {
		t.Errorf("LBHolders(.210) = %v, %v", got, err)
	}
}

// testCA returns a self-signed CA certificate, or a leaf when isCA is false.
func testCA(t *testing.T, isCA bool) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "booty-local-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  isCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func secretJSON(data map[string][]byte) string {
	var b strings.Builder
	b.WriteString(`{"kind":"Secret","metadata":{"name":"booty-local-ca-secret","namespace":"cert-manager"},"type":"kubernetes.io/tls","data":{`)
	first := true
	for _, k := range []string{"ca.crt", "tls.crt", "tls.key"} {
		v, ok := data[k]
		if !ok {
			continue
		}
		if !first {
			b.WriteString(",")
		}
		first = false
		b.WriteString(`"` + k + `":"` + base64.StdEncoding.EncodeToString(v) + `"`)
	}
	b.WriteString("}}")
	return b.String()
}

func TestPlatformCA(t *testing.T) {
	ca, leaf := testCA(t, true), testCA(t, false)
	got, err := PlatformCA([]byte(secretJSON(map[string][]byte{"ca.crt": ca, "tls.crt": leaf, "tls.key": []byte("k")})))
	if err != nil || got != string(ca) {
		t.Errorf("ca.crt: %v", err)
	}
	got, err = PlatformCA([]byte(secretJSON(map[string][]byte{"tls.crt": ca})))
	if err != nil || got != string(ca) {
		t.Errorf("tls.crt fallback: %v", err)
	}
	if _, err := PlatformCA([]byte(secretJSON(map[string][]byte{"ca.crt": leaf}))); err == nil || !strings.Contains(err.Error(), "not a CA") {
		t.Errorf("leaf = %v", err)
	}
	if _, err := PlatformCA([]byte(secretJSON(map[string][]byte{"tls.key": []byte("k")}))); err == nil || !strings.Contains(err.Error(), "neither ca.crt nor tls.crt") {
		t.Errorf("no cert = %v", err)
	}
	if _, err := PlatformCA([]byte(secretJSON(map[string][]byte{"ca.crt": []byte("junk")}))); err == nil || !strings.Contains(err.Error(), "no PEM certificate") {
		t.Errorf("junk = %v", err)
	}
}

func TestSecretAndConfigMapData(t *testing.T) {
	sec, err := SecretData([]byte(`{"kind":"Secret","data":{"username":"Ym9vdHktYWRtaW4=","password":"aHVudGVyMg=="}}`))
	if err != nil || string(sec["username"]) != "booty-admin" || string(sec["password"]) != "hunter2" {
		t.Errorf("SecretData = %q, %v", sec, err)
	}
	cm, err := ConfigMapData([]byte(`{"kind":"ConfigMap","data":{"Corefile":".:53 {\n    template IN A lab.booty.test {\n    }\n}\n"}}`))
	if err != nil || !strings.Contains(cm["Corefile"], "template IN A lab.booty.test") {
		t.Errorf("ConfigMapData = %q, %v", cm, err)
	}
}

func TestDaemonSetsReady(t *testing.T) {
	ready := `{"kind":"List","items":[{"metadata":{"name":"spegel","namespace":"spegel"},"status":{"desiredNumberScheduled":2,"numberReady":2,"updatedNumberScheduled":2}}]}`
	if err := DaemonSetsReady([]byte(ready)); err != nil {
		t.Errorf("ready: %v", err)
	}
	crash := `{"kind":"List","items":[{"metadata":{"name":"spegel","namespace":"spegel"},"status":{"desiredNumberScheduled":1,"numberReady":0,"updatedNumberScheduled":1}}]}`
	if err := DaemonSetsReady([]byte(crash)); err == nil || err.Error() != "spegel/spegel: 0 of 1 ready, 1 updated" {
		t.Errorf("crashlooping = %v", err)
	}
	if err := DaemonSetsReady([]byte(`{"kind":"List","items":[]}`)); err == nil || err.Error() != "no DaemonSets" {
		t.Errorf("empty = %v", err)
	}
}

func TestUIDs(t *testing.T) {
	before, err := ObjectUIDs([]byte(`{"kind":"List","items":[
	 {"kind":"Namespace","metadata":{"name":"gitea","uid":"u1"}},
	 {"kind":"Deployment","metadata":{"name":"argocd-server","namespace":"argocd","uid":"u2"}},
	 {"kind":"StatefulSet","metadata":{"name":"gitea","namespace":"gitea","uid":"u3"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if before["Namespace//gitea"] != "u1" || before["Deployment/argocd/argocd-server"] != "u2" {
		t.Fatalf("ObjectUIDs = %v", before)
	}
	after := map[string]string{"Namespace//gitea": "u1", "Deployment/argocd/argocd-server": "u9", "Service/argocd/new": "u4"}
	got := UIDChanges(before, after)
	want := []string{"recreated Deployment/argocd/argocd-server", "deleted StatefulSet/gitea/gitea"}
	if !slices.Equal(got, want) {
		t.Errorf("UIDChanges = %q, want %q", got, want)
	}
}

func TestDeleteEvents(t *testing.T) {
	data := `{"kind":"List","items":[
	 {"metadata":{"creationTimestamp":"2026-12-21T09:00:00Z"},"involvedObject":{"kind":"ReplicaSet","namespace":"argocd","name":"argocd-server-1"},"reason":"SuccessfulDelete","message":"Deleted pod: argocd-server-1-x","lastTimestamp":"2026-12-21T09:00:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:31:00Z"},"involvedObject":{"kind":"ReplicaSet","namespace":"gitea","name":"gitea-7c9"},"reason":"SuccessfulDelete","message":"Deleted pod: gitea-7c9-abcde","lastTimestamp":"2026-12-21T10:31:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:32:00Z"},"involvedObject":{"kind":"CronJob","namespace":"kube-system","name":"descheduler"},"reason":"SuccessfulDelete","message":"Deleted job descheduler-1","lastTimestamp":"2026-12-21T10:32:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:33:00Z"},"involvedObject":{"kind":"PersistentVolumeClaim","namespace":"gitea","name":"gitea-data"},"reason":"VolumeDeleted","message":"x","eventTime":"2026-12-21T10:33:00.123456Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T08:00:00Z"},"involvedObject":{"kind":"Pod","namespace":"argocd","name":"p"},"reason":"Killing","message":"Stopping container; pod is being deleted","lastTimestamp":"2026-12-21T08:00:00Z","series":{"lastObservedTime":"2026-12-21T10:34:00.000000Z"}},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:35:00Z"},"involvedObject":{"kind":"Pod","namespace":"argocd","name":"q"},"reason":"Pulled","message":"Successfully pulled image","lastTimestamp":"2026-12-21T10:35:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:36:00Z"},"involvedObject":{"kind":"Job","namespace":"kube-system","name":"kured-uncordon-29967810"},"reason":"SuccessfulDelete","message":"Deleted pod: kured-uncordon-29967810-9kctm","lastTimestamp":"2026-12-21T10:36:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:37:00Z"},"involvedObject":{"kind":"Job","namespace":"cert-manager","name":"cert-manager-startupapicheck"},"reason":"SuccessfulDelete","message":"Deleted pod: cert-manager-startupapicheck-x7k2p","lastTimestamp":"2026-12-21T10:37:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:38:00Z"},"involvedObject":{"kind":"Job","namespace":"default","name":"foo-1234567"},"reason":"SuccessfulDelete","message":"Deleted pod: foo-1234567-abcde","lastTimestamp":"2026-12-21T10:38:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:39:00Z"},"involvedObject":{"kind":"ReplicaSet","namespace":"gitea","name":"gitea-56789245"},"reason":"SuccessfulDelete","message":"Deleted pod: gitea-56789245-fghij","lastTimestamp":"2026-12-21T10:39:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:40:00Z"},"involvedObject":{"kind":"Job","namespace":"default","name":"backup-20261223-full"},"reason":"SuccessfulDelete","message":"Deleted pod: backup-20261223-full-abcde","lastTimestamp":"2026-12-21T10:40:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:41:00Z"},"involvedObject":{"kind":"Job","namespace":"default","name":"-29967810"},"reason":"SuccessfulDelete","message":"Deleted pod: -29967810-abcde","lastTimestamp":"2026-12-21T10:41:00Z"},
	 {"metadata":{"creationTimestamp":"2026-12-21T10:42:00Z"},"involvedObject":{"kind":"Job","namespace":"kube-system","name":"kured-uncordon-29967811"},"reason":"FailedDelete","message":"Error deleting: etcdserver: request timed out","lastTimestamp":"2026-12-21T10:42:00Z"}]}`
	since := time.Date(2026, 12, 21, 10, 30, 0, 0, time.UTC)
	got, err := DeleteEvents([]byte(data), since)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"ReplicaSet gitea/gitea-7c9: SuccessfulDelete: Deleted pod: gitea-7c9-abcde",
		"PersistentVolumeClaim gitea/gitea-data: VolumeDeleted: x",
		"Pod argocd/p: Killing: Stopping container; pod is being deleted",
		"Job cert-manager/cert-manager-startupapicheck: SuccessfulDelete: Deleted pod: cert-manager-startupapicheck-x7k2p",
		"Job default/foo-1234567: SuccessfulDelete: Deleted pod: foo-1234567-abcde",
		"ReplicaSet gitea/gitea-56789245: SuccessfulDelete: Deleted pod: gitea-56789245-fghij",
		"Job default/backup-20261223-full: SuccessfulDelete: Deleted pod: backup-20261223-full-abcde",
		"Job default/-29967810: SuccessfulDelete: Deleted pod: -29967810-abcde",
		"Job kube-system/kured-uncordon-29967811: FailedDelete: Error deleting: etcdserver: request timed out",
	}
	if !slices.Equal(got, want) {
		t.Errorf("DeleteEvents =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestEvictedPods(t *testing.T) {
	log := `I1226 10:00:01.000000       1 descheduler.go:120] "Starting descheduler"
I1226 10:00:02.000000       1 evictions.go:603] "Evicted pod" pod="adguard/adguard-home-7c9-abcde" reason="" strategy="LowNodeUtilization" node="node1" profile="default"
I1226 10:00:02.000000       1 evictions.go:601] "Evicted pod in dry run mode" pod="velero/velero-6d9-fghij" reason="" strategy="RemoveDuplicates" node="node1" profile="default"
I1226 10:00:03.000000       1 evictions.go:603] "Evicted pod" pod="velero/velero-6d9-fghij" reason="" strategy="RemoveDuplicates" node="node1" profile="default"
I1226 10:00:04.000000       1 profile.go:350] "Total number of evictions/requests" extension point="Balance" evictedPods=2 evictionRequests=0`
	got := EvictedPods(log)
	want := []string{"adguard/adguard-home-7c9-abcde", "velero/velero-6d9-fghij"}
	if !slices.Equal(got, want) {
		t.Errorf("EvictedPods = %q, want %q", got, want)
	}
	if got := EvictedPods("E1226 10:00:01.000000       1 server.go:100] \"failed decoding descheduler's policy config\""); got != nil {
		t.Errorf("EvictedPods of a log without evictions = %q, want none", got)
	}
}

func TestObjectLabels(t *testing.T) {
	got, err := ObjectLabels([]byte(`{"kind":"List","items":[{"metadata":{"name":"lab-velero-fsb-default-kopia-maintain-job-1798347754715-npd7x","namespace":"velero","labels":{"velero.io/exclude-from-backup":"true","velero.io/repo-name":"lab-velero-fsb-default-kopia"}}},{"metadata":{"name":"other","namespace":"velero"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if l := got["velero/lab-velero-fsb-default-kopia-maintain-job-1798347754715-npd7x"]; len(got) != 2 || l[VeleroExcludeLabel] != "true" || got["velero/other"] != nil {
		t.Errorf("ObjectLabels = %v", got)
	}
	if _, err := ObjectLabels([]byte("No resources found")); err == nil {
		t.Error("non-JSON output decoded")
	}
}

func TestVeleroMaintenancePodLabels(t *testing.T) {
	// The chart renders the global entry with toPrettyJson (B25).
	cm := `{"kind":"ConfigMap","metadata":{"name":"velero-repo-maintenance"},"data":{"global":"{\n  \"keepLatestMaintenanceJobs\": 3,\n  \"podLabels\": {\n    \"velero.io/exclude-from-backup\": \"true\"\n  }\n}"}}`
	got, err := VeleroMaintenancePodLabels([]byte(cm))
	if err != nil || len(got) != 1 || got[VeleroExcludeLabel] != "true" {
		t.Errorf("VeleroMaintenancePodLabels = %v, %v", got, err)
	}
	// The chart's default, before the fix: no podLabels.
	got, err = VeleroMaintenancePodLabels([]byte(`{"data":{"global":"{\n  \"keepLatestMaintenanceJobs\": 3\n}"}}`))
	if err != nil || got != nil {
		t.Errorf("without podLabels = %v, %v", got, err)
	}
	if _, err := VeleroMaintenancePodLabels([]byte(`{"data":{}}`)); err == nil || !strings.Contains(err.Error(), "no global entry") {
		t.Errorf("no global entry = %v", err)
	}
	if _, err := VeleroMaintenancePodLabels([]byte(`{"data":{"global":"keepLatestMaintenanceJobs: 3"}}`)); err == nil {
		t.Error("a non-JSON global entry decoded")
	}
}

func TestVeleroBackupPods(t *testing.T) {
	// Trimmed `velero backup describe --details -o json` output of Velero v1.18.2.
	out := `{"metadata":{"name":"lab-maint-1","namespace":"velero"},"phase":"Completed","status":{"resourceList":{"v1/Namespace":["velero"],"v1/Pod":["velero/lab-velero-fsb-default-kopia-maintain-job-1798347754715-npd7x","velero/node-agent-x2b7c","velero/repo-maintain-job-1798347754716-abcde","velero/velero-6d9c8b7f5-fghij"]}}}`
	pods, err := VeleroBackupPods([]byte(out))
	if err != nil || len(pods) != 4 {
		t.Fatalf("VeleroBackupPods = %q, %v", pods, err)
	}
	want := []string{"velero/lab-velero-fsb-default-kopia-maintain-job-1798347754715-npd7x", "velero/repo-maintain-job-1798347754716-abcde"}
	if got := VeleroMaintenancePods(pods); !slices.Equal(got, want) {
		t.Errorf("VeleroMaintenancePods = %q, want %q", got, want)
	}
	if got := VeleroMaintenancePods([]string{"velero/velero-6d9c8b7f5-fghij", "lab/maintain-job-1"}); got != nil {
		t.Errorf("VeleroMaintenancePods without maintenance pods = %q", got)
	}
	if _, err := VeleroBackupPods([]byte(`{"status":{"errorGettingResourceList":"<backup resource list not found>"}}`)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing resource list = %v", err)
	}
	if _, err := VeleroBackupPods([]byte(`{"status":{"phase":"Completed"}}`)); err == nil || !strings.Contains(err.Error(), "--details") {
		t.Errorf("no --details = %v", err)
	}
	if _, err := VeleroBackupPods([]byte("An error occurred: backups.velero.io \"x\" not found")); err == nil {
		t.Error("non-JSON output decoded")
	}
}

func TestIsVeleroMaintenancePod(t *testing.T) {
	if !IsVeleroMaintenancePod("velero/repo-maintain-job-1") || IsVeleroMaintenancePod("lab/maintain-job-1") {
		t.Error("IsVeleroMaintenancePod")
	}
}
