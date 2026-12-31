package platform

import "strings"

// BootyEnvHeader is the first line of /etc/booty/booty.env.
const BootyEnvHeader = "# Managed by bootyctl up. A re-run changes only the keys of the flags it is given and keeps every other line."

// bootyEnvHeaderPrefix starts every header bootyctl up has written.
const bootyEnvHeaderPrefix = "# Managed by bootyctl up"

// ParseBootyEnv returns the KEY=VALUE pairs of an environment file as
// bootyctl up writes it (systemd's EnvironmentFile=). It skips comments,
// blank lines and lines without '=', strips one pair of matching quotes
// around a value, and like systemd takes the last of repeated keys.
func ParseBootyEnv(content string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		if k, v, ok := envPair(line); ok {
			out[k] = v
		}
	}
	return out
}

// envPair splits one environment-file line into key and value.
func envPair(line string) (key, value string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
		return "", "", false
	}
	k, v, ok := strings.Cut(line, "=")
	k, v = strings.TrimSpace(k), strings.TrimSpace(v)
	if !ok || k == "" {
		return "", "", false
	}
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		v = v[1 : len(v)-1]
	}
	return k, v, true
}

// MergeBootyEnv merges rendered, RenderBootyEnv's output, into existing,
// the current file. A key of rendered keeps existing's line in place
// unless replace(key) says to take rendered's; a key existing lacks is
// appended in rendered's order. Every other line, comments and keys
// bootyctl up does not manage, stays where it was, and BootyEnvHeader
// replaces the old header. An empty existing gives rendered.
func MergeBootyEnv(existing, rendered string, replace func(key string) bool) string {
	managed := map[string]string{} // key -> rendered line
	var order []string
	for _, line := range strings.Split(strings.TrimSuffix(rendered, "\n"), "\n") {
		if k, _, ok := envPair(line); ok {
			managed[k] = line
			order = append(order, k)
		}
	}
	out := []string{BootyEnvHeader}
	seen := map[string]bool{}
	if existing != "" {
		for _, line := range strings.Split(strings.TrimSuffix(existing, "\n"), "\n") {
			if strings.HasPrefix(line, bootyEnvHeaderPrefix) {
				continue
			}
			if k, _, ok := envPair(line); ok && managed[k] != "" {
				seen[k] = true
				if replace(k) {
					line = managed[k]
				}
			}
			out = append(out, line)
		}
	}
	for _, k := range order {
		if !seen[k] {
			out = append(out, managed[k])
		}
	}
	return strings.Join(out, "\n") + "\n"
}
