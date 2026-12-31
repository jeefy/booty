package infra

import (
	"context"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// CacheLog returns what the docker.io cache wrote to stdout from since on:
// its access log, one combined-format line per request.
func CacheLog(ctx context.Context, env labenv.Env, since time.Time) (string, error) {
	return labenv.Output(env.Command(ctx, "podman", "logs", "--since", since.UTC().Format(time.RFC3339), CacheContainer))
}

// CacheServed reports whether log, the cache's access log, has a request
// from ip for path, with or without a query (containerd adds ?ns=docker.io
// when it asks a mirror).
func CacheServed(log, ip, path string) bool {
	for _, line := range strings.Split(log, "\n") {
		host, rest, ok := strings.Cut(line, " ")
		if !ok || host != ip {
			continue
		}
		if _, after, found := strings.Cut(rest, " "+path); found && (strings.HasPrefix(after, " ") || strings.HasPrefix(after, "?")) {
			return true
		}
	}
	return false
}
