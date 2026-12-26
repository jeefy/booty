package preflight

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

type fakeInfo os.FileMode

func (f fakeInfo) Name() string       { return "fake" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() os.FileMode  { return os.FileMode(f) }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return os.FileMode(f).IsDir() }
func (f fakeInfo) Sys() any           { return nil }

const gib = 1 << 30

// okProbes describes a workstation that passes every check.
func okProbes() Probes {
	return Probes{
		MemAvailable: func() (uint64, error) { return 30 * gib, nil },
		FreeBytes:    func(string) (uint64, error) { return 200 * gib, nil },
		Routes: func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("192.168.1.0/24")}, nil
		},
		LookPath: func(file string) (string, error) { return "/usr/bin/" + file, nil },
		Stat: func(path string) (os.FileInfo, error) {
			switch {
			case path == "/dev/kvm":
				return fakeInfo(os.ModeDevice | os.ModeCharDevice | 0o666), nil
			case strings.HasPrefix(path, "/usr/share/edk2/ovmf/"):
				return fakeInfo(0o644), nil
			}
			return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
		},
		Sudo:          func(context.Context) error { return nil },
		VirshNetworks: func(context.Context) ([]string, error) { return nil, nil },
	}
}

func okOptions() Options {
	return Options{
		State:           labenv.State{Root: "/var/tmp/booty-lab"},
		CheckSubnetFree: true,
		Env:             labenv.Env{Extra: map[string]string{"HOME": "/home/tester"}},
	}
}

func failed(rs []Result) []string {
	var names []string
	for _, r := range rs {
		if r.Err != nil {
			names = append(names, r.Name)
		}
	}
	return names
}

func TestRunAllPass(t *testing.T) {
	// The harness's own environment may hold a production kubeconfig and
	// Booty token; the scrubbed Env must hide them.
	t.Setenv("KUBECONFIG", "/home/tester/.kube/prod")
	t.Setenv("BOOTY_TOKEN", "prod-token")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	rs := Run(context.Background(), okProbes(), okOptions())
	if f := failed(rs); len(f) != 0 {
		t.Fatalf("failed checks: %v (%v)", f, Err(rs))
	}
	if Err(rs) != nil {
		t.Fatal("Err of all-pass results is not nil")
	}
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.Name
	}
	for _, want := range []string{"kube isolation", "memory", "disk", "tool virsh", "tool swtpm_setup", "file /dev/kvm",
		"file " + labenv.OVMFCodeSecBoot, "file " + labenv.OVMFVarsSecBoot, "sudo", "libvirt", "subnet route", "subnet libvirt network"} {
		if !slices.Contains(names, want) {
			t.Errorf("check %q did not run; ran %v", want, names)
		}
	}
}

func TestRunFailureModes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(p *Probes, o *Options)
		want   string
		msg    string
	}{
		{"kubeconfig passed in", func(_ *Probes, o *Options) {
			o.Env.Extra["KUBECONFIG"] = "/home/tester/.kube/prod"
		}, "kube isolation", "KUBECONFIG=/home/tester/.kube/prod is visible"},
		{"default kubeconfig readable", func(p *Probes, o *Options) {
			o.Env.Extra["KUBECONFIG"] = ""
			stat := p.Stat
			p.Stat = func(path string) (os.FileInfo, error) {
				if path == "/home/tester/.kube/config" {
					return fakeInfo(0o600), nil
				}
				return stat(path)
			}
		}, "kube isolation", "would read /home/tester/.kube/config"},
		{"booty variable", func(_ *Probes, o *Options) {
			o.Env.Extra["BOOTY_TOKEN"] = "s3cr3t"
		}, "kube isolation", "BOOTY_TOKEN is set"},
		{"kubernetes variable", func(_ *Probes, o *Options) {
			o.Env.Extra["KUBERNETES_SERVICE_HOST"] = "10.0.0.1"
		}, "kube isolation", "KUBERNETES_SERVICE_HOST is set"},
		{"low memory", func(p *Probes, _ *Options) {
			p.MemAvailable = func() (uint64, error) { return 21 * gib, nil }
		}, "memory", "MemAvailable is 21.0 GiB, need 22.0 GiB"},
		{"low disk", func(p *Probes, _ *Options) {
			p.FreeBytes = func(path string) (uint64, error) {
				if path != "/var/tmp/booty-lab" {
					return 0, fmt.Errorf("unexpected path %s", path)
				}
				return 99 * gib, nil
			}
		}, "disk", "99.0 GiB free for /var/tmp/booty-lab, need 100.0 GiB"},
		{"missing tool", func(p *Probes, _ *Options) {
			p.LookPath = func(file string) (string, error) {
				if file == "swtpm" {
					return "", errors.New("executable file not found in $PATH")
				}
				return "/usr/bin/" + file, nil
			}
		}, "tool swtpm", "not found"},
		{"missing secboot OVMF", func(p *Probes, _ *Options) {
			stat := p.Stat
			p.Stat = func(path string) (os.FileInfo, error) {
				if path == labenv.OVMFCodeSecBoot {
					return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
				}
				return stat(path)
			}
		}, "file " + labenv.OVMFCodeSecBoot, "install edk2-ovmf"},
		{"no /dev/kvm", func(p *Probes, _ *Options) {
			stat := p.Stat
			p.Stat = func(path string) (os.FileInfo, error) {
				if path == "/dev/kvm" {
					return fakeInfo(0o644), nil
				}
				return stat(path)
			}
		}, "file /dev/kvm", "not a character device"},
		{"sudo needs a password", func(p *Probes, _ *Options) {
			p.Sudo = func(context.Context) error { return errors.New("sudo: a password is required") }
		}, "sudo", "sudo -v"},
		{"subnet routed", func(p *Probes, _ *Options) {
			p.Routes = func() ([]netip.Prefix, error) {
				return []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("10.77.0.0/16")}, nil
			}
		}, "subnet route", "10.77.0.0/16"},
		{"libvirt network on the subnet", func(p *Probes, _ *Options) {
			p.VirshNetworks = func(context.Context) ([]string, error) { return []string{"old-lab"}, nil }
		}, "subnet libvirt network", "old-lab"},
		{"libvirt unreachable", func(p *Probes, _ *Options) {
			p.VirshNetworks = func(context.Context) ([]string, error) { return nil, errors.New("failed to connect to the hypervisor") }
		}, "libvirt", "hypervisor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, o := okProbes(), okOptions()
			tc.mutate(&p, &o)
			rs := Run(context.Background(), p, o)
			if f := failed(rs); !slices.Equal(f, []string{tc.want}) {
				t.Fatalf("failed checks = %v, want [%s]", f, tc.want)
			}
			err := Err(rs)
			if err == nil || !strings.Contains(err.Error(), tc.want+": ") || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("Err = %v, want %q and %q", err, tc.want, tc.msg)
			}
			if strings.Contains(err.Error(), "s3cr3t") {
				t.Fatal("Err leaks a variable's value")
			}
		})
	}
}

// TestRunDefaultThresholdsAreInclusive: a fresh run asks for 22 GiB
// MemAvailable and 100 GiB free (spec §4.1), and exactly that is enough. A
// full `run --fresh` uses about 70 GiB of the state volume, and the run
// guard stops every run below RunGuardMinDiskBytes (15 GiB), so the floor
// leaves a margin above the two.
func TestRunDefaultThresholdsAreInclusive(t *testing.T) {
	if DefaultMinDiskBytes != 100*gib {
		t.Errorf("DefaultMinDiskBytes = %d, want 100 GiB", DefaultMinDiskBytes)
	}
	p, o := okProbes(), okOptions()
	p.MemAvailable = func() (uint64, error) { return DefaultMinMemBytes, nil }
	p.FreeBytes = func(string) (uint64, error) { return DefaultMinDiskBytes, nil }
	if f := failed(Run(context.Background(), p, o)); len(f) != 0 {
		t.Fatalf("failed checks at exactly 22 GiB / 100 GiB: %v", f)
	}
	o.MinMemBytes = DefaultMinMemBytes + 1
	if f := failed(Run(context.Background(), p, o)); !slices.Equal(f, []string{"memory"}) {
		t.Fatalf("MinMemBytes override: failed checks = %v", f)
	}
}

// TestRunResumeDiskFloorIsInclusive: `run --from N` asks for 40 GiB free
// (spec §4.1 as amended on 2026-12-24), and exactly 40 GiB is enough.
func TestRunResumeDiskFloorIsInclusive(t *testing.T) {
	p, o := okProbes(), okOptions()
	o.MinDiskBytes = DefaultResumeMinDiskBytes
	p.FreeBytes = func(string) (uint64, error) { return 40 * gib, nil }
	if f := failed(Run(context.Background(), p, o)); len(f) != 0 {
		t.Fatalf("failed checks at exactly 40 GiB free: %v", f)
	}
	p.FreeBytes = func(string) (uint64, error) { return 40*gib - 1, nil }
	rs := Run(context.Background(), p, o)
	if f := failed(rs); !slices.Equal(f, []string{"disk"}) {
		t.Fatalf("failed checks at 40 GiB - 1 byte free = %v, want [disk]", f)
	}
	if err := Err(rs); !strings.Contains(err.Error(), "need 40.0 GiB") {
		t.Errorf("disk error = %v, want it to name the 40 GiB floor", err)
	}
}

func TestRunSkipsSubnetChecksWhenAsked(t *testing.T) {
	p, o := okProbes(), okOptions()
	p.Routes = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24")}, nil }
	p.VirshNetworks = func(context.Context) ([]string, error) { return []string{"other"}, nil }
	o.CheckSubnetFree = false
	if f := failed(Run(context.Background(), p, o)); len(f) != 0 {
		t.Fatalf("failed checks = %v", f)
	}
}

func TestParseMemAvailable(t *testing.T) {
	got, err := parseMemAvailable([]byte("MemTotal:       65536000 kB\nMemFree:         1000 kB\nMemAvailable:   27262976 kB\n"))
	if err != nil || got != 27262976*1024 {
		t.Fatalf("parseMemAvailable = %d, %v", got, err)
	}
	if _, err := parseMemAvailable([]byte("MemTotal: 1 kB\n")); err == nil {
		t.Fatal("want an error without MemAvailable")
	}
}

func TestNetworkPrefixes(t *testing.T) {
	for name, tc := range map[string]struct {
		xml  string
		want []string
	}{
		"default network": {`<network><name>default</name><bridge name='virbr0'/><ip address='192.168.122.1' netmask='255.255.255.0'><dhcp/></ip></network>`, []string{"192.168.122.0/24"}},
		"prefix and ipv6": {`<network><ip address='10.77.0.1' prefix='24'/><ip family='ipv6' address='fd00::1' prefix='64'/></network>`, []string{"10.77.0.0/24"}},
		"classful":        {`<network><ip address='10.1.2.1'/></network>`, []string{"10.0.0.0/8"}},
		"no ip":           {`<network><name>isolated</name></network>`, nil},
	} {
		got, err := networkPrefixes([]byte(tc.xml))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var gotS []string
		for _, p := range got {
			gotS = append(gotS, p.String())
		}
		if !slices.Equal(gotS, tc.want) {
			t.Errorf("%s: prefixes = %v, want %v", name, gotS, tc.want)
		}
	}
}

func TestDefaultProbesReadTheHost(t *testing.T) {
	if _, err := os.Stat("/proc/meminfo"); err != nil {
		t.Skip("no /proc on this host")
	}
	p := DefaultProbes(labenv.NewEnv(labenv.State{Root: t.TempDir()}))
	if mem, err := p.MemAvailable(); err != nil || mem == 0 {
		t.Errorf("MemAvailable = %d, %v", mem, err)
	}
	if free, err := p.FreeBytes(filepath.Join(t.TempDir(), "not", "yet")); err != nil || free == 0 {
		t.Errorf("FreeBytes of a missing dir = %d, %v", free, err)
	}
	if _, err := p.Routes(); err != nil {
		t.Errorf("Routes: %v", err)
	}
	if path, err := p.LookPath("sh"); err != nil || !filepath.IsAbs(path) {
		t.Errorf("LookPath(sh) = %q, %v", path, err)
	}
	if _, err := p.LookPath("lab-no-such-tool"); err == nil {
		t.Error("LookPath of a missing tool succeeded")
	}
}
