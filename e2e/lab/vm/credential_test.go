package vm

import (
	"context"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBk+q/9yLAB0key booty-lab"

// smbiosDoc is the part of a domain that carries SMBIOS OEM strings.
type smbiosDoc struct {
	SMBIOS []struct {
		Mode string `xml:"mode,attr"`
	} `xml:"os>smbios"`
	SysInfo []struct {
		Type    string   `xml:"type,attr"`
		Entries []string `xml:"oemStrings>entry"`
	} `xml:"sysinfo"`
}

func parseSMBIOS(t *testing.T, doc string) smbiosDoc {
	t.Helper()
	var d smbiosDoc
	if err := xml.Unmarshal([]byte(doc), &d); err != nil {
		t.Fatalf("parse: %v\n%s", err, doc)
	}
	return d
}

func wsDoc(t *testing.T) string {
	t.Helper()
	doc, err := domainXML(labenv.WS2, labenv.State{Root: "/lab"}, true)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// added matches the two pieces WithCredential adds.
var added = regexp.MustCompile(`(?s)<smbios mode='sysinfo'/>|<sysinfo type='smbios'>.*?</sysinfo>\n?`)

func TestWithCredential(t *testing.T) {
	doc := wsDoc(t)
	out, err := WithCredential(doc, SSHKeyCredential, testKey)
	if err != nil {
		t.Fatal(err)
	}
	d := parseSMBIOS(t, out)
	if len(d.SMBIOS) != 1 || d.SMBIOS[0].Mode != "sysinfo" {
		t.Errorf("os/smbios = %+v, want one with mode sysinfo", d.SMBIOS)
	}
	want := "io.systemd.credential:ssh.authorized_keys.root=" + testKey
	if len(d.SysInfo) != 1 || d.SysInfo[0].Type != "smbios" ||
		len(d.SysInfo[0].Entries) != 1 || d.SysInfo[0].Entries[0] != want {
		t.Errorf("sysinfo = %+v, want one smbios entry %q", d.SysInfo, want)
	}
	if rest := added.ReplaceAllString(out, ""); rest != doc {
		t.Errorf("WithCredential changed more than it added:\n%s", out)
	}
	again, err := WithCredential(out, SSHKeyCredential, testKey)
	if err != nil || again != out {
		t.Errorf("second WithCredential = %v, changed %v", err, again != out)
	}
}

// TestWithCredentialDumped checks that the entry libvirt writes back in
// `virsh dumpxml` (double quotes, its own layout) counts as present.
func TestWithCredentialDumped(t *testing.T) {
	dumped := `<domain type="kvm">
  <name>booty-lab-ws2</name>
  <os firmware="efi">
    <type arch="x86_64" machine="pc-q35-11.1">hvm</type>
    <smbios mode="sysinfo"/>
  </os>
  <sysinfo type="smbios">
    <oemStrings>
      <entry>io.systemd.credential:ssh.authorized_keys.root=` + testKey + `</entry>
    </oemStrings>
  </sysinfo>
</domain>
`
	out, err := WithCredential(dumped, SSHKeyCredential, testKey)
	if err != nil || out != dumped {
		t.Errorf("WithCredential(dumped) = %v, changed %v", err, out != dumped)
	}
}

func TestWithCredentialEscapes(t *testing.T) {
	value := `a<b>&"c'`
	out, err := WithCredential(wsDoc(t), "lab.test", value)
	if err != nil {
		t.Fatal(err)
	}
	d := parseSMBIOS(t, out)
	if len(d.SysInfo) != 1 || len(d.SysInfo[0].Entries) != 1 ||
		d.SysInfo[0].Entries[0] != "io.systemd.credential:lab.test="+value {
		t.Errorf("sysinfo = %+v", d.SysInfo)
	}
}

func TestWithCredentialRejects(t *testing.T) {
	doc := wsDoc(t)
	withKey, err := WithCredential(doc, SSHKeyCredential, testKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, doc, cred, value, err string
	}{
		{"empty name", doc, "", testKey, `credential name "" is not valid`},
		{"slash", doc, "a/b", testKey, `credential name "a/b" is not valid`},
		{"equals", doc, "a=b", testKey, `credential name "a=b" is not valid`},
		{"dot", doc, ".", testKey, `credential name "." is not valid`},
		{"empty value", doc, SSHKeyCredential, "", "credential ssh.authorized_keys.root: the value must be one non-empty line"},
		{"newline", doc, SSHKeyCredential, testKey + "\nx", "credential ssh.authorized_keys.root: the value must be one non-empty line"},
		{"other value", withKey, SSHKeyCredential, "ssh-ed25519 other", "the domain already has SMBIOS settings; WithCredential only adds them to a domain without any"},
		{"host smbios", strings.Replace(doc, "</os>", "<smbios mode='host'/></os>", 1), SSHKeyCredential, testKey, "the domain already has SMBIOS settings; WithCredential only adds them to a domain without any"},
		{"no os", "<domain type='kvm'><name>booty-lab-ws2</name></domain>", SSHKeyCredential, testKey, "the domain XML has 0 </os>, want 1"},
		{"bad XML", "<domain><os></domain>", SSHKeyCredential, testKey, "parse domain XML: XML syntax error on line 1: element <os> closed by </domain>"},
		{"two os", strings.Replace(doc, "<features>", "<os></os><features>", 1), SSHKeyCredential, testKey, "the domain XML has 2 </os>, want 1"},
		{"not a domain", "<network></network>", SSHKeyCredential, testKey, "parse domain XML: expected element type <domain> but have <network>"},
	} {
		out, err := WithCredential(tc.doc, tc.cred, tc.value)
		if err == nil || err.Error() != tc.err {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
		}
		if out != "" {
			t.Errorf("%s: returned a document with the error", tc.name)
		}
	}
}

// TestWithCredentialValidates checks the result against libvirt's schema
// when virt-xml-validate is installed.
func TestWithCredentialValidates(t *testing.T) {
	validate, err := exec.LookPath("virt-xml-validate")
	if err != nil {
		t.Skip("virt-xml-validate not installed")
	}
	out, err := WithCredential(wsDoc(t), SSHKeyCredential, testKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ws2.xml")
	if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command(validate, path, "domain").CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, b)
	}
}

// credVirsh serves $FAKE/dom.xml for dumpxml, keeps a copy of every
// defined file as $FAKE/dom.xml and logs each call to $FAKE/log.
const credVirsh = `#!/bin/sh
shift 2 # -c qemu:///system
echo "$*" >> "$FAKE/log"
case "$1" in
dumpxml) cat "$FAKE/dom.xml" ;;
define) cp "$2" "$FAKE/dom.xml" ;;
esac
`

func TestSetCredential(t *testing.T) {
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "virsh"), []byte(credVirsh), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake, "dom.xml"), []byte(wsDoc(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	env := labenv.NewEnv(labenv.State{Root: t.TempDir()})
	env.Extra = map[string]string{"PATH": fake + ":" + os.Getenv("PATH"), "FAKE": fake}
	ctx := context.Background()
	for range 2 {
		if err := SetCredential(ctx, env, labenv.WS2.Domain(), SSHKeyCredential, testKey); err != nil {
			t.Fatal(err)
		}
	}
	log, err := os.ReadFile(filepath.Join(fake, "log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(lines) != 3 || lines[0] != "dumpxml --inactive booty-lab-ws2" ||
		!strings.HasPrefix(lines[1], "define "+env.State.VMDir("ws2")+"/.domain-") ||
		lines[2] != "dumpxml --inactive booty-lab-ws2" {
		t.Errorf("virsh calls:\n%s", log)
	}
	dom, err := os.ReadFile(filepath.Join(fake, "dom.xml"))
	if err != nil {
		t.Fatal(err)
	}
	d := parseSMBIOS(t, string(dom))
	if len(d.SysInfo) != 1 || len(d.SysInfo[0].Entries) != 1 ||
		d.SysInfo[0].Entries[0] != "io.systemd.credential:"+SSHKeyCredential+"="+testKey {
		t.Errorf("defined sysinfo = %+v", d.SysInfo)
	}
}
