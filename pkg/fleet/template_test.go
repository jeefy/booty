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
			"config[0].inline[0].content: template references unsupported field: .DEVICE_ID"},
		"base64 content": {inlineConfig(map[string]any{"path": "/etc/a", "content": enc, "contentEncoding": "base64"}),
			"config[0].inline[0].content: template references unsupported field: .DEVICE_ID"},
		"inline path": {inlineConfig(map[string]any{"path": "/etc/{{ .metadata.annotations.x }}", "content": ""}),
			"config[0].inline[0].path: template references unsupported field: .metadata.annotations.x"},
		"os image": {map[string]any{"os": map[string]any{"image": "quay.io/x/y:{{ .status.os }}"}},
			"os.image: template references unsupported field: .status.os"},
		"git path": {map[string]any{"config": []any{map[string]any{"name": "repo", "gitRef": map[string]any{
			"repository": "r", "targetRevision": "main", "path": "/{{ .metadata.name.x }}"}}}},
			"config[0].gitRef.path: template references unsupported field: .metadata.name.x"},
		"root field in with": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ with .metadata.labels }}{{ .metadata.name }}{{ end }}`}),
			"config[0].inline[0].content: template references root field inside 'with' body: .metadata.name"},
		"range": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ range .metadata.labels }}x{{ end }}`}),
			"config[0].inline[0].content: template contains unsupported elements"},
		"syntax": {inlineConfig(map[string]any{"path": "/etc/a", "content": `{{ .metadata.name `}),
			"config[0].inline[0].content: invalid parameter syntax"},
	} {
		err := ValidateFleet(templateFleet(tc.spec))
		if !errors.Is(err, ErrInvalidFleet) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: ValidateFleet = %v, want an invalid fleet error with %q", name, err, tc.want)
		}
	}
}
