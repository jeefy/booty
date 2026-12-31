package plan

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
)

var (
	poolT = Target{Kind: "ZFSPool", Name: "tank", Pool: "tank"}
	diskT = Target{Kind: "ZFSBlockDevice", Name: "/dev/disk/by-id/ata-X"}
	encT  = &zfsv1.Encryption{Enabled: true, KeyProvider: "kubernetes-secret", KeyRef: &zfsv1.KeyRef{SecretNamespace: "booty-zfs", SecretName: "k", SecretKey: "key"}}
	dsT   = Target{Kind: "ZFSDataset", Name: "tank/fs", Pool: "tank", Mountpoint: "/tank/fs", Encryption: encT}
)

func job(action string, t Target, params map[string]string) zfsv1.ZFSJobSpec {
	return zfsv1.ZFSJobSpec{NodeName: "n", Action: zfsv1.JobAction(action), TargetRef: zfsv1.TargetRef{Kind: t.Kind, Name: "obj"}, Parameters: params}
}

func TestJobRender(t *testing.T) {
	cases := []struct {
		action      string
		t           Target
		params      map[string]string
		cli         string
		destructive bool
		progress    Progress
	}{
		{"pool.scrub", poolT, nil, "zpool scrub tank", false, ProgressScan},
		{"pool.scrub", poolT, map[string]string{"op": "stop"}, "zpool scrub -s tank", false, ProgressNone},
		{"pool.trim", poolT, nil, "zpool trim -w tank", false, ProgressNone},
		{"pool.replace", poolT, map[string]string{"old": "ata-A", "new": "/dev/disk/by-id/ata-B"}, "zpool replace tank ata-A /dev/disk/by-id/ata-B", true, ProgressScan},
		{"pool.raidzExpand", poolT, map[string]string{"vdev": "raidz1-0", "device": "/dev/disk/by-id/ata-B"}, "zpool attach -w tank raidz1-0 /dev/disk/by-id/ata-B\n# RAIDZ expansion cannot be undone; the vdev keeps its parity level", true, ProgressNone},
		{"pool.checkpoint", poolT, nil, "zpool checkpoint tank", false, ProgressNone},
		{"pool.checkpoint", poolT, map[string]string{"op": "discard"}, "zpool checkpoint -d -w tank", true, ProgressNone},
		{"pool.upgrade", poolT, nil, "zpool upgrade tank\n# enabling new features is irreversible; older OpenZFS can no longer import the pool", true, ProgressNone},
		{"pool.import", poolT, map[string]string{"dir": "/var/tmp/pools", "readonly": "true"}, "zpool import -d /var/tmp/pools -o readonly=on tank", false, ProgressNone},
		{"pool.export", poolT, nil, "zpool export tank", true, ProgressNone},
		{"disk.locateLed", diskT, map[string]string{"state": "off"}, "ledctl locate_off=/dev/disk/by-id/ata-X", false, ProgressNone},
		{"disk.wipe", diskT, map[string]string{"mode": "discard"}, "zpool labelclear -f /dev/disk/by-id/ata-X || true\nwipefs -a /dev/disk/by-id/ata-X\nblkdiscard -f /dev/disk/by-id/ata-X", true, ProgressNone},
		{"disk.burnIn", diskT, map[string]string{"mode": "readonly"}, "badblocks -b 4096 -sv /dev/disk/by-id/ata-X", false, ProgressNone},
		{"disk.burnIn", diskT, nil, "badblocks -b 4096 -wsv /dev/disk/by-id/ata-X\n# badblocks -w overwrites the whole disk four times; expect many hours per TB", true, ProgressNone},
		{"disk.smartTest", diskT, map[string]string{"type": "long"}, "smartctl -t long /dev/disk/by-id/ata-X", false, ProgressSMART},
		{"dataset.unlock", dsT, nil, "zfs load-key -L prompt tank/fs < <current key from Secret booty-zfs/k[key]>\nzfs mount tank/fs", false, ProgressNone},
		{"dataset.rotateKey", dsT, map[string]string{"secretKey": "key2"}, "zfs change-key -o keyformat=hex -o keylocation=prompt tank/fs < <new key from Secret booty-zfs/k[key2]>\n# update the ZFSDataset's spec.encryption.keyRef to the new key after this job succeeds", true, ProgressNone},
		{"dataset.rollback", dsT, map[string]string{"snapshot": "daily-1", "recursive": "true"}, "zfs rollback -r tank/fs@daily-1\n# rollback discards every change made after the snapshot", true, ProgressNone},
		{"dataset.clone", dsT, map[string]string{"snapshot": "s", "target": "tank/copy"}, "zfs clone tank/fs@s tank/copy", false, ProgressNone},
		{"dataset.fioBenchmark", dsT, map[string]string{"runtime": "5"}, "fio --name=booty-bench --filename=/tank/fs/.booty-fio-bench --rw=randrw --bs=4k --size=1G --runtime=5 --time_based --ioengine=psync --unlink=1 --output-format=json", false, ProgressTimed},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		seen[c.action] = true
		p, err := Job(job(c.action, c.t, c.params), c.t)
		if err != nil {
			t.Errorf("%s: %v", c.action, err)
			continue
		}
		if p.CLI() != c.cli || p.Destructive != c.destructive || p.Progress != c.progress {
			t.Errorf("%s %v:\n got %q destructive=%v progress=%v\nwant %q", c.action, c.params, p.CLI(), p.Destructive, p.Progress, c.cli)
		}
	}
	for _, a := range Actions {
		if !seen[string(a)] {
			t.Errorf("no render test for %s", a)
		}
	}
}

func TestJobRenderErrors(t *testing.T) {
	bad := []struct {
		action string
		t      Target
		params map[string]string
	}{
		{"pool.scrub", diskT, nil},
		{"pool.scrub", poolT, map[string]string{"bogus": "1"}},
		{"pool.scrub", poolT, map[string]string{"op": "nuke"}},
		{"pool.replace", poolT, map[string]string{"old": "a", "new": "relative"}},
		{"pool.replace", poolT, map[string]string{"old": "a", "new": "/dev/../etc/passwd"}},
		{"pool.replace", poolT, map[string]string{"old": "-f", "new": "/dev/sdb"}},
		{"pool.raidzExpand", poolT, map[string]string{"vdev": "mirror-0", "device": "/dev/sdb"}},
		{"dataset.rollback", dsT, map[string]string{"snapshot": "a b"}},
		{"dataset.clone", dsT, map[string]string{"snapshot": "s", "target": "other/x"}},
		{"dataset.fioBenchmark", Target{Kind: "ZFSDataset", Name: "tank/fs", Mountpoint: "none"}, nil},
		{"dataset.fioBenchmark", dsT, map[string]string{"runtime": "99999"}},
		{"dataset.unlock", Target{Kind: "ZFSDataset", Name: "tank/fs"}, nil},
		{"pool.nope", poolT, nil},
	}
	for _, c := range bad {
		if _, err := Job(job(c.action, c.t, c.params), c.t); err == nil {
			t.Errorf("%s %v must fail", c.action, c.params)
		}
	}
}

func TestQuoteAndConfirmName(t *testing.T) {
	if got := Quote([]string{"clevis", "encrypt", "tang", `{"url":"http://t"}`}); got != `clevis encrypt tang '{"url":"http://t"}'` {
		t.Error(got)
	}
	if diskT.ConfirmName() != "ata-X" || poolT.ConfirmName() != "tank" {
		t.Error("confirm name")
	}
}

func i32(v int32) *int32 { return &v }
func bp(v bool) *bool    { return &v }

func TestPoolCreateAdd(t *testing.T) {
	spec := zfsv1.ZFSPoolSpec{PoolName: "tank", Ashift: i32(12), Autotrim: bp(true), Failmode: "continue", FastDedup: &zfsv1.FastDedup{Enabled: true, Quota: "auto"}}
	vdevs := []zfsv1.Vdev{
		{Class: "data", Layout: "mirror", Devices: []string{"/a", "/b"}},
		{Class: "special", Layout: "mirror", Devices: []string{"/c", "/d"}},
		{Class: "log", Layout: "stripe", Devices: []string{"/e"}},
		{Class: "cache", Layout: "stripe", Devices: []string{"/f"}},
		{Class: "spare", Devices: []string{"/g"}},
	}
	s, err := PoolCreate(spec, vdevs)
	if err != nil {
		t.Fatal(err)
	}
	want := "zpool create -o ashift=12 -o feature@fast_dedup=enabled -o autotrim=on -o dedup_table_quota=auto -o failmode=continue tank mirror /a /b special mirror /c /d log /e cache /f spare /g"
	if got := Quote(s.Argv); got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	if _, err := PoolCreate(spec, nil); err == nil {
		t.Error("no vdevs must fail")
	}
	if _, err := PoolCreate(spec, []zfsv1.Vdev{{Devices: []string{"ata-unresolved"}}}); err == nil {
		t.Error("unresolved device must fail")
	}
	a, err := PoolAdd("tank", []zfsv1.Vdev{{Layout: "raidz2", Devices: []string{"/a", "/b", "/c", "/d"}}})
	if err != nil || Quote(a.Argv) != "zpool add tank raidz2 /a /b /c /d" {
		t.Errorf("%v %v", a.Argv, err)
	}
}

func TestDatasetCreate(t *testing.T) {
	q := resource.MustParse("1Gi")
	s, err := DatasetCreate(zfsv1.ZFSDatasetSpec{Path: "tank/vol", Type: "volume", VolSize: &q, Properties: &zfsv1.DatasetProperties{Volblocksize: "16K", Recordsize: "1M", Copies: i32(2)}}, "")
	if err != nil || Quote(s.Argv) != "zfs create -V 1073741824 -o copies=2 -o volblocksize=16K tank/vol" || s.Key != nil {
		t.Fatalf("%v %v", s.Argv, err)
	}
	s, err = DatasetCreate(zfsv1.ZFSDatasetSpec{Path: "tank/sec", Type: "filesystem", Encryption: &zfsv1.Encryption{Enabled: true, KeyProvider: "tpm2"}}, "JWE")
	if err != nil || Quote(s.Argv) != "zfs create -o encryption=aes-256-gcm -o keyformat=hex -o keylocation=prompt -o storage.bluefin.io:clevis-jwe=JWE tank/sec" || s.Key == nil || s.Key.Purpose != KeyNew {
		t.Fatalf("%v %v", s.Argv, err)
	}
	s, err = DatasetCreate(zfsv1.ZFSDatasetSpec{Path: "tank/raw", Encryption: &zfsv1.Encryption{Enabled: true, KeyProvider: "raw-keyfile", KeyRef: &zfsv1.KeyRef{KeyFilePath: "/etc/zfs/raw.key"}}}, "")
	if err != nil || !strings.Contains(Quote(s.Argv), "keyformat=raw -o keylocation=file:///etc/zfs/raw.key") || s.Key != nil {
		t.Fatalf("%v %v", s.Argv, err)
	}
	for _, e := range []zfsv1.Encryption{{Enabled: true}, {Enabled: true, KeyProvider: "vault"}, {Enabled: true, KeyProvider: "tang-clevis"}, {Enabled: true, KeyProvider: "tang-clevis", KeyRef: &zfsv1.KeyRef{TangURL: "http://tang", TangThumbprint: "not a thumbprint"}}, {Enabled: true, KeyProvider: "tang-clevis", KeyRef: &zfsv1.KeyRef{TangURL: "httpx://tang", TangThumbprint: "AbCdEfGhIjKlMnOpQrSt"}}, {Enabled: true, KeyProvider: "passphrase", KeyRef: &zfsv1.KeyRef{SecretName: "x"}}, {Enabled: true, KeyProvider: "raw-keyfile", KeyRef: &zfsv1.KeyRef{KeyFilePath: "rel"}}} {
		if _, err := DatasetCreate(zfsv1.ZFSDatasetSpec{Path: "tank/x", Encryption: &e}, ""); err == nil {
			t.Errorf("%+v must fail", e)
		}
	}
}

func TestValidateEncryptionTangPinned(t *testing.T) {
	e := zfsv1.Encryption{Enabled: true, KeyProvider: "tang-clevis", KeyRef: &zfsv1.KeyRef{TangURL: "http://tang.lan", TangThumbprint: "AbCdEfGhIjKlMnOpQrSt"}}
	if err := ValidateEncryption(e); err != nil {
		t.Fatal(err)
	}
	// Existing datasets (sealed before thumbprints) still validate.
	e.KeyRef.TangThumbprint = ""
	if err := ValidateEncryption(e); err != nil {
		t.Fatal(err)
	}
}

func TestSameValue(t *testing.T) {
	for _, c := range [][2]string{{"128K", "131072"}, {"none", "0"}, {"1G", "1073741824"}, {"zstd", "ZSTD"}, {"10GiB", "10737418240"}} {
		if !SameValue(c[0], c[1]) {
			t.Errorf("%v", c)
		}
	}
	if SameValue("lz4", "zstd") || SameValue("1M", "131072") {
		t.Error("different values")
	}
}

func TestRotateKeyNilKeyRefNoPanic(t *testing.T) {
	tgt := Target{Kind: "ZFSDataset", Name: "tank/fs", Pool: "tank", Encryption: &zfsv1.Encryption{Enabled: true, KeyProvider: "raw-keyfile"}}
	// Must not panic on a raw-keyfile dataset whose KeyRef is nil, whatever the outcome.
	_, _ = Job(job("dataset.rotateKey", tgt, map[string]string{"keyFilePath": "/etc/zfs/k"}), tgt)
}
