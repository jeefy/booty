//go:build lab

package lab_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeefy/booty/e2e/lab/bootstrap"
	"github.com/jeefy/booty/e2e/lab/fleetlab"
	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/labtest"
	"github.com/jeefy/booty/e2e/lab/telemetrylab"
	"github.com/jeefy/booty/e2e/lab/vm"
	"github.com/jeefy/booty/e2e/lab/zfslab"
	"github.com/jeefy/booty/pkg/fleet"
	"github.com/jeefy/booty/pkg/gitea"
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

	l.Item(t, "enable-telemetry", 35*time.Minute, func(c *labtest.C) {
		p7DropGoneNode(c, labenv.Node2)
		out, err := l.Node1.Bootyctl(c.Ctx(), "platform", "fleet", "--telemetry")
		if err != nil {
			c.Fatalf("bootyctl platform fleet --telemetry: %v\n%s", err, out)
		}
		if !strings.Contains(out, "Flight Control configuration updated.") {
			c.Errorf("bootyctl platform fleet --telemetry printed %q, want \"Flight Control configuration updated.\"", out)
		}
		p7CollectorF18(c)
		p1WaitApps(c, 20*time.Minute, "flightctl", "fleet-telemetry", "monitoring", "envoy-gateway")
		for _, obj := range [][]string{
			{"-n", telemetrylab.RuleNamespace, "get", "prometheusrules.monitoring.coreos.com", telemetrylab.RuleName, "-o", "name"},
			{"-n", "flightctl", "get", "tlsroutes.gateway.networking.k8s.io", "flightctl-telemetry", "-o", "name"},
			{"-n", "flightctl", "get", "service", "flightctl-telemetry-gateway", "-o", "name"},
		} {
			if _, err := l.Node1.Kubectl(c.Ctx(), obj...); err != nil {
				c.Errorf("%v", err)
			}
		}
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
		endpoint := "endpoint: telemetry.fleet." + labenv.LabDomain + ":4317"
		if !strings.Contains(want, endpoint) {
			c.Errorf("bootyctl fleet telemetry has no %q:\n%s", endpoint, want)
		}
		out, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "telemetry", p7Fleet)
		lab := false
		switch {
		case err != nil && strings.Contains(err.Error(), telemetrylab.F19Rejected):
			c.Errorf("F19: Flight Control rejects the certificate request `bootyctl fleet telemetry %s` adds (%s); the lab applies its own: %v",
				p7Fleet, telemetrylab.F19Rejected, err)
			lab = true
		case err != nil:
			c.Fatalf("bootyctl fleet telemetry %s: %v\n%s", p7Fleet, err, out)
		default:
			if lines := strings.Split(strings.TrimSpace(out), "\n"); lines[len(lines)-1] != "updated "+p7Fleet {
				c.Errorf("bootyctl fleet telemetry %s printed %q, want it to end with \"updated %s\"", p7Fleet, out, p7Fleet)
			}
		}
		if served := p7ServedConfig(c, want); served != want {
			want, lab = served, true
		}
		if lab {
			p7LabProvider(c, want)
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
		err := labenv.Eventually(c.Ctx(), 3*time.Minute, 10*time.Second, issued)
		if err != nil {
			if _, derr := l.WS1.Run(c.Ctx(), "test -s "+labenv.ShellQuote(telemetrylab.CertDropIn)); derr == nil {
				c.Errorf("F19: ws1 has %s but no certificate after 3 minutes: the flightctl agent reads certs.d only at start, on SIGHUP and hourly, and the rollout does not reload it; the lab reloads the agent (%v)",
					telemetrylab.CertDropIn, err)
				if _, err := l.WS1.Run(c.Ctx(), "systemctl reload flightctl-agent"); err != nil {
					c.Fatalf("reload flightctl-agent on ws1: %v", err)
				}
			}
			err = labenv.Eventually(c.Ctx(), 7*time.Minute, 10*time.Second, issued)
		}
		if err != nil {
			c.Fatalf("%v", err)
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
		p7GatewayF21(c)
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

// p7CollectorF18 watches the in-cluster collector until its Application is
// Synced/Healthy or its log shows F18. On F18 it records the defect, commits
// telemetrylab.F18Values to Booty's repo as an operator would, and has Argo
// CD refresh the Application. It leaves a collector that stays down for
// other reasons to the p1WaitApps after it.
func p7CollectorF18(c *labtest.C) {
	l := c.Lab()
	var crash string
	err := labenv.Eventually(c.Ctx(), 12*time.Minute, 15*time.Second, func(ctx context.Context) error {
		apps, _, err := p1Apps(ctx, l)
		if err != nil {
			return err
		}
		p := bootstrap.AppProblems([]string{telemetrylab.CollectorApp}, apps)
		if len(p) == 0 {
			return nil
		}
		for _, prev := range []string{"--previous=false", "--previous=true"} {
			// No pod or no previous container yet is not an answer either way.
			out, _ := l.Node1.Kubectl(ctx, "-n", telemetrylab.CollectorNamespace, "logs",
				"deploy/"+telemetrylab.CollectorDeployment, "--tail=100", prev)
			if telemetrylab.F18Crash(out) {
				crash = out
				return nil
			}
		}
		return fmt.Errorf("%s, and its collector log does not show F18", strings.Join(p, "; "))
	})
	if err != nil {
		c.Logf("the %s collector: %v", telemetrylab.CollectorApp, err)
		return
	}
	if crash == "" {
		return
	}
	c.Artifact("collector-f18.log", []byte(crash))
	c.Errorf("F18: the %s collector (chart opentelemetry-collector, image collector-contrib) crash-loops: %s; see collector-f18.log",
		telemetrylab.CollectorApp, telemetrylab.F18Log)

	repo, err := zfslab.BootstrapRepo([]byte(zfsCtl(c, "platform", "status", "--json")))
	if err != nil {
		c.Fatalf("%v", err)
	}
	var fc gitea.ContentEntry
	p5Gitea(c, zfslab.GiteaFilePath(repo, telemetrylab.CollectorValues, telemetrylab.GiteaBranch), &fc)
	values, err := fc.Decoded()
	if err != nil {
		c.Fatalf("%s: %v", telemetrylab.CollectorValues, err)
	}
	fixed, changed, err := telemetrylab.F18Values(values)
	if err != nil {
		c.Fatalf("F18 workaround: %v", err)
	}
	if changed {
		body, err := telemetrylab.GiteaPutBody(fixed, fc.SHA, telemetrylab.GiteaBranch,
			"test(booty-lab): work around F18 with "+telemetrylab.F18Gate)
		if err != nil {
			c.Fatalf("%v", err)
		}
		p7GiteaPut(c, telemetrylab.GiteaContentsPath(repo, telemetrylab.CollectorValues), body)
	}
	if _, err := l.Node1.Kubectl(c.Ctx(), "-n", "argocd", "annotate", "applications.argoproj.io",
		telemetrylab.CollectorApp, "argocd.argoproj.io/refresh=normal", "--overwrite"); err != nil {
		c.Fatalf("refresh Application %s: %v", telemetrylab.CollectorApp, err)
	}
	c.Logf("F18 workaround: committed %s to %s:%s and refreshed Application %s",
		telemetrylab.F18Gate, repo, telemetrylab.CollectorValues, telemetrylab.CollectorApp)
	l.Note("phase 7 (F18): %s in %s carries %s; a re-render of the telemetry files drops it", telemetrylab.CollectorValues, repo, telemetrylab.F18Gate)
}

// p7ServedConfig returns config with its OTLP endpoint moved to a port on
// which homelab-gateway serves the endpoint's host, recording F20 when
// Booty's port is not one.
func p7ServedConfig(c *labtest.C, config string) string {
	from, err := telemetrylab.OTLPEndpoint(config)
	if err != nil {
		c.Fatalf("bootyctl fleet telemetry: %v", err)
	}
	gw, err := c.Lab().Node1.Kubectl(c.Ctx(), "-n", telemetrylab.HomelabGatewayNamespace, "get",
		"gateways.gateway.networking.k8s.io", telemetrylab.HomelabGateway, "-o", "json")
	if err != nil {
		c.Fatalf("%v", err)
	}
	to, err := telemetrylab.ServedEndpoint(from, []byte(gw))
	if to == from {
		return config
	}
	c.Artifact("homelab-gateway.json", []byte(gw))
	if err != nil {
		c.Fatalf("Gateway %s/%s: %v", telemetrylab.HomelabGatewayNamespace, telemetrylab.HomelabGateway, err)
	}
	c.Errorf("F20: ws1's collector sends to %s, but Gateway %s/%s serves that host over TLS passthrough only at %s; the lab sends it there",
		from, telemetrylab.HomelabGatewayNamespace, telemetrylab.HomelabGateway, to)
	served, err := telemetrylab.RewriteEndpoint(config, from, to)
	if err != nil {
		c.Fatalf("%v", err)
	}
	return served
}

// p7LabProvider puts the lab's stand-in for Booty's telemetry provider
// (telemetrylab.LabProvider) with config into the fleet p7Fleet through
// `fleets apply -f -`.
func p7LabProvider(c *labtest.C, config string) {
	l := c.Lab()
	raw, err := l.Node1.Kubectl(c.Ctx(), "-n", platform.FleetNamespace, "get", "secret", telemetrylab.TelemetryGatewayTLS,
		"-o", `jsonpath={.data.ca\.crt}`)
	if err != nil {
		c.Fatalf("%v", err)
	}
	ca, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		c.Fatalf("Secret %s/%s ca.crt: %v", platform.FleetNamespace, telemetrylab.TelemetryGatewayTLS, err)
	}
	provider, err := telemetrylab.LabProvider(config, ca)
	if err != nil {
		c.Fatalf("%v", err)
	}
	list, err := l.Node1.Bootyctl(c.Ctx(), "fleet", "fleets", "list", "--json")
	if err != nil {
		c.Fatalf("bootyctl fleet fleets list --json: %v", err)
	}
	f, ok, err := fleetlab.FindFleet([]byte(list), p7Fleet)
	if err != nil || !ok {
		c.Fatalf("fleet %s in `fleets list` (found %v): %v", p7Fleet, ok, err)
	}
	m, err := telemetrylab.LabManifest(f, provider)
	if err != nil {
		c.Fatalf("%v", err)
	}
	c.Artifact("fleet-lab-telemetry.json", m)
	argv := []string{labenv.RemoteBootyctl, "--server", labenv.Node1Booty, "fleet", "fleets", "apply", "-f", "-"}
	cmd := l.Node1.Command(c.Ctx(), "BOOTY_TOKEN_CACHE="+labenv.ShellQuote(labenv.RemoteTokenCache)+" "+labenv.ShellQuote(argv...))
	cmd.Stdin = bytes.NewReader(m)
	out, err := labenv.Output(cmd)
	if err != nil {
		c.Fatalf("fleets apply %s with the lab's telemetry provider: %v", p7Fleet, err)
	}
	if !fleetlab.HasLine(out, "replaced "+p7Fleet) {
		c.Errorf("fleets apply printed %q, want a line \"replaced %s\"", out, p7Fleet)
	}
	c.Logf("F19/F20 workaround: fleet %s carries the lab's %s provider (see fleet-lab-telemetry.json)", p7Fleet, fleet.TelemetryConfigName)
	l.Note("phase 7 (F19, F20): fleet %s carries the lab's %s provider, not Booty's", p7Fleet, fleet.TelemetryConfigName)
}

// p7GatewayF21 restarts the telemetry gateway when it runs without the
// forward its ConfigMap has (F21) and waits for it to log that forward.
func p7GatewayF21(c *labtest.C) {
	l := c.Lab()
	ns := platform.FleetNamespace
	cm, err := l.Node1.Kubectl(c.Ctx(), "-n", ns, "get", "configmap", telemetrylab.TelemetryGatewayConfig, "-o", `jsonpath={.data.config\.yaml}`)
	if err != nil {
		c.Fatalf("%v", err)
	}
	if !strings.Contains(cm, platform.TelemetryCollectorOTLP) {
		c.Logf("ConfigMap %s/%s does not forward to %s; not checking F21", ns, telemetrylab.TelemetryGatewayConfig, platform.TelemetryCollectorOTLP)
		return
	}
	forward := func(ctx context.Context) (string, bool, error) {
		log, err := l.Node1.Kubectl(ctx, "-n", ns, "logs", "deploy/"+telemetrylab.TelemetryGateway, "--limit-bytes=65536")
		if err != nil {
			return "", false, err
		}
		return telemetrylab.GatewayForward(log)
	}
	got, found, err := forward(c.Ctx())
	switch {
	case err != nil:
		c.Fatalf("the telemetry gateway's config: %v", err)
	case !found:
		c.Logf("the telemetry gateway's log has no config line; not checking F21")
		return
	case got == platform.TelemetryCollectorOTLP:
		return
	}
	c.Errorf("F21: ConfigMap %s/%s forwards to %s, but the running %s started with forward %q and nothing restarts it; the lab deletes its pod",
		ns, telemetrylab.TelemetryGatewayConfig, platform.TelemetryCollectorOTLP, telemetrylab.TelemetryGateway, got)
	if _, err := l.Node1.Kubectl(c.Ctx(), "-n", ns, "delete", "pod", "-l", telemetrylab.TelemetryGatewayPods, "--wait=true", "--timeout=2m"); err != nil {
		c.Fatalf("restart %s: %v", telemetrylab.TelemetryGateway, err)
	}
	err = labenv.Eventually(c.Ctx(), 5*time.Minute, 10*time.Second, func(ctx context.Context) error {
		got, _, err := forward(ctx)
		if err != nil {
			return err
		}
		if got != platform.TelemetryCollectorOTLP {
			return fmt.Errorf("%s forwards to %q", telemetrylab.TelemetryGateway, got)
		}
		return nil
	})
	if err != nil {
		c.Fatalf("the restarted %s: %v", telemetrylab.TelemetryGateway, err)
	}
	c.Logf("F21 workaround: restarted %s, which now forwards to %s", telemetrylab.TelemetryGateway, platform.TelemetryCollectorOTLP)
	l.Note("phase 7 (F21): restarted %s so it forwards to the in-cluster collector", telemetrylab.TelemetryGateway)
}

// p7GiteaPut sends body to Gitea's "update a file" API at apiPath as
// gitea-admin, like p5Gitea, with the body on stdin.
func p7GiteaPut(c *labtest.C, apiPath string, body []byte) {
	script := `set -euo pipefail
s() { ` + zfsK0s + ` -n gitea get secret gitea-admin -o "jsonpath={.data.$1}" | base64 -d; }
u=$(s username)
p=$(s password)
curl -fsS --max-time 30 -K <(printf 'user = "%s:%s"\n' "$u" "$p") -X PUT -H 'Content-Type: application/json' -H 'Accept: application/json' --data-binary @- ` +
		labenv.ShellQuote(platform.DefaultGiteaHostURL+apiPath) + ` >/dev/null`
	cmd := c.Lab().Node1.Command(c.Ctx(), script)
	cmd.Stdin = bytes.NewReader(body)
	if _, err := labenv.Output(cmd); err != nil {
		c.Fatalf("Gitea PUT %s: %v", apiPath, err)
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
