//go:build lab

package lab_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/telemetrylab"
	"github.com/jeefy/booty/e2e/lab/vm"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/platform"
)

const (
	// p7Fleet is the fleet phase 6 creates with `fleets apply` and enrolls
	// ws1 in.
	p7Fleet = "bluefin"
	// p7PromtoolDir holds the promtool unit tests and the rule file they
	// were written for (relative to e2e/lab, the test's working directory).
	p7PromtoolDir = "testdata/promtool"
)

// phase7Telemetry turns on workstation telemetry and follows ws1's metrics
// from its OTel collector through the flightctl telemetry gateway into
// Prometheus, `bootyctl fleet health` and the web device panel. It fires
// WorkstationHot live from a node_exporter textfile and resolves it, and
// runs promtool on the rules whose for-durations are too long to wait for.
func phase7Telemetry(t *testing.T, l *labtest.Lab) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := l.WS1.Run(ctx, "rm -f "+labenv.ShellQuote(telemetrylab.HotFile)); err != nil {
			t.Logf("phase 7 cleanup: remove %s on ws1: %v", telemetrylab.HotFile, err)
		}
	})

	l.Item(t, "ws1-node-exporter", 2*time.Minute, func(c *labtest.C) {
		out, err := l.WS1.Run(c.Ctx(), "curl -fsS --max-time 10 "+telemetrylab.NodeExporterURL)
		if err != nil {
			c.Fatalf("node_exporter on ws1 at %s (F11: the ws image must run it): %v", telemetrylab.NodeExporterURL, err)
		}
		c.Artifact("node-exporter.txt", []byte(out))
		if err := telemetrylab.CheckNodeExporter(out); err != nil {
			c.Errorf("ws1 node_exporter (F11): %v", err)
		}
		dir := labenv.ShellQuote(telemetrylab.TextfileDir)
		if _, err := l.WS1.Run(c.Ctx(), "test -d "+dir+" && test -w "+dir); err != nil {
			c.Errorf("textfile collector directory %s on ws1 (F11): %v", telemetrylab.TextfileDir, err)
		}
	})

	l.Item(t, "enable-telemetry", 30*time.Minute, func(c *labtest.C) {
		p7DropGoneNode(c, labenv.Node2)
		out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "fleet", "--telemetry")
		if err != nil {
			c.Fatalf("bootyctl platform fleet --telemetry: %v\n%s", err, out)
		}
		if !strings.Contains(out, "Flight Control configuration updated.") {
			c.Errorf("bootyctl platform fleet --telemetry printed %q, want \"Flight Control configuration updated.\"", out)
		}
		// Booty only commits the telemetry files to Git. Argo CD notices the
		// commit when it next polls Git, about every 3 minutes per app, and
		// until then the app is Synced at the previous commit, so
		// p1WaitApps alone can pass before the objects exist. Wait for the
		// objects first, and for the gateway's Deployment to carry the
		// forward env: its Service exists before telemetry is on, so only
		// the env proves that the flightctl app synced the telemetry commit.
		// They and the apps share the item's 20 minutes for Argo CD, and the
		// apps get at least 5.
		deadline := time.Now().Add(20 * time.Minute)
		err = labenv.Eventually(c.Ctx(), 20*time.Minute, p1Poll, func(ctx context.Context) error {
			var missing []error
			for _, obj := range [][]string{
				{"-n", telemetrylab.RuleNamespace, "get", "prometheusrules.monitoring.coreos.com", telemetrylab.RuleName, "-o", "name"},
				{"-n", "flightctl", "get", "tlsroutes.gateway.networking.k8s.io", "flightctl-telemetry", "-o", "name"},
			} {
				if _, err := l.Node1.Kubectl(ctx, obj...); err != nil {
					missing = append(missing, err)
				}
			}
			fwd, err := l.Node1.Kubectl(ctx, "-n", platform.FleetNamespace, "get", "deploy", telemetrylab.TelemetryGateway,
				"-o", "jsonpath={.spec.template.spec.containers[*].env[?(@.name==\""+platform.TelemetryForwardEnv+"\")].value}")
			switch {
			case err != nil:
				missing = append(missing, err)
			case strings.TrimSpace(fwd) != platform.TelemetryCollectorOTLP:
				missing = append(missing, fmt.Errorf("deployment %s/%s has %s=%q, want %q",
					platform.FleetNamespace, telemetrylab.TelemetryGateway, platform.TelemetryForwardEnv, strings.TrimSpace(fwd), platform.TelemetryCollectorOTLP))
			}
			return errors.Join(missing...)
		})
		if err != nil {
			c.Errorf("not every telemetry object exists: %v", err)
		}
		p1WaitApps(c, max(time.Until(deadline), 5*time.Minute), "flightctl", "fleet-telemetry", "monitoring", "envoy-gateway")
	})

	l.Item(t, "promtool-rules", 10*time.Minute, func(c *labtest.C) {
		raw, err := l.Node1.Kubectl(c.Ctx(), "-n", telemetrylab.RuleNamespace, "get",
			"prometheusrules.monitoring.coreos.com", telemetrylab.RuleName, "-o", "json")
		if err != nil {
			c.Fatalf("%v", err)
		}
		rules, err := telemetrylab.RuleFile([]byte(raw))
		if err != nil {
			c.Fatalf("%v", err)
		}
		c.Artifact(telemetrylab.RuleFileName, rules)
		golden, err := os.ReadFile(filepath.Join(p7PromtoolDir, telemetrylab.RuleFileName))
		if err != nil {
			c.Fatalf("%v", err)
		}
		if !bytes.Equal(rules, golden) {
			c.Errorf("the live %s differs from %s/%s, which the promtool tests were written for; see the %s artifact",
				telemetrylab.RuleName, p7PromtoolDir, telemetrylab.RuleFileName, telemetrylab.RuleFileName)
		}
		tests, err := telemetrylab.LoadPromtoolTests(p7PromtoolDir)
		if err != nil {
			c.Fatalf("%v", err)
		}
		if err := telemetrylab.CheckCoverage(rules, tests); err != nil {
			c.Errorf("the promtool tests do not cover the live rules: %v", err)
		}

		dir, err := os.MkdirTemp("", "booty-lab-promtool-")
		if err != nil {
			c.Fatalf("%v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		files := slices.Sorted(maps.Keys(tests))
		if err := os.WriteFile(filepath.Join(dir, telemetrylab.RuleFileName), rules, 0o644); err != nil {
			c.Fatalf("%v", err)
		}
		for _, name := range files {
			data, err := os.ReadFile(filepath.Join(p7PromtoolDir, name))
			if err != nil {
				c.Fatalf("%v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
				c.Fatalf("%v", err)
			}
		}
		args := telemetrylab.PromtoolArgs(dir, l.Versions.Get("PROMTOOL_IMAGE"), files...)
		out, err := l.Env.Command(c.Ctx(), "podman", args...).CombinedOutput()
		c.Artifact("promtool.txt", out)
		if err != nil {
			c.Errorf("promtool test rules on the live %s: %v\n%s", telemetrylab.RuleName, err, out)
		}
	})

	l.Item(t, "fleet-telemetry", 20*time.Minute, func(c *labtest.C) {
		want, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "telemetry")
		if err != nil {
			c.Fatalf("bootyctl fleet telemetry: %v", err)
		}
		// Port 443: homelab-gateway's fleet-tls listener (F20).
		endpoint := "telemetry.fleet." + labenv.LabDomain + ":443"
		if got, err := telemetrylab.OTLPEndpoint(want); err != nil {
			c.Errorf("bootyctl fleet telemetry: no OTLP endpoint: %v\n%s", err, want)
		} else if got != endpoint {
			c.Errorf("bootyctl fleet telemetry sends to %q, want %s:\n%s", got, endpoint, want)
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "telemetry", p7Fleet)
		if err != nil {
			c.Fatalf("bootyctl fleet telemetry %s: %v\n%s", p7Fleet, err, out)
		}
		if lines := strings.Split(strings.TrimSpace(out), "\n"); lines[len(lines)-1] != "updated "+p7Fleet {
			c.Errorf("bootyctl fleet telemetry %s printed %q, want it to end with \"updated %s\"", p7Fleet, out, p7Fleet)
		}
		err = labenv.Eventually(c.Ctx(), 15*time.Minute, 15*time.Second, func(ctx context.Context) error {
			got, err := l.WS1.Run(ctx, "cat "+labenv.ShellQuote(telemetrylab.OTelConfigPath))
			if err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("%s on ws1 is not the config `bootyctl fleet telemetry` prints", telemetrylab.OTelConfigPath)
			}
			return nil
		})
		if err != nil {
			c.Fatalf("the %s rollout did not reach ws1: %v", p7Fleet, err)
		}
	})

	l.Item(t, "otel-cert", 15*time.Minute, func(c *labtest.C) {
		files := labenv.ShellQuote(telemetrylab.OTelCertFile, telemetrylab.OTelKeyFile, telemetrylab.OTelCAFile)
		dev := p7Device(c)
		issued := func(ctx context.Context) error {
			if _, err := l.WS1.Run(ctx, "for f in "+files+`; do test -s "$f" || { echo "missing $f" >&2; exit 1; }; done`); err != nil {
				return fmt.Errorf("the flightctl agent has not issued the otel certificate: %w", err)
			}
			return nil
		}
		// The agent reads certs.d only at start, on SIGHUP and hourly; the
		// provider's afterupdating hook sends the SIGHUP.
		if err := labenv.Eventually(c.Ctx(), 10*time.Minute, 10*time.Second, issued); err != nil {
			c.Fatalf("%v (the provider's hook %s should have reloaded the agent)", err, fleet.OTelReloadHookPath)
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "devices", "get", dev)
		if err != nil {
			c.Fatalf("ws1's device %s: %v", dev, err)
		}
		c.Artifact("device.yaml", []byte(out))
		c.Logf("ws1 is device %s", dev)
	})

	l.Item(t, "otlp-in-prometheus", 25*time.Minute, func(c *labtest.C) {
		dev := p7Device(c)
		p7GatewayForward(c)
		if err := p7WaitSeries(c, 15*time.Minute,
			fmt.Sprintf(`system_uptime_seconds{device_id=%q}`, dev),
			fmt.Sprintf(`booty:workstation_last_report_timestamp{device_id=%q}`, dev),
			fmt.Sprintf(`system_cpu_utilization_ratio{device_id=%q,state="idle"}`, dev),
			fmt.Sprintf(`system_memory_utilization_ratio{device_id=%q,state="used"}`, dev),
			fmt.Sprintf(`system_filesystem_utilization_ratio{device_id=%q,mountpoint=~"/|/var|/sysroot"}`, dev),
		); err != nil {
			c.Fatalf("ws1's OTLP metrics are not in Prometheus: %v", err)
		}
	})

	l.Item(t, "node-exporter-series", 15*time.Minute, func(c *labtest.C) {
		dev := p7Device(c)
		q := fmt.Sprintf(`node_scrape_collector_success{device_id=%q}`, dev)
		err := labenv.Eventually(c.Ctx(), 10*time.Minute, 30*time.Second, func(ctx context.Context) error {
			samples, err := l.PromQuery(ctx, q)
			if err != nil {
				return err
			}
			got := map[string]float64{}
			for _, s := range samples {
				got[s.Metric["collector"]] = s.Value
			}
			for _, coll := range telemetrylab.RequiredCollectors {
				if _, ok := got[coll]; !ok {
					return fmt.Errorf("%s: no sample for collector %s (got %v)", q, coll, got)
				}
			}
			if got["textfile"] != 1 {
				return fmt.Errorf("%s: textfile collector reports %v", q, got["textfile"])
			}
			return nil
		})
		if err != nil {
			c.Fatalf("ws1's node_exporter series are not in Prometheus: %v", err)
		}
	})

	l.Item(t, "hot-textfile", 15*time.Minute, func(c *labtest.C) {
		dev := p7Device(c)
		if _, err := l.WS1.Run(c.Ctx(), labenv.WriteFileScript(telemetrylab.HotFile, telemetrylab.HotTextfile, 0o644)); err != nil {
			c.Fatalf("write %s on ws1: %v", telemetrylab.HotFile, err)
		}
		out, err := l.WS1.Run(c.Ctx(), "curl -fsS --max-time 10 "+telemetrylab.NodeExporterURL)
		if err != nil {
			c.Fatalf("node_exporter on ws1: %v", err)
		}
		samples, err := telemetrylab.Samples(out, "node_hwmon_temp_celsius")
		if err != nil {
			c.Fatalf("node_exporter on ws1: %v", err)
		}
		if !slices.ContainsFunc(samples, func(s telemetrylab.Sample) bool {
			return s.Labels["chip"] == telemetrylab.HotChip && s.Value == telemetrylab.HotCelsius
		}) {
			c.Fatalf("node_exporter on ws1 does not export the %s textfile sample: %v", telemetrylab.HotFile, samples)
		}
		q := fmt.Sprintf(`node_hwmon_temp_celsius{device_id=%q,chip=%q}`, dev, telemetrylab.HotChip)
		err = labenv.Eventually(c.Ctx(), 10*time.Minute, 30*time.Second, func(ctx context.Context) error {
			s, err := l.PromQuery(ctx, q)
			if err != nil {
				return err
			}
			if len(s) != 1 || s[0].Value != telemetrylab.HotCelsius {
				return fmt.Errorf("%s = %v, want one sample of %d", q, s, telemetrylab.HotCelsius)
			}
			return nil
		})
		if err != nil {
			c.Fatalf("%v", err)
		}
	})

	l.Item(t, "fleet-health", 10*time.Minute, func(c *labtest.C) {
		dev := p7Device(c)
		var out string
		err := labenv.Eventually(c.Ctx(), 5*time.Minute, 20*time.Second, func(ctx context.Context) error {
			var err error
			out, err = l.Node1.Bootyctl(ctx, "fleet", "health", dev)
			if err != nil {
				return err
			}
			h, err := telemetrylab.ParseHealth(out)
			if err != nil {
				return err
			}
			return telemetrylab.CheckHealth(h, time.Now(), 30*time.Minute, telemetrylab.HotCelsius)
		})
		c.Artifact("health.json", []byte(out))
		if err != nil {
			c.Fatalf("bootyctl fleet health %s: %v", dev, err)
		}
	})

	l.Item(t, "web-device-panel", 5*time.Minute, func(c *labtest.C) {
		dev := p7Device(c)
		email, okEmail := l.Get("dexAdminEmail")
		password, okPassword := l.Get("dexAdminPassword")
		if !okEmail || !okPassword {
			c.Fatalf("the Dex admin login from phase 2 (dexAdminEmail, dexAdminPassword) is not recorded")
		}
		c.Playwright("specs/telemetry.spec.ts", map[string]string{
			"LAB_BOOTY_URL":    labenv.Node1Booty,
			"LAB_DEX_EMAIL":    email,
			"LAB_DEX_PASSWORD": password,
			"LAB_WS1_DEVICE":   dev,
			"LAB_HOT_CELSIUS":  strconv.Itoa(telemetrylab.HotCelsius),
		})
	})

	l.Item(t, "hot-alert-fires", 30*time.Minute, func(c *labtest.C) {
		dev := p7Device(c)
		if err := p7WaitAlert(c, 25*time.Minute, dev, "firing"); err != nil {
			c.Fatalf("WorkstationHot did not fire for %s: %v", dev, err)
		}
	})

	l.Item(t, "hot-alert-resolves", 45*time.Minute, func(c *labtest.C) {
		dev := p7Device(c)
		if _, err := l.WS1.Run(c.Ctx(), "rm -f "+labenv.ShellQuote(telemetrylab.HotFile)); err != nil {
			c.Fatalf("remove %s on ws1: %v", telemetrylab.HotFile, err)
		}
		// The in-cluster collector keeps a series for metric_expiration (30m)
		// after its last sample.
		if err := p7WaitAlert(c, 40*time.Minute, dev, ""); err != nil {
			c.Fatalf("WorkstationHot did not resolve for %s: %v", dev, err)
		}
	})
}

// p7Device returns ws1's Flight Control device name, which phase 6 records
// (p6WS1DeviceKey), or skips the item without it.
func p7Device(c *labtest.C) string {
	dev, ok := c.Lab().Get(p6WS1DeviceKey)
	if !ok || dev == "" {
		c.Skipf("needs ws1's device name %s from phase6/approve-ws1", p6WS1DeviceKey)
	}
	return dev
}

// p7DropGoneNode deletes m's Node object while m's domain is shut off, as
// phase 6's wave B leaves node2 (telemetrylab.GoneNodeArgs).
func p7DropGoneNode(c *labtest.C, m labenv.Machine) {
	l := c.Lab()
	state, err := vm.DomainState(c.Ctx(), l.Env, m.Domain())
	if err != nil {
		c.Fatalf("%v", err)
	}
	args := telemetrylab.GoneNodeArgs(m.Name, state)
	if args == nil {
		return
	}
	if _, err := l.Node1.Kubectl(c.Ctx(), args...); err != nil {
		c.Fatalf("delete the Node of %s, whose domain is %s: %v", m.Name, state, err)
	}
	c.Logf("deleted the Node of %s: its domain %s is %s", m.Name, m.Domain(), state)
	l.Note("phase 7: deleted the Node of %s, shut off since wave B, so Argo CD can finish monitoring syncs", m.Name)
}

// p7GatewayForward waits for the telemetry gateway to log the forward to the
// in-cluster collector. The gateway reads it only at start; the env Booty
// sets with it (platform.TelemetryForwardEnv) rolls the gateway when
// telemetry is turned on.
func p7GatewayForward(c *labtest.C) {
	l := c.Lab()
	ns := platform.FleetNamespace
	err := labenv.Eventually(c.Ctx(), 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
		log, err := l.Node1.Kubectl(ctx, "-n", ns, "logs", "deploy/"+telemetrylab.TelemetryGateway, "--limit-bytes=65536")
		if err != nil {
			return err
		}
		got, found, err := telemetrylab.GatewayForward(log)
		switch {
		case err != nil:
			return err
		case !found:
			return errors.New("its log has no config line")
		case got != platform.TelemetryCollectorOTLP:
			return fmt.Errorf("it runs with forward %q", got)
		}
		return nil
	})
	if err != nil {
		c.Fatalf("%s/%s does not forward to %s: %v", ns, telemetrylab.TelemetryGateway, platform.TelemetryCollectorOTLP, err)
	}
}

// p7WaitSeries waits until every query returns at least one sample.
func p7WaitSeries(c *labtest.C, timeout time.Duration, queries ...string) error {
	return labenv.Eventually(c.Ctx(), timeout, 30*time.Second, func(ctx context.Context) error {
		var missing []string
		for _, q := range queries {
			s, err := c.Lab().PromQuery(ctx, q)
			if err != nil {
				return err
			}
			if len(s) == 0 {
				missing = append(missing, q)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("no samples for %s", strings.Join(missing, ", "))
		}
		return nil
	})
}

// p7WaitAlert waits until Prometheus reports WorkstationHot for dev in
// state want ("" = no pending or firing alert), logging each change.
func p7WaitAlert(c *labtest.C, timeout time.Duration, dev, want string) error {
	last := "unset"
	return labenv.Eventually(c.Ctx(), timeout, 30*time.Second, func(ctx context.Context) error {
		alerts, err := c.Lab().PromAlerts(ctx)
		if err != nil {
			return err
		}
		got := telemetrylab.AlertState(alerts, "WorkstationHot", dev)
		if got != last {
			c.Logf("WorkstationHot for %s: %q", dev, got)
			last = got
		}
		if got != want {
			return fmt.Errorf("WorkstationHot for %s is %q, want %q", dev, got, want)
		}
		return nil
	})
}
