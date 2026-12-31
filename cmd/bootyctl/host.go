package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/cluster/k8s"
	"github.com/jeefy/booty/pkg/cluster/pki"
	"github.com/jeefy/booty/pkg/cluster/token"
	"github.com/jeefy/booty/pkg/cni"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/jeefy/booty/pkg/kubeadm"
	"github.com/jeefy/booty/pkg/platform"
	"github.com/spf13/cobra"
)

type preflightReport struct {
	OS        string
	Arch      string
	OSPretty  string
	Hostname  string
	PrimaryIP string
	PrimaryMA string
	IsRoot    bool
	HasSystem bool
	CgroupsV2 bool
	SwapOn    bool
	FreeGB    uint64
	Errors    []string
	Warnings  []string
}

func runPreflight(dataDir string) preflightReport {
	r := preflightReport{
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		OSPretty: readOSPrettyName(),
		IsRoot:   os.Geteuid() == 0,
	}
	if h, err := os.Hostname(); err == nil {
		r.Hostname = h
	}
	if ip, err := config.DetectServerIP(); err == nil {
		r.PrimaryIP = ip
		r.PrimaryMA = macForIP(ip)
	}
	if runtime.GOOS != "linux" {
		r.Errors = append(r.Errors, fmt.Sprintf("unsupported OS %q: bootyctl up and join require Linux", runtime.GOOS))
	}
	if !r.IsRoot {
		r.Errors = append(r.Errors, "must run as root (re-run with sudo)")
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		r.HasSystem = true
	} else {
		r.Errors = append(r.Errors, "systemd is required (/run/systemd/system not found)")
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err == nil {
		r.CgroupsV2 = true
	} else {
		r.Warnings = append(r.Warnings, "cgroups v2 not detected at /sys/fs/cgroup/cgroup.controllers")
	}
	if swapActive() {
		r.SwapOn = true
		r.Warnings = append(r.Warnings, "swap is enabled; Kubernetes works best with swap disabled (`sudo swapoff -a`)")
	}
	checkDir := dataDir
	if checkDir == "" {
		checkDir = "/"
	}
	for checkDir != "/" {
		if _, err := os.Stat(checkDir); err == nil {
			break
		}
		checkDir = filepath.Dir(checkDir)
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(checkDir, &stat); err == nil {
		r.FreeGB = (stat.Bavail * uint64(stat.Bsize)) / (1024 * 1024 * 1024)
		if r.FreeGB < 10 {
			r.Warnings = append(r.Warnings, fmt.Sprintf("low disk space on %s: %d GiB free (recommend >= 20 GiB)", checkDir, r.FreeGB))
		}
	}
	return r
}

// upEnvFile is the booty.env bootyctl up merges into (a variable for tests).
var upEnvFile = platform.DefaultEnvFile

// upEnvFlags maps each booty.env key bootyctl up renders from a flag to
// that flag. A re-run keeps a key's value unless its flag is passed; keys
// with no flag keep theirs always.
var upEnvFlags = map[string]string{
	"BOOTY_DATADIR":              "data-dir",
	"BOOTY_SERVERIP":             "endpoint",
	"BOOTY_CONTROLPLANEENDPOINT": "endpoint",
	"BOOTY_HTTPPORT":             "http-port",
	"BOOTY_CNI":                  "cni",
	"BOOTY_K0SVERSION":           "k0s-version",
}

// readUpEnv returns upEnvFile's content, "" when it does not exist. A dry
// run that cannot read it warns and goes on without it.
func readUpEnv(out io.Writer, dryRun bool) (string, error) {
	data, err := os.ReadFile(upEnvFile)
	switch {
	case err == nil:
		return string(data), nil
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case dryRun:
		_, _ = fmt.Fprintf(out, "  WARN: %v; the dry run shows booty.env without its current keys\n", err)
		return "", nil
	case errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0:
		return "", fmt.Errorf("%w; must run as root (re-run with sudo)", err)
	}
	return "", err
}

func newUpCmd() *cobra.Command {
	var (
		endpoint      string
		dataDir       string
		httpPort      int
		cniName       string
		k0sVersion    string
		bootyBin      string
		k0sBin        string
		monitoring    string
		exposure      string
		domain        string
		metallbPool   string
		zfs           bool
		skipPreflight bool
		dryRun        bool
	)
	cmd := &cobra.Command{
		Use:   "up",
		Short: "Bootstrap a fresh Linux host into a solo-mode Booty homelab (Cilium + k0s + local-path)",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			// A re-run takes the flags it is not given from booty.env, so
			// booty.env, k0s and the CNI keep the first run's settings.
			existingEnv, err := readUpEnv(out, dryRun)
			if err != nil {
				return err
			}
			prev := platform.ParseBootyEnv(existingEnv)
			seeded := map[string]bool{}
			for key, v := range map[string]*string{
				"BOOTY_DATADIR":              &dataDir,
				"BOOTY_CONTROLPLANEENDPOINT": &endpoint,
				"BOOTY_CNI":                  &cniName,
				"BOOTY_K0SVERSION":           &k0sVersion,
			} {
				flag, ok := upEnvFlags[key]
				if !ok {
					return fmt.Errorf("internal: %s has no flag in upEnvFlags", key)
				}
				if prev[key] != "" && !cmd.Flags().Changed(flag) {
					*v = prev[key]
					seeded[key] = true
				}
			}
			if p := prev["BOOTY_HTTPPORT"]; p != "" && !cmd.Flags().Changed("http-port") {
				if httpPort, err = strconv.Atoi(p); err != nil {
					return fmt.Errorf("%s: BOOTY_HTTPPORT=%s is not a port", upEnvFile, p)
				}
			}
			if err := platform.ValidateMonitoring(monitoring); err != nil {
				return err
			}
			if err := platform.ValidateExposure(exposure); err != nil {
				return err
			}
			if err := k0s.ValidateVersion(k0sVersion); err != nil {
				if seeded["BOOTY_K0SVERSION"] {
					return fmt.Errorf("%s: BOOTY_K0SVERSION: %w", upEnvFile, err)
				}
				return err
			}

			report := preflightHost(dataDir)
			layout := hostLayout()
			if k0sBin == "" {
				k0sBin = layout.K0sBin()
			}
			if bootyBin == "" {
				bootyBin = layout.BootyBin()
			}
			report.Errors = append(report.Errors, execLabelErrors(selinuxEnforcePath, binFlag{"--k0s-bin", k0sBin}, binFlag{"--booty-bin", bootyBin})...)
			if report.IsRoot {
				report.Errors = append(report.Errors, checkDestinations(upDestinations(k0sBin, dataDir, cniName)...)...)
			}
			if endpoint == "" {
				endpoint = report.PrimaryIP
			}
			if endpoint == "" {
				endpoint = "127.0.0.1"
			}

			_, _ = fmt.Fprintf(out, "Preflight: os=%s (%s) arch=%s ip=%s mac=%s free=%dGiB\n",
				report.OS, nonEmpty(report.OSPretty, "linux"), report.Arch, nonEmpty(endpoint, "unknown"), nonEmpty(report.PrimaryMA, "unknown"), report.FreeGB)
			_, _ = fmt.Fprintln(out, layoutLine(layout))
			zfsChoice := decideZFS(cmd.Flags().Changed("zfs"), zfs, zfsHostRoot)
			_, _ = fmt.Fprintln(out, zfsChoice.Line)
			for _, w := range report.Warnings {
				_, _ = fmt.Fprintf(out, "  WARN: %s\n", w)
			}
			if !skipPreflight && !dryRun && len(report.Errors) > 0 {
				for _, e := range report.Errors {
					_, _ = fmt.Fprintf(out, "  FAIL: %s\n", e)
				}
				return errors.New("preflight checks failed (pass --skip-preflight to override)")
			}

			envContent := platform.MergeBootyEnv(existingEnv, platform.RenderBootyEnv(platform.BootyServiceConfig{
				DataDir:              dataDir,
				ServerIP:             endpoint,
				HTTPPort:             httpPort,
				ControlPlaneEndpoint: endpoint,
				CNI:                  cniName,
				PlatformMode:         platform.ModeSolo,
				K0sVersion:           k0sVersion,
			}), func(key string) bool {
				flag, ok := upEnvFlags[key]
				return ok && cmd.Flags().Changed(flag)
			})
			k0sUnit := platform.SoloControllerUnit(k0sBin, zfsChoice.Labels())
			bootyUnit := platform.RenderBootyService(bootyBin, platform.DefaultEnvFile)

			if dryRun {
				_, _ = fmt.Fprintln(out, "\n[dry-run] Would initialize solo-mode platform with:")
				_, _ = fmt.Fprintf(out, "  dataDir:    %s\n  endpoint:   %s\n  cni:        %s\n  k0sVersion: %s\n  monitoring: %s\n  exposure:   %s\n",
					dataDir, endpoint, cniName, k0sVersion, monitoring, exposure)
				_, _ = fmt.Fprintf(out, "\n--- %s ---\n%s", upEnvFile, envContent)
				_, _ = fmt.Fprintf(out, "\n--- /etc/systemd/system/%s ---\n%s", k0s.ControllerUnit, k0sUnit)
				for _, f := range []k0s.File{k0s.ContainerdRegistryFile(), k0s.InotifySysctlFile()} {
					_, _ = fmt.Fprintf(out, "\n--- %s ---\n%s", f.Path, f.Contents)
				}
				_, _ = fmt.Fprintf(out, "\n--- /etc/systemd/system/%s ---\n%s", platform.BootyServiceUnit, bootyUnit)
				return nil
			}

			ctx := cmd.Context()

			// 1. Initialize persisted platform state (refuses if already fleet).
			platformDir := filepath.Join(dataDir, config.PlatformDir)
			_, statErr := os.Stat(filepath.Join(platformDir, platform.StateFileName))
			fresh := errors.Is(statErr, os.ErrNotExist)
			pm, err := platform.Open(platformDir, platform.ModeSolo, endpoint)
			if err != nil {
				return fmt.Errorf("platform state: %w", err)
			}
			// On re-runs only explicitly passed flags override persisted
			// settings; defaults must not clobber earlier choices.
			apply := func(flag string) bool { return fresh || cmd.Flags().Changed(flag) }
			st := pm.State()
			if apply("endpoint") {
				st.ControlPlaneEndpoint = endpoint
			}
			if apply("monitoring") {
				st.Monitoring = platform.MonitoringProfile(monitoring)
			}
			if apply("exposure") {
				st.Networking.Exposure = platform.ExposureMode(exposure)
			}
			if apply("domain") {
				st.Networking.Domain = domain
			}
			if apply("metallb-pool") {
				st.Networking.MetalLBPool = metallbPool
			}
			if err := platform.ValidateAdGuardIPs(pm.State(), st); err != nil {
				return err
			}
			if err := pm.Save(st); err != nil {
				return err
			}

			// 2. Load or generate cluster PKI & bootstrap tokens.
			clusterDir := filepath.Join(dataDir, config.ClusterDir)
			ca, err := pki.LoadOrCreate(filepath.Join(clusterDir, config.ClusterPKIDir))
			if err != nil {
				return fmt.Errorf("cluster PKI: %w", err)
			}
			tokStore, err := token.Open(filepath.Join(clusterDir, config.ClusterTokensFile))
			if err != nil {
				return fmt.Errorf("cluster tokens: %w", err)
			}

			// 3. Download pinned k0s binary (SHA-256 verified) and cache for future fleet workers.
			hostArch := k0s.NormalizeArch(runtime.GOARCH)
			cachedK0s := filepath.Join(clusterDir, "bin", "k0s-"+hostArch)
			_, _ = fmt.Fprintf(out, "Downloading k0s %s (%s)...\n", k0sVersion, hostArch)
			k0sSum, err := k0s.ResolveSHA256(ctx, nil, k0sVersion, hostArch)
			if err != nil {
				return fmt.Errorf("resolving k0s checksum: %w", err)
			}
			if err := downloadVerified(ctx, k0s.DownloadURLForArch(k0sVersion, hostArch), cachedK0s, k0sSum, 0o755); err != nil {
				return fmt.Errorf("downloading k0s: %w", err)
			}
			if err := copyFile(cachedK0s, k0sBin, 0o755); err != nil {
				return fmt.Errorf("installing %s: %w", k0sBin, err)
			}

			// 4. Write k0s PKI, ClusterConfig, bootstrap token Secrets, and systemd unit.
			for name, data := range ca.Files() {
				if err := writeFileMode(filepath.Join(k0s.PKIDir, name), data, 0o600); err != nil {
					return err
				}
			}
			k0sYAML, err := k0s.ConfigYAML(endpoint, config.DefaultPodCIDR, config.DefaultServiceCIDR, cniName)
			if err != nil {
				return fmt.Errorf("rendering k0s.yaml: %w", err)
			}
			if err := writeFileMode(k0s.ConfigPath, k0sYAML, 0o600); err != nil {
				return err
			}
			if err := writeK0sFile(out, k0s.ContainerdRegistryFile()); err != nil {
				return err
			}
			if err := writeK0sFile(out, k0s.InotifySysctlFile()); err != nil {
				return err
			}
			secretsYAML, err := renderK0sBootstrapSecrets(tokStore)
			if err != nil {
				return err
			}
			if err := writeFileMode(k0s.TokensManifest, secretsYAML, 0o600); err != nil {
				return err
			}
			if err := writeFileMode(filepath.Join("/etc/systemd/system", k0s.ControllerUnit), []byte(k0sUnit), 0o644); err != nil {
				return err
			}

			// 5. Render CNI oneshot unit (Cilium by default) when custom CNI is selected.
			if k0s.Custom(cniName) {
				install, err := cni.Render(cniName, "", config.DefaultPodCIDR, cni.Target{
					After:      k0s.ControllerUnit,
					Weak:       true,
					Kubectl:    k0sBin + " kubectl",
					Kubeconfig: k0s.AdminKubeconfig,
					Marker:     filepath.Join(dataDir, "cni-applied"),
				})
				if err != nil {
					return fmt.Errorf("rendering CNI %s: %w", cniName, err)
				}
				if err := writeFileMode(cni.ScriptPath, []byte(install.Script), 0o755); err != nil {
					return err
				}
				if err := writeFileMode(filepath.Join("/etc/systemd/system", cni.UnitName), []byte(install.Unit), 0o644); err != nil {
					return err
				}
			}

			// 6. Write /etc/booty/booty.env (merged) and booty.service.
			if err := writeFileMode(upEnvFile, []byte(envContent), 0o600); err != nil {
				return err
			}
			if err := writeFileMode(filepath.Join("/etc/systemd/system", platform.BootyServiceUnit), []byte(bootyUnit), 0o644); err != nil {
				return err
			}

			// 7. Record local host in hardware.json.
			if report.PrimaryMA != "" {
				db, err := hardware.Open(filepath.Join(dataDir, "hardware.json"))
				if err == nil {
					_, _ = db.Put(hardware.Host{
						MAC:      report.PrimaryMA,
						Hostname: nonEmpty(report.Hostname, "booty-cp"),
						IP:       endpoint,
						OS:       hardware.OSLinux,
						Role:     hardware.RoleControlPlane,
						Running:  report.OSPretty,
						Booted:   time.Now().UTC().Format(time.RFC3339),
					})
					_ = db.Close()
				}
			}

			// 8. Reload systemd and start k0scontroller (+ CNI installer) + booty.
			_, _ = fmt.Fprintln(out, "Starting k0scontroller.service...")
			if err := runSystemctl(ctx, "daemon-reload"); err != nil {
				return err
			}
			applySysctl(ctx, out)
			if err := runSystemctl(ctx, "enable", "--now", k0s.ControllerUnit); err != nil {
				return err
			}
			if k0s.Custom(cniName) {
				if err := runSystemctl(ctx, "enable", "--now", cni.UnitName); err != nil {
					return err
				}
			}

			_, _ = fmt.Fprintln(out, "Waiting for Kubernetes API server (/readyz)...")
			adminKC, err := ca.AdminKubeconfig("127.0.0.1")
			if err != nil {
				return err
			}
			kcfg, err := kubeadm.ParseKubeconfig(adminKC, "")
			if err != nil {
				return err
			}
			k8sClient := k8s.New(kubeadm.NewClient(kcfg))
			if err := waitReadyz(ctx, k8sClient, 3*time.Minute); err != nil {
				return err
			}

			_, _ = fmt.Fprintln(out, "Applying local-path default StorageClass...")
			if err := k8sClient.ApplyYAML(ctx, platform.LocalPathManifest(platform.LocalPathStorageDir), "booty"); err != nil {
				return fmt.Errorf("applying local-path provisioner: %w", err)
			}
			// kubelet names the node after the lowercased hostname.
			note, err := applyZFSLabel(ctx, k8sClient, strings.ToLower(report.Hostname), zfsChoice)
			if err != nil {
				return err
			}
			if note != "" {
				_, _ = fmt.Fprintln(out, note)
			}

			if _, err := os.Stat(bootyBin); err == nil {
				_, _ = fmt.Fprintln(out, "Starting booty.service...")
				if err := runSystemctl(ctx, "enable", "--now", platform.BootyServiceUnit); err != nil {
					return err
				}
			} else {
				_, _ = fmt.Fprintf(out, "NOTE: %s not found; install booty binary there and run `systemctl enable --now %s`\n", bootyBin, platform.BootyServiceUnit)
			}

			_, _ = fmt.Fprint(out, upSummary(endpoint, httpPort))
			return nil
		},
	}

	cmd.Flags().StringVar(&endpoint, "endpoint", "", "Control-plane IP or DNS name (a re-run takes BOOTY_CONTROLPLANEENDPOINT from booty.env; else autodetected from the default route)")
	cmd.Flags().StringVar(&dataDir, "data-dir", platform.DefaultDataDir, "Booty data directory (a re-run takes BOOTY_DATADIR from booty.env)")
	cmd.Flags().IntVar(&httpPort, "http-port", 8080, "HTTP port for booty.service (a re-run takes BOOTY_HTTPPORT from booty.env)")
	cmd.Flags().StringVar(&cniName, "cni", cni.Cilium, "CNI plugin (cilium, calico, flannel, none; a re-run takes BOOTY_CNI from booty.env)")
	cmd.Flags().StringVar(&k0sVersion, "k0s-version", k0s.DefaultVersion, "Pinned k0s version to install (v1.36 or later; a re-run takes BOOTY_K0SVERSION from booty.env)")
	cmd.Flags().StringVar(&bootyBin, "booty-bin", "", bootyBinUsage)
	cmd.Flags().StringVar(&k0sBin, "k0s-bin", "", k0sBinUsage)
	cmd.Flags().StringVar(&monitoring, "monitoring", string(platform.MonitoringLite), "Monitoring profile: 'lite' (default) or 'prometheus'")
	cmd.Flags().StringVar(&exposure, "exposure", string(platform.ExposureSimple), "Exposure mode: 'simple' (default) or 'custom'")
	cmd.Flags().StringVar(&domain, "domain", "", "Custom domain when --exposure=custom")
	cmd.Flags().StringVar(&metallbPool, "metallb-pool", "", "Optional MetalLB L2 IP range; its first address is the ingress VIP, kept for Envoy Gateway")
	cmd.Flags().BoolVar(&zfs, "zfs", false, zfsUsage)
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "Continue even if preflight checks fail")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered units and configuration without modifying the host")
	return cmd
}

// upSummary is the closing message of `bootyctl up`. Every bootyctl line in
// it must name a real command (TestUpSummaryCommandsExist).
func upSummary(endpoint string, port int) string {
	server := "http://" + net.JoinHostPort(endpoint, strconv.Itoa(port))
	return fmt.Sprintf("\nSolo homelab is up!\n"+
		"  UI:         %s/ui/\n"+
		"  Bootstrap:  bootyctl --server %s platform bootstrap --watch\n"+
		"  Kubeconfig: bootyctl --server %s kubeconfig -o ~/.kube/config\n"+
		"  Scale up:   bootyctl --server %s fleet promote\n",
		server, server, server, server)
}

func newJoinCmd() *cobra.Command {
	var (
		enrollToken   string
		hostname      string
		macAddr       string
		k0sBin        string
		zfs           bool
		skipPreflight bool
		dryRun        bool
		trustBootySum bool
	)
	cmd := &cobra.Command{
		Use:   "join <booty-url>",
		Short: "Join this Linux host as a worker to an existing Booty fleet",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bootyURL := strings.TrimRight(strings.TrimSpace(args[0]), "/")
			if strings.TrimSpace(enrollToken) == "" {
				return errors.New("--token is required (mint one on the control plane with `bootyctl fleet token`)")
			}

			out := cmd.OutOrStdout()
			report := preflightHost("/")
			layout := hostLayout()
			if k0sBin == "" {
				k0sBin = layout.K0sBin()
			}
			if hostname == "" {
				hostname = report.Hostname
			}
			if macAddr == "" {
				macAddr = report.PrimaryMA
			}
			if macAddr == "" {
				return errors.New("could not detect primary MAC address; pass --mac explicitly")
			}

			// Refuse a host that cannot take the install before enrolling:
			// enrolling spends the single-use token.
			report.Errors = append(report.Errors, execLabelErrors(selinuxEnforcePath, binFlag{"--k0s-bin", k0sBin})...)
			if report.IsRoot {
				report.Errors = append(report.Errors, checkDestinations(joinDestinations(k0sBin, layout)...)...)
			}
			_, _ = fmt.Fprintln(out, layoutLine(layout))
			zfsChoice := decideZFS(cmd.Flags().Changed("zfs"), zfs, zfsHostRoot)
			_, _ = fmt.Fprintln(out, zfsChoice.Line)
			if !skipPreflight && !dryRun && len(report.Errors) > 0 {
				for _, e := range report.Errors {
					_, _ = fmt.Fprintf(out, "  FAIL: %s\n", e)
				}
				return errors.New("preflight checks failed (pass --skip-preflight to override)")
			}

			if dryRun {
				_, _ = fmt.Fprintf(out, "[dry-run] Would enroll %s (%s, arch=%s) against %s, install k0s to %s, write %s and %s, apply the sysctl drop-ins, and start %s\n",
					hostname, macAddr, k0s.NormalizeArch(runtime.GOARCH), bootyURL, k0sBin, k0s.ContainerdRegistryDropIn, k0s.InotifySysctlDropIn, k0s.WorkerUnit)
				return nil
			}

			ctx := cmd.Context()
			client := newAPIClient(bootyURL)
			enrolled, err := client.enroll(ctx, fleetEnrollReq{
				Token:    enrollToken,
				MAC:      macAddr,
				Hostname: hostname,
				Arch:     runtime.GOARCH,
				OSPretty: report.OSPretty,
			})
			if err != nil {
				return err
			}

			workerUnit := platform.WorkerUnit(k0sBin, zfsChoice.Labels())
			healthScript := platform.RenderNodeHealthScript(enrolled.BootyURL, enrolled.MAC, enrolled.Hostname)
			healthSvc, healthTimer := platform.RenderNodeHealthUnits(layout.HealthScript)

			_, _ = fmt.Fprintf(out, "Downloading k0s %s from %s...\n", enrolled.K0sVersion, enrolled.K0sURL)
			// Resolve the checksum independently over HTTPS (pinned or the
			// release's sha256sums.txt): the enroll response and a binary
			// served by Booty travel over plain HTTP and could be swapped
			// together. Fall back to Booty's value only when GitHub is
			// unreachable (air-gapped).
			k0sSum, sumErr := k0s.ResolveSHA256(ctx, nil, enrolled.K0sVersion, runtime.GOARCH)
			if sumErr != nil {
				if enrolled.K0sSHA256 == "" {
					return fmt.Errorf("cannot verify k0s binary: %w", sumErr)
				}
				if !trustBootySum {
					return fmt.Errorf("cannot verify k0s binary independently: %w (on an air-gapped network pass --trust-booty-checksum to accept the checksum Booty sends over plain HTTP)", sumErr)
				}
				_, _ = fmt.Fprintf(out, "Warning: %v; verifying against the checksum supplied by Booty\n", sumErr)
				k0sSum = enrolled.K0sSHA256
			} else if enrolled.K0sSHA256 != "" && !strings.EqualFold(enrolled.K0sSHA256, k0sSum) {
				return fmt.Errorf("k0s checksum from Booty (%s) does not match the published one (%s)", enrolled.K0sSHA256, k0sSum)
			}
			if err := downloadVerified(ctx, enrolled.K0sURL, k0sBin, k0sSum, 0o755); err != nil {
				return fmt.Errorf("downloading k0s: %w", err)
			}
			if err := writeFileMode(k0s.TokenPath, []byte(enrolled.JoinToken+"\n"), 0o600); err != nil {
				return err
			}
			if err := writeK0sFile(out, k0s.ContainerdRegistryFile()); err != nil {
				return err
			}
			if err := writeK0sFile(out, k0s.InotifySysctlFile()); err != nil {
				return err
			}
			if err := writeFileMode(filepath.Join("/etc/systemd/system", k0s.WorkerUnit), []byte(workerUnit), 0o644); err != nil {
				return err
			}
			if err := writeFileMode(layout.HealthScript, []byte(healthScript), 0o755); err != nil {
				return err
			}
			if err := writeFileMode(filepath.Join("/etc/systemd/system", platform.NodeHealthUnit), []byte(healthSvc), 0o644); err != nil {
				return err
			}
			if err := writeFileMode(filepath.Join("/etc/systemd/system", platform.NodeHealthTimer), []byte(healthTimer), 0o644); err != nil {
				return err
			}

			_, _ = fmt.Fprintln(out, "Enabling and starting k0sworker.service...")
			if err := runSystemctl(ctx, "daemon-reload"); err != nil {
				return err
			}
			applySysctl(ctx, out)
			if err := runSystemctl(ctx, "enable", "--now", k0s.WorkerUnit); err != nil {
				return err
			}
			if err := runSystemctl(ctx, "enable", "--now", platform.NodeHealthTimer); err != nil {
				return err
			}

			_, _ = fmt.Fprintf(out, "\nJoined fleet at %s as %s (%s)!\n", enrolled.Endpoint, enrolled.Hostname, enrolled.MAC)
			return nil
		},
	}

	cmd.Flags().StringVar(&enrollToken, "token", "", "Fleet enrollment token (required)")
	cmd.Flags().StringVar(&hostname, "hostname", "", "Hostname to register (defaults to local hostname)")
	cmd.Flags().StringVar(&macAddr, "mac", "", "MAC address to register (defaults to primary NIC MAC)")
	cmd.Flags().StringVar(&k0sBin, "k0s-bin", "", k0sBinUsage)
	cmd.Flags().BoolVar(&zfs, "zfs", false, zfsJoinUsage)
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "Continue even if preflight checks fail")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print join plan without enrolling or modifying the host")
	cmd.Flags().BoolVar(&trustBootySum, "trust-booty-checksum", false, "When the published k0s checksum is unreachable (air-gapped), trust the one Booty supplies over plain HTTP")
	return cmd
}

func renderK0sBootstrapSecrets(store *token.Store) ([]byte, error) {
	var out []byte
	for i, item := range []struct {
		purpose token.Purpose
		role    k0s.Role
	}{{token.PurposeK0sWorker, k0s.Worker}, {token.PurposeK0sController, k0s.Controller}} {
		e, err := store.Current(item.purpose)
		if err != nil {
			return nil, err
		}
		sec, err := token.K0sBootstrapSecret(item.role, e.Token, e.Expires)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			out = append(out, []byte("---\n")...)
		}
		out = append(out, sec...)
	}
	return out, nil
}

// downloadTimeout bounds a whole binary download.
var downloadTimeout = 15 * time.Minute

func downloadVerified(ctx context.Context, srcURL, dstPath, expectedSHA256 string, mode os.FileMode) error {
	if strings.TrimSpace(expectedSHA256) == "" {
		return fmt.Errorf("refusing to install %s without a SHA-256 checksum", srcURL)
	}
	if ok, _ := fileMatchesSHA256(dstPath, expectedSHA256); ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srcURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s returned HTTP %d", srcURL, resp.StatusCode)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".booty-dl-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if expectedSHA256 != "" && !strings.EqualFold(got, strings.TrimSpace(expectedSHA256)) {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", srcURL, got, expectedSHA256)
	}
	return os.Rename(tmpPath, dstPath)
}

func fileMatchesSHA256(path, want string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), strings.TrimSpace(want)), nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".booty-cp-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

func writeFileMode(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	return config.WriteFileAtomic(path, data, mode)
}

// writeK0sFile writes a file k0s.Render also puts on PXE and Bluefin nodes.
// It leaves a file that already has f's contents and mode alone: k0s
// restarts containerd on every write in its containerd.d directory, even one
// with the same bytes, so a re-run of up or join would restart it (B24).
func writeK0sFile(out io.Writer, f k0s.File) error {
	mode := os.FileMode(f.Mode)
	if fi, err := os.Stat(f.Path); err == nil && fi.Mode() == mode {
		if old, err := os.ReadFile(f.Path); err == nil && string(old) == f.Contents {
			_, _ = fmt.Fprintf(out, "Keeping %s (unchanged)\n", f.Path)
			return nil
		}
	}
	return writeFileMode(f.Path, []byte(f.Contents), mode)
}

// applySysctl has systemd-sysctl.service apply the sysctl drop-ins again,
// k0s.InotifySysctlFile among them, so that k0s starts with the raised
// limits without a reboot. It applies every drop-in in the order
// systemd-sysctl uses at boot, so an administrator's later file still
// wins. A failure only warns: the drop-in applies at the next boot, and
// join has already spent its enrollment token.
func applySysctl(ctx context.Context, out io.Writer) {
	if err := runSystemctl(ctx, "restart", sysctlService); err != nil {
		_, _ = fmt.Fprintf(out, "  WARN: %v; %s applies at the next boot\n", err, k0s.InotifySysctlDropIn)
	}
}

// sysctlService applies /etc/sysctl.d and the other sysctl.d directories.
const sysctlService = "systemd-sysctl.service"

func runSystemctl(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func waitReadyz(ctx context.Context, client *k8s.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := client.Readyz(ctx); err == nil {
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("kubernetes API server did not become ready within %s: %w", timeout, lastErr)
}

func readOSPrettyName() string {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			return strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`)
		}
	}
	return ""
}

func swapActive() bool {
	data, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return len(lines) > 1
}

func macForIP(ipStr string) string {
	target := net.ParseIP(ipStr)
	if target == nil {
		return ""
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if len(iface.HardwareAddr) == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.Equal(target) {
				return iface.HardwareAddr.String()
			}
		}
	}
	return ""
}
