package main

import (
	"strings"
	"testing"
)

// TestUpSummaryCommandsExist resolves every bootyctl command line that the
// `bootyctl up` summary prints against the real command tree, so a hint can
// never name a command that does not exist (B1).
func TestUpSummaryCommandsExist(t *testing.T) {
	summary := upSummary("10.0.0.1", 8080)
	checked := 0
	for _, line := range strings.Split(summary, "\n") {
		i := strings.Index(line, "bootyctl ")
		if i < 0 {
			continue
		}
		fields := strings.Fields(line[i+len("bootyctl "):])
		var args []string
		for j := 0; j < len(fields); j++ {
			if fields[j] == "--server" {
				j++ // skip the URL
				continue
			}
			if strings.HasPrefix(fields[j], "-") {
				break
			}
			args = append(args, fields[j])
		}
		if len(args) == 0 {
			t.Fatalf("summary line %q names no command", line)
		}
		cmd, _, err := newRootCmd().Find(args)
		if err != nil {
			t.Fatalf("summary line %q: %v", line, err)
		}
		if want := args[len(args)-1]; cmd.Name() != want {
			t.Fatalf("summary line %q resolves to %q, want %q", line, cmd.CommandPath(), want)
		}
		checked++
	}
	if checked == 0 {
		t.Fatalf("summary has no bootyctl lines:\n%s", summary)
	}
	if !strings.Contains(summary, "bootyctl --server http://10.0.0.1:8080 platform bootstrap --watch") {
		t.Fatalf("summary does not name `platform bootstrap --watch`:\n%s", summary)
	}
}
