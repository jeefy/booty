package infra

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
)

// InstallMinDuration is the lab Booty's --installMinDuration: how long
// after the install boot a netboot UKI fetch counts as "install finished"
// under --doInstallClearOn=next-boot when booty-install.service's success
// report did not arrive (pkg/server/bluefin.go bluefinInstallDone). The
// report marks a lab host installed just before it reboots (P9), so this
// fallback must never decide in the lab: an hour is longer than phase 0's
// install wait (45 minutes) and `lab smoke --install`'s (30 minutes). A
// lab install takes 28-41 s from one UKI fetch to the next, so a host
// whose report is lost gets the install again on every boot until the
// wait gives up, and phase0/node*-installed names the trigger that marked
// the host installed (topology.CheckInstallReported).
const InstallMinDuration = time.Hour

// updateSchedule is the lab Booty's --updateSchedule (spec §4.3): the
// cron schedule of the Flatcar, CoreOS, Bluefin and Secure Boot checks,
// moved to once a year so no check runs during a lab run. Booty still runs
// each check once at startup.
const updateSchedule = "0 0 1 1 *"

// LabBootyURL is the lab Booty's base URL as the lab VMs and the
// workstation reach it.
var LabBootyURL = "http://" + net.JoinHostPort(labenv.HostIP, strconv.Itoa(labenv.LabBootyHTTPPort))

// labBootyClient talks to the lab Booty directly, never through a proxy.
var labBootyClient = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

// labBootyHealthTimeout bounds the wait for /healthz after a start.
var labBootyHealthTimeout = 60 * time.Second

// bootyFlag renders one Booty flag. name is a pkg/config flag constant,
// so every flag the lab passes exists in cmd/main.go.
func bootyFlag(name string, value any) string { return fmt.Sprintf("--%s=%v", name, value) }

// LabBootyArgs is the lab Booty's command line after the binary:
// ProxyDHCP bound to virbr-blab only, the lab ports, the pinned Bluefin
// release and nothing else to download, installs cleared by
// booty-install.service's success report (--doInstallClearOn=next-boot,
// with the timing fallback out of reach: InstallMinDuration), the lab SSH
// key for `core` and, with the P2 fix, root on the installed disk, no
// platform, no auth and no scheduled version checks.
func LabBootyArgs(st labenv.State, bluefinVersion string) []string {
	return []string{
		bootyFlag(config.DataDir, st.BootyDataDir()),
		bootyFlag(config.ServerIP, labenv.HostIP),
		bootyFlag(config.HttpPort, labenv.LabBootyHTTPPort),
		bootyFlag(config.TFTPPort, labenv.LabBootyTFTPPort),
		bootyFlag(config.ProxyDHCP, true),
		bootyFlag(config.ProxyDHCPListen, labenv.Bridge),
		bootyFlag(config.BluefinVersion, bluefinVersion),
		bootyFlag(config.FlatcarChannel, config.ChannelNone),
		bootyFlag(config.CoreOSChannel, config.ChannelNone),
		bootyFlag(config.DoInstallClearOn, config.ClearOnNextBoot),
		bootyFlag(config.InstallMinDuration, InstallMinDuration),
		bootyFlag(config.SSHAuthorizedKeysFl, st.SSHKey()+".pub"),
		bootyFlag(config.Platform, config.PlatformOff),
		bootyFlag(config.Auth, auth.ModeNone),
		bootyFlag(config.UpdateSchedule, updateSchedule),
	}
}

// systemdRunArgs runs bin as the transient unit labenv.LabBootyUnit under
// the caller's uid and gid with CAP_NET_BIND_SERVICE as its only
// capability (ProxyDHCP binds UDP 67). --collect unloads the unit when it
// stops, even after a failure, so nothing named booty-lab-* lingers.
func systemdRunArgs(st labenv.State, uid, gid int, bin string, args []string) []string {
	return append([]string{
		"systemd-run",
		"--unit=" + labenv.LabBootyUnit,
		"--description=booty-lab: lab Booty",
		"--collect",
		"--uid=" + strconv.Itoa(uid),
		"--gid=" + strconv.Itoa(gid),
		"--working-directory=" + st.BootyDataDir(),
		"--property=AmbientCapabilities=CAP_NET_BIND_SERVICE",
		"--property=CapabilityBoundingSet=CAP_NET_BIND_SERVICE",
		"--",
		bin,
	}, args...)
}

// StartLabBooty (re)starts the lab Booty from bootyBin, copied to
// <state>/bin/booty first when it lives elsewhere, as labenv.LabBootyUnit.
// EnsureBluefin must have run. It refuses to start unless the lab nft
// table is loaded and the ports are free, waits for /healthz, and then
// fails closed: unless CheckLabBooty passes, it stops the unit again.
func StartLabBooty(ctx context.Context, env labenv.Env, v labenv.Versions, bootyBin string) error {
	st := env.State
	if err := StopLabBooty(ctx, env); err != nil {
		return err
	}
	if err := CheckNFT(ctx, env); err != nil {
		return err
	}
	for _, p := range []struct{ network, addr string }{
		{"tcp", net.JoinHostPort("", strconv.Itoa(labenv.LabBootyHTTPPort))},
		{"udp", net.JoinHostPort("", strconv.Itoa(labenv.LabBootyTFTPPort))},
	} {
		if err := portFree(p.network, p.addr); err != nil {
			return err
		}
	}
	if _, err := os.Stat(st.SSHKey() + ".pub"); err != nil {
		return fmt.Errorf("lab SSH key: %w (State.EnsureSSHKey creates it)", err)
	}
	bin := filepath.Join(st.BinDir(), "booty")
	if filepath.Clean(bootyBin) != bin {
		data, err := os.ReadFile(bootyBin)
		if err != nil {
			return err
		}
		if err := labenv.WriteFileAtomic(bin, data, 0o755); err != nil {
			return err
		}
	}
	// SELinux: systemd (init_t) may not execute user_tmp_t files, the
	// label of everything under /var/tmp. bin_t runs as
	// unconfined_service_t. The user owns the file, so no sudo is needed.
	if _, err := labenv.Output(env.Command(ctx, "chcon", "-t", "bin_t", bin)); err != nil {
		return err
	}
	args := systemdRunArgs(st, os.Getuid(), os.Getgid(), bin, LabBootyArgs(st, v.Get("BLUEFIN_VERSION")))
	if _, err := labenv.Output(env.Sudo(ctx, args...)); err != nil {
		return err
	}
	err := waitLabBooty(ctx, env)
	if err == nil {
		err = CheckLabBooty(ctx, env)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("lab Booty: %w (journalctl -u %s)", err, labenv.LabBootyUnit), StopLabBooty(ctx, env))
	}
	return nil
}

// waitLabBooty waits for /healthz to answer 200. It gives up at once
// when the unit is gone, which --collect makes happen on any exit.
func waitLabBooty(ctx context.Context, env labenv.Env) error {
	ctx, cancel := context.WithTimeout(ctx, labBootyHealthTimeout)
	defer cancel()
	for {
		loaded, err := labBootyLoaded(ctx, env)
		if err != nil {
			return err
		}
		if !loaded {
			return fmt.Errorf("%s exited", labenv.LabBootyUnit)
		}
		err = expectStatus(ctx, labBootyClient, http.MethodGet, LabBootyURL+"/healthz", http.StatusOK)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no healthy /healthz after %s: %w", labBootyHealthTimeout, err)
		case <-time.After(time.Second):
		}
	}
}

// StopLabBooty stops labenv.LabBootyUnit if it is loaded.
func StopLabBooty(ctx context.Context, env labenv.Env) error {
	loaded, err := labBootyLoaded(ctx, env)
	if err != nil || !loaded {
		return err
	}
	_, err = labenv.Output(env.Sudo(ctx, "systemctl", "stop", labenv.LabBootyUnit))
	return err
}

func labBootyLoaded(ctx context.Context, env labenv.Env) (bool, error) {
	out, err := labenv.Output(env.Command(ctx, "systemctl", "show", "--property=LoadState", "--value", labenv.LabBootyUnit))
	return strings.TrimSpace(out) == "loaded", err
}

// CheckLabBooty is the lab Booty's safety check: the unit is active, the
// lab nft table is loaded, and the unit's process listens where
// checkBindings allows and nowhere else.
func CheckLabBooty(ctx context.Context, env labenv.Env) error {
	pidOut, err := labenv.Output(env.Command(ctx, "systemctl", "show", "--property=MainPID", "--value", labenv.LabBootyUnit))
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidOut))
	if err != nil || pid <= 0 {
		return fmt.Errorf("%s is not running (MainPID %q)", labenv.LabBootyUnit, strings.TrimSpace(pidOut))
	}
	if err := CheckNFT(ctx, env); err != nil {
		return err
	}
	// Booty gains CAP_NET_BIND_SERVICE on exec, which makes it
	// non-dumpable: only root can map its sockets to its PID.
	udp, err := labenv.Output(env.Sudo(ctx, "ss", "-Hulnp"))
	if err != nil {
		return err
	}
	tcp, err := labenv.Output(env.Sudo(ctx, "ss", "-Htlnp"))
	if err != nil {
		return err
	}
	return checkBindings(udp, tcp, pid)
}

// checkBindings checks the `ss -Hulnp` and `ss -Htlnp` listings for the
// sockets of pid: ProxyDHCP's UDP 67 and 4011 bound to virbr-blab with
// SO_BINDTODEVICE, 67 on the limited broadcast address so libvirt's
// dnsmasq keeps its unicast renewals (ss prints
// 255.255.255.255%virbr-blab:67 and 0.0.0.0%virbr-blab:4011), TFTP on UDP
// 16969, HTTP on TCP 18080, and no other listener. TFTP and HTTP listen on
// every interface; the lab nft table drops them on all but virbr-blab and
// lo.
func checkBindings(udp, tcp string, pid int) error {
	dhcpLocal := map[string]string{
		"67":                        "255.255.255.255%" + labenv.Bridge,
		strconv.Itoa(proxyDHCPPort): "0.0.0.0%" + labenv.Bridge,
	}
	var errs []error
	var dhcpPorts []string
	for _, local := range socketsOf(udp, pid) {
		host, port := splitLocal(local)
		want, isDHCP := dhcpLocal[port]
		switch {
		case isDHCP:
			if host != want {
				errs = append(errs, fmt.Errorf("ProxyDHCP listens on %s, not %s:%s", local, want, port))
				continue
			}
			dhcpPorts = append(dhcpPorts, port)
		case port == strconv.Itoa(labenv.LabBootyTFTPPort):
		default:
			errs = append(errs, fmt.Errorf("unexpected UDP listener %s", local))
		}
	}
	slices.Sort(dhcpPorts)
	if !slices.Equal(dhcpPorts, []string{strconv.Itoa(proxyDHCPPort), "67"}) {
		errs = append(errs, fmt.Errorf("ProxyDHCP ports on %s are %v, want [67 %d]", labenv.Bridge, dhcpPorts, proxyDHCPPort))
	}
	httpSeen := false
	for _, local := range socketsOf(tcp, pid) {
		if _, port := splitLocal(local); port == strconv.Itoa(labenv.LabBootyHTTPPort) {
			httpSeen = true
			continue
		}
		errs = append(errs, fmt.Errorf("unexpected TCP listener %s", local))
	}
	if !httpSeen {
		errs = append(errs, fmt.Errorf("no HTTP listener on port %d", labenv.LabBootyHTTPPort))
	}
	return errors.Join(errs...)
}

// socketsOf returns the local address column of the ss lines whose
// process column names pid.
func socketsOf(listing string, pid int) []string {
	needle := "pid=" + strconv.Itoa(pid) + ","
	var out []string
	for _, line := range strings.Split(listing, "\n") {
		f := strings.Fields(line)
		if len(f) >= 6 && strings.Contains(strings.Join(f[5:], " "), needle) {
			out = append(out, f[3])
		}
	}
	return out
}

// splitLocal splits an ss local address ("255.255.255.255%virbr-blab:67",
// "*:18080", "[::]:16969") at its last colon.
func splitLocal(local string) (host, port string) {
	i := strings.LastIndex(local, ":")
	if i < 0 {
		return local, ""
	}
	return local[:i], local[i+1:]
}
