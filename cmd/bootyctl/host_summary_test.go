package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TestUpSummaryCommandsExist resolves every bootyctl command line that the
// `bootyctl up` summary prints against the real command tree, so a hint can
// never name a command or a flag that does not exist (B1).
func TestUpSummaryCommandsExist(t *testing.T) {
	summary := upSummary("10.0.0.1", 8080)
	root := newRootCmd()
	checked := 0
	for _, line := range strings.Split(summary, "\n") {
		i := strings.Index(line, "bootyctl ")
		if i < 0 {
			continue
		}
		fields := strings.Fields(line[i+len("bootyctl "):])
		// The command words run up to the first flag; --server and its URL
		// come before them. Every field from first on is a flag or a value.
		var args []string
		first := len(fields)
		for j := 0; j < len(fields); j++ {
			if fields[j] == "--server" {
				j++ // skip the URL
				continue
			}
			if strings.HasPrefix(fields[j], "-") {
				first = j
				break
			}
			args = append(args, fields[j])
		}
		if len(args) == 0 {
			t.Fatalf("summary line %q names no command", line)
		}
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatalf("summary line %q: %v", line, err)
		}
		if want := args[len(args)-1]; cmd.Name() != want {
			t.Fatalf("summary line %q resolves to %q, want %q", line, cmd.CommandPath(), want)
		}
		for j := 0; j < len(fields); j++ {
			field := fields[j]
			if !strings.HasPrefix(field, "-") {
				if j >= first {
					t.Errorf("summary line %q: %q is neither a flag nor a flag's value", line, field)
				}
				continue // a command word
			}
			name, _, hasValue := strings.Cut(field, "=")
			f := summaryFlag(cmd, name)
			if f == nil {
				t.Errorf("summary line %q: %s has no flag %s", line, cmd.CommandPath(), field)
				continue
			}
			if !hasValue && f.NoOptDefVal == "" {
				j++ // the flag takes the next field as its value
			}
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

// summaryFlag looks up a --name or -x flag on cmd, then among the flags cmd
// inherits from its parents (such as the root's --server).
func summaryFlag(cmd *cobra.Command, name string) *pflag.Flag {
	if long, ok := strings.CutPrefix(name, "--"); ok {
		if f := cmd.Flags().Lookup(long); f != nil {
			return f
		}
		return cmd.InheritedFlags().Lookup(long)
	}
	short := strings.TrimPrefix(name, "-")
	if len(short) != 1 {
		return nil // ShorthandLookup panics on more than one character
	}
	if f := cmd.Flags().ShorthandLookup(short); f != nil {
		return f
	}
	return cmd.InheritedFlags().ShorthandLookup(short)
}

func TestUpSummaryBracketsIPv6(t *testing.T) {
	if s := upSummary("fd00::10", 8080); !strings.Contains(s, "http://[fd00::10]:8080/ui/") {
		t.Fatalf("summary:\n%s", s)
	}
}
