package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jeefy/booty/pkg/config"
)

// GitOpsBaselineFileName records the content hash of every platform-managed
// file Booty last committed to the GitOps repo (see gitea.SyncManagedFiles).
const GitOpsBaselineFileName = "gitops-baseline.json"

// GitOpsBaseline returns the persisted managed-file baseline (empty if none).
func (m *Manager) GitOpsBaseline() (map[string]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]string{}
	data, err := os.ReadFile(filepath.Join(m.dir, GitOpsBaselineFileName))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", GitOpsBaselineFileName, err)
	}
	return out, nil
}

// SaveGitOpsBaseline persists the managed-file baseline.
func (m *Manager) SaveGitOpsBaseline(b map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(m.dir, GitOpsBaselineFileName), append(data, '\n'), 0o600)
}

// renderedHeader is the comment block at the top of a file Booty renders
// into the GitOps repo. syncManagedGitOps never reverts an edit made in Git
// (see gitea.SyncManagedFiles), so the header says what happens instead:
// once the file is edited in Git, Booty stops updating it. Disabling the
// addon still deletes the file (DisabledAddonDeletePaths).
func renderedHeader(section string) string {
	return "# Rendered by Booty (" + section + "). Booty updates this file on every sync\n" +
		"# until it is edited in Git; after that the sync leaves it alone and new\n" +
		"# Booty defaults for it stop applying. Disabling the addon deletes this\n" +
		"# file, edited or not.\n"
}
