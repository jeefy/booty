package config

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/viper"
)

// Keys lists every viper key Booty reads, in declaration order. GET /config
// renders each of them with its effective value and where it came from.
var Keys = []string{
	FlatcarChannel, FlatcarVersion, CoreOSChannel, IgnitionFile, HardwareMap,
	CoreOSArchitecture, FlatcarArchitecture, Debug, UpdateSchedule, HttpPort,
	TFTPPort, TFTPBlockSize, TFTP, WebDir, DataDir, FlatcarURL, CoreOSURL, ServerIP,
	ServerHttpPort, JoinString, JoinStringFile, KubeadmJoin, JoinTokenTTL,
	Profile, K8sVersion, CNIVersion, CrictlVersion, ContainerdDisk,
	KubeletUnitsURL, DoInstallClearOn, Builtin,
	SSHAuthorizedKeys, SSHAuthorizedKeysFl, ProxyDHCP, ProxyDHCPListen,
	ProxyDHCPRelay, ProxyDHCPPorts, Version, Timestamp, AutoRegister,
	HostnameTemplate, BluefinRepo, BluefinVersion, BluefinKeyring,
	BluefinOCI, GithubToken,
	InstallMinDuration, ClusterDistribution, ControlPlane, ControlPlaneEndpt,
	ClusterCADir, CNI, CNIRelease, PodCIDR, ServiceCIDR, K0sTokenFile,
	Kubeconfig, ControlPlaneDisk, K0sVersion, EFIBootloader, SecureBoot,
	SecureBootIPXEShim, SecureBootIPXE, FedoraShimVersion, FedoraGrubVersion,
	SecureBootTrusted, Platform,
	Auth, OIDCIssuer, OIDCClientID, OIDCClientSecret, OIDCClientSecretFile,
	OIDCCAFile, OIDCCLIClientID, OIDCScopes, OIDCGroupsClaim, OIDCUsernameClaim,
	AuthPublicURL, AuthSessionTTL, AuthAdmins, AuthOperators, AuthViewers,
	AuthDefaultRole, FleetConsoleIdleTimeout, FleetConsoleMaxDuration,
}

// Where a setting's effective value comes from, mirroring viper's
// precedence: an explicitly passed flag beats the environment, which beats
// the built-in default.
const (
	SourceFlag    = "flag"
	SourceEnv     = "env"
	SourceDefault = "default"
)

// FlagChanged reports whether the operator passed the flag for key on the
// command line. cmd/main wires it to the root command's
// pflag.FlagSet.Changed; while it is nil (tests, library use) nothing is
// attributed to a flag.
var FlagChanged func(key string) bool

// legacyEnv are the pre-BOOTY_ environment names LoadConfig still binds.
var legacyEnv = map[string][]string{
	FlatcarVersion: {"FLATCAR_VERSION_PIN"},
	IgnitionFile:   {"IGNITION_FILE"},
	HardwareMap:    {"HARDWARE_MAP"},
}

// EnvName is the BOOTY_<KEY> environment variable viper reads for key.
func EnvName(key string) string {
	return "BOOTY_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
}

// SettingSource reports where the effective value of key comes from. Values
// Booty computes itself at startup (the autodetected serverIP, the derived
// serverHttpPort, the build stamp) count as defaults.
func SettingSource(key string) string {
	if FlagChanged != nil && FlagChanged(key) {
		return SourceFlag
	}
	if _, ok := os.LookupEnv(EnvName(key)); ok {
		return SourceEnv
	}
	for _, name := range legacyEnv[key] {
		if _, ok := os.LookupEnv(name); ok {
			return SourceEnv
		}
	}
	return SourceDefault
}

// SettingValue renders the effective value of key for display: bools and
// numbers via fmt, durations in Go notation, slices comma-joined.
func SettingValue(key string) string {
	switch v := viper.Get(key).(type) {
	case nil:
		return ""
	case string:
		return v
	case time.Duration:
		return v.String()
	case []string:
		return strings.Join(v, ", ")
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, ", ")
	default:
		return fmt.Sprint(v)
	}
}

// StringList reads a list setting such as --authAdmins. A string (a
// BOOTY_* environment variable) is split on commas and whitespace; a list
// (a flag, which pflag splits on commas, or a default) keeps its elements.
// Entries are trimmed and empty ones dropped. Not for values that contain
// spaces; SSH keys use SSHAuthorizedKeyList.
func StringList(key string) []string {
	return splitList(key, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// splitList reads the list setting key: a string is split where sep
// returns true, a list keeps its elements. Entries are trimmed and empty
// ones dropped; an unset key gives nil.
func splitList(key string, sep func(rune) bool) []string {
	var parts []string
	switch v := viper.Get(key).(type) {
	case nil:
		return nil
	case string:
		parts = strings.FieldsFunc(v, sep)
	default:
		parts = viper.GetStringSlice(key)
	}
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
