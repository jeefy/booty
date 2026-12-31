package labenv

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// ModulePath is the Go module path of this repo.
const ModulePath = "github.com/jeefy/booty"

// Versions holds the pins from hack/lab/versions.env.
type Versions map[string]string

// RequiredVersionKeys must be present and non-empty in versions.env.
var RequiredVersionKeys = []string{
	"BLUEFIN_VERSION",
	"WS_BASE_IMAGE",
	"BIB_IMAGE",
	"REGISTRY_IMAGE",
	"MINIO_IMAGE",
	"PLAYWRIGHT_IMAGE",
	"PLAYWRIGHT_VERSION",
	"COSIGN_IMAGE",
	"PROMTOOL_IMAGE",
	"ZBAR_IMAGE",
	"FLIGHTCTL_AGENT_VERSION",
}

var (
	versionKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	// imagePinRe is registry/repo:tag@sha256:<64 hex>. Every *_IMAGE key must match.
	imagePinRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[0-9]+)?(/[a-z0-9._-]+)+:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}@sha256:[0-9a-f]{64}$`)
)

// LoadVersions reads KEY=VALUE lines. Blank lines and lines starting with '#'
// are skipped, and spaces around keys and values are trimmed. It fails on
// duplicate keys, on a missing or empty RequiredVersionKeys entry, and on any
// *_IMAGE value that is not pinned as ref:tag@sha256:<digest>.
func LoadVersions(path string) (Versions, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	v := Versions{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !versionKeyRe.MatchString(key) {
			return nil, fmt.Errorf("%s:%d: want KEY=VALUE, got %q", path, n, line)
		}
		if _, dup := v[key]; dup {
			return nil, fmt.Errorf("%s:%d: duplicate key %s", path, n, key)
		}
		v[key] = strings.TrimSpace(val)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var errs []error
	for _, k := range RequiredVersionKeys {
		if v[k] == "" {
			errs = append(errs, fmt.Errorf("%s: %s is missing or empty", path, k))
		}
	}
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if strings.HasSuffix(k, "_IMAGE") && v[k] != "" && !imagePinRe.MatchString(v[k]) {
			errs = append(errs, fmt.Errorf("%s: %s=%s must be pinned as ref:tag@sha256:<digest>", path, k, v[k]))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return v, nil
}

// Get returns the value of key. It panics if key is absent, which only
// happens for keys LoadVersions does not require.
func (v Versions) Get(key string) string {
	val, ok := v[key]
	if !ok {
		panic(fmt.Sprintf("labenv: version key %s is not set in versions.env", key))
	}
	return val
}

// RepoRoot walks up from the working directory to the directory whose go.mod
// declares ModulePath.
func RepoRoot() (string, error) {
	start, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for dir := start; ; {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil && modulePath(data) == ModulePath {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod for module %s at or above %s", ModulePath, start)
		}
		dir = parent
	}
}

func modulePath(gomod []byte) string {
	for _, line := range strings.Split(string(gomod), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}
