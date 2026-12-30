package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	v3_6 "github.com/coreos/ignition/v2/config/v3_6"
	ign36 "github.com/coreos/ignition/v2/config/v3_6/types"
	"github.com/jeefy/booty/pkg/autopilot/controller"
	"github.com/jeefy/booty/pkg/cluster"
	"github.com/jeefy/booty/pkg/cluster/k0s"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	ign "github.com/jeefy/booty/pkg/ignition"
	"github.com/jeefy/booty/pkg/power"
	"github.com/jeefy/booty/pkg/versions"
	"github.com/spf13/viper"
)

const (
	bluefinPathPrefix = "/bluefin/"
	// bluefinBootFile is the name Booty hands UEFI HTTP Boot clients; any
	// *.efi below /bluefin/<mac>/ serves the current netboot UKI.
	bluefinBootFile = "bluefin-server-netboot.efi"
	// bluefinNodeConfig is the name the netboot initrd HEADs next to the
	// UKI's URL when no Ignition credential is present.
	bluefinNodeConfig = "bluefin-node.ign"
	// bluefinInstalledName is the name booty-install.service POSTs to
	// once systemd-sysinstall has written the disk (handleBluefinInstalled).
	bluefinInstalledName = "installed"

	bluefinInstallUnit   = "booty-install.service"
	bluefinVarLabel      = "bluefin-var"
	bluefinVarMountUnit  = "var.mount"
	bluefinExtensionsDir = "/etc/extensions"
	bluefinK0sSysext     = "/var/lib/k0s/k0s.raw"
	bluefinK0sFirstBoot  = "k0s-first-boot.service"
	// bluefinESP is where run-bluefin-boot.mount mounts the ESP of the
	// running DDI, the installer's source.
	bluefinESP      = "/run/bluefin/boot"
	bluefinESPMount = "run-bluefin-boot.mount"

	// Booty's scripts live next to kubeadm-join.sh on Bluefin: /etc is
	// writable on a diskless node, /opt is not guaranteed to be.
	bluefinUpdateCheckScript  = "/etc/booty/update-check"
	bluefinHealthReportScript = "/etc/booty/health-report"

	// bluefinInstalledConfig holds, on the live system, the Ignition config
	// of the installed disk: booty-install.service hands it to
	// systemd-sysinstall as the ignition.config system credential.
	bluefinInstalledConfig = "/etc/booty/installed.ign"
	// bluefinInstalledExtensionsDir keeps an installed node's sysexts on its
	// persistent /var, where systemd-sysupdate's transfers put them too.
	bluefinInstalledExtensionsDir = "/var/lib/extensions"

	// bluefinSSHUser is the login the sshkeys builtin provisions on a
	// Bluefin node, the same name Flatcar and CoreOS use, so the SSH
	// actuator and operators treat every OS alike. The image ships root
	// locked ("!unprovisioned", projectbluefin/server #275, 26.10) and its
	// sshd runs without PAM, which refuses key logins to a locked account,
	// so root's authorized_keys are useless.
	bluefinSSHUser = "core"
	// bluefinSudoersFile grants core passwordless sudo, as upstream's
	// developer-mode recipe does (/etc/sudoers.d/50-<user>, 0440); the
	// image's sudo includes /etc/sudoers.d.
	bluefinSudoersFile = "/etc/sudoers.d/booty-core"
	// bluefinNoPassword is the shadow field of an account with no password
	// login that is not locked: useradd's default "!" locks the account,
	// which sshd (UsePAM no) refuses even for keys.
	bluefinNoPassword = "*"
)

// bluefinBootURL is the UEFI HTTP Boot URL of mac's netboot UKI. The MAC is
// written with dashes so no firmware URL parser trips over colons in the
// path; the route accepts either form.
func bluefinBootURL(mac string) string {
	return "http://" + config.ServerHostPort() + bluefinPathPrefix + strings.ReplaceAll(mac, ":", "-") + "/" + bluefinBootFile
}

// BluefinHTTPBoot is the ProxyDHCP HostHTTPBoot hook: a registered Bluefin
// host (or any unknown MAC under --autoRegister=bluefin) is offered its
// netboot UKI, an installed one that is not being reinstalled is offered
// nothing so its firmware boots the disk, and everyone else keeps the
// default answer.
func BluefinHTTPBoot(hw net.HardwareAddr) (string, bool) {
	mac := hw.String()
	host, ok := hardware.Get(mac)
	switch {
	case !ok:
		if viper.GetString(config.AutoRegister) == "bluefin" {
			return bluefinBootURL(mac), true
		}
		return "", false
	case host.OS != "bluefin":
		return "", false
	case host.Installed() && !host.DoInstall:
		return "", true
	}
	return bluefinBootURL(mac), true
}

// handleBluefinRequest serves /bluefin/<mac>/<name> to registered Bluefin
// hosts: bluefin-server-netboot_<version>.efi is that release's netboot UKI
// (any cached release), any other *.efi the host's target release's,
// bluefin-server-netboot_<version>.{linux,initrd,ucode} that UKI's section
// payload (the BIOS path), bluefin-server_<version>.raw the DDI of any
// cached release, SHA256SUMS(.gpg) and bluefin-node.ign (the host's
// Ignition config) the release the host netbooted last (its target when it
// has not netbooted yet, or that release was pruned): the initrd asking for
// them came from that kernel, and the target may have moved under it since
// (a boot loop the autopilot rolls back). The target release is the host's
// targetVersion, else current. POST installed is the install unit's
// success report (handleBluefinInstalled). It is routed before the mux
// (firmware never follows the mux's clean-path redirects) and answers HEAD
// like GET.
func (s *Server) handleBluefinRequest(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if slices.Contains(strings.Split(r.URL.Path, "/"), "..") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	rawMAC, name, ok := strings.Cut(strings.TrimPrefix(path.Clean(r.URL.Path), bluefinPathPrefix), "/")
	if !ok || name == "" || strings.Contains(name, "/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	mac, err := hardware.NormalizeMAC(rawMAC)
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if name == bluefinInstalledName {
		s.handleBluefinInstalled(w, r, mac)
		return
	}
	if r.Method == http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	switch {
	case strings.EqualFold(path.Ext(name), ".efi"):
		s.serveBluefinUKI(w, r, mac, name)
		return
	case isBluefinSectionName(name):
		s.serveBluefinUKISection(w, r, mac, name)
		return
	case name == bluefinNodeConfig:
		s.serveBluefinNodeConfig(w, r, mac)
		return
	}
	host, ok := hardware.Get(mac)
	if !ok || host.OS != "bluefin" {
		writeError(w, http.StatusNotFound, "host not registered as bluefin")
		return
	}
	switch {
	case name == versions.BluefinSumsFile || name == versions.BluefinSigFile:
		m, ok := bluefinBootedRelease(host)
		if !ok {
			writeError(w, http.StatusNotFound, "no Bluefin release cached yet")
			return
		}
		serveBluefinFile(w, r, m.Version, name, "application/octet-stream")
	case strings.HasPrefix(name, "bluefin-server_") && strings.HasSuffix(name, ".raw"):
		m, ok := bluefinManifestWhere(func(m versions.BluefinManifest) bool { return m.DDI == name })
		if !ok {
			writeError(w, http.StatusNotFound, "not a cached Bluefin release")
			return
		}
		serveBluefinFile(w, r, m.Version, name, "application/octet-stream")
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

// bluefinReleaseFor is the release host boots: its targetVersion when
// cached, else the current release.
func bluefinReleaseFor(host *hardware.Host) (versions.BluefinManifest, bool) {
	if target := versions.EffectiveTarget(host); target != "" {
		if m, ok := versions.BluefinManifestFor(target); ok {
			return m, true
		}
	}
	return versions.CurrentBluefinManifest()
}

// bluefinBootedRelease is the release the host's running initrd or OS
// came from (NetbootVersion, while cached), else the release it boots
// next.
func bluefinBootedRelease(host *hardware.Host) (versions.BluefinManifest, bool) {
	if host.NetbootVersion != "" {
		if m, ok := versions.BluefinManifestFor(host.NetbootVersion); ok {
			return m, true
		}
	}
	return bluefinReleaseFor(host)
}

// bluefinManifestWhere finds the cached release (newest first) match
// accepts; versioned file names resolve through it, so a host mid-boot on
// any retained release finishes.
func bluefinManifestWhere(match func(versions.BluefinManifest) bool) (versions.BluefinManifest, bool) {
	for _, m := range versions.CachedBluefinManifests() {
		if match(m) {
			return m, true
		}
	}
	return versions.BluefinManifest{}, false
}

// bluefinHost resolves a boot request to a registered Bluefin host. A real
// boot from an unknown MAC auto-registers it under --autoRegister=bluefin
// and is recorded as an unknown host otherwise; other --autoRegister values
// never register through this path.
func bluefinHost(r *http.Request, mac string) (*hardware.Host, bool) {
	host, ok := hardware.Get(mac)
	if !ok && !isPreview(r) {
		if viper.GetString(config.AutoRegister) == "bluefin" {
			host = autoRegister(mac, remoteIP(r))
			ok = host != nil
		} else {
			hardware.Observe(mac, remoteIP(r))
			slog.Warn("Unknown host requested a Bluefin netboot UKI", "mac", mac, "ip", remoteIP(r))
		}
	}
	return host, ok && host.OS == "bluefin"
}

// serveBluefinUKI answers the firmware's (or iPXE's) fetch of the netboot
// UKI, the start of an EFI netboot.
func (s *Server) serveBluefinUKI(w http.ResponseWriter, r *http.Request, mac, name string) {
	host, now, ok := bluefinBootHost(w, r, mac, hardware.PlatformEFI)
	if !ok {
		return
	}
	m, err := bluefinUKIFor(host, name)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	s.recordBluefinNetboot(r, mac, host, hardware.PlatformEFI, m.Version, m.NetbootUKI, now)
	serveBluefinFile(w, r, m.Version, m.NetbootUKI, efiContentType)
}

// bluefinBootHost is the shared start of every netboot fetch (the EFI UKI,
// the BIOS kernel): it resolves the host (auto-registering under
// --autoRegister=bluefin), finishes a pending install on EFI (see
// bluefinInstallDone), and answers 404 to an installed host that is not
// being reinstalled, so the firmware moves on to the disk.
func bluefinBootHost(w http.ResponseWriter, r *http.Request, mac, platform string) (*hardware.Host, time.Time, bool) {
	now := time.Now()
	host, ok := bluefinHost(r, mac)
	if !ok {
		writeError(w, http.StatusNotFound, "host not registered as bluefin")
		return nil, now, false
	}
	if !isPreview(r) && platform == hardware.PlatformEFI {
		host = bluefinInstallDone(mac, host, now)
	}
	if host.Installed() && !host.DoInstall {
		slog.Info("Installed Bluefin host asked to netboot; answering 404 so it boots its disk", "mac", mac, "platform", platform)
		writeError(w, http.StatusNotFound, "host is installed; set doInstall to reinstall it")
		return nil, now, false
	}
	return host, now, true
}

// recordBluefinNetboot records a real netboot: a GET stamps the platform
// and the release served (the initrd's checksum fetch depends on it) and,
// when the fetch came from the host itself (fromHost), booted, the IP and
// L0 for the autopilot and the power tracker; an EFI boot that installs
// (doInstall with an installDisk) stamps installServedAt. A BIOS boot never
// installs, so it stamps nothing that could later count as a finished
// install.
func (s *Server) recordBluefinNetboot(r *http.Request, mac string, host *hardware.Host, platform, version, file string, now time.Time) {
	if isPreview(r) {
		return
	}
	if r.Method == http.MethodGet {
		byHost := fromHost(r, host)
		ip, stamp := remoteIP(r), now.UTC().Format(time.RFC3339)
		if _, err := hardware.Update(mac, func(h *hardware.Host) {
			h.NetbootPlatform, h.NetbootVersion = platform, version
			if !byHost {
				return
			}
			h.Booted = stamp
			if ip != "" {
				h.IP = ip
			}
		}); err != nil {
			slog.Error("Could not record boot", "mac", mac, "error", err)
		}
		host.NetbootPlatform, host.NetbootVersion = platform, version
		if byHost {
			s.powerFetch(mac, power.FetchKernel)
			s.autopilotFetch(mac, controller.FetchKernel)
		} else {
			slog.Info("Bluefin netboot fetched from an address that is not the host's; not counting it as a boot", "mac", mac, "ip", ip, "hostIP", host.IP)
		}
	}
	if platform == hardware.PlatformEFI {
		recordInstallServed(mac, host, now)
	}
	slog.Info("Serving Bluefin netboot", "mac", mac, "platform", platform, "version", version, "file", file, "method", r.Method, "doInstall", host.DoInstall)
}

// bluefinInstallDone is the fallback of --doInstallClearOn=next-boot for
// Bluefin, for an install whose success report (handleBluefinInstalled)
// never arrived: the first netboot UKI fetch at least --installMinDuration
// after an install boot was served means systemd-sysinstall finished and
// rebooted, so doInstall is cleared and the host marked installed; an
// earlier one means the install failed and it is served again. It returns
// the host as it should be answered. 'booted' behaves the same for
// Bluefin: the installed disk runs no booty-booted.service, so it never
// POSTs /booted, and waiting for it would reinstall on every boot. The live
// install boot does POST /booted, before the disk is written, so
// handleBootedRequest leaves a pending Bluefin install alone. A host
// without installDisk never installs, so an installServedAt an older Booty
// left on it is ignored here and dropped by recordInstallServed.
func bluefinInstallDone(mac string, host *hardware.Host, now time.Time) *hardware.Host {
	if !host.DoInstall || host.InstallDisk == "" || viper.GetString(config.DoInstallClearOn) == config.ClearOnIgnition {
		return host
	}
	served, err := time.Parse(time.RFC3339, host.InstallServedAt)
	if err != nil {
		return host
	}
	if elapsed := now.Sub(served); elapsed < viper.GetDuration(config.InstallMinDuration) {
		slog.Info("Netboot again too soon after the install boot; keeping doInstall", "mac", mac, "elapsed", elapsed.Round(time.Second), "min", viper.GetDuration(config.InstallMinDuration))
		return host
	}
	if updated, _ := markBluefinInstalled(mac, "next boot after install"); updated != nil {
		return updated
	}
	return host
}

// recordInstallServed stamps installServedAt when this boot of a Bluefin
// host will install, so bluefinInstallDone can measure from it. A doInstall
// host without an installDisk is never served the install unit, so it is
// not stamped: its next netboot must not count as the reboot after an
// install. A stamp an older Booty left on such a host is dropped. An edit
// sends the whole record back, so only one made from a record fetched
// before this netboot can still bring the old stamp back with installDisk.
func recordInstallServed(mac string, host *hardware.Host, now time.Time) {
	if host == nil || host.OS != "bluefin" {
		return
	}
	if !bluefinInstallsNow(host) {
		if host.DoInstall && host.InstallDisk == "" && host.InstallServedAt != "" {
			if _, err := hardware.Update(mac, func(h *hardware.Host) {
				if h.InstallDisk == "" {
					h.InstallServedAt = ""
				}
			}); err != nil {
				slog.Error("Could not drop a leftover installServedAt", "mac", mac, "error", err)
			}
		}
		return
	}
	stamp := now.UTC().Format(time.RFC3339)
	if _, err := hardware.Update(mac, func(h *hardware.Host) { h.InstallServedAt = stamp }); err != nil {
		slog.Error("Could not record install served", "mac", mac, "error", err)
	}
}

// markBluefinInstalled clears doInstall and switches the host to mode
// installed, after which it gets no netboot answer until doInstall is set
// again. On a write failure the host is still returned when the change was
// applied in memory (see hardware.Update), so it is not reinstalled.
func markBluefinInstalled(mac, trigger string) (*hardware.Host, error) {
	return markBluefinInstalledIf(mac, trigger, nil)
}

// markBluefinInstalledIf is markBluefinInstalled for a caller that checked
// the host first: a non-nil still runs again on the record being written,
// under the database lock, and when it fails the host is left alone and
// errBluefinInstallChanged returned, so a /register that changed the
// install in between is not overwritten. A host deleted in between gets
// a nil host and hardware.ErrNotFound.
func markBluefinInstalledIf(mac, trigger string, still func(*hardware.Host) bool) (*hardware.Host, error) {
	changed := false
	updated, err := hardware.Update(mac, func(h *hardware.Host) {
		if still != nil && !still(h) {
			changed = true
			return
		}
		h.DoInstall, h.InstallServedAt, h.Mode = false, "", hardware.ModeInstalled
	})
	if changed {
		return nil, errBluefinInstallChanged
	}
	if errors.Is(err, hardware.ErrNotFound) {
		slog.Warn("Host deleted before it could be marked installed", "mac", mac)
		return nil, err
	}
	if err != nil {
		slog.Error("Could not mark Bluefin host installed", "mac", mac, "error", err)
		return updated, err
	}
	slog.Info("Cleared doInstall; Bluefin host now boots from disk", "mac", mac, "trigger", trigger)
	return updated, nil
}

// bluefinInstallsNow reports whether host's node config carries the install
// unit: doInstall with an installDisk, on an EFI netboot.
func bluefinInstallsNow(host *hardware.Host) bool {
	return host.DoInstall && host.InstallDisk != "" && !host.NetbootsBIOS()
}

// serveBluefinNodeConfig answers the initrd's HEAD and GET of
// bluefin-node.ign with the host's rendered Ignition config, 404 when there
// is nothing to configure. Only a real GET records the boot and, under
// --doInstallClearOn=ignition, marks an installing host installed: the
// config it just received carries the install unit.
func (s *Server) serveBluefinNodeConfig(w http.ResponseWriter, r *http.Request, mac string) {
	host, ok := hardware.Get(mac)
	if !ok || host.OS != "bluefin" {
		writeError(w, http.StatusNotFound, "host not registered as bluefin")
		return
	}
	preview := isPreview(r)
	cfg, err := s.renderBluefinNode(r.Context(), mac, host, !preview)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to render ignition config")
		return
	}
	if bluefinNodeEmpty(cfg) {
		writeError(w, http.StatusNotFound, "nothing to configure for this host")
		return
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode ignition config")
		return
	}
	if !preview && r.Method == http.MethodGet {
		if err := hardware.MarkBooted(mac, remoteIP(r), time.Now()); err != nil {
			slog.Error("Could not record boot", "mac", mac, "error", err)
		}
		s.powerFetch(mac, power.FetchIgnition)
		s.autopilotFetch(mac, controller.FetchIgnition)
		if bluefinInstallsNow(host) && viper.GetString(config.DoInstallClearOn) == config.ClearOnIgnition {
			_, _ = markBluefinInstalled(mac, "ignition fetch")
		}
		slog.Info("Serving Bluefin node Ignition", "mac", mac, "bytes", len(body))
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSONBody(w, r, http.StatusOK, body)
}

func serveBluefinFile(w http.ResponseWriter, r *http.Request, version, name, contentType string) {
	p := config.DataPath(config.BluefinDir, version, name)
	f, err := os.Open(p)
	if err != nil {
		slog.Error("Bluefin release file missing", "path", p, "error", err)
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	defer config.CloseQuietly(f, p)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// bluefinExtensions is what the host runs: its own extensions plus k0s
// when Booty provisions a k0s cluster, which every Bluefin host joins.
func (s *Server) bluefinExtensions(host *hardware.Host) []string {
	exts := slices.Clone(host.Extensions)
	if m := s.clusterManager; m != nil && m.Settings.Distribution == cluster.K0s && !slices.Contains(exts, hardware.ExtensionK0s) {
		exts = append(exts, hardware.ExtensionK0s)
	}
	slices.Sort(exts)
	return exts
}

// renderBluefinNode builds the Ignition config (spec 3.6.0) a Bluefin host
// boots with. Diskless nodes run Ignition on every boot on a fresh tmpfs
// root, so everything is idempotent: files overwrite, the state disk is
// created once and never wiped. mint says whether a k0s worker token or a
// kubeadm join token may be minted (false for previews); a real fetch also
// renders for the release the host netbooted, a preview for its target.
func (s *Server) renderBluefinNode(ctx context.Context, mac string, host *hardware.Host, mint bool) (ign36.Config, error) {
	var cfg ign36.Config
	cfg.Ignition.Version = ign36.MaxVersion.String()
	features := builtinFeatures()
	if features[ign.FeatureHostname] && host.Hostname != "" {
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile("/etc/hostname", host.Hostname+"\n", 0o644))
	}
	var keys []string
	if features[ign.FeatureSSHKeys] {
		var err error
		keys, err = ign.LoadSSHKeys(viper.GetString(config.SSHAuthorizedKeysFl), config.SSHAuthorizedKeyList())
		if err != nil {
			slog.Warn("Could not read SSH authorized keys file", "file", viper.GetString(config.SSHAuthorizedKeysFl), "error", err)
		}
		if len(keys) > 0 {
			addBluefinCoreUser(&cfg, keys)
			// Bluefin ships sshd disabled by preset; keys are useless without it.
			cfg.Systemd.Units = append(cfg.Systemd.Units, ign36.Unit{Name: "sshd.service", Enabled: boolPtr(true)})
		}
	}
	addBluefinBootyUnits(&cfg, mac, features)
	if host.StateDisk != "" {
		addBluefinStateDisk(&cfg, host.StateDisk)
	}

	release, haveRelease := bluefinReleaseFor(host)
	if mint {
		release, haveRelease = bluefinBootedRelease(host)
	}
	exts := s.bluefinExtensions(host)
	if len(exts) > 0 {
		if !haveRelease {
			slog.Warn("No Bluefin release cached; serving the node config without its extensions", "mac", mac, "extensions", exts)
		} else {
			addBluefinExtensions(&cfg, mac, release, exts)
		}
	}
	var node *k0s.Node
	if m := s.clusterManager; m != nil && m.Settings.Distribution == cluster.K0s {
		var err error
		node, err = m.K0sNodeFiles(ctx, hardware.Snapshot().Hosts, host, config.ServerHostPort(), mint)
		if err != nil {
			slog.Error("k0s node unavailable; serving the Bluefin node config without it", "mac", mac, "role", cluster.RoleOf(host), "error", err)
		}
		addK0sNode(&cfg, node)
	}
	if node == nil && slices.Contains(exts, hardware.ExtensionK0s) {
		// The image's k0s-first-boot.service runs the k0s sysext without
		// Booty's k0s node: outside --clusterDistribution=k0s, or when Booty
		// renders none for the host (an external control plane's controller,
		// a worker without a token, an error). Its k0s needs the inotify
		// limits all the same; Booty's k0s node carries them otherwise.
		f := k0s.InotifySysctlFile()
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile(f.Path, f.Contents, f.Mode))
	}
	if s.bluefinJoinsKubeadm(mac, host) {
		s.addBluefinKubeadmWorker(ctx, &cfg, mac, host, release, haveRelease, mint)
	}
	if host.DoInstall {
		switch {
		case host.NetbootsBIOS():
			slog.Warn("doInstall set but the host netbooted in legacy BIOS mode; installing needs UEFI, booting diskless without installing", "mac", mac)
		case host.InstallDisk == "":
			slog.Warn("doInstall set without installDisk; booting diskless without installing", "mac", mac)
		case !haveRelease:
			slog.Warn("doInstall set but no Bluefin release cached", "mac", mac)
		default:
			installed := bluefinInstalledNode(mac, host, release, exts, features[ign.FeatureHostname], keys)
			carry := !bluefinNodeEmpty(installed)
			if carry {
				body, err := json.Marshal(installed)
				if err != nil {
					return cfg, err
				}
				cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile(bluefinInstalledConfig, string(body), 0o600))
			}
			cfg.Systemd.Units = append(cfg.Systemd.Units, bluefinUnit(bluefinInstallUnit, bluefinInstallUnitContents(mac, release.Version, host.InstallDisk, carry)))
		}
	}

	if host.IgnitionFile == "" {
		return cfg, nil
	}
	user, err := renderUserIgnition(mac, host, "")
	if err != nil {
		return cfg, err
	}
	child, rpt, err := v3_6.ParseCompatibleVersion(user)
	if err != nil {
		slog.Error("Host Ignition template does not parse as Ignition 3.x", "mac", mac, "file", host.IgnitionFile, "error", err, "report", rpt.String())
		return cfg, err
	}
	return v3_6.Merge(cfg, child), nil
}

// addBluefinCoreUser provisions core (wheel, bash, no password login) with
// keys and a passwordless sudoers drop-in.
func addBluefinCoreUser(cfg *ign36.Config, keys []string) {
	user := ign36.PasswdUser{
		Name:         bluefinSSHUser,
		Groups:       []ign36.Group{"wheel"},
		Shell:        strPtr("/bin/bash"),
		PasswordHash: strPtr(bluefinNoPassword),
	}
	for _, k := range keys {
		user.SSHAuthorizedKeys = append(user.SSHAuthorizedKeys, ign36.SSHAuthorizedKey(k))
	}
	cfg.Passwd.Users = append(cfg.Passwd.Users, user)
	cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile(bluefinSudoersFile, bluefinSSHUser+" ALL=(ALL) NOPASSWD: ALL\n", 0o440))
}

// addBluefinBootyUnits gives a Bluefin node the booted callback, the
// update-check timer, the health report and the Wake-on-LAN .link file
// the Flatcar/CoreOS builtin fragment carries, honouring the same
// --builtin toggles; the scripts are inline files under /etc/booty.
func addBluefinBootyUnits(cfg *ign36.Config, mac string, features ign.Features) {
	server := config.ServerHostPort()
	if features[ign.FeatureBooted] {
		cfg.Systemd.Units = append(cfg.Systemd.Units, bluefinUnit(ign.BootedUnitName, ign.BootedUnit(server)))
	}
	if features[ign.FeatureUpdate] {
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile(bluefinUpdateCheckScript, ign.UpdateCheckScript(server), 0o755))
		cfg.Systemd.Units = append(cfg.Systemd.Units,
			ign36.Unit{Name: ign.UpdateServiceName, Contents: strPtr(ign.UpdateServiceFor(bluefinUpdateCheckScript))},
			bluefinUnit(ign.UpdateTimerName, ign.UpdateTimer),
		)
	}
	if features[ign.FeatureHealth] {
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile(bluefinHealthReportScript, ign.HealthReportScript(server), 0o755))
		cfg.Systemd.Units = append(cfg.Systemd.Units, bluefinUnit(ign.HealthUnitName, ign.HealthUnit(bluefinHealthReportScript)))
	}
	if features[ign.FeatureWoL] && mac != "" {
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile(ign.WoLLinkPath, ign.WoLLink(mac), 0o644))
	}
}

func bluefinNodeEmpty(cfg ign36.Config) bool {
	return len(cfg.Storage.Files) == 0 && len(cfg.Storage.Disks) == 0 && len(cfg.Storage.Filesystems) == 0 &&
		len(cfg.Storage.Directories) == 0 && len(cfg.Storage.Links) == 0 && len(cfg.Systemd.Units) == 0 &&
		len(cfg.Passwd.Users) == 0 && len(cfg.Passwd.Groups) == 0 && cfg.Ignition.Config.Merge == nil && cfg.Ignition.Config.Replace.Source == nil
}

func boolPtr(b bool) *bool         { return &b }
func strPtr(s string) *string      { return &s }
func intPtr(i int) *int            { return &i }
func bluefinOverwrite() ign36.Node { return ign36.Node{Overwrite: boolPtr(true)} }

// bluefinInlineFile overwrites path on every boot: Ignition refuses to
// write over an existing file otherwise, and /var may be persistent.
func bluefinInlineFile(p, contents string, mode int) ign36.File {
	n := bluefinOverwrite()
	n.Path = p
	return ign36.File{Node: n, FileEmbedded1: ign36.FileEmbedded1{Contents: ign36.Resource{Source: strPtr(ign.DataURL(contents))}, Mode: intPtr(mode)}}
}

func bluefinRemoteFile(p, source, sha256 string) ign36.File {
	n := bluefinOverwrite()
	n.Path = p
	return ign36.File{Node: n, FileEmbedded1: ign36.FileEmbedded1{
		Contents: ign36.Resource{Source: strPtr(source), Verification: ign36.Verification{Hash: strPtr("sha256-" + sha256)}},
		Mode:     intPtr(0o644),
	}}
}

func bluefinUnit(name, contents string) ign36.Unit {
	return ign36.Unit{Name: name, Enabled: boolPtr(true), Contents: strPtr(contents)}
}

// addBluefinStateDisk keeps /var on disk: partition and xfs labelled
// bluefin-var, created when missing and never wiped, mounted by the real
// root's var.mount (as tests/fixtures/ignition/var-on-disk.ign in
// projectbluefin/server). The filesystem also names path /var so
// Ignition's mount stage writes the config's /var files onto the disk
// instead of the tmpfs var.mount later covers.
func addBluefinStateDisk(cfg *ign36.Config, disk string) {
	cfg.Storage.Disks = append(cfg.Storage.Disks, ign36.Disk{
		Device:     disk,
		WipeTable:  boolPtr(false),
		Partitions: []ign36.Partition{{Number: 1, Label: strPtr(bluefinVarLabel), WipePartitionEntry: boolPtr(false)}},
	})
	cfg.Storage.Filesystems = append(cfg.Storage.Filesystems, ign36.Filesystem{
		Device:         "/dev/disk/by-partlabel/" + bluefinVarLabel,
		Format:         strPtr("xfs"),
		Label:          strPtr(bluefinVarLabel),
		Path:           strPtr("/var"),
		WipeFilesystem: boolPtr(false),
	})
	cfg.Systemd.Units = append(cfg.Systemd.Units, bluefinUnit(bluefinVarMountUnit, `[Unit]
Description=Persistent /var on the Ignition-provisioned disk

[Mount]
What=/dev/disk/by-label/`+bluefinVarLabel+`
Where=/var
Type=xfs
Options=defaults

[Install]
WantedBy=local-fs.target
`))
}

// addBluefinExtensions downloads the opted-in sysexts from Booty's copy of
// the release. zfs, kubestellar and the NVIDIA driver flavours land in
// /etc/extensions under their versioned name (their extension-release file
// is extension-release.<name>_<version>); nvidia-container-toolkit, on its
// own version axis like k0s, lands under its stable name
// (extension-release.nvidia-container-toolkit); k0s is placed where
// k0s-first-boot.service picks it up.
func addBluefinExtensions(cfg *ign36.Config, mac string, release versions.BluefinManifest, exts []string) {
	for _, name := range exts {
		sysext, ok := release.Sysexts[name]
		if !ok {
			slog.Warn("Bluefin release has no such sysext; skipping it", "mac", mac, "extension", name, "version", release.Version)
			continue
		}
		source := bluefinSysextURL(release.Version, sysext)
		if name == hardware.ExtensionK0s {
			cfg.Storage.Files = append(cfg.Storage.Files, bluefinRemoteFile(bluefinK0sSysext, source, sysext.Sha256))
			cfg.Systemd.Units = append(cfg.Systemd.Units, ign36.Unit{Name: bluefinK0sFirstBoot, Enabled: boolPtr(true)})
			continue
		}
		if name == hardware.ExtensionZFS {
			addBluefinZFSImport(cfg)
		}
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinRemoteFile(filepath.Join(bluefinExtensionsDir, bluefinSysextFile(name, sysext)), source, sysext.Sha256))
	}
}

// bluefinZFSImportLinks are the links, path then target, that `systemctl
// enable zfs-import-cache.service zfs-import.target` makes.
var bluefinZFSImportLinks = [][2]string{
	{"/etc/systemd/system/zfs-import.target.wants/zfs-import-cache.service", "/usr/lib/systemd/system/zfs-import-cache.service"},
	{"/etc/systemd/system/zfs.target.wants/zfs-import.target", "/usr/lib/systemd/system/zfs-import.target"},
}

// addBluefinZFSImport makes a host with the zfs sysext import its pools at
// every boot. Bluefin Server's sysext has zfs.target want only
// zfs-import-scan.service, which is skipped once /etc/zfs/zpool.cache is not
// empty, and zpool create writes that cachefile, so a pool was not imported
// again after a reboot. zfs-import-cache.service imports the pools the
// cachefile lists, so a pool exported on purpose stays exported, and
// zfs-import.target orders zfs-mount.service after the import. They are
// links, not enabled units: Ignition enables a unit through a preset, and
// these units come with the sysext, which an installed disk merges only
// after Ignition has run on its first boot.
func addBluefinZFSImport(cfg *ign36.Config) {
	for _, l := range bluefinZFSImportLinks {
		n := bluefinOverwrite()
		n.Path = l[0]
		cfg.Storage.Links = append(cfg.Storage.Links, ign36.Link{Node: n, LinkEmbedded1: ign36.LinkEmbedded1{Target: strPtr(l[1]), Hard: boolPtr(false)}})
	}
}

// bluefinSysextURL is where Booty serves a sysext of a cached release.
func bluefinSysextURL(version string, sysext versions.BluefinSysext) string {
	return "http://" + config.ServerHostPort() + "/data/" + path.Join(config.BluefinDir, version, sysext.File)
}

// bluefinSysextFile is the name a sysext is merged under: its versioned
// release file name, except nvidia-container-toolkit, which keeps its
// stable name.
func bluefinSysextFile(name string, sysext versions.BluefinSysext) string {
	if name == hardware.ExtensionNvidiaContainerToolkit {
		return name + ".raw"
	}
	return sysext.File
}

// bluefinInstalledNode is the Ignition config the installed disk applies.
// systemd-sysinstall stores it next to the installed UKI as the
// ignition.config system credential (sealed to the TPM when there is one,
// else with the null key); the disk initrd's bluefin-ignition-credentials
// imports it and Ignition applies it on every boot. It carries what the
// node must keep: the hostname, root's SSH keys with sshd enabled (the
// image ships root locked, so root gets passwordHash "*", like core on the
// live system), core exactly as the live system has it, because the SSH
// actuator logs in as core (pkg/autopilot/actuator/ssh.go), per
// extension a unit that fetches the sysext from Booty once, checked by
// sha256, and with zfs the links that import the pools at boot
// (addBluefinZFSImport). Booty's own units and k0s stay on the live system.
func bluefinInstalledNode(mac string, host *hardware.Host, release versions.BluefinManifest, exts []string, hostname bool, keys []string) ign36.Config {
	var cfg ign36.Config
	cfg.Ignition.Version = ign36.MaxVersion.String()
	if hostname && host.Hostname != "" {
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile("/etc/hostname", host.Hostname+"\n", 0o644))
	}
	if len(keys) > 0 {
		root := ign36.PasswdUser{Name: "root", PasswordHash: strPtr(bluefinNoPassword)}
		for _, k := range keys {
			root.SSHAuthorizedKeys = append(root.SSHAuthorizedKeys, ign36.SSHAuthorizedKey(k))
		}
		cfg.Passwd.Users = append(cfg.Passwd.Users, root)
		addBluefinCoreUser(&cfg, keys)
		cfg.Systemd.Units = append(cfg.Systemd.Units, ign36.Unit{Name: "sshd.service", Enabled: boolPtr(true)})
	}
	var fetchers []string
	for _, name := range exts {
		sysext, ok := release.Sysexts[name]
		switch {
		case name == hardware.ExtensionK0s:
			slog.Warn("The installed disk does not carry the k0s sysext; it runs on the netbooted node only", "mac", mac)
		case ok:
			unit := "booty-sysext-" + name + ".service"
			cfg.Systemd.Units = append(cfg.Systemd.Units, bluefinUnit(unit, bluefinSysextUnitContents(name, release.Version, sysext, fetchers)))
			fetchers = append(fetchers, unit)
			if name == hardware.ExtensionZFS {
				addBluefinZFSImport(&cfg)
			}
		}
	}
	return cfg
}

// bluefinSysextUnitContents fetches a sysext from Booty onto an installed
// node, checks its sha256 before putting it in place, and merges it. It
// runs until the sysext is there, retrying on failure.
//
// On the installed disk's first boot nothing is merged at boot, so the
// image skips bluefin-sysext-activate.service, which starts the units a
// sysext ships (zfs.target and its module load). After the merge the unit
// therefore reloads and starts it again, the sequence of Bluefin's own
// bluefin-sysext-fetch. Like the image's own boot oneshots it stays active
// once done (RemainAfterExit), so activate's re-request of multi-user.target
// finds it active instead of starting it again. It is ordered after the
// module loaders because a refresh briefly unmerges /usr.
//
// earlier names the fetch units emitted before this one. The unit is
// ordered after them and after bluefin-sysext-activate.service, so the
// units run one at a time in name order. In parallel, one unit's activate
// would queue its sysext's module load while another is still downloading.
// The other's After= on the module loaders does not hold it then, because
// ordering only gates when a job starts, so its refresh can unmerge /usr
// while the load reads it, and the load fails. At boot all the units' jobs
// are queued together. Each waits for the unit before it, which queues
// activate's job as its last step; activate queues the module loads
// (through multi-user.target) before it finishes, so the next unit waits
// for them as well before it downloads. Each unit names every earlier one,
// not just the one before it, because ordering does not pass through a
// unit that has no queued job: a retry of an earlier unit that is queued
// while this one still waits holds this one back too.
//
// A unit whose attempt fails does not hold the later ones back: they start
// while it waits to retry. Its retry then runs alongside them, so the race
// is back in both directions: its refresh can fail a later sysext's module
// load, and once the retry succeeds, its activate queues its own module
// load, which a later unit already downloading does not wait for (ordering
// again), so that unit's refresh can fail it. The activate that the
// refreshing unit starts next can run a failed load again; at the latest
// it runs on the next boot, which merges the sysexts at boot.
//
// Only the module loaders are waited for, as in bluefin-sysext-fetch. A
// sysext's other units that read /usr are not: nvidia-ldconfig.service
// (After=systemd-sysext.service only, RemainAfterExit) can still meet the
// next unit's refresh and leave the linker cache without the NVIDIA
// libraries until the next boot.
func bluefinSysextUnitContents(name, version string, sysext versions.BluefinSysext, earlier []string) string {
	file := bluefinSysextFile(name, sysext)
	target := path.Join(bluefinInstalledExtensionsDir, file)
	partial := path.Join(bluefinInstalledExtensionsDir, "."+file+".booty")
	after := ""
	if len(earlier) > 0 {
		after = "After=" + strings.Join(earlier, " ") + "\n"
	}
	return `[Unit]
Description=Booty: fetch the ` + name + ` sysext
Wants=network-online.target
After=network-online.target
After=systemd-sysext.service zfs-load-module.service nvidia-load.service
After=bluefin-sysext-activate.service
` + after + `ConditionPathExists=!` + target + `

[Service]
Type=oneshot
RemainAfterExit=yes
Restart=on-failure
RestartSec=30s
ExecStart=/usr/bin/mkdir -p ` + bluefinInstalledExtensionsDir + `
ExecStart=/usr/bin/curl -fsS --retry 10 --retry-delay 3 --retry-all-errors -o ` + partial + ` ` + bluefinSysextURL(version, sysext) + `
ExecStart=/bin/bash -c 'echo "` + sysext.Sha256 + `  ` + partial + `" | /usr/bin/sha256sum -c -'
ExecStart=/usr/bin/mv -f ` + partial + ` ` + target + `
ExecStart=/usr/bin/systemd-sysext refresh
ExecStart=/usr/bin/systemctl daemon-reload
ExecStart=/usr/bin/systemctl start --no-block bluefin-sysext-activate.service

[Install]
WantedBy=multi-user.target
`
}

func addK0sNode(cfg *ign36.Config, node *k0s.Node) {
	if node == nil {
		return
	}
	for _, f := range node.Files {
		cfg.Storage.Files = append(cfg.Storage.Files, bluefinInlineFile(f.Path, f.Contents, f.Mode))
	}
	for _, u := range node.Units {
		unit := ign36.Unit{Name: u.Name, Contents: strPtr(u.Contents)}
		if u.WantedBy != "" {
			unit.Enabled = boolPtr(true)
		}
		cfg.Systemd.Units = append(cfg.Systemd.Units, unit)
	}
}

// bluefinInstallUnitContents installs the running DDI to disk with
// systemd-sysinstall, reports the finished install to Booty and reboots
// into the disk; the disk UKI comes from the ESP of the DDI the node
// booted. carry stores bluefinInstalledConfig with it as the
// ignition.config credential.
//
// systemd-sysinstall runs with --reboot=no and the unit reboots through
// SuccessAction=reboot. A oneshot runs its ExecStart lines in order and
// stops at the first that fails, so the report runs only after
// systemd-sysinstall exited 0, when the disk is complete. Under
// --doInstallClearOn=next-boot and booted the report is what marks the
// host installed (handleBluefinInstalled), so the netboot after the reboot
// gets no answer and the firmware boots the disk; bluefinInstallDone's
// timing rule is left for a report that never arrives. The report names
// the disk, so it counts only for the install it is about; systemd
// expands % specifiers in ExecStart, so the '%' of the URL's escapes is
// doubled. The report's '-' keeps a report Booty never got from failing
// the unit: the disk is written, and the host must still reboot into it.
// --max-time bounds each attempt, as a oneshot has no start timeout and a
// hung Booty would otherwise hold the reboot forever. A failed
// systemd-sysinstall fails the unit, which then neither reports nor
// reboots, and the live system stays up. The unit has no RemainAfterExit:
// it would stay active, and SuccessAction would never fire.
func bluefinInstallUnitContents(mac, version, disk string, carry bool) string {
	kernel := fmt.Sprintf("%s/EFI/Linux/bluefin-server-%s.efi", bluefinESP, version)
	credential := ""
	if carry {
		credential = " --load-credential=ignition.config:" + bluefinInstalledConfig
	}
	return `[Unit]
Description=Booty: install Bluefin Server ` + version + ` to ` + disk + `
Wants=network-online.target
After=network-online.target ` + bluefinESPMount + `
Requires=` + bluefinESPMount + `
SuccessAction=reboot

[Service]
Type=oneshot
ExecStart=/usr/bin/systemd-sysinstall --erase=yes --confirm=no --variables=yes --reboot=no --definitions=` + bluefinESP + `/bluefin/repart.d --kernel=` + kernel + credential + ` ` + disk + `
ExecStart=-/usr/bin/curl -fsS --max-time 10 --retry 5 --retry-connrefused -X POST ` + strings.ReplaceAll(bluefinInstalledURL(mac, disk), "%", "%%") + `

[Install]
WantedBy=multi-user.target
`
}
