package service

import (
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// Clean is the GitOps form of o: apiVersion, kind, name/namespace,
// labels, annotations (without kubectl's last-applied copy) and spec.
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
	if l, ok := md["labels"].(map[string]any); ok && len(l) > 0 {
		m["labels"] = l
	}
	if a, ok := md["annotations"].(map[string]any); ok {
		delete(a, "kubectl.kubernetes.io/last-applied-configuration")
		if len(a) > 0 {
			m["annotations"] = a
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
