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
		{"comparison error", `{"metadata":{"name":"democratic-csi-dataset"},"status":{"sync":{"status":"Unknown"},"health":{"status":"Healthy"},"conditions":[{"type":"ComparisonError","message":"Failed to compare desired state to live state: failed to calculate diff: error calculating server side diff: serverSideDiff error: error running server side apply in dryrun mode for resource StorageClass/zfs-dataset: StorageClass.storage.k8s.io \"zfs-dataset\" is invalid: reclaimPolicy: Invalid value: \"Retain\": field is immutable"}],"operationState":{"phase":"Succeeded","message":"successfully synced (no more tasks)"}}}`,
			[]string{"democratic-csi-dataset is Unknown/Healthy", "condition ComparisonError: Failed to compare desired state to live state", "field is immutable; last operation Succeeded: successfully synced (no more tasks)"}},
		{"two conditions", `{"metadata":{"name":"democratic-csi-zvol"},"status":{"sync":{"status":"Unknown"},"health":{"status":"Healthy"},"conditions":[{"type":"ComparisonError","message":"a"},{"type":"SharedResourceWarning","message":"b"}],"operationState":{"phase":"Failed","message":"x"}}}`,
			[]string{"; condition ComparisonError: a; condition SharedResourceWarning: b; last operation Failed: x"}},
		{"synced healthy with a warning", `{"metadata":{"name":"democratic-csi-zvol"},"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"},"conditions":[{"type":"SharedResourceWarning","message":"StorageClass/zfs-zvol is part of applications a and b"}]}}`, nil},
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
