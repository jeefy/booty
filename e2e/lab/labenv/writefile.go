package labenv

import (
	"fmt"
	"os"
	"path"
	"strings"
)

// WriteFileScript returns a bash script that writes content to file with
// mode on a lab machine: it creates file's directory, writes a temporary
// file next to file and renames it over file. A reader never sees half a
// file, and node_exporter's textfile collector, which reads only *.prom,
// never sees the temporary one.
func WriteFileScript(file, content string, mode os.FileMode) string {
	q := ShellQuote
	return strings.Join([]string{
		"set -euo pipefail",
		"mkdir -p " + q(path.Dir(file)),
		"tmp=$(mktemp " + q(file+".XXXXXX") + ")",
		`trap 'rm -f "$tmp"' EXIT`,
		"printf '%s' " + q(content) + ` > "$tmp"`,
		fmt.Sprintf(`chmod %o "$tmp"`, mode.Perm()),
		`mv -f "$tmp" ` + q(file),
	}, "\n") + "\n"
}

// WriteStdinScript is WriteFileScript for content the script reads from
// its stdin, for files too big for one command line (Linux takes at most
// 128 KiB in one argument).
func WriteStdinScript(file string, mode os.FileMode) string {
	q := ShellQuote
	return strings.Join([]string{
		"set -euo pipefail",
		"mkdir -p " + q(path.Dir(file)),
		"tmp=$(mktemp " + q(file+".XXXXXX") + ")",
		`trap 'rm -f "$tmp"' EXIT`,
		`cat > "$tmp"`,
		fmt.Sprintf(`chmod %o "$tmp"`, mode.Perm()),
		`mv -f "$tmp" ` + q(file),
	}, "\n") + "\n"
}
