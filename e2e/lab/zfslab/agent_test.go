package zfslab

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAgentDaemonSetRolledOut(t *testing.T) {
	const image = "10.77.0.1:5000/booty:0123abcd-zfs-agent"
	ds := func(gen, observed int64, img string, desired, updated, available int32) string {
		b, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"name": "booty-zfs-agent", "generation": gen},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []map[string]string{
				{"name": "agent", "image": img},
			}}}},
			"status": map[string]any{"observedGeneration": observed, "desiredNumberScheduled": desired,
				"updatedNumberScheduled": updated, "numberAvailable": available, "numberReady": available},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cases := []struct {
		name, json string
		want       string // substring of the error; "" means rolled out
	}{
		{"rolled out", ds(3, 3, image, 2, 2, 2), ""},
		{"old image", ds(3, 3, "10.77.0.1:5000/booty:0123abcd", 2, 2, 2), `runs "10.77.0.1:5000/booty:0123abcd", want "` + image + `"`},
		{"not observed", ds(4, 3, image, 2, 2, 2), "generation 4 not yet observed (at 3)"},
		{"rolling", ds(4, 4, image, 2, 1, 1), "1 of 2 pods updated"},
		{"starting", ds(4, 4, image, 2, 2, 1), "1 of 2 pods available"},
		{"no agent container", `{"metadata":{"name":"booty-zfs-agent"}}`, `runs "", want`},
	}
	for _, tc := range cases {
		var d AgentDaemonSet
		if err := json.Unmarshal([]byte(tc.json), &d); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		err := d.RolledOut(image)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: RolledOut = %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}
