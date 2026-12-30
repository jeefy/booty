package service

import (
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// trackingMetadata are the labels and annotations kubectl and Argo CD
// write on live objects; Git never carries them.
var trackingMetadata = []string{"kubectl.kubernetes.io/last-applied-configuration", ArgoTrackingID, ArgoInstance, ArgoInstallationID}

// Clean is the GitOps form of o: apiVersion, kind, name/namespace,
// labels, annotations and spec, without trackingMetadata. Booty diffs and
// commits this form, and in direct mode server-side-applies it, so neither
// a GitOps patch nor a direct apply touches Argo CD's tracking on the live
// object (a direct apply releases any tracking key Booty's field manager
// owned before).
func Clean(k KindInfo, o Object) Object {
	var cp Object
	_ = decode(o, &cp)
	md := meta(cp)
	m := map[string]any{}
	if n := str(md, "name"); n != "" {
		m["name"] = n
	} else if g := str(md, "generateName"); g != "" {
		m["generateName"] = g
	}
	if k.Namespaced {
		m["namespace"] = nonEmpty(str(md, "namespace"), DefaultJobNamespace)
	}
	for _, key := range []string{"labels", "annotations"} {
		if kv, ok := md[key].(map[string]any); ok {
			for _, t := range trackingMetadata {
				delete(kv, t)
			}
			if len(kv) > 0 {
				m[key] = kv
			}
		}
	}
	out := Object{"apiVersion": APIVersion, "kind": k.Kind, "metadata": m}
	if spec, ok := cp["spec"]; ok {
		out["spec"] = spec
	}
	return out
}

// MergePatch is the JSON merge patch (RFC 7386) that turns from into to.
func MergePatch(from, to any) any {
	fm, fok := from.(map[string]any)
	tm, tok := to.(map[string]any)
	if !fok || !tok {
		return to
	}
	out := map[string]any{}
	for k, tv := range tm {
		fv, ok := fm[k]
		if ok && reflect.DeepEqual(fv, tv) {
			continue
		}
		if _, isMap := tv.(map[string]any); ok && isMap {
			if _, wasMap := fv.(map[string]any); wasMap {
				out[k] = MergePatch(fv, tv)
				continue
			}
		}
		out[k] = tv
	}
	for k := range fm {
		if _, ok := tm[k]; !ok {
			out[k] = nil
		}
	}
	return out
}

// YAML renders v as YAML ("" on error, which JSON-decoded values never hit).
func YAML(v any) string {
	b, err := yaml.Marshal(v)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(b), "\n") + "\n"
}
