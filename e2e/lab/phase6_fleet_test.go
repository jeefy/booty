//go:build lab

package lab_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/fleetlab"
	"github.com/jeefy/booty/e2e/lab/infra"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/preflight"
	"github.com/jeefy/booty/e2e/lab/vm"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/platform"
)

const (
	// p6Domain is the Flight Control domain: api.<domain> and
	// agent-api.<domain> resolve to the Envoy VIP through the lab's wildcard.
	p6Domain = "fleet." + labenv.LabDomain
	// p6Fixture is the fleet manifest, relative to e2e/lab (the test's
	// working directory).
	p6Fixture = "testdata/fleet/bluefin.yaml"
	// p6RemoteDir holds the QR code on node1 until it is copied off.
	p6RemoteDir = "/root/booty-lab-p6"
	// p6Site is the site label every bundle gives its device.
	p6Site = "home"
	// p6Poll is how often the phase polls flightctl through Booty.
	p6Poll = 15 * time.Second
	// p6Console is what the console session runs; the output it waits for
	// is not in the input, so an echo cannot fake it.
	p6Console = "echo BOOTY_LAB_CONSOLE_$((6*7))\nexit\n"
	p6Marker  = "BOOTY_LAB_CONSOLE_42"
	// p6BadOrigin is the Origin of the cross-site WebSocket attempt.
	p6BadOrigin = "http://attacker.invalid"
	// p6WS1DeviceKey and p6WS2DeviceKey are the run values that hold the
	// Flight Control device names of ws1 and ws2 for later phases.
	p6WS1DeviceKey = "p6.ws1Device"
	p6WS2DeviceKey = "p6.ws2Device"
)

// p6State is what the items of phase 6 hand to later items. Enrollment
// requests and devices are named after the agent's key; a device has the
// name of the request it was approved from.
type p6State struct {
	ws1ER     string // ws1's pending request (enroll-ws1-qr)
	ws1       string // ws1's device (approve-ws1)
	ws2Denied string // ws2's denied request (deny-ws2)
	ws2       string // ws2's device (reenroll-ws2)
}

// p6Run is shared by the items of one phase 6 run. An item abandoned after
// its timeout may still run, so the state is guarded.
type p6Run struct {
	l  *labtest.Lab
	mu sync.Mutex
	s  p6State
}

func (r *p6Run) get() p6State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.s
}

func (r *p6Run) update(f func(*p6State)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(&r.s)
}

// phase6Fleet is checklist §6 (spec §5.2 row 6). Its first item is the wave
// B transition (spec §4.7). It leaves fleet bluefin on ws image
// v1 at a 100% threshold, with ws1 enrolled as the canary and ws2
// decommissioned; phases 7 and 8 build on that.
func phase6Fleet(t *testing.T, l *labtest.Lab) {
	run := &p6Run{l: l}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := l.Node1.Run(ctx, "rm -rf "+p6RemoteDir); err != nil {
			t.Logf("phase 6 cleanup: remove %s on node1: %v", p6RemoteDir, err)
		}
	})

	l.Item(t, "wave-b", 45*time.Minute, func(c *labtest.C) {
		node2 := labenv.Node2.Domain()
		state, err := vm.DomainState(c.Ctx(), l.Env, node2)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if state == vm.StateShutOff {
			c.Logf("%s is already shut off", node2)
		} else {
			out, err := l.Node1.Kubectl(c.Ctx(), "drain", labenv.Node2.Name,
				"--ignore-daemonsets", "--delete-emptydir-data", "--force", "--timeout=10m")
			c.Artifact("drain.txt", []byte(out))
			result := fmt.Sprintf("drained (%d pods evicted)", fleetlab.CountEvicted(out))
			if err != nil {
				c.Errorf("kubectl drain %s: %v", labenv.Node2.Name, err)
				result = "drain failed"
			}
			if err := vm.Shutdown(c.Ctx(), l.Env, node2, vm.ShutdownTimeout); err != nil {
				c.Fatalf("%v", err)
			}
			l.Note("wave B: %s %s and shut down; ws1 and ws2 started", labenv.Node2.Name, result)
		}
		// Spec §4.7: check the host's memory again before the wave starts.
		avail, err := preflight.DefaultProbes(l.Env).MemAvailable()
		if err != nil {
			c.Fatalf("read MemAvailable: %v", err)
		}
		if err := fleetlab.CheckWaveBMemory(avail); err != nil {
			c.Fatalf("%v", err)
		}
		c.Logf("MemAvailable %.1f GiB before ws1 and ws2 start", float64(avail)/(1<<30))
		pub, err := os.ReadFile(l.Env.State.SSHKey() + ".pub")
		if err != nil {
			c.Fatalf("read the lab's SSH key: %v", err)
		}
		for _, ws := range []labenv.Remote{l.WS1, l.WS2} {
			// A fresh ws disk makes new host keys on its first boot.
			if err := p6ForgetHost(c.Ctx(), l.Env, ws.Machine.IP); err != nil {
				c.Fatalf("forget %s's host key: %v", ws.Machine.Name, err)
			}
			// sshd refuses the image's key file for root (vm.SSHKeyCredential).
			if err := vm.SetCredential(c.Ctx(), l.Env, ws.Machine.Domain(), vm.SSHKeyCredential, strings.TrimSpace(string(pub))); err != nil {
				c.Fatalf("%v", err)
			}
			if err := vm.Start(c.Ctx(), l.Env, ws.Machine.Domain()); err != nil {
				c.Fatalf("%v", err)
			}
		}
		for _, ws := range []labenv.Remote{l.WS1, l.WS2} {
			if err := ws.WaitSSH(c.Ctx(), 15*time.Minute); err != nil {
				c.Fatalf("%s: %v", ws.Machine.Name, err)
			}
		}
	})

	l.Item(t, "fleet-enable", 40*time.Minute, func(c *labtest.C) {
		out := run.bootyctl(c, fleetlab.EnableArgs(p6Domain)...)
		if !fleetlab.HasLine(out, "Flight Control configuration updated.") {
			c.Errorf("bootyctl platform fleet printed %q, want \"Flight Control configuration updated.\"", out)
		}
		unblocked := false
		err := labenv.Eventually(c.Ctx(), 35*time.Minute, p6Poll, func(ctx context.Context) error {
			app, err := run.app(ctx)
			if err != nil {
				return err
			}
			if s := app.State(); s != "Synced/Healthy" {
				if why := fleetlab.HookDeadlock(app); why != "" && !unblocked {
					unblocked = true
					c.Errorf("F13: %s", why)
					if err := run.unblockF13(ctx, c, app); err != nil {
						return fmt.Errorf("F13 workaround: %w", err)
					}
				}
				return fmt.Errorf("argocd application flightctl is %s, want Synced/Healthy", s)
			}
			pods, err := l.Node1.Kubectl(ctx, "-n", "flightctl", "get", "pods", "-o", "json")
			if err != nil {
				return err
			}
			return fleetlab.PodsReady([]byte(pods))
		})
		if err != nil {
			c.Fatalf("Flight Control did not come up: %v", err)
		}
	})

	l.Item(t, "fleet-status-oidc", 10*time.Minute, func(c *labtest.C) {
		if _, code, err := run.api(c.Ctx(), "/api/fleet/status", ""); err != nil || code != http.StatusUnauthorized {
			c.Errorf("GET /api/fleet/status without a token: status %d, %v; want 401", code, err)
		}
		tok, id := run.token(c)
		var st fleetlab.Status
		err := labenv.Eventually(c.Ctx(), 8*time.Minute, p6Poll, func(ctx context.Context) error {
			body, code, err := run.api(ctx, "/api/fleet/status", tok)
			if err != nil {
				return err
			}
			if code != http.StatusOK {
				return fmt.Errorf("GET /api/fleet/status: status %d: %.200s", code, body)
			}
			st, err = fleetlab.CheckStatus(body, p6Domain)
			return err
		})
		if err != nil {
			c.Fatalf("Flight Control status through Booty: %v", err)
		}
		c.Logf("%s sees flightctl %s with %d devices", id.Username, st.Version, *st.Devices)
		out := run.bootyctl(c, "fleet", "devices", "list", "--json")
		if _, err := fleetlab.ParseDevices([]byte(out)); err != nil {
			c.Errorf("%v", err)
		}
	})

	l.Item(t, "fleet-home-status", 10*time.Minute, func(c *labtest.C) {
		email, okEmail := l.Get("dexAdminEmail")
		password, okPassword := l.Get("dexAdminPassword")
		if !okEmail || !okPassword {
			c.Fatalf("the Dex admin login from phase 2 (dexAdminEmail, dexAdminPassword) is not recorded")
		}
		c.Playwright("specs/fleet.spec.ts", map[string]string{
			"LAB_BOOTY_URL":    labenv.Node1Booty,
			"LAB_DEX_EMAIL":    email,
			"LAB_DEX_PASSWORD": password,
			"LAB_FLEET_API":    "https://api." + p6Domain,
		})
	})

	l.Item(t, "fleet-apply-first", 5*time.Minute, func(c *labtest.C) {
		// F1: the fleet exists before any device enrolls.
		run.apply(c, "v1", fleetlab.Threshold, "created")
		raw := run.bootyctl(c, "fleet", "fleets", "list", "--json")
		f, ok, err := fleetlab.FindFleet([]byte(raw), fleetlab.FleetName)
		switch {
		case err != nil:
			c.Fatalf("%v", err)
		case !ok:
			c.Fatalf("fleets list does not show %s", fleetlab.FleetName)
		case f.ManagedBy() != "":
			c.Errorf("fleet %s is managed by ResourceSync %s; phase 6 applies it through Booty", fleetlab.FleetName, f.ManagedBy())
		}
		run.follow(c, "rollout.jsonl", 3*time.Minute, func(rs fleet.RolloutStatus) error {
			return fleetlab.CheckPlan(rs, fleetlab.Threshold)
		})
	})

	l.Item(t, "bundle-ignition", 5*time.Minute, func(c *labtest.C) {
		// The snippet carries a client key: it is checked, never logged.
		out, err := l.Node1.Bootyctl(c.Ctx(), append([]string{"fleet", "bundle", "--format", "ignition"}, p6LabelArgs("ignition")...)...)
		if err != nil {
			c.Fatalf("bootyctl fleet bundle --format ignition: %v", err)
		}
		if err := fleetlab.CheckIgnition(out, p6Labels("ignition")); err != nil {
			c.Errorf("%v", err)
		}
	})

	l.Item(t, "enroll-ws1-qr", 20*time.Minute, func(c *labtest.C) {
		remote := p6RemoteDir + "/ws1.png"
		if _, err := l.Node1.Run(c.Ctx(), "install -d -m 0700 "+p6RemoteDir+" && rm -f "+remote); err != nil {
			c.Fatalf("%v", err)
		}
		made := time.Now()
		run.bootyctl(c, append([]string{"fleet", "bundle", "--format", "qr", "-o", remote}, p6LabelArgs("ws1")...)...)
		dir, err := os.MkdirTemp("", "booty-lab-p6-qr-")
		if err != nil {
			c.Fatalf("%v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		local := filepath.Join(dir, "ws1.png")
		if err := l.Node1.CopyFrom(c.Ctx(), remote, local); err != nil {
			c.Fatalf("%v", err)
		}
		if _, err := l.Node1.Run(c.Ctx(), "rm -f "+remote); err != nil {
			c.Errorf("remove %s on node1: %v", remote, err)
		}
		png, err := os.ReadFile(local)
		if err != nil {
			c.Fatalf("%v", err)
		}
		args, err := fleetlab.ZbarArgs(l.Versions.Get("ZBAR_IMAGE"), dir, "ws1.png")
		if err != nil {
			c.Fatalf("%v", err)
		}
		decoded, err := labenv.Output(l.Env.Command(c.Ctx(), "podman", args...))
		if err != nil {
			c.Fatalf("decode the QR code with ZBAR_IMAGE: %v", err)
		}
		link, err := fleetlab.ParseInstall(decoded)
		if err != nil {
			c.Fatalf("the QR code: %v", err)
		}
		// F10: the link is single-use and valid for 15 minutes.
		if _, err := l.WS1.Run(c.Ctx(), "curl -fsSL "+labenv.ShellQuote(link)+" | sudo sh"); err != nil {
			c.Fatalf("run the QR code's install command on ws1: %v", err)
		}
		if took := time.Since(made); took > 15*time.Minute {
			c.Errorf("the install ran %s after the bundle was made; the link is only valid for 15 minutes", took.Round(time.Second))
		}
		// The link is dead now, so the image is no longer a credential.
		c.Artifact("ws1.png", png)
		if code, err := run.status(c.Ctx(), link); err != nil || code != http.StatusNotFound {
			c.Errorf("the used install link answers status %d, %v; want 404 (single use)", code, err)
		}
		er := run.waitER(c, "ws1", 10*time.Minute)
		if er.State != "Pending" {
			c.Fatalf("ws1's enrollment request %s is %s, want Pending", er.Metadata.Name, er.State)
		}
		run.update(func(s *p6State) { s.ws1ER = er.Metadata.Name })
	})

	l.Item(t, "approve-ws1", 20*time.Minute, func(c *labtest.C) {
		name := p6Need(c, run.get().ws1ER, "ws1's enrollment request", "enroll-ws1-qr")
		out := run.bootyctl(c, "fleet", "enrollments", "approve", name, "--fleet", fleetlab.FleetName, "--ring", "canary")
		if !strings.HasPrefix(out, "approved "+name+" (labels ") {
			c.Errorf("enrollments approve printed %q, want \"approved %s (labels …)\"", out, name)
		}
		d := run.waitDevice(c, name, p6DeviceLabels("ws1", "canary"), 15*time.Minute)
		run.update(func(s *p6State) { s.ws1 = name })
		if err := l.Set(p6WS1DeviceKey, name); err != nil {
			c.Fatalf("record ws1's device: %v", err)
		}
		// F4: integrity is information only.
		if in := fleetlab.Integrity(d); len(in) > 0 {
			c.Artifact("integrity.json", in)
			c.Logf("ws1 status.integrity (information only): %s", in)
		} else {
			c.Logf("ws1 reports no status.integrity (information only)")
		}
	})

	l.Item(t, "deny-ws2", 15*time.Minute, func(c *labtest.C) {
		run.enrollShell(c, l.WS2, "ws2")
		er := run.waitER(c, "ws2", 10*time.Minute)
		name := er.Metadata.Name
		if er.State != "Pending" {
			c.Fatalf("ws2's enrollment request %s is %s, want Pending", name, er.State)
		}
		out := run.bootyctl(c, "fleet", "enrollments", "deny", name)
		if !fleetlab.HasLine(out, "denied "+name) {
			c.Errorf("enrollments deny printed %q, want \"denied %s\"", out, name)
		}
		raw := run.bootyctl(c, "fleet", "enrollments", "list", "--state", "denied", "--json")
		ers, err := fleetlab.ParseERs([]byte(raw))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if got, ok := fleetlab.FindER(ers, fleetlab.HostLabel, "ws2"); !ok || got.Metadata.Name != name || got.State != "Denied" {
			c.Errorf("enrollments list --state denied does not show %s as Denied", name)
		}
		raw = run.bootyctl(c, "fleet", "devices", "list", "--json")
		ds, err := fleetlab.ParseDevices([]byte(raw))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if _, ok := fleetlab.FindDevice(ds, name); ok {
			c.Errorf("the denied request %s became a device", name)
		}
		run.update(func(s *p6State) { s.ws2Denied = name })
	})

	l.Item(t, "reenroll-ws2", 45*time.Minute, func(c *labtest.C) {
		denied := p6Need(c, run.get().ws2Denied, "ws2's denied request", "deny-ws2")
		// A denied request is final for the agent's key. Dropping the agent's
		// state makes a new key and so a new request.
		if _, err := l.WS2.Run(c.Ctx(), "systemctl stop flightctl-agent && find /var/lib/flightctl -mindepth 1 ! -type d -delete"); err != nil {
			c.Fatalf("reset the agent on ws2: %v", err)
		}
		run.enrollShell(c, l.WS2, "ws2")
		er := run.waitER(c, "ws2", 10*time.Minute, denied)
		name := er.Metadata.Name
		out := run.bootyctl(c, "fleet", "enrollments", "approve", name, "--fleet", fleetlab.FleetName)
		if !strings.HasPrefix(out, "approved "+name+" (labels ") {
			c.Errorf("enrollments approve printed %q, want \"approved %s (labels …)\"", out, name)
		}
		run.waitDevice(c, name, p6DeviceLabels("ws2", ""), 15*time.Minute)
		run.update(func(s *p6State) { s.ws2 = name })
		if err := l.Set(p6WS2DeviceKey, name); err != nil {
			c.Fatalf("record ws2's device: %v", err)
		}
		run.follow(c, "rollout.jsonl", 25*time.Minute, func(rs fleet.RolloutStatus) error {
			return fleetlab.UpToDate(rs, 2)
		})
	})

	l.Item(t, "rollout-v2", 60*time.Minute, func(c *labtest.C) {
		run.needBoth(c)
		before := run.templateVersion(c)
		run.apply(c, "v2", fleetlab.Threshold, "replaced")
		perBatch := false
		run.follow(c, "rollout.jsonl", 55*time.Minute, func(rs fleet.RolloutStatus) error {
			if rs.TemplateVersion != before && fleetlab.PerBatch(rs) {
				perBatch = true
			}
			return fleetlab.Converged(rs, before, 2)
		})
		if !perBatch {
			c.Errorf("the rollout never showed the canary batch updated while the final batch was pending")
		}
		run.checkOS(c, l.WS1, "v2")
		run.checkOS(c, l.WS2, "v2")
	})

	l.Item(t, "v3-bad-suspends", 75*time.Minute, func(c *labtest.C) {
		run.needBoth(c)
		before := run.templateVersion(c)
		run.apply(c, "v3-bad", fleetlab.Threshold, "replaced")
		rs := run.follow(c, "rollout.jsonl", 70*time.Minute, func(rs fleet.RolloutStatus) error {
			return fleetlab.Suspended(rs, before)
		})
		c.Logf("suspended: %s", fleetlab.Summary(rs))
		// ws2 is in the final batch: the suspended rollout must not reach it.
		run.checkOS(c, l.WS2, "v2")
		if rel, err := l.WS1.Run(c.Ctx(), "cat "+fleetlab.ReleaseFile); err == nil {
			c.Logf("ws1 (canary) runs %s after v3-bad", strings.TrimSpace(rel))
		}
	})

	l.Item(t, "resume", 75*time.Minute, func(c *labtest.C) {
		run.needBoth(c)
		rs, err := run.rollout(c.Ctx())
		if err != nil {
			c.Fatalf("%v", err)
		}
		if err := fleetlab.Suspended(rs, ""); err != nil {
			c.Skipf("needs the suspended rollout from item v3-bad-suspends: %v", err)
		}
		tv := rs.TemplateVersion
		out := run.bootyctl(c, "fleet", "fleets", "resume", fleetlab.FleetName, "--confirm", fleetlab.FleetName)
		if !fleetlab.HasLine(out, "resumed "+fleetlab.FleetName) {
			c.Errorf("fleets resume printed %q, want \"resumed %s\"", out, fleetlab.FleetName)
		}
		run.follow(c, "rollout.jsonl", 70*time.Minute, func(rs fleet.RolloutStatus) error {
			if rs.TemplateVersion != tv {
				return fmt.Errorf("the template version changed from %s to %s", tv, rs.TemplateVersion)
			}
			if !fleetlab.Finished(rs) {
				return fmt.Errorf("the rollout has not finished: %s", fleetlab.Summary(rs))
			}
			return nil
		})
	})

	l.Item(t, "rollback-v1", 75*time.Minute, func(c *labtest.C) {
		run.needBoth(c)
		before := run.templateVersion(c)
		out := run.bootyctl(c, "fleet", "fleets", "versions", fleetlab.FleetName)
		c.Artifact("versions.txt", []byte(out))
		rows, err := fleetlab.ParseVersions(out)
		if err != nil {
			c.Fatalf("%v", err)
		}
		to, err := fleetlab.RollbackTarget(rows, infra.WSImage("v1"), before)
		if err != nil {
			c.Fatalf("%v", err)
		}
		out = run.bootyctl(c, "fleet", "fleets", "rollback", fleetlab.FleetName, "--to", to, "--confirm", fleetlab.FleetName)
		if !fleetlab.HasLine(out, "rolled back "+fleetlab.FleetName) {
			c.Errorf("fleets rollback printed %q, want \"rolled back %s\"", out, fleetlab.FleetName)
		}
		run.follow(c, "rollout.jsonl", 50*time.Minute, func(rs fleet.RolloutStatus) error {
			return fleetlab.Converged(rs, before, 2)
		})
		run.checkOS(c, l.WS1, "v1")
		run.checkOS(c, l.WS2, "v1")

		// resume lowered the fleet threshold. Restore the fixture's, so a
		// failing canary stops later rollouts again.
		run.apply(c, "v1", fleetlab.Threshold, "replaced")
		raw := run.bootyctl(c, "fleet", "fleets", "list", "--json")
		f, ok, err := fleetlab.FindFleet([]byte(raw), fleetlab.FleetName)
		switch {
		case err != nil:
			c.Fatalf("%v", err)
		case !ok || f.Spec.RolloutPolicy == nil || f.Spec.RolloutPolicy.SuccessThreshold != fleetlab.Threshold:
			c.Errorf("fleet %s did not get its %s successThreshold back", fleetlab.FleetName, fleetlab.Threshold)
		}
		run.follow(c, "restore.jsonl", 20*time.Minute, func(rs fleet.RolloutStatus) error {
			return fleetlab.Converged(rs, "", 2)
		})
	})

	l.Item(t, "rendered-resume", 5*time.Minute, func(c *labtest.C) {
		ws1 := p6Need(c, run.get().ws1, "ws1's device", "approve-ws1")
		out := run.bootyctl(c, "fleet", "devices", "rendered", ws1, "--json")
		c.Artifact("rendered.json", []byte(out))
		r, err := fleetlab.ParseRendered([]byte(out))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if drift := r.Drift(fleetlab.FleetName); len(drift) > 0 {
			c.Errorf("devices rendered %s does not match the fleet template: %s", ws1, strings.Join(drift, "; "))
		}
		out = run.bootyctl(c, "fleet", "devices", "resume", ws1)
		if !fleetlab.HasLine(out, ws1+": resumed 0 device(s)") {
			c.Errorf("devices resume printed %q, want \"%s: resumed 0 device(s)\"", out, ws1)
		}
	})

	l.Item(t, "console", 10*time.Minute, func(c *labtest.C) {
		ws1 := p6Need(c, run.get().ws1, "ws1's device", "approve-ws1")
		reason := "booty lab phase 6 at " + time.Now().UTC().Format(time.RFC3339)
		var out string
		err := labenv.Eventually(c.Ctx(), 8*time.Minute, 30*time.Second, func(ctx context.Context) error {
			o, err := run.bootyctlIn(ctx, p6Console, "fleet", "console", ws1, "--reason", reason, "--notty")
			if err != nil {
				return err
			}
			if !strings.Contains(o, p6Marker) {
				return fmt.Errorf("the console printed %q, want %s", o, p6Marker)
			}
			out = o
			return nil
		})
		if err != nil {
			c.Fatalf("bootyctl fleet console %s: %v", ws1, err)
		}
		c.Artifact("console.txt", []byte(out))
		tok, id := run.token(c)
		route := fleetlab.ConsoleRoute(ws1)
		es := run.audit(c, tok, url.Values{"route": {route}, "since": {"30m"}})
		if e, ok := fleetlab.ConsoleStart(es, id.Username, route, reason); ok {
			c.Logf("audited: %s opened console session %s on %s: %q", e.User, e.Session, ws1, e.Reason)
		} else {
			c.Errorf("the audit log has no console.start by %s on %s with reason %q", id.Username, route, reason)
		}
	})

	l.Item(t, "console-cross-origin", 5*time.Minute, func(c *labtest.C) {
		ws1 := p6Need(c, run.get().ws1, "ws1's device", "approve-ws1")
		tok, id := run.token(c)
		req, err := fleetlab.ConsoleUpgrade(c.Ctx(), labenv.Node1Booty, ws1, "booty lab cross-origin check", tok, p6BadOrigin)
		if err != nil {
			c.Fatalf("%v", err)
		}
		resp, err := l.HTTP().Do(req)
		if err != nil {
			c.Fatalf("WebSocket upgrade with Origin %s: %v", p6BadOrigin, err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "cross-origin WebSocket refused") {
			c.Errorf("WebSocket upgrade with Origin %s: status %d %.200q; want 403 cross-origin WebSocket refused", p6BadOrigin, resp.StatusCode, body)
		}
		route := fleetlab.ConsoleRoute(ws1)
		es := run.audit(c, tok, url.Values{"route": {route}, "result": {"denied"}, "since": {"10m"}})
		if _, ok := fleetlab.CrossOriginDenied(es, id.Username, route); !ok {
			c.Errorf("the audit log has no denied GET %s by %s", route, id.Username)
		}
	})

	l.Item(t, "decommission-ws2", 15*time.Minute, func(c *labtest.C) {
		s := run.get()
		ws1 := p6Need(c, s.ws1, "ws1's device", "approve-ws1")
		ws2 := p6Need(c, s.ws2, "ws2's device", "reenroll-ws2")
		// DESTRUCTIVE: ws2 leaves for good. ws1 stays for phases 7 and 8.
		out := run.bootyctl(c, "fleet", "devices", "decommission", ws2, "--confirm", ws2)
		if !fleetlab.HasLine(out, ws2+": decommission (Unenroll) requested") {
			c.Errorf("devices decommission printed %q, want \"%s: decommission (Unenroll) requested\"", out, ws2)
		}
		err := labenv.Eventually(c.Ctx(), 12*time.Minute, p6Poll, func(ctx context.Context) error {
			raw, err := l.Node1.Bootyctl(ctx, "fleet", "devices", "list", "--json")
			if err != nil {
				return err
			}
			ds, err := fleetlab.ParseDevices([]byte(raw))
			if err != nil {
				return err
			}
			if d, ok := fleetlab.FindDevice(ds, ws1); !ok || fleetlab.Decommissioned(d) {
				return errors.New("ws1 is gone or decommissioned")
			}
			if d, ok := fleetlab.FindDevice(ds, ws2); ok && !fleetlab.Decommissioned(d) {
				lifecycle := "unknown"
				if d.Status != nil {
					lifecycle = d.Status.Lifecycle.Status
				}
				return fmt.Errorf("ws2 (%s) is still %s", ws2, lifecycle)
			}
			return nil
		})
		if err != nil {
			c.Fatalf("decommission %s: %v", ws2, err)
		}
	})
}

// bootyctl runs bootyctl on node1 as the admin phase 2 logged in and ends
// the item on an error. The error carries bootyctl's stderr, never stdout.
func (r *p6Run) bootyctl(c *labtest.C, args ...string) string {
	out, err := r.l.Node1.Bootyctl(c.Ctx(), args...)
	if err != nil {
		c.Fatalf("bootyctl %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// bootyctlIn is Remote.Bootyctl with stdin.
func (r *p6Run) bootyctlIn(ctx context.Context, stdin string, args ...string) (string, error) {
	argv := append([]string{labenv.RemoteBootyctl, "--server", labenv.Node1Booty}, args...)
	cmd := r.l.Node1.Command(ctx, "BOOTY_TOKEN_CACHE="+labenv.ShellQuote(labenv.RemoteTokenCache)+" "+labenv.ShellQuote(argv...))
	cmd.Stdin = strings.NewReader(stdin)
	return labenv.Output(cmd)
}

// apply sends the fixture with ws image tag and threshold through `fleets
// apply -f -` and checks that bootyctl printed "<verb> bluefin".
func (r *p6Run) apply(c *labtest.C, tag, threshold, verb string) {
	f, err := fleetlab.LoadFleet(p6Fixture)
	if err != nil {
		c.Fatalf("%v", err)
	}
	m, err := fleetlab.Manifest(f, infra.WSImage(tag), threshold)
	if err != nil {
		c.Fatalf("%v", err)
	}
	out, err := r.bootyctlIn(c.Ctx(), string(m), "fleet", "fleets", "apply", "-f", "-")
	if err != nil {
		c.Fatalf("fleets apply %s (%s, %s): %v", fleetlab.FleetName, tag, threshold, err)
	}
	if !fleetlab.HasLine(out, verb+" "+fleetlab.FleetName) {
		c.Fatalf("fleets apply printed %q, want a line \"%s %s\"", out, verb, fleetlab.FleetName)
	}
}

// app reads the flightctl Argo CD Application.
func (r *p6Run) app(ctx context.Context) (fleetlab.App, error) {
	raw, err := r.l.Node1.Kubectl(ctx, "-n", "argocd", "get", "applications.argoproj.io", "flightctl", "-o", "json")
	if err != nil {
		return fleetlab.App{}, err
	}
	return fleetlab.ParseApp([]byte(raw))
}

// patchApp merge-patches the flightctl Application.
func (r *p6Run) patchApp(ctx context.Context, patch string) error {
	_, err := r.l.Node1.Kubectl(ctx, "-n", "argocd", "patch", "applications.argoproj.io", "flightctl", "--type", "merge", "-p", patch)
	return err
}

// unblockF13 gets Flight Control past F13 (see fleetlab/argo.go) so that
// the rest of phase 6 can run. stuck is the Application waiting for the
// dry-run hook. It ends that sync, syncs once without hooks (which creates
// the ServiceAccounts, the database and the Deployments), makes the CA
// bundle the PostSync hook would, then syncs again with hooks: the dry
// run, the encryption key and, once the Deployments are healthy, the CA
// bundle Job now run. The caller waits for Synced/Healthy.
func (r *p6Run) unblockF13(ctx context.Context, c *labtest.C, stuck fleetlab.App) error {
	if err := r.patchApp(ctx, fleetlab.TerminatePatch); err != nil {
		return fmt.Errorf("terminate the stuck sync: %w", err)
	}
	a := stuck
	err := labenv.Eventually(ctx, 2*time.Minute, 5*time.Second, func(ctx context.Context) error {
		var err error
		if a, err = r.app(ctx); err != nil {
			return err
		}
		if a.Busy() {
			return fmt.Errorf("the sync is still %s: %s", a.OpPhase, a.OpMessage)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("terminate the stuck sync: %w", err)
	}
	c.Logf("F13 workaround: the stuck sync ended (%s: %s)", a.OpPhase, a.OpMessage)
	if a, err = r.syncApp(ctx, a.OpStarted, "apply", 10*time.Minute); err != nil {
		return err
	}
	c.Logf("F13 workaround: synced without hooks (%s: %s); now %s", a.OpPhase, a.OpMessage, a.State())
	if err := r.caBundle(ctx, c); err != nil {
		return err
	}
	if a, err = r.syncApp(ctx, a.OpStarted, "hook", 20*time.Minute); err != nil {
		return err
	}
	c.Logf("F13 workaround: synced with hooks (%s: %s); now %s", a.OpPhase, a.OpMessage, a.State())
	return nil
}

// syncApp starts a lab sync of the flightctl Application with strategy
// and waits until it has finished, whatever its result. after is when the
// operation before it started.
func (r *p6Run) syncApp(ctx context.Context, after time.Time, strategy string, timeout time.Duration) (fleetlab.App, error) {
	patch, err := fleetlab.SyncPatch(strategy)
	if err != nil {
		return fleetlab.App{}, err
	}
	if err := r.patchApp(ctx, patch); err != nil {
		return fleetlab.App{}, fmt.Errorf("start the %s sync: %w", strategy, err)
	}
	var a fleetlab.App
	err = labenv.Eventually(ctx, timeout, 5*time.Second, func(ctx context.Context) error {
		var err error
		if a, err = r.app(ctx); err != nil {
			return err
		}
		if !a.Ran(strategy, after) {
			return fmt.Errorf("the %s sync has not finished: %s %s", strategy, a.OpPhase, a.OpMessage)
		}
		return nil
	})
	if err != nil {
		return a, fmt.Errorf("the %s sync: %w", strategy, err)
	}
	return a, nil
}

// caBundle makes Secret flightctl/flightctl-ca-bundle from cert-manager's
// CA certificates, as the chart's PostSync hook does, unless it exists.
func (r *p6Run) caBundle(ctx context.Context, c *labtest.C) error {
	if _, err := r.l.Node1.Kubectl(ctx, "-n", "flightctl", "get", "secret", fleetlab.CABundleSecret, "-o", "name"); err == nil {
		c.Logf("F13 workaround: Secret flightctl/%s exists", fleetlab.CABundleSecret)
		return nil
	}
	var m []byte
	err := labenv.Eventually(ctx, 5*time.Minute, 5*time.Second, func(ctx context.Context) error {
		var crt [2]string
		for i, name := range []string{fleetlab.CASecret, fleetlab.SignerSecret} {
			out, err := r.l.Node1.Kubectl(ctx, "-n", "flightctl", "get", "secret", name, "-o", `jsonpath={.data.tls\.crt}`)
			if err != nil {
				return err
			}
			crt[i] = out
		}
		var err error
		m, err = fleetlab.CABundle("flightctl", crt[0], crt[1])
		return err
	})
	if err != nil {
		return fmt.Errorf("cert-manager's CA certificates: %w", err)
	}
	cmd := r.l.Node1.Command(ctx, labenv.ShellQuote(platform.VarLib.K0sBin(), "kubectl", "apply", "-f", "-"))
	cmd.Stdin = bytes.NewReader(m)
	if _, err := labenv.Output(cmd); err != nil {
		return fmt.Errorf("create Secret flightctl/%s: %w", fleetlab.CABundleSecret, err)
	}
	c.Logf("F13 workaround: made Secret flightctl/%s from %s and %s, as the chart's PostSync hook would", fleetlab.CABundleSecret, fleetlab.CASecret, fleetlab.SignerSecret)
	return nil
}

// rollout reads `fleets rollout bluefin --json`.
func (r *p6Run) rollout(ctx context.Context) (fleet.RolloutStatus, error) {
	out, err := r.l.Node1.Bootyctl(ctx, "fleet", "fleets", "rollout", fleetlab.FleetName, "--json")
	if err != nil {
		return fleet.RolloutStatus{}, err
	}
	return fleetlab.ParseRollout([]byte(out))
}

// templateVersion is the fleet's current template version.
func (r *p6Run) templateVersion(c *labtest.C) string {
	rs, err := r.rollout(c.Ctx())
	if err != nil {
		c.Fatalf("%v", err)
	}
	return rs.TemplateVersion
}

// follow polls the rollout until done accepts it. It logs every change,
// keeps each distinct status as a JSON line in the artifact name and ends
// the item on timeout.
func (r *p6Run) follow(c *labtest.C, name string, timeout time.Duration, done func(fleet.RolloutStatus) error) fleet.RolloutStatus {
	var (
		log  bytes.Buffer
		last fleet.RolloutStatus
		prev string
	)
	err := labenv.Eventually(c.Ctx(), timeout, p6Poll, func(ctx context.Context) error {
		out, err := r.l.Node1.Bootyctl(ctx, "fleet", "fleets", "rollout", fleetlab.FleetName, "--json")
		if err != nil {
			return err
		}
		rs, err := fleetlab.ParseRollout([]byte(out))
		if err != nil {
			return err
		}
		last = rs
		if s := fleetlab.Summary(rs); s != prev {
			prev = s
			c.Logf("rollout: %s", s)
			log.WriteString(strings.TrimSpace(out) + "\n")
		}
		return done(rs)
	})
	if log.Len() > 0 {
		c.Artifact(name, log.Bytes())
	}
	if err != nil {
		c.Fatalf("rollout of %s: %v", fleetlab.FleetName, err)
	}
	return last
}

// token checks the admin's bootyctl login on node1 and returns its ID
// token for direct API calls, with the identity Booty sees. whoami
// refreshes a token about to expire. The token is never logged.
func (r *p6Run) token(c *labtest.C) (string, auth.Identity) {
	if _, err := r.l.Node1.Bootyctl(c.Ctx(), "whoami"); err != nil {
		c.Fatalf("bootyctl whoami on node1 (phase 2 logs node1 in as the admin): %v", err)
	}
	cache, err := r.l.Node1.Run(c.Ctx(), "cat "+labenv.RemoteTokenCache)
	if err != nil {
		c.Fatalf("read the bootyctl token cache on node1: %v", err)
	}
	tok, err := fleetlab.BearerToken([]byte(cache), labenv.Node1Booty, time.Now(), 30*time.Second)
	if err != nil {
		c.Fatalf("%v", err)
	}
	body, code, err := r.api(c.Ctx(), "/auth/me", tok)
	if err != nil || code != http.StatusOK {
		c.Fatalf("GET /auth/me: status %d, %v", code, err)
	}
	id, err := fleetlab.CheckMe(body, auth.RoleAdmin)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return tok, id
}

// api GETs path on the lab Booty, with token as bearer unless it is "".
func (r *p6Run) api(ctx context.Context, path, token string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, labenv.Node1Booty+path, nil)
	if err != nil {
		return nil, 0, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := r.l.HTTP().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return body, resp.StatusCode, err
}

// status GETs link and returns the status code without reading the body.
func (r *p6Run) status(ctx context.Context, link string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return 0, err
	}
	resp, err := r.l.HTTP().Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// audit reads GET /auth/audit (admin) with query q.
func (r *p6Run) audit(c *labtest.C, token string, q url.Values) []auth.AuditEntry {
	body, code, err := r.api(c.Ctx(), "/auth/audit?"+q.Encode(), token)
	if err != nil || code != http.StatusOK {
		c.Fatalf("GET /auth/audit: status %d, %v: %.200s", code, err, body)
	}
	es, err := fleetlab.ParseAudit(body)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return es
}

// waitER waits for the newest enrollment request whose agent asked for
// lab-host=host, ignoring the requests in skip.
func (r *p6Run) waitER(c *labtest.C, host string, timeout time.Duration, skip ...string) fleetlab.ER {
	var er fleetlab.ER
	err := labenv.Eventually(c.Ctx(), timeout, p6Poll, func(ctx context.Context) error {
		out, err := r.l.Node1.Bootyctl(ctx, "fleet", "enrollments", "list", "--state", "all", "--json")
		if err != nil {
			return err
		}
		ers, err := fleetlab.ParseERs([]byte(out))
		if err != nil {
			return err
		}
		var ok bool
		if er, ok = fleetlab.FindER(ers, fleetlab.HostLabel, host, skip...); !ok {
			return fmt.Errorf("no new enrollment request with %s=%s", fleetlab.HostLabel, host)
		}
		return nil
	})
	if err != nil {
		c.Fatalf("%s's agent did not ask to enroll: %v", host, err)
	}
	c.Logf("%s asked to enroll as %s (%s)", host, er.Metadata.Name, er.State)
	return er
}

// waitDevice waits until device name has labels and belongs to the fleet.
func (r *p6Run) waitDevice(c *labtest.C, name string, labels map[string]string, timeout time.Duration) fleet.Device {
	var d fleet.Device
	err := labenv.Eventually(c.Ctx(), timeout, p6Poll, func(ctx context.Context) error {
		out, err := r.l.Node1.Bootyctl(ctx, "fleet", "devices", "list", "--json")
		if err != nil {
			return err
		}
		ds, err := fleetlab.ParseDevices([]byte(out))
		if err != nil {
			return err
		}
		var ok bool
		if d, ok = fleetlab.FindDevice(ds, name); !ok {
			return fmt.Errorf("no device %s", name)
		}
		if miss := fleetlab.MissingLabels(d, labels); len(miss) > 0 {
			return fmt.Errorf("device %s lacks the labels %s", name, strings.Join(miss, ", "))
		}
		if want := "Fleet/" + fleetlab.FleetName; d.Metadata.Owner != want {
			return fmt.Errorf("device %s is owned by %q, want %s", name, d.Metadata.Owner, want)
		}
		return nil
	})
	if err != nil {
		c.Fatalf("%v", err)
	}
	return d
}

// enrollShell makes a shell bundle for host on node1 and runs it on ws.
// The bundle carries a client key: it is checked and piped on, never
// logged.
func (r *p6Run) enrollShell(c *labtest.C, ws labenv.Remote, host string) {
	out, err := r.l.Node1.Bootyctl(c.Ctx(), append([]string{"fleet", "bundle", "--format", "shell"}, p6LabelArgs(host)...)...)
	if err != nil {
		c.Fatalf("bootyctl fleet bundle --format shell: %v", err)
	}
	if err := fleetlab.CheckShell(out, p6Labels(host)); err != nil {
		c.Fatalf("%v", err)
	}
	cmd := ws.Command(c.Ctx(), "bash -s")
	cmd.Stdin = strings.NewReader(out)
	if _, err := labenv.Output(cmd); err != nil {
		c.Fatalf("run the shell bundle on %s: %v", ws.Machine.Name, err)
	}
}

// checkOS checks that ws booted ws image tag: bootc's booted image and the
// release file the image carries.
func (r *p6Run) checkOS(c *labtest.C, ws labenv.Remote, tag string) {
	raw, err := ws.Run(c.Ctx(), "bootc status --format=json")
	if err != nil {
		c.Errorf("%s: bootc status: %v", ws.Machine.Name, err)
		return
	}
	c.Artifact("bootc-"+ws.Machine.Name+".json", []byte(raw))
	b, err := fleetlab.ParseBootc([]byte(raw))
	if err != nil {
		c.Errorf("%s: %v", ws.Machine.Name, err)
		return
	}
	release, err := ws.Run(c.Ctx(), "cat "+fleetlab.ReleaseFile)
	if err != nil {
		c.Errorf("%s: %v", ws.Machine.Name, err)
		return
	}
	if err := fleetlab.CheckBooted(b, release, infra.WSRepository, tag); err != nil {
		c.Errorf("%s: %v", ws.Machine.Name, err)
	}
}

// needBoth skips the item unless ws1 and ws2 are devices of the fleet.
func (r *p6Run) needBoth(c *labtest.C) {
	s := r.get()
	p6Need(c, s.ws1, "ws1's device", "approve-ws1")
	p6Need(c, s.ws2, "ws2's device", "reenroll-ws2")
}

// p6Need returns v, or skips the item when the earlier item did not record
// it.
func p6Need(c *labtest.C, v, what, item string) string {
	if v == "" {
		c.Skipf("needs %s from item %s", what, item)
	}
	return v
}

// p6Labels are the default labels the bundle for host gives its device.
func p6Labels(host string) map[string]string {
	return map[string]string{"site": p6Site, fleetlab.HostLabel: host}
}

// p6LabelArgs are p6Labels as bootyctl -l flags.
func p6LabelArgs(host string) []string {
	return []string{"-l", "site=" + p6Site, "-l", fleetlab.HostLabel + "=" + host}
}

// p6DeviceLabels are the labels of host's device after `enrollments approve
// --fleet bluefin [--ring ring]`: the bundle's, the fleet's selector and
// the ring.
func p6DeviceLabels(host, ring string) map[string]string {
	want := p6Labels(host)
	want["fleet"] = fleetlab.FleetName
	if ring != "" {
		want["ring"] = ring
	}
	return want
}

// p6ForgetHost drops ip from the lab's known_hosts.
func p6ForgetHost(ctx context.Context, env labenv.Env, ip string) error {
	if _, err := os.Stat(env.State.KnownHosts()); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	_, err := labenv.Output(env.Command(ctx, "ssh-keygen", "-R", ip, "-f", env.State.KnownHosts()))
	return err
}
