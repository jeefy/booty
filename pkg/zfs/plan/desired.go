package plan

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

// ZFS user properties holding a clevis-sealed (tpm2, tang) dataset key.
const (
	JWEProperty        = "storage.bluefin.io:clevis-jwe"
	JWEPendingProperty = "storage.bluefin.io:clevis-jwe-pending"
)

var tangThumbprint = regexp.MustCompile(`^[A-Za-z0-9_-]{16,}$`)

// ValidateEncryption checks that e names a supported provider with the
// reference it needs.
func ValidateEncryption(e zfsv1.Encryption) error {
	r := e.KeyRef
	switch e.KeyProvider {
	case "tpm2":
	case "tang-clevis":
		if r == nil || (!strings.HasPrefix(r.TangURL, "http://") && !strings.HasPrefix(r.TangURL, "https://")) {
			return fmt.Errorf("tang-clevis needs an http(s) keyRef.tangUrl")
		}
		// The thumbprint is only needed to seal a new key (agent seal);
		// datasets sealed before it existed keep unlocking without it.
		if r.TangThumbprint != "" && !tangThumbprint.MatchString(r.TangThumbprint) {
			return fmt.Errorf("keyRef.tangThumbprint is not a JWK thumbprint")
		}
	case "kubernetes-secret", "passphrase":
		if r == nil || r.SecretName == "" || r.SecretKey == "" {
			return fmt.Errorf("%s needs keyRef.secretName and keyRef.secretKey", e.KeyProvider)
		}
	case "raw-keyfile":
		if r == nil || !filepath.IsAbs(r.KeyFilePath) || filepath.Clean(r.KeyFilePath) != r.KeyFilePath {
			return fmt.Errorf("raw-keyfile needs an absolute keyRef.keyFilePath")
		}
	case "":
		return fmt.Errorf("encryption.keyProvider is required")
	default:
		return fmt.Errorf("unsupported key provider %q", e.KeyProvider)
	}
	return nil
}

// KeyFormat is the ZFS keyformat and keylocation for e's provider: a
// passphrase for passphrase, a hex key on stdin for tpm2, tang-clevis
// and kubernetes-secret, a raw key file for raw-keyfile.
func KeyFormat(e zfsv1.Encryption) (format, location string) {
	switch e.KeyProvider {
	case "passphrase":
		return "passphrase", "prompt"
	case "raw-keyfile":
		return "raw", "file://" + e.KeyRef.KeyFilePath
	}
	return "hex", "prompt"
}

// VdevArgs renders vdevs (devices already resolved to paths) as zpool
// create/add arguments.
func VdevArgs(vdevs []zfsv1.Vdev) ([]string, error) {
	var out []string
	for i, v := range vdevs {
		class, layout := string(v.Class), string(v.Layout)
		if class == "" {
			class = "data"
		}
		if layout == "" {
			layout = "stripe"
		}
		if len(v.Devices) == 0 {
			return nil, fmt.Errorf("vdev %d has no devices", i)
		}
		for _, d := range v.Devices {
			if !filepath.IsAbs(d) {
				return nil, fmt.Errorf("vdev %d: device %q is not resolved to a path", i, d)
			}
		}
		switch class {
		case "data":
		case "log", "special", "dedup":
			out = append(out, class)
		case "cache", "spare":
			// Cache and spare devices take no layout.
			out = append(out, class)
			out = append(out, v.Devices...)
			continue
		default:
			return nil, fmt.Errorf("vdev %d: unknown class %q", i, class)
		}
		switch layout {
		case "stripe":
		case "mirror", "raidz1", "raidz2", "raidz3", "draid":
			out = append(out, layout)
		default:
			return nil, fmt.Errorf("vdev %d: unknown layout %q", i, layout)
		}
		out = append(out, v.Devices...)
	}
	return out, nil
}

// PoolProperties are the zpool properties spec sets ("" values omitted).
func PoolProperties(spec zfsv1.ZFSPoolSpec) map[string]string {
	onoff := func(b *bool) string {
		if b == nil {
			return ""
		}
		if *b {
			return "on"
		}
		return "off"
	}
	p := map[string]string{
		"autotrim":   onoff(spec.Autotrim),
		"autoexpand": onoff(spec.Autoexpand),
		"failmode":   spec.Failmode,
	}
	if spec.FastDedup != nil && spec.FastDedup.Quota != "" {
		p["dedup_table_quota"] = spec.FastDedup.Quota
	}
	for k, v := range p {
		if v == "" {
			delete(p, k)
		}
	}
	return p
}

// MutablePoolProperties are synced on an existing managed pool.
var MutablePoolProperties = []string{"autotrim", "autoexpand", "failmode", "dedup_table_quota"}

// PoolCreate renders `zpool create` for spec with vdev devices resolved.
// It never forces (-f): zpool refuses devices that carry a label.
func PoolCreate(spec zfsv1.ZFSPoolSpec, vdevs []zfsv1.Vdev) (Step, error) {
	if len(vdevs) == 0 {
		return Step{}, fmt.Errorf("spec.vdevs is empty")
	}
	argv := []string{"zpool", "create"}
	if spec.Ashift != nil {
		argv = append(argv, "-o", "ashift="+strconv.Itoa(int(*spec.Ashift)))
	}
	if spec.Compatibility != "" {
		argv = append(argv, "-o", "compatibility="+spec.Compatibility)
	}
	if spec.FastDedup != nil && spec.FastDedup.Enabled {
		argv = append(argv, "-o", "feature@fast_dedup=enabled")
	}
	argv = append(argv, propArgs("-o", PoolProperties(spec))...)
	args, err := VdevArgs(vdevs)
	if err != nil {
		return Step{}, err
	}
	argv = append(append(argv, spec.PoolName), args...)
	return Step{Argv: argv}, nil
}

// PoolAdd renders `zpool add` of new vdevs (no -f: a mismatched
// replication level is refused).
func PoolAdd(pool string, vdevs []zfsv1.Vdev) (Step, error) {
	args, err := VdevArgs(vdevs)
	if err != nil {
		return Step{}, err
	}
	return Step{Argv: append([]string{"zpool", "add", pool}, args...)}, nil
}

// DatasetProperties are the zfs properties spec sets.
func DatasetProperties(p *zfsv1.DatasetProperties) map[string]string {
	if p == nil {
		return map[string]string{}
	}
	m := map[string]string{
		"compression":  p.Compression,
		"recordsize":   p.Recordsize,
		"volblocksize": p.Volblocksize,
		"atime":        p.Atime,
		"sync":         p.Sync,
		"dedup":        p.Dedup,
		"direct":       p.Direct,
		"quota":        p.Quota,
		"refquota":     p.Refquota,
		"reservation":  p.Reservation,
	}
	if p.Copies != nil {
		m["copies"] = strconv.Itoa(int(*p.Copies))
	}
	for k, v := range m {
		if v == "" {
			delete(m, k)
		}
	}
	return m
}

// CreateOnlyDatasetProperties cannot be changed after creation.
var CreateOnlyDatasetProperties = []string{"volblocksize"}

// DatasetCreate renders `zfs create` for spec. With encryption the key is
// read from stdin (or the key file); a clevis-sealed key's JWE is passed
// in jwe and stored as a user property in the same command.
func DatasetCreate(spec zfsv1.ZFSDatasetSpec, jwe string) (Step, error) {
	argv := []string{"zfs", "create"}
	if spec.Type == "volume" {
		if spec.VolSize == nil || spec.VolSize.Value() <= 0 {
			return Step{}, fmt.Errorf("volSize is required for a volume")
		}
		argv = append(argv, "-V", strconv.FormatInt(spec.VolSize.Value(), 10))
	}
	props := DatasetProperties(spec.Properties)
	if spec.Type != "volume" {
		delete(props, "volblocksize")
	} else {
		delete(props, "recordsize")
	}
	argv = append(argv, propArgs("-o", props)...)
	var key *KeyInput
	if e := spec.Encryption; e != nil && e.Enabled {
		if err := ValidateEncryption(*e); err != nil {
			return Step{}, err
		}
		cipher := e.Cipher
		if cipher == "" {
			cipher = "aes-256-gcm"
		}
		format, location := KeyFormat(*e)
		argv = append(argv, "-o", "encryption="+cipher, "-o", "keyformat="+format, "-o", "keylocation="+location)
		if jwe != "" {
			argv = append(argv, "-o", JWEProperty+"="+jwe)
		}
		if location == "prompt" {
			key = &KeyInput{Purpose: KeyNew, Encryption: *e}
		}
	}
	return Step{Argv: append(argv, spec.Path), Key: key}, nil
}

// propArgs renders sorted "-o k=v" pairs.
func propArgs(flag string, m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		out = append(out, flag, k+"="+m[k])
	}
	return out
}

// SameValue compares a desired property value with the observed one from
// `zfs list -p`/`zpool get -p` (sizes are bytes there, "none" is 0).
func SameValue(want, got string) bool {
	if strings.EqualFold(want, got) {
		return true
	}
	w, ok1 := ParseSize(want)
	g, ok2 := ParseSize(got)
	return ok1 && ok2 && w == g
}

// ParseSize parses ZFS sizes: 4096, 128K, 1.5G, 10GiB, none (0).
func ParseSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "none" || s == "-" {
		return 0, true
	}
	if s == "" {
		return 0, false
	}
	u := strings.ToUpper(s)
	u = strings.TrimSuffix(u, "IB")
	u = strings.TrimSuffix(u, "B")
	mult := int64(1)
	if n := len(u); n > 0 {
		if i := strings.IndexByte("KMGTPE", u[n-1]); i >= 0 {
			mult = int64(1) << (10 * (i + 1))
			u = u[:n-1]
		}
	}
	f, err := strconv.ParseFloat(u, 64)
	if err != nil || f < 0 {
		return 0, false
	}
	return int64(f * float64(mult)), true
}
