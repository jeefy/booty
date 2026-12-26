package platform

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestGatewayPinnedToIngressIP: Envoy's LoadBalancer Service asks MetalLB
// for the ingress VIP by name instead of taking whichever address is free
// when it is created (B7).
func TestGatewayPinnedToIngressIP(t *testing.T) {
	st := DefaultState(ModeSolo, "192.168.50.10")
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatal(err)
	}
	gw := string(files["envoy-gateway/gateway.yaml"])
	if !strings.Contains(gw, `metallb.universe.tf/loadBalancerIPs: "192.168.50.200"`) {
		t.Fatalf("envoy-gateway/gateway.yaml does not pin the ingress VIP:\n%s", gw)
	}
	var proxy struct {
		Spec struct {
			Provider struct {
				Kubernetes struct {
					EnvoyService struct {
						Type        string            `yaml:"type"`
						Annotations map[string]string `yaml:"annotations"`
					} `yaml:"envoyService"`
				} `yaml:"kubernetes"`
			} `yaml:"provider"`
		} `yaml:"spec"`
	}
	docs := strings.Split(gw, "\n---\n")
	if err := yaml.Unmarshal([]byte(docs[1]), &proxy); err != nil {
		t.Fatalf("EnvoyProxy: %v\n%s", err, docs[1])
	}
	svc := proxy.Spec.Provider.Kubernetes.EnvoyService
	if svc.Type != "LoadBalancer" || svc.Annotations["metallb.universe.tf/loadBalancerIPs"] != "192.168.50.200" {
		t.Fatalf("EnvoyProxy envoyService = %+v", svc)
	}
}

// TestMetalLBPoolReservesIngressVIP: the ingress VIP sits in its own
// autoAssign: false pool, so no unpinned LoadBalancer Service (AdGuard, an
// app) can take it before Envoy does (D-B7).
func TestMetalLBPoolReservesIngressVIP(t *testing.T) {
	for _, tc := range []struct {
		pool, ingress string
		rest          []string
	}{
		{"192.168.50.200-192.168.50.220", "192.168.50.200/32", []string{"192.168.50.201-192.168.50.220"}},
		{" 192.168.50.200 - 192.168.50.201 ", "192.168.50.200/32", []string{"192.168.50.201/32"}},
		{"192.168.50.0/27", "192.168.50.0/32", []string{"192.168.50.1-192.168.50.31"}},
		{"192.168.50.5/27", "192.168.50.5/32", []string{"192.168.50.0-192.168.50.4", "192.168.50.6-192.168.50.31"}},
		{"192.168.50.200", "192.168.50.200/32", nil},
		{"fd00::10-fd00::20", "fd00::10/128", []string{"fd00::11-fd00::20"}},
	} {
		st := State{Networking: NetworkingConfig{MetalLBPool: tc.pool}}
		if got := effectiveIngressIP(st) + "/"; !strings.HasPrefix(tc.ingress, got) {
			t.Errorf("pool %q: effectiveIngressIP = %q, the reserved pool is %q", tc.pool, got, tc.ingress)
		}
		pools := map[string]struct {
			addresses  []string
			autoAssign *bool
		}{}
		var l2 []string
		for _, doc := range strings.Split(renderMetalLBPool(tc.pool), "\n---\n") {
			var obj struct {
				Kind     string `yaml:"kind"`
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
				Spec struct {
					Addresses      []string `yaml:"addresses"`
					AutoAssign     *bool    `yaml:"autoAssign"`
					IPAddressPools []string `yaml:"ipAddressPools"`
				} `yaml:"spec"`
			}
			if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
				t.Fatalf("pool %q: %v\n%s", tc.pool, err, doc)
			}
			switch obj.Kind {
			case "IPAddressPool":
				pools[obj.Metadata.Name] = struct {
					addresses  []string
					autoAssign *bool
				}{obj.Spec.Addresses, obj.Spec.AutoAssign}
			case "L2Advertisement":
				l2 = obj.Spec.IPAddressPools
			}
		}
		in, ok := pools["homelab-ingress"]
		if !ok || len(in.addresses) != 1 || in.addresses[0] != tc.ingress || in.autoAssign == nil || *in.autoAssign {
			t.Errorf("pool %q: homelab-ingress = %+v, want [%s] with autoAssign false", tc.pool, in, tc.ingress)
		}
		rest, ok := pools["homelab-pool"]
		if strings.Join(rest.addresses, ",") != strings.Join(tc.rest, ",") || ok != (tc.rest != nil) || rest.autoAssign != nil {
			t.Errorf("pool %q: homelab-pool = %+v (present %v), want %v", tc.pool, rest, ok, tc.rest)
		}
		wantL2 := "homelab-ingress"
		if tc.rest != nil {
			wantL2 += ",homelab-pool"
		}
		if strings.Join(l2, ",") != wantL2 {
			t.Errorf("pool %q: L2Advertisement pools = %v, want %s", tc.pool, l2, wantL2)
		}
	}
}

// TestMetalLBAppRetriesRefusedSync: on an install from before the split,
// MetalLB's webhook refuses homelab-ingress while homelab-pool still holds
// the VIP, and Argo CD does not run a failed automated sync of the same
// commit again unless the Application retries (D-B7).
func TestMetalLBAppRetriesRefusedSync(t *testing.T) {
	st := DefaultState(ModeSolo, "192.168.50.10")
	st.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	files, err := RenderGitOpsRepo(TemplateOptions{State: st})
	if err != nil {
		t.Fatal(err)
	}
	var app struct {
		Spec struct {
			SyncPolicy struct {
				SyncOptions []string `yaml:"syncOptions"`
				Retry       struct {
					Limit   int `yaml:"limit"`
					Backoff struct {
						Duration    string `yaml:"duration"`
						Factor      int    `yaml:"factor"`
						MaxDuration string `yaml:"maxDuration"`
					} `yaml:"backoff"`
				} `yaml:"retry"`
			} `yaml:"syncPolicy"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(files["argocd-apps/metallb.yaml"], &app); err != nil {
		t.Fatalf("metallb Application: %v", err)
	}
	r := app.Spec.SyncPolicy.Retry
	if r.Limit != 5 || r.Backoff.Duration != "5s" || r.Backoff.Factor != 2 || r.Backoff.MaxDuration != "3m" {
		t.Fatalf("metallb syncPolicy.retry = %+v, want limit 5 with backoff 5s x2 up to 3m\n%s", r, files["argocd-apps/metallb.yaml"])
	}
	if n := len(app.Spec.SyncPolicy.SyncOptions); n != 3 {
		t.Fatalf("metallb syncOptions = %v, want the three it had", app.Spec.SyncPolicy.SyncOptions)
	}
}

// TestValidateAdGuardIPs: a request may not put AdGuard on the ingress VIP.
// The rule is the request handlers', and checks only what a request changes,
// so ValidateState still accepts a state that already has the clash, and its
// other settings stay editable.
func TestValidateAdGuardIPs(t *testing.T) {
	cur := DefaultState(ModeSolo, "192.168.50.10")
	next := cur
	next.Addons.DNS.AdGuardIP = "192.168.50.200"
	if err := ValidateAdGuardIPs(cur, next); err != nil {
		t.Fatalf("no pool, so no VIP: %v", err)
	}
	cur.Networking.MetalLBPool = "192.168.50.200-192.168.50.220"
	next.Networking.MetalLBPool = cur.Networking.MetalLBPool
	err := ValidateAdGuardIPs(cur, next)
	if err == nil || !strings.Contains(err.Error(), "dns.adguardIP 192.168.50.200 is the ingress VIP") {
		t.Fatalf("adguardIP set to the VIP: %v", err)
	}
	if err := ValidateState(next); err != nil {
		t.Fatalf("ValidateState must not lock out an existing clash: %v", err)
	}
	// The web UI sends an existing clash back unchanged.
	if err := ValidateAdGuardIPs(next, next); err != nil {
		t.Fatalf("unchanged clash: %v", err)
	}
	// Moving the VIP onto an AdGuard IP is refused. A pool change that keeps
	// the VIP is not checked.
	cur.Addons.DNS.AdGuardIP = "192.168.50.201"
	next = cur
	next.Networking.MetalLBPool = "192.168.50.201-192.168.50.220"
	if err := ValidateAdGuardIPs(cur, next); err == nil || !strings.Contains(err.Error(), "dns.adguardIP 192.168.50.201 is the ingress VIP") {
		t.Fatalf("VIP moved onto adguardIP: %v", err)
	}
	clash := cur
	clash.Addons.DNS.AdGuardIP = "192.168.50.200"
	next = clash
	next.Networking.MetalLBPool = "192.168.50.200-192.168.50.230"
	if err := ValidateAdGuardIPs(clash, next); err != nil {
		t.Fatalf("pool grown, VIP unchanged: %v", err)
	}
	next = cur
	next.Addons.DNS.AdGuardSecondaryIP = " 192.168.50.200 "
	if err := ValidateAdGuardIPs(cur, next); err == nil || !strings.Contains(err.Error(), "dns.adguardSecondaryIP 192.168.50.200 is the ingress VIP") {
		t.Fatalf("adguardSecondaryIP set to the VIP: %v", err)
	}
	next.Addons.DNS.AdGuardSecondaryIP = "192.168.50.202"
	if err := ValidateAdGuardIPs(cur, next); err != nil {
		t.Fatalf("AdGuard off the VIP: %v", err)
	}
}
