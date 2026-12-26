package gitea

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeRepo struct {
	mu    sync.Mutex
	files map[string]string
	ops   []FileChange
}

func (f *fakeRepo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const prefix = "/api/v1/repos/o/r/contents"
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, prefix+"/"):
		p := strings.TrimPrefix(r.URL.Path, prefix+"/")
		c, ok := f.files[p]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"path": p, "sha": "sha-" + p, "content": base64.StdEncoding.EncodeToString([]byte(c))})
	case r.Method == http.MethodPost && r.URL.Path == prefix:
		var req struct {
			Files []FileChange `json:"files"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, fc := range req.Files {
			f.ops = append(f.ops, fc)
			switch fc.Operation {
			case "delete":
				delete(f.files, fc.Path)
			default:
				raw, _ := base64.StdEncoding.DecodeString(fc.Content)
				f.files[fc.Path] = string(raw)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": "c1"}})
	default:
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

func TestSyncManagedFilesThreeWay(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	srv := httptest.NewServer(repo)
	defer srv.Close()
	c := New(srv.URL, "tok")
	ctx := context.Background()

	v1 := map[string][]byte{"a.yaml": []byte("chart: 1.0\n"), "b.yaml": []byte("b1\n"), "c.yaml": []byte("c1\n")}
	res, err := c.SyncManagedFiles(ctx, "o/r", "main", "seed", Author{}, v1, nil, nil)
	if err != nil || len(res.Skipped) != 0 {
		t.Fatalf("seed: %v skipped=%v", err, res.Skipped)
	}
	base := res.Baseline

	// Renovate bumps a.yaml; operator deletes c.yaml.
	repo.files["a.yaml"] = "chart: 2.0\n"
	delete(repo.files, "c.yaml")

	v2 := map[string][]byte{"a.yaml": []byte("chart: 1.0\nnew: x\n"), "b.yaml": []byte("b2\n"), "c.yaml": []byte("c2\n"), "d.yaml": []byte("d\n")}
	res, err = c.SyncManagedFiles(ctx, "o/r", "main", "resync", Author{}, v2, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	if repo.files["a.yaml"] != "chart: 2.0\n" {
		t.Errorf("Renovate bump reverted: %q", repo.files["a.yaml"])
	}
	if _, ok := repo.files["c.yaml"]; ok {
		t.Error("operator-deleted file re-created")
	}
	if repo.files["b.yaml"] != "b2\n" || repo.files["d.yaml"] != "d\n" {
		t.Errorf("unmodified/new files not synced: %v", repo.files)
	}
	if strings.Join(res.Skipped, ",") != "a.yaml,c.yaml" {
		t.Errorf("Skipped = %v", res.Skipped)
	}

	// Deletes apply and drop from baseline, so a later re-enable re-creates.
	res, err = c.SyncManagedFiles(ctx, "o/r", "main", "disable", Author{}, nil, []string{"d.yaml"}, res.Baseline)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Baseline["d.yaml"]; ok {
		t.Error("deleted path still in baseline")
	}
	res, err = c.SyncManagedFiles(ctx, "o/r", "main", "enable", Author{}, map[string][]byte{"d.yaml": []byte("d\n")}, nil, res.Baseline)
	if err != nil || repo.files["d.yaml"] != "d\n" {
		t.Fatalf("re-enable: %v files=%v", err, repo.files)
	}
}
