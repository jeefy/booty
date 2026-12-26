package zfslab

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestArgoAppReady(t *testing.T) {
	cases := []struct {
		name, json string
		want       []string // substrings of the error; nil means Ready
	}{
		{"synced healthy", `{"metadata":{"name":"democratic-csi-dataset"},"status":{"sync":{"status":"Synced","revision":"abc"},"health":{"status":"Healthy"}}}`, nil},
		{"progressing", `{"metadata":{"name":"snapshot-controller"},"status":{"sync":{"status":"Synced"},"health":{"status":"Progressing","message":"Waiting for rollout"}}}`,
			[]string{"snapshot-controller is Synced/Progressing", "health: Waiting for rollout"}},
		{"sync failed", `{"metadata":{"name":"booty-zfs"},"status":{"sync":{"status":"OutOfSync"},"health":{"status":"Missing"},"operationState":{"phase":"Failed","message":"one or more objects failed to apply"}}}`,
			[]string{"booty-zfs is OutOfSync/Missing", "last operation Failed: one or more objects failed to apply"}},
		{"no status", `{"metadata":{"name":"democratic-csi-zvol"}}`, []string{"democratic-csi-zvol is Unknown/Unknown"}},
	}
	for _, tc := range cases {
		var app ArgoApp
		if err := json.Unmarshal([]byte(tc.json), &app); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		err := app.Ready()
		if tc.want == nil {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: Ready() = nil", tc.name)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %q lacks %q", tc.name, err, w)
			}
		}
	}
}
