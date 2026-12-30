package bootstrap

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The helpers below read `kubectl get -o json` output. The repo has no Go
// types for these objects, so each decodes only the fields it needs and
// ignores the rest.

type meta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	UID       string            `json:"uid"`
	Labels    map[string]string `json:"labels"`
}

// decodeList decodes the items of a kubectl List into T.
func decodeList[T any](what string, data []byte) ([]T, error) {
	var l struct {
		Items []T `json:"items"`
	}
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("decode %s: %w (output: %.200s)", what, err, data)
	}
	return l.Items, nil
}

// Node is one Kubernetes node.
type Node struct {
	Name   string
	Ready  bool
	Labels map[string]string
}

// ParseNodes decodes `kubectl get nodes -o json`.
func ParseNodes(data []byte) ([]Node, error) {
	items, err := decodeList[struct {
		Metadata meta `json:"metadata"`
		Status   struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}]("nodes", data)
	if err != nil {
		return nil, err
	}
	nodes := make([]Node, len(items))
	for i, it := range items {
		nodes[i] = Node{Name: it.Metadata.Name, Labels: it.Metadata.Labels}
		for _, c := range it.Status.Conditions {
			if c.Type == "Ready" {
				nodes[i].Ready = c.Status == "True"
			}
		}
	}
	return nodes, nil
}

// NodeProblems lists the nodes in want that are missing or not Ready, and,
// when label is set, those without label=true.
func NodeProblems(nodes []Node, want []string, label string) []string {
	var out []string
	for _, name := range want {
		i := slices.IndexFunc(nodes, func(n Node) bool { return n.Name == name })
		if i < 0 {
			out = append(out, name+": missing")
			continue
		}
		if !nodes[i].Ready {
			out = append(out, name+": not Ready")
		}
		if label != "" && nodes[i].Labels[label] != "true" {
			out = append(out, fmt.Sprintf("%s: no label %s=true", name, label))
		}
	}
	return out
}

// App is one Argo CD Application.
type App struct {
	Name         string
	Sync         string
	Health       string
	ReconciledAt time.Time
}

// ParseApps decodes `kubectl get applications.argoproj.io -o json`, sorted
// by name.
func ParseApps(data []byte) ([]App, error) {
	items, err := decodeList[struct {
		Metadata meta `json:"metadata"`
		Status   struct {
			Sync struct {
				Status string `json:"status"`
			} `json:"sync"`
			Health struct {
				Status string `json:"status"`
			} `json:"health"`
			ReconciledAt time.Time `json:"reconciledAt"`
		} `json:"status"`
	}]("applications", data)
	if err != nil {
		return nil, err
	}
	apps := make([]App, len(items))
	for i, it := range items {
		apps[i] = App{Name: it.Metadata.Name, Sync: it.Status.Sync.Status, Health: it.Status.Health.Status, ReconciledAt: it.Status.ReconciledAt}
	}
	slices.SortFunc(apps, func(a, b App) int { return strings.Compare(a.Name, b.Name) })
	return apps, nil
}

// AllNames returns the sorted union of want and the live Application names,
// without skip.
func AllNames(want []string, live []App, skip ...string) []string {
	names := slices.Clone(want)
	for _, a := range live {
		names = append(names, a.Name)
	}
	names = slices.DeleteFunc(names, func(n string) bool { return slices.Contains(skip, n) })
	slices.Sort(names)
	return slices.Compact(names)
}

// AppProblems lists the names that are missing from live or not
// Synced/Healthy there.
func AppProblems(names []string, live []App) []string {
	var out []string
	for _, name := range names {
		i := slices.IndexFunc(live, func(a App) bool { return a.Name == name })
		switch {
		case i < 0:
			out = append(out, name+": missing")
		case live[i].Sync != "Synced" || live[i].Health != "Healthy":
			out = append(out, fmt.Sprintf("%s: %s/%s", name, live[i].Sync, live[i].Health))
		}
	}
	return out
}

// Stale returns the Applications Argo CD has not reconciled since since.
func Stale(apps []App, since time.Time) []string {
	var out []string
	for _, a := range apps {
		if a.ReconciledAt.Before(since) {
			out = append(out, a.Name)
		}
	}
	return out
}

// GatewayAddresses returns status.addresses of a Gateway.
func GatewayAddresses(data []byte) ([]string, error) {
	var g struct {
		Status struct {
			Addresses []struct {
				Value string `json:"value"`
			} `json:"addresses"`
		} `json:"status"`
	}
	if err := json.Unmarshal(data, &g); err != nil {
		return nil, fmt.Errorf("decode gateway: %w (output: %.200s)", err, data)
	}
	var out []string
	for _, a := range g.Status.Addresses {
		out = append(out, a.Value)
	}
	return out, nil
}

// LBHolders returns "namespace/name" of the Services whose load balancer
// ingress has ip, from `kubectl get services -A -o json`.
func LBHolders(data []byte, ip string) ([]string, error) {
	items, err := decodeList[struct {
		Metadata meta `json:"metadata"`
		Status   struct {
			LoadBalancer struct {
				Ingress []struct {
					IP string `json:"ip"`
				} `json:"ingress"`
			} `json:"loadBalancer"`
		} `json:"status"`
	}]("services", data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, it := range items {
		for _, in := range it.Status.LoadBalancer.Ingress {
			if in.IP == ip {
				out = append(out, it.Metadata.Namespace+"/"+it.Metadata.Name)
				break
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// IngressPool returns spec.addresses and spec.autoAssign of a MetalLB
// IPAddressPool, from `kubectl get ipaddresspools.metallb.io <name> -o json`.
// MetalLB defaults an absent autoAssign to true.
func IngressPool(data []byte) (addresses []string, autoAssign bool, err error) {
	var p struct {
		Kind string `json:"kind"`
		Spec struct {
			Addresses  []string `json:"addresses"`
			AutoAssign *bool    `json:"autoAssign"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, false, fmt.Errorf("decode IPAddressPool: %w (output: %.200s)", err, data)
	}
	if p.Kind != "IPAddressPool" {
		return nil, false, fmt.Errorf("kind is %q, want IPAddressPool (output: %.200s)", p.Kind, data)
	}
	return p.Spec.Addresses, p.Spec.AutoAssign == nil || *p.Spec.AutoAssign, nil
}

// SecretData decodes the base64 data of `kubectl get secret -o json`.
func SecretData(data []byte) (map[string][]byte, error) {
	var s struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("decode secret: %w", err)
	}
	return s.Data, nil
}

// ConfigMapData decodes the data of `kubectl get configmap -o json`.
func ConfigMapData(data []byte) (map[string]string, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(data, &cm); err != nil {
		return nil, fmt.Errorf("decode configmap: %w (output: %.200s)", err, data)
	}
	return cm.Data, nil
}

// PlatformCA returns the PEM of the CA certificate in cert-manager's CA
// Secret (`kubectl get secret -o json`): ca.crt, or tls.crt for a
// self-signed root that cert-manager stores without ca.crt.
func PlatformCA(data []byte) (string, error) {
	sec, err := SecretData(data)
	if err != nil {
		return "", err
	}
	key := "ca.crt"
	if len(sec[key]) == 0 {
		key = "tls.crt"
	}
	raw := sec[key]
	if len(raw) == 0 {
		return "", errors.New("the CA secret has neither ca.crt nor tls.crt")
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fmt.Errorf("%s holds no PEM certificate", key)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	if !cert.IsCA {
		return "", fmt.Errorf("%s (subject %s) is not a CA certificate", key, cert.Subject)
	}
	return string(raw), nil
}

// DaemonSetsReady returns an error unless every DaemonSet in `kubectl get
// daemonsets -o json` has all its desired pods ready and updated.
func DaemonSetsReady(data []byte) error {
	items, err := decodeList[struct {
		Metadata meta `json:"metadata"`
		Status   struct {
			Desired int `json:"desiredNumberScheduled"`
			Ready   int `json:"numberReady"`
			Updated int `json:"updatedNumberScheduled"`
		} `json:"status"`
	}]("daemonsets", data)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return errors.New("no DaemonSets")
	}
	var problems []string
	for _, it := range items {
		s := it.Status
		if s.Desired == 0 || s.Ready < s.Desired || s.Updated < s.Desired {
			problems = append(problems, fmt.Sprintf("%s/%s: %d of %d ready, %d updated", it.Metadata.Namespace, it.Metadata.Name, s.Ready, s.Desired, s.Updated))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// ObjectUIDs maps "Kind/namespace/name" to metadata.uid for the items of a
// `kubectl get … -A -o json` List.
func ObjectUIDs(data []byte) (map[string]string, error) {
	items, err := decodeList[struct {
		Kind     string `json:"kind"`
		Metadata meta   `json:"metadata"`
	}]("objects", data)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(items))
	for _, it := range items {
		out[it.Kind+"/"+it.Metadata.Namespace+"/"+it.Metadata.Name] = it.Metadata.UID
	}
	return out, nil
}

// UIDChanges lists the objects of before that after lacks ("deleted") or
// holds with another UID ("recreated"), sorted by key.
func UIDChanges(before, after map[string]string) []string {
	keys := make([]string, 0, len(before))
	for k := range before {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []string
	for _, k := range keys {
		uid, ok := after[k]
		switch {
		case !ok:
			out = append(out, "deleted "+k)
		case uid != before[k]:
			out = append(out, "recreated "+k)
		}
	}
	return out
}

var deleteRE = regexp.MustCompile(`(?i)delet`)

// cronJobRunRE matches the name the CronJob controller gives each run's Job:
// the CronJob's name, a dash, and the scheduled time in minutes since the
// epoch (descheduler-29967810).
var cronJobRunRE = regexp.MustCompile(`^.+-[0-9]{8,}$`)

// DeleteEvents returns the events in `kubectl get events -A -o json` last
// seen at or after since whose reason or message mentions a deletion, the
// check `kubectl get events -A | grep -i delet` stands for. Two kinds of
// SuccessfulDelete are routine and left out, because controllers emit them
// on their own schedule, not because of the re-sync:
//   - a CronJob's, when it prunes the Jobs of old runs;
//   - the Job of a CronJob run (named <cronjob>-<scheduled minute>), when the
//     Job controller deletes the pods of a failed run, such as one that hit
//     its backoff limit.
//
// Any other Job's SuccessfulDelete, such as a fixed-name Helm hook Job's, is
// still reported.
func DeleteEvents(data []byte, since time.Time) ([]string, error) {
	items, err := decodeList[struct {
		Metadata struct {
			CreationTimestamp time.Time `json:"creationTimestamp"`
		} `json:"metadata"`
		InvolvedObject struct {
			Kind      string `json:"kind"`
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"involvedObject"`
		Reason        string    `json:"reason"`
		Message       string    `json:"message"`
		LastTimestamp time.Time `json:"lastTimestamp"`
		EventTime     time.Time `json:"eventTime"`
		Series        struct {
			LastObservedTime time.Time `json:"lastObservedTime"`
		} `json:"series"`
	}]("events", data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ev := range items {
		last := ev.Metadata.CreationTimestamp
		for _, t := range []time.Time{ev.LastTimestamp, ev.EventTime, ev.Series.LastObservedTime} {
			if t.After(last) {
				last = t
			}
		}
		if last.Before(since) {
			continue
		}
		if !deleteRE.MatchString(ev.Reason) && !deleteRE.MatchString(ev.Message) {
			continue
		}
		o := ev.InvolvedObject
		if ev.Reason == "SuccessfulDelete" && (o.Kind == "CronJob" || (o.Kind == "Job" && cronJobRunRE.MatchString(o.Name))) {
			continue
		}
		out = append(out, fmt.Sprintf("%s %s/%s: %s: %s", o.Kind, o.Namespace, o.Name, ev.Reason, ev.Message))
	}
	return out, nil
}

// evictedRE matches the pod of a descheduler eviction log line, such as
// `"Evicted pod" pod="velero/velero-6d9" reason="" strategy="..."`.
var evictedRE = regexp.MustCompile(`"Evicted pod" pod="([^"]+)"`)

// EvictedPods returns the namespace/name of every pod a descheduler log
// says it evicted, dry-run evictions left out, in log order.
func EvictedPods(log string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if m := evictedRE.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

// VeleroExcludeLabel set to "true" keeps a resource out of every Velero
// backup.
const VeleroExcludeLabel = "velero.io/exclude-from-backup"

// ObjectLabels maps "namespace/name" to metadata.labels for the items of a
// `kubectl get … -o json` List.
func ObjectLabels(data []byte) (map[string]map[string]string, error) {
	items, err := decodeList[struct {
		Metadata meta `json:"metadata"`
	}]("objects", data)
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]string, len(items))
	for _, it := range items {
		out[it.Metadata.Namespace+"/"+it.Metadata.Name] = it.Metadata.Labels
	}
	return out, nil
}

// VeleroMaintenancePodLabels returns the podLabels of the "global" entry of
// Velero's velero-repo-maintenance ConfigMap (`kubectl get configmap -o
// json`): the labels Velero gives the pod of every repository-maintenance
// Job.
func VeleroMaintenancePodLabels(data []byte) (map[string]string, error) {
	cm, err := ConfigMapData(data)
	if err != nil {
		return nil, err
	}
	global, ok := cm["global"]
	if !ok {
		return nil, errors.New("the ConfigMap has no global entry")
	}
	var g struct {
		PodLabels map[string]string `json:"podLabels"`
	}
	if err := json.Unmarshal([]byte(global), &g); err != nil {
		return nil, fmt.Errorf("decode the global entry: %w (%.200s)", err, global)
	}
	return g.PodLabels, nil
}

// VeleroBackupPods returns the "namespace/name" of every pod in a Backup's
// resource list, from `velero backup describe <name> --details -o json`.
func VeleroBackupPods(data []byte) ([]string, error) {
	var d struct {
		Status struct {
			ResourceList map[string][]string `json:"resourceList"`
			Error        string              `json:"errorGettingResourceList"`
		} `json:"status"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("decode velero backup describe: %w (output: %.200s)", err, data)
	}
	if d.Status.Error != "" {
		return nil, fmt.Errorf("velero backup describe: %s", d.Status.Error)
	}
	if d.Status.ResourceList == nil {
		return nil, errors.New("velero backup describe printed no resource list (run it with --details)")
	}
	return d.Status.ResourceList["v1/Pod"], nil
}

// VeleroMaintenancePods returns the entries ("namespace/name") of Velero's
// repository-maintenance pods: Velero names each Job
// "<repository>-maintain-job-<ms>", or "repo-maintain-job-<ms>" when that
// is too long, and the Job names its pod after itself.
func VeleroMaintenancePods(pods []string) []string {
	var out []string
	for _, p := range pods {
		if IsVeleroMaintenancePod(p) {
			out = append(out, p)
		}
	}
	return out
}

// IsVeleroMaintenancePod tells whether p ("namespace/name") is a Velero
// repository-maintenance pod.
func IsVeleroMaintenancePod(p string) bool {
	return strings.HasPrefix(p, "velero/") && strings.Contains(p, "maintain-job-")
}
