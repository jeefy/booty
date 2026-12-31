package gitea

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
)

// ContentHash returns the hex SHA-256 of file content, as recorded in a
// managed-file baseline.
func ContentHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ManagedSyncResult reports the outcome of SyncManagedFiles.
type ManagedSyncResult struct {
	Commit string
	// Baseline maps path -> ContentHash of what the caller last wrote. Persist
	// it and pass it back on the next sync.
	Baseline map[string]string
	// Skipped lists desired paths left untouched because they were modified
	// or deleted in Git since the caller last wrote them.
	Skipped []string
}

// SyncManagedFiles is a three-way variant of UpsertFiles. A desired file is
// written only when Git still holds exactly what the caller last wrote (per
// baseline) or the path has never been written; files changed by Renovate or
// an operator, and files deleted after Booty wrote them, are left alone and
// reported in Skipped. deletePaths are removed unconditionally (they express
// a feature being disabled).
func (c *Client) SyncManagedFiles(ctx context.Context, repo, branch, message string, author Author, desired map[string][]byte, deletePaths []string, baseline map[string]string) (ManagedSyncResult, error) {
	if branch == "" {
		branch = "main"
	}
	next := make(map[string]string, len(baseline)+len(desired))
	for k, v := range baseline {
		next[k] = v
	}
	res := ManagedSyncResult{Baseline: next}

	paths := make([]string, 0, len(desired))
	for p := range desired {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var changes []FileChange
	for _, p := range paths {
		raw := desired[p]
		want := ContentHash(raw)
		last, tracked := baseline[p]
		existing, err := c.GetFile(ctx, repo, p, branch)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return res, fmt.Errorf("checking %s: %w", p, err)
		}
		if existing == nil {
			if tracked {
				res.Skipped = append(res.Skipped, p)
				continue
			}
			changes = append(changes, FileChange{Operation: "create", Path: p, Content: base64.StdEncoding.EncodeToString(raw)})
			next[p] = want
			continue
		}
		cur, decErr := existing.Decoded()
		if decErr != nil {
			return res, fmt.Errorf("decoding %s: %w", p, decErr)
		}
		curHash := ContentHash(cur)
		if curHash == want {
			next[p] = want
			continue
		}
		if !tracked || curHash != last {
			res.Skipped = append(res.Skipped, p)
			continue
		}
		changes = append(changes, FileChange{Operation: "update", Path: p, SHA: existing.SHA, Content: base64.StdEncoding.EncodeToString(raw)})
		next[p] = want
	}
	for _, p := range deletePaths {
		existing, err := c.GetFile(ctx, repo, p, branch)
		if errors.Is(err, ErrNotFound) {
			delete(next, p)
			continue
		}
		if err != nil {
			return res, fmt.Errorf("checking delete %s: %w", p, err)
		}
		changes = append(changes, FileChange{Operation: "delete", Path: p, SHA: existing.SHA})
		delete(next, p)
	}
	if len(changes) == 0 {
		return res, nil
	}
	sha, err := c.ChangeFiles(ctx, repo, branch, message, author, changes)
	if err != nil {
		res.Baseline = baseline
		return res, err
	}
	res.Commit = sha
	return res, nil
}
