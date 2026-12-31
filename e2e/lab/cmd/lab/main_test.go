package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDispatch(t *testing.T) {
	var got []string
	register("test-echo", "records its arguments", func(_ context.Context, args []string) error {
		got = args
		return nil
	})
	defer delete(commands, "test-echo")

	var out bytes.Buffer
	if err := dispatch(context.Background(), []string{"test-echo", "--x", "y"}, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"--x", "y"}) {
		t.Errorf("args = %q", got)
	}

	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}, {"bogus"}} {
		out.Reset()
		err := dispatch(context.Background(), args, &out)
		if !errors.Is(err, errUsage) {
			t.Errorf("dispatch(%q) = %v, want errUsage", args, err)
		}
		for _, want := range []string{"usage: hack/lab/lab <command> [flags]", "  test-echo  records its arguments\n", "  preflight  ", "  up         ", "  run        ", "  down       ", "  prune      "} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("dispatch(%q) output lacks %q:\n%s", args, want, out.String())
			}
		}
		// The usage lists every command once, sorted by name.
		var listed []string
		for _, line := range strings.Split(out.String(), "\n") {
			if rest, ok := strings.CutPrefix(line, "  "); ok {
				listed = append(listed, strings.Fields(rest)[0])
			}
		}
		if want := slices.Sorted(maps.Keys(commands)); !slices.Equal(listed, want) {
			t.Errorf("dispatch(%q) lists commands %q, want %q", args, listed, want)
		}
		// Only a command the CLI does not know is called unknown.
		unknown := strings.Contains(out.String(), "unknown command")
		if wantUnknown := len(args) > 0 && args[0] == "bogus"; unknown != wantUnknown {
			t.Errorf("dispatch(%q) says unknown command: %v, want %v:\n%s", args, unknown, wantUnknown, out.String())
		}
	}
	if !strings.Contains(out.String(), `lab: unknown command "bogus"`) {
		t.Errorf("unknown command not named:\n%s", out.String())
	}
}

func TestRegisterRefusesDuplicates(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("registering run twice did not panic")
		}
	}()
	register("run", "again", func(context.Context, []string) error { return nil })
}

// mainArgsEnv holds the JSON arguments of a child test process that runs
// main; see TestMainExitCodes.
const mainArgsEnv = "LAB_TEST_MAIN_ARGS"

// TestMainExitCodes runs main in a child process. A command line the CLI
// cannot run prints the usage and exits 2, any other error prints
// "lab: <error>" and exits 1, and Ctrl-C cancels the command's context.
func TestMainExitCodes(t *testing.T) {
	if raw, ok := os.LookupEnv(mainArgsEnv); ok {
		var args []string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		register("test-wait", "waits until its context ends", func(ctx context.Context, _ []string) error {
			_, _ = fmt.Fprintln(os.Stderr, "test-wait: waiting")
			<-ctx.Done()
			return ctx.Err()
		})
		os.Args = append([]string{"lab"}, args...)
		main()
		t.Fatal("main returned instead of exiting")
	}

	const usage = "usage: hack/lab/lab <command> [flags]\n"
	for _, c := range []struct {
		name      string
		args      []string
		interrupt bool // send SIGINT once the command waits
		code      int
		stderr    string
		prefix    bool // stderr only has to start with the text above
	}{
		{name: "no command", code: 2, stderr: usage, prefix: true},
		{name: "-h", args: []string{"-h"}, code: 2, stderr: usage, prefix: true},
		{name: "--help", args: []string{"--help"}, code: 2, stderr: usage, prefix: true},
		{name: "unknown command", args: []string{"bogus"}, code: 2, stderr: "lab: unknown command \"bogus\"\n" + usage, prefix: true},
		// run refuses its flags before it looks at the host.
		{name: "failing command", args: []string{"run"}, code: 1, stderr: "lab: run: give exactly one of --fresh or --from N\n"},
		{name: "Ctrl-C", args: []string{"test-wait"}, interrupt: true, code: 1, stderr: "test-wait: waiting\nlab: context canceled\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, stderr := runMain(t, c.args, c.interrupt)
			if code != c.code {
				t.Errorf("exit code %d, want %d; stderr:\n%s", code, c.code, stderr)
			}
			if c.prefix && !strings.HasPrefix(stderr, c.stderr) || !c.prefix && stderr != c.stderr {
				t.Errorf("stderr =\n%s\nwant (prefix %v)\n%s", stderr, c.prefix, c.stderr)
			}
		})
	}
}

// runMain runs main with args in a child test process and returns its exit
// code and stderr. With interrupt, it sends the child SIGINT after the
// child's first stderr line.
func runMain(t *testing.T, args []string, interrupt bool) (int, string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainExitCodes$")
	cmd.Env = append(os.Environ(), mainArgsEnv+"="+string(raw))
	pipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(pipe)
	var stderr strings.Builder
	if interrupt {
		line, err := r.ReadString('\n')
		stderr.WriteString(line)
		if err != nil {
			t.Errorf("child stderr before SIGINT: %v", err)
		} else if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Error(err)
		}
	}
	rest, err := io.ReadAll(r)
	if err != nil {
		t.Error(err)
	}
	stderr.Write(rest)
	err = cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, stderr.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), stderr.String()
	}
	t.Fatalf("child: %v; stderr:\n%s", err, stderr.String())
	return 0, ""
}
