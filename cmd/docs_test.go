package main

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

// TestAuthDocListsAuthFlags: the flag table in docs/auth.md has a row for
// every --oidc* and --auth* flag (A7). The console flags are documented in
// docs/fleet.md, so only these two prefixes are checked.
func TestAuthDocListsAuthFlags(t *testing.T) {
	doc, err := os.ReadFile("../docs/auth.md")
	if err != nil {
		t.Fatal(err)
	}
	Cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if !strings.HasPrefix(f.Name, "oidc") && !strings.HasPrefix(f.Name, "auth") {
			return
		}
		row := regexp.MustCompile("(?m)^\\| `--" + regexp.QuoteMeta(f.Name) + "` \\|")
		if !row.Match(doc) {
			t.Errorf("docs/auth.md has no flag table row for `--%s`", f.Name)
		}
	})
}
