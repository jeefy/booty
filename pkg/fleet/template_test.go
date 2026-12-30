package fleet

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// templateFleet is seqFleet with spec as its device template.
func templateFleet(spec map[string]any) Fleet {
	f := seqFleet()
	f.Spec.Template.Spec = spec
	return f
}

func inlineConfig(files ...map[string]any) map[string]any {
	inline := make([]any, len(files))
	for i, f := range files {
		inline[i] = f
	}
	return map[string]any{"config": []any{map[string]any{"name": "files", "inline": inline}}}
}

// F19: Flight Control 1.4 lets a fleet template reference only
// .metadata.name and .metadata.labels.<key>; Booty says so before the 400.
func TestValidateFleetTemplateReferences(t *testing.T) {
	for name, spec := range map[string]map[string]any{
		"telemetry provider": {"config": []any{TelemetryProvider("fleet.home.lan", []byte("CA"))}},
		"name and labels": inlineConfig(map[string]any{
			"path":    "/etc/{{ .metadata.name }}.conf",
			"content": `{{ if .metadata.labels.ring }}ring={{ .metadata.labels.ring }}{{ else }}{{ $.metadata.name }}{{ end }}`,
		}),
		"with body": inlineConfig(map[string]any{
			"path": "/etc/ring", "content": `{{ with .metadata.labels }}{{ .ring }}{{ end }}`,
		}),
		"function": inlineConfig(map[string]any{
			"path": "/etc/name", "content": `{{ upper .metadata.name }}`,
		}),
		"10 nested ifs":  inlineConfig(map[string]any{"path": "/etc/a", "content": strings.Repeat("{{ if .metadata.name }}", 10) + "x" + strings.Repeat("{{ end }}", 10)}),
		"secretRef name": {"config": []any{map[string]any{"name": "s", "secretRef": map[string]any{"name": "{{ .metadata.name }}", "namespace": "ns", "mountPath": "/etc/s"}}}},
		"httpRef suffix": {"config": []any{map[string]any{"name": "h", "httpRef": map[string]any{"repository": "r", "filePath": "/etc/h", "suffix": "/{{ .metadata.labels.x }}"}}}},
		"with else":      inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ with .metadata.labels }}x{{ else }}{{ .metadata.name }}{{ end }}`}),
		"no template": {"os": map[string]any{"image": "quay.io/x/y:1"}, "config": []any{
			map[string]any{"name": "repo", "gitRef": map[string]any{"repository": "r", "targetRevision": "main", "path": "/x"}},
		}},
	} {
		if err := ValidateFleet(templateFleet(spec)); err != nil {
			t.Errorf("%s: ValidateFleet = %v, want nil", name, err)
		}
	}

	enc := base64.StdEncoding.EncodeToString([]byte("id={{.DEVICE_ID}}\n"))
	for name, tc := range map[string]struct {
		spec map[string]any
		want string
	}{
		"inline content": {inlineConfig(map[string]any{"path": "/etc/a", "content": "cn: {{.DEVICE_ID}}"}),
			"spec.template.spec.config[0].inline[0].content: template references unsupported field: .DEVICE_ID"},
		"base64 content": {inlineConfig(map[string]any{"path": "/etc/a", "content": enc, "contentEncoding": "base64"}),
			"spec.template.spec.config[0].inline[0].content: template references unsupported field: .DEVICE_ID"},
		"inline path": {inlineConfig(map[string]any{"path": "/etc/{{ .metadata.annotations.x }}", "content": ""}),
			"spec.template.spec.config[0].inline[0].path: template references unsupported field: .metadata.annotations.x"},
		"os image": {map[string]any{"os": map[string]any{"image": "quay.io/x/y:{{ .status.os }}"}},
			"spec.template.spec.os.image: template references unsupported field: .status.os"},
		"git path": {map[string]any{"config": []any{map[string]any{"name": "repo", "gitRef": map[string]any{
			"repository": "r", "targetRevision": "main", "path": "/{{ .metadata.name.x }}"}}}},
			"spec.template.spec.config[0].gitRef.path: template references unsupported field: .metadata.name.x"},
		"root field in with": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ with .metadata.labels }}{{ .metadata.name }}{{ end }}`}),
			"spec.template.spec.config[0].inline[0].content: template references root field inside 'with' body: .metadata.name"},
		"range": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ range .metadata.labels }}x{{ end }}`}),
			"spec.template.spec.config[0].inline[0].content: template contains unsupported elements"},
		"syntax": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ .metadata.name `}),
			"spec.template.spec.config[0].inline[0].content: invalid parameter syntax"},
		"define": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{define "t"}}{{.status}}{{end}}`}),
			"spec.template.spec.config[0].inline[0].content: template references unsupported field: .status"},
		"11 nested ifs": {inlineConfig(map[string]any{"path": "/etc/a", "content": strings.Repeat("{{ if .metadata.name }}", 11) + "x" + strings.Repeat("{{ end }}", 11)}),
			"maximum nesting depth of 10"},
		"$.status":    {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ $.status }}`}), "unsupported field: .status"},
		"chained":     {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ (.metadata).name }}`}), "chained field access"},
		"nested pipe": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ printf "%s" (.status) }}`}), "unsupported field: .status"},
		"secretRef": {map[string]any{"config": []any{map[string]any{"name": "s", "secretRef": map[string]any{"name": "{{ .status }}"}}}},
			"spec.template.spec.config[0].secretRef.name: template references unsupported field: .status"},
	} {
		err := ValidateFleet(templateFleet(tc.spec))
		if !errors.Is(err, ErrInvalidFleet) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: ValidateFleet = %v, want an invalid fleet error with %q", name, err, tc.want)
		}
	}
}
