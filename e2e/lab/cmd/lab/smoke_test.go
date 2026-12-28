package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
)

func TestParseSmoke(t *testing.T) {
	for _, c := range []struct {
		args    []string
		want    smokePlan
		wantErr string
	}{
		{args: nil, want: smokePlan{}},
		{args: []string{"--keep"}, want: smokePlan{keep: true}},
		{args: []string{"--install", "--keep"}, want: smokePlan{install: true, keep: true}},
		{args: []string{"--install", "--ignition-file", "p2-spike.bu", "--keep"}, want: smokePlan{install: true, ignitionFile: "p2-spike.bu", keep: true}},
		{args: []string{"--install", "--keep", "--extensions", "nvidia-open-595,zfs"}, want: smokePlan{install: true, keep: true, extensions: []string{"nvidia-open-595", "zfs"}}},
		{args: []string{"--extensions=zfs"}, want: smokePlan{extensions: []string{"zfs"}}},
		{args: []string{"--extensions", " nvidia-open-595 , zfs "}, want: smokePlan{extensions: []string{"nvidia-open-595", "zfs"}}},
		{args: []string{"--extensions", ""}, wantErr: "--extensions: empty extension name"},
		{args: []string{"--extensions", "zfs,,k0s"}, wantErr: "--extensions: empty extension name"},
		{args: []string{"--extensions", "zfs,"}, wantErr: "--extensions: empty extension name"},
		{args: []string{"--destroy"}, want: smokePlan{destroy: true}},
		{args: []string{"--destroy", "--keep"}, wantErr: "--destroy takes no other flag"},
		{args: []string{"--destroy", "--install"}, wantErr: "--destroy takes no other flag"},
		{args: []string{"--destroy", "--ignition-file=x.bu"}, wantErr: "--destroy takes no other flag"},
		{args: []string{"--destroy", "--extensions", "zfs"}, wantErr: "--destroy takes no other flag"},
		{args: []string{"--keep", "extra"}, wantErr: "unexpected arguments"},
		{args: []string{"--bogus"}, wantErr: "flag provided but not defined"},
	} {
		got, err := parseSmoke(c.args)
		switch {
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("parseSmoke(%q) error = %v, want %q", c.args, err, c.wantErr)
			}
		case err != nil:
			t.Errorf("parseSmoke(%q): %v", c.args, err)
		case !reflect.DeepEqual(got, c.want):
			t.Errorf("parseSmoke(%q) = %+v, want %+v", c.args, got, c.want)
		}
	}
}

// TestScratchRegistration checks that the scratch host is registered the
// way infra.RegisterNode registers node1 and node2, apart from doInstall,
// ignitionFile and, with --extensions, the extensions.
func TestScratchRegistration(t *testing.T) {
	m := infra.ScratchMachine
	if m.Domain() != "booty-lab-scratch" || m.MAC != "52:54:00:77:00:99" || m.IP != "10.77.0.99" {
		t.Fatalf("scratch machine = %+v", m)
	}
	if slices.ContainsFunc(labenv.Machines(), func(x labenv.Machine) bool { return x.Name == m.Name || x.MAC == m.MAC }) {
		t.Fatal("the scratch VM must not be one of the suite's machines")
	}
	diskless := scratchRegistration(smokePlan{keep: true})
	want := infra.NodeRegistration(m)
	want.DoInstall = false
	if !reflect.DeepEqual(diskless, want) {
		t.Errorf("diskless registration = %+v, want %+v", diskless, want)
	}
	install := scratchRegistration(smokePlan{install: true, ignitionFile: "p2-spike.bu"})
	want = infra.NodeRegistration(m)
	want.IgnitionFile = "p2-spike.bu"
	if !reflect.DeepEqual(install, want) {
		t.Errorf("install registration = %+v, want %+v", install, want)
	}
	if install.Hostname != "scratch" || install.OS != "bluefin" || install.InstallDisk != "/dev/vda" || !install.DoInstall || !slices.Equal(install.Extensions, []string{"zfs"}) {
		t.Errorf("install registration = %+v", install)
	}
	exts := []string{"nvidia-open-595", "zfs"}
	other := scratchRegistration(smokePlan{install: true, keep: true, extensions: exts})
	want = infra.NodeRegistration(m)
	want.Extensions = []string{"nvidia-open-595", "zfs"}
	if !reflect.DeepEqual(other, want) {
		t.Errorf("--extensions registration = %+v, want %+v", other, want)
	}
	exts[0] = "changed"
	if other.Extensions[0] != "nvidia-open-595" {
		t.Errorf("the registration shares the plan's extensions slice: %q", other.Extensions)
	}
	if def := infra.NodeRegistration(m); !slices.Equal(def.Extensions, []string{"zfs"}) {
		t.Errorf("NodeRegistration extensions = %q, want [zfs] (the default is unchanged)", def.Extensions)
	}
}

// TestRegistrationSummary checks the "register ..." step line's summary,
// which names the extensions the scratch host is registered with.
func TestRegistrationSummary(t *testing.T) {
	for _, c := range []struct {
		p    smokePlan
		want string
	}{
		{smokePlan{}, `os=bluefin doInstall=false ignitionFile="" extensions=zfs`},
		{smokePlan{install: true, ignitionFile: "p2-spike.bu"}, `os=bluefin doInstall=true ignitionFile="p2-spike.bu" extensions=zfs`},
		{smokePlan{install: true, extensions: []string{"nvidia-open-595", "zfs"}}, `os=bluefin doInstall=true ignitionFile="" extensions=nvidia-open-595,zfs`},
	} {
		if got := registrationSummary(scratchRegistration(c.p)); got != c.want {
			t.Errorf("registrationSummary(%+v) = %q, want %q", c.p, got, c.want)
		}
	}
}

func TestSmokeRegistered(t *testing.T) {
	c, ok := commands["smoke"]
	if !ok || !strings.Contains(c.usage, "booty-lab-scratch") {
		t.Fatalf("smoke command = %+v, %t", c, ok)
	}
	if err := c.fn(context.Background(), []string{"--destroy", "--keep"}); err == nil || !strings.Contains(err.Error(), "--destroy takes no other flag") {
		t.Errorf("smoke --destroy --keep = %v", err)
	}
}

func TestForgetHost(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	st := labenv.State{Root: t.TempDir()}
	env := labenv.NewEnv(st)
	if err := forgetHost(context.Background(), env, infra.ScratchMachine.IP); err != nil {
		t.Fatalf("without known_hosts: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(st.KnownHosts()), 0o700); err != nil {
		t.Fatal(err)
	}
	const other = "10.77.0.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICuLm3GmyJ2mkssVy1FLTwuZ1xgjwpG2wKGVllU6y4zR\n"
	lines := "10.77.0.99 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDNj2s9NXYy8sTfOazXZhyxRUUw6WzeZlIbnyjJ5KpH2\n" + other
	if err := os.WriteFile(st.KnownHosts(), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := forgetHost(context.Background(), env, infra.ScratchMachine.IP); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(st.KnownHosts())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != other {
		t.Errorf("known_hosts after forgetHost = %q, want %q", got, other)
	}
}

// fakeDestroyTools are the only commands TestSmokeDestroy puts on PATH.
// They use shell builtins only and log each call to $FAKE/calls. virsh
// knows one shut-off booty-lab-scratch; systemctl prints $MAINPID as the
// lab Booty's MainPID; sudo prints $NFT for the lab nft table (failing
// when it is empty) and $SS_UDP and $SS_TCP for ss.
var fakeDestroyTools = map[string]string{
	"virsh": `#!/bin/sh
echo "virsh $*" >> "$FAKE/calls"
case "$3" in
list) echo booty-lab-scratch ;;
domstate) echo "shut off" ;;
undefine) ;;
*) exit 3 ;;
esac
`,
	"systemctl": `#!/bin/sh
echo "systemctl $*" >> "$FAKE/calls"
[ "$*" = "show --property=MainPID --value booty-lab-booty.service" ] || exit 3
echo "$MAINPID"
`,
	"sudo": `#!/bin/sh
echo "sudo $*" >> "$FAKE/calls"
[ "$1" = -n ] && [ "$2" = -- ] || exit 2
shift 2
case "$*" in
"nft list table inet booty-lab") [ -n "$NFT" ] || exit 1; printf '%s\n' "$NFT" ;;
"ss -Hulnp") printf '%s' "$SS_UDP" ;;
"ss -Htlnp") printf '%s' "$SS_TCP" ;;
*) exit 3 ;;
esac
`,
}

// TestSmokeDestroy: --destroy removes booty-lab-scratch and its disks,
// and unregisters it only through a lab Booty that passes CheckLabBooty.
// With the lab down, 10.77.0.1 is no local address, so a request to it
// would leave the host by the default route.
func TestSmokeDestroy(t *testing.T) {
	type request struct{ method, path, body string }
	var (
		mu  sync.Mutex
		got []request
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, request{r.Method, r.URL.RequestURI(), string(body)})
	}))
	defer srv.Close()
	old := infra.LabBootyURL
	infra.LabBootyURL = srv.URL
	defer func() { infra.LabBootyURL = old }()

	const pid = "4242"
	udp := `UNCONN 0 0 255.255.255.255%virbr-blab:67 0.0.0.0:* users:(("booty",pid=4242,fd=9))
UNCONN 0 0 0.0.0.0%virbr-blab:4011 0.0.0.0:* users:(("booty",pid=4242,fd=10))
UNCONN 0 0 *:16969 *:* users:(("booty",pid=4242,fd=4))
`
	tcp := `LISTEN 0 4096 *:18080 *:* users:(("booty",pid=4242,fd=7))
`
	remove := "==> remove booty-lab-scratch and its registration\n"
	for name, c := range map[string]struct {
		mainPID, nft string
		wantOut      string
		wantReqs     []request
	}{
		"lab up": {
			mainPID:  pid,
			nft:      infra.NFTRuleset(),
			wantOut:  remove,
			wantReqs: []request{{http.MethodPost, "/unregister", `{"mac":"52:54:00:77:00:99"}`}},
		},
		"lab down": {
			mainPID: "0",
			wantOut: remove + "==> not unregistering 52:54:00:77:00:99: booty-lab-booty.service is not running (MainPID \"0\"); `hack/lab/lab down` deletes the lab Booty's data, registrations included\n",
		},
		"lab Booty running without the nft table": {
			mainPID: pid,
			wantOut: remove + "==> not unregistering 52:54:00:77:00:99: nft table inet booty-lab is not loaded: sudo -n -- nft list table inet booty-lab: exit status 1; `hack/lab/lab down` deletes the lab Booty's data, registrations included\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			mu.Lock()
			got = nil
			mu.Unlock()
			fake := t.TempDir()
			for tool, script := range fakeDestroyTools {
				if err := os.WriteFile(filepath.Join(fake, tool), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			st := labenv.State{Root: t.TempDir()}
			env := labenv.NewEnv(st)
			env.Extra = map[string]string{"PATH": fake, "FAKE": fake, "MAINPID": c.mainPID, "NFT": c.nft, "SS_UDP": udp, "SS_TCP": tcp}
			disk := filepath.Join(st.VMDir(infra.ScratchMachine.Name), "root.qcow2")
			if err := os.MkdirAll(filepath.Dir(disk), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(disk, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			l := &lab{st: st, env: env, out: &out}

			if err := l.smoke(context.Background(), smokePlan{destroy: true}); err != nil {
				t.Fatalf("smoke --destroy: %v", err)
			}
			if out.String() != c.wantOut {
				t.Errorf("output = %q, want %q", out.String(), c.wantOut)
			}
			mu.Lock()
			reqs := got
			mu.Unlock()
			if !reflect.DeepEqual(reqs, c.wantReqs) {
				t.Errorf("lab Booty requests = %q, want %q", reqs, c.wantReqs)
			}
			calls, err := os.ReadFile(filepath.Join(fake, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(calls), "virsh -c qemu:///system undefine --nvram booty-lab-scratch\n") {
				t.Errorf("calls = %q, want the scratch domain undefined", calls)
			}
			if _, err := os.Stat(st.VMDir(infra.ScratchMachine.Name)); !os.IsNotExist(err) {
				t.Errorf("scratch disks left: %v", err)
			}
		})
	}
}
