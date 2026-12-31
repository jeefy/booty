package zfslab

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// TreeStateScript returns a bash script printing one sorted line per entry
// under dir (dir itself, dot files and subdirectories included): type,
// size, mtime with nanoseconds and path relative to dir. Two runs print the
// same text only if nothing under dir was added, removed, resized or
// touched. It needs only bash, stat and sort: Bluefin Server nodes have no
// find, awk or xargs.
func TreeStateScript(dir string) string {
	return fmt.Sprintf(`set -euo pipefail
shopt -s globstar dotglob nullglob
cd %s
LC_ALL=C stat -c '%%F %%s %%y %%n' -- . ** | LC_ALL=C sort
`, labenv.ShellQuote(dir))
}

// Digests returns the digest column of sha256sum output, one per line in
// order, so callers need no awk on the node.
func Digests(out string) ([]string, error) {
	out = strings.TrimSuffix(out, "\n")
	if out == "" {
		return nil, fmt.Errorf("no sha256sum lines")
	}
	var sums []string
	for _, line := range strings.Split(out, "\n") {
		// sha256sum escapes odd file names and marks the line with "\".
		sum, _, _ := strings.Cut(strings.TrimPrefix(line, `\`), " ")
		if b, err := hex.DecodeString(sum); err != nil || len(b) != 32 {
			return nil, fmt.Errorf("sha256sum line %q has no SHA-256 digest", line)
		}
		sums = append(sums, sum)
	}
	return sums, nil
}
