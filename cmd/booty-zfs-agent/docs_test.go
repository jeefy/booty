package main

import (
	"os"
	"regexp"
	"testing"

	"github.com/spf13/pflag"
)

// TestZFSDocListsAgentFlags: the agent flag table in docs/zfs.md has a row
// for every flag the agent registers.
func TestZFSDocListsAgentFlags(t *testing.T) {
	doc, err := os.ReadFile("../../docs/zfs.md")
	if err != nil {
		t.Fatal(err)
	}
	newRootCmd().Flags().VisitAll(func(f *pflag.Flag) {
		row := regexp.MustCompile("(?m)^\\| `--" + regexp.QuoteMeta(f.Name) + "` \\|")
		if !row.Match(doc) {
			t.Errorf("docs/zfs.md has no agent flag table row for `--%s`", f.Name)
		}
	})
}
