package platform

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// fleetExtraDocs decodes Booty's flightctl/extra manifests.
func fleetExtraDocs(t *testing.T, files map[string][]byte) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for p, b := range files {
		if !strings.HasPrefix(p, "flightctl/extra/") {
			continue
		}
		docs = append(docs, decodeYAMLDocs(t, p, bytes.NewReader(b))...)
	}
	return docs
}

func objName(obj map[string]any) string {
	md, _ := obj["metadata"].(map[string]any)
	n, _ := md["name"].(string)
	return n
}

func objAnnotations(obj map[string]any) map[string]any {
	md, _ := obj["metadata"].(map[string]any)
	a, _ := md["annotations"].(map[string]any)
	return a
}

// argoPhase is the Argo CD sync phase of a rendered object: an
// argocd.argoproj.io/hook annotation wins, and Helm hooks map as Argo CD
// maps them (pre-install/pre-upgrade: PreSync, post-install/post-upgrade:
// PostSync, post-delete: PostDelete). Everything else is Sync.
func argoPhase(obj map[string]any) string {
	ann := objAnnotations(obj)
	if h, _ := ann["argocd.argoproj.io/hook"].(string); h != "" {
		return h
	}
	h, _ := ann["helm.sh/hook"].(string)
	switch {
	case h == "":
		return "Sync"
	case strings.Contains(h, "pre-install"), strings.Contains(h, "pre-upgrade"):
		return "PreSync"
	case strings.Contains(h, "post-install"), strings.Contains(h, "post-upgrade"):
		return "PostSync"
	case strings.Contains(h, "post-delete"):
		return "PostDelete"
	}
	return "helm:" + h
}

// podTemplateSpec is spec.template.spec of a Deployment, StatefulSet,
// DaemonSet or Job.
func podTemplateSpec(obj map[string]any) map[string]any {
	spec, _ := obj["spec"].(map[string]any)
	tmpl, _ := spec["template"].(map[string]any)
	ps, _ := tmpl["spec"].(map[string]any)
	return ps
}

// secretNames lists the Secrets a pod spec needs: secret and projected
// volumes, env secretKeyRefs and envFrom secretRefs that are not optional.
func secretNames(ps map[string]any) []string {
	var out []string
	add := func(ref map[string]any, key string) {
		if ref == nil || ref["optional"] == true {
			return
		}
		if n, _ := ref[key].(string); n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	vols, _ := ps["volumes"].([]any)
	for _, v := range vols {
		vm, _ := v.(map[string]any)
		s, _ := vm["secret"].(map[string]any)
		add(s, "secretName")
		pr, _ := vm["projected"].(map[string]any)
		srcs, _ := pr["sources"].([]any)
		for _, src := range srcs {
			sm, _ := src.(map[string]any)
			s, _ := sm["secret"].(map[string]any)
			add(s, "name")
		}
	}
	for _, key := range []string{"initContainers", "containers"} {
		cs, _ := ps[key].([]any)
		for _, c := range cs {
			cm, _ := c.(map[string]any)
			env, _ := cm["env"].([]any)
			for _, e := range env {
				em, _ := e.(map[string]any)
				vf, _ := em["valueFrom"].(map[string]any)
				s, _ := vf["secretKeyRef"].(map[string]any)
				add(s, "name")
			}
			ef, _ := cm["envFrom"].([]any)
			for _, e := range ef {
				em, _ := e.(map[string]any)
				s, _ := em["secretRef"].(map[string]any)
				add(s, "name")
			}
		}
	}
	return out
}

// firstImage is the image of a pod spec's first container.
func firstImage(ps map[string]any) string {
	cs, _ := ps["containers"].([]any)
	if len(cs) == 0 {
		return ""
	}
	cm, _ := cs[0].(map[string]any)
	img, _ := cm["image"].(string)
	return img
}

// TestFleetFirstArgoSync checks F13: the first Argo CD sync of the
// flightctl chart needs no hook that waits for the Sync phase, and every
// Secret the Sync-phase workloads use is made by then.
func TestFleetFirstArgoSync(t *testing.T) {
	const caBundle = "flightctl-ca-bundle"
	st := fleetState()
	files := RenderAddonFiles("http://git/r.git", st)
	var v struct {
		UpgradeHooks struct {
			DatabaseMigrationDryRun *bool `yaml:"databaseMigrationDryRun"`
			ScaleDown               struct {
				Condition string `yaml:"condition"`
			} `yaml:"scaleDown"`
		} `yaml:"upgradeHooks"`
	}
	if err := yaml.Unmarshal(files["flightctl/values.yaml"], &v); err != nil {
		t.Fatal(err)
	}
	if d := v.UpgradeHooks.DatabaseMigrationDryRun; d == nil || *d {
		got := "unset"
		if d != nil {
			got = "true"
		}
		t.Errorf("upgradeHooks.databaseMigrationDryRun is %s, want false: the dry run is a PreSync hook that needs the Sync phase's ServiceAccount and database", got)
	}
	if c := v.UpgradeHooks.ScaleDown.Condition; c != "never" {
		t.Errorf("upgradeHooks.scaleDown.condition = %q, want never: lookup() is empty under Argo CD, so the scale-to-zero hook would run on every sync", c)
	}
	if app := string(files["argocd-apps/flightctl.yaml"]); !strings.Contains(app, "      path: flightctl/extra\n") {
		t.Errorf("the flightctl Application has no flightctl/extra source:\n%s", app)
	}
	extra := fleetExtraDocs(t, files)
	for p := range files {
		if strings.HasPrefix(p, "flightctl/extra/") && !slices.Contains(fleetFiles, p) {
			t.Errorf("%s is not in fleetFiles, so disabling fleet would leave it", p)
		}
	}
	var hook map[string]any
	for _, d := range extra {
		if d["kind"] == "Job" {
			hook = d
		}
	}
	if hook == nil {
		t.Fatal("flightctl/extra has no Job that makes Secret flightctl-ca-bundle in the Sync phase")
	}
	ann := objAnnotations(hook)
	if ann["argocd.argoproj.io/hook"] != "Sync" || ann["argocd.argoproj.io/hook-delete-policy"] != "BeforeHookCreation" {
		t.Errorf("Job %s annotations = %v, want a Sync hook with hook-delete-policy BeforeHookCreation", objName(hook), ann)
	}
	ps := podTemplateSpec(hook)
	if b, _ := yaml.Marshal(ps); !strings.Contains(string(b), "name: "+caBundle) || !strings.Contains(string(b), "ca-bundle.crt: ") {
		t.Errorf("Job %s does not write %s/ca-bundle.crt:\n%s", objName(hook), caBundle, b)
	}
	// Under set -e, a CA read inside printf's arguments fails unnoticed and
	// the bundle lacks that CA; a plain assignment fails the hook.
	script := strings.Join(containerArgs(hook, "ca-bundle"), "\n")
	for _, want := range []string{
		"\nCA=$(crt flightctl-ca)\n",
		"\nSIGNER=$(crt flightctl-client-signer-ca)\n",
		`"$K" get secret -n "$NS" flightctl-ca flightctl-client-signer-ca -o name >&2 || true`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Job %s's script has no %q:\n%s", objName(hook), want, script)
		}
	}
	for l := range strings.SplitSeq(script, "\n") {
		if strings.Contains(l, "printf") && strings.Contains(l, "$(crt") {
			t.Errorf("Job %s reads a CA inside printf's arguments, where set -e misses a failed read: %s", objName(hook), strings.TrimSpace(l))
		}
	}
	sa, _ := ps["serviceAccountName"].(string)
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding"} {
		var obj map[string]any
		for _, d := range extra {
			if d["kind"] == kind && objName(d) == sa {
				obj = d
			}
		}
		if obj == nil {
			t.Errorf("flightctl/extra has no %s %s for the hook", kind, sa)
			continue
		}
		if argoPhase(obj) != "Sync" || objAnnotations(obj)["argocd.argoproj.io/sync-wave"] != "-1" {
			t.Errorf("%s %s must be a plain resource at sync-wave -1, before the hook (annotations %v)", kind, sa, objAnnotations(obj))
		}
	}

	docs := helmTemplate(t, "flightctl", FleetNamespace, "oci://quay.io/flightctl/charts/flightctl", "", FleetChartVersion, string(files["flightctl/values.yaml"]))
	all := append(append([]map[string]any{}, docs...), extra...)
	phase := map[string]string{}
	for _, d := range all {
		k, _ := d["kind"].(string)
		phase[k+"/"+objName(d)] = argoPhase(d)
	}
	for _, d := range all {
		if d["kind"] != "Job" || argoPhase(d) != "PreSync" {
			continue
		}
		if sa, _ := podTemplateSpec(d)["serviceAccountName"].(string); sa != "" && phase["ServiceAccount/"+sa] != "PreSync" {
			t.Errorf("PreSync Job %s runs as ServiceAccount %s, which Argo CD creates in phase %q, after PreSync", objName(d), sa, phase["ServiceAccount/"+sa])
		}
	}
	if findObject(docs, "Job", "flightctl-preupgrade-scale-to-zero") != nil {
		t.Error("the chart still renders the scale-to-zero PreSync hook")
	}
	// What makes each Secret before or during the Sync phase. The chart's
	// Jobs do not declare what they write, so this map is by hand; the
	// checks below keep its entries honest.
	producers := map[string]string{
		FleetDBMasterSecretName:    "Booty (SyncFleetSecrets)",
		FleetDBAppSecretName:       "Booty (SyncFleetSecrets)",
		FleetDBMigrationSecretName: "Booty (SyncFleetSecrets)",
		FleetKVSecretName:          "Booty (SyncFleetSecrets)",
		"flightctl-encryption-key": "PreSync Job flightctl-encryption-key-generator-1",
		caBundle:                   "Booty's Sync hook Job " + objName(hook),
	}
	if j := findObject(docs, "Job", "flightctl-encryption-key-generator-1"); j == nil || argoPhase(j) != "PreSync" {
		t.Error("the chart no longer makes flightctl-encryption-key in PreSync Job flightctl-encryption-key-generator-1: update the producer map")
	}
	for _, d := range docs {
		if d["kind"] == "Certificate" && argoPhase(d) == "Sync" {
			spec, _ := d["spec"].(map[string]any)
			if s, _ := spec["secretName"].(string); s != "" {
				producers[s] = "Certificate " + objName(d)
			}
		}
	}
	checked := 0
	for _, d := range docs {
		switch d["kind"] {
		case "Deployment", "StatefulSet", "DaemonSet", "Job":
		default:
			continue
		}
		if argoPhase(d) != "Sync" {
			continue
		}
		for _, s := range secretNames(podTemplateSpec(d)) {
			checked++
			if producers[s] == "" {
				t.Errorf("%s %s uses Secret %s, which nothing makes by the Sync phase", d["kind"], objName(d), s)
			}
		}
	}
	if checked == 0 {
		t.Error("no Sync-phase workload uses a Secret: the render is not what this test expects")
	}
	// The hook runs the chart's own CLI image (values.yaml clusterCli).
	if cj := findObject(docs, "Job", "flightctl-ca-bundle-creator-1"); cj == nil {
		t.Error("the chart no longer renders flightctl-ca-bundle-creator-1, whose work Booty's hook does early")
	} else if img := firstImage(podTemplateSpec(cj)); img != firstImage(ps) {
		t.Errorf("Booty's hook runs %s, the chart's CA bundle Job %s", firstImage(ps), img)
	}
}
