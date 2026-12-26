package vm

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/jeefy/booty/e2e/lab/labenv"
)

// SSHKeyCredential is the systemd credential the ws images turn into
// root's authorized_keys: their /usr/lib/tmpfiles.d/provision.conf has
// `f^ /root/.ssh/authorized_keys ... ssh.authorized_keys.root`. The
// image's own key file, /usr/share/booty-lab/authorized_keys, is owned by
// uid 1000 (COPY keeps the build context's owner), so sshd's StrictModes
// refuses it for root; the credential gives root a file it owns.
const SSHKeyCredential = "ssh.authorized_keys.root"

// credentialName is what WithCredential accepts as a credential name: a
// plain file name, which is what systemd needs.
var credentialName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// errHasSMBIOS reports a domain whose SMBIOS settings WithCredential would
// have to merge with.
var errHasSMBIOS = errors.New("the domain already has SMBIOS settings; WithCredential only adds them to a domain without any")

// domainSMBIOS is the part of a domain that carries SMBIOS OEM strings.
type domainSMBIOS struct {
	XMLName xml.Name `xml:"domain"`
	SMBIOS  []struct {
		Mode string `xml:"mode,attr"`
	} `xml:"os>smbios"`
	SysInfo []struct {
		Type    string   `xml:"type,attr"`
		Entries []string `xml:"oemStrings>entry"`
	} `xml:"sysinfo"`
}

// WithCredential returns the domain XML doc with the systemd credential
// name=value added as an SMBIOS type 11 OEM string
// (io.systemd.credential:name=value), which systemd imports at boot. It
// returns doc unchanged when the credential is already there, and an
// error for a domain with any other SMBIOS settings.
func WithCredential(doc, name, value string) (string, error) {
	if !credentialName.MatchString(name) {
		return "", fmt.Errorf("credential name %q is not valid", name)
	}
	if value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return "", fmt.Errorf("credential %s: the value must be one non-empty line", name)
	}
	var d domainSMBIOS
	if err := xml.Unmarshal([]byte(doc), &d); err != nil {
		return "", fmt.Errorf("parse domain XML: %w", err)
	}
	want := "io.systemd.credential:" + name + "=" + value
	if len(d.SMBIOS) == 1 && d.SMBIOS[0].Mode == "sysinfo" && len(d.SysInfo) == 1 &&
		d.SysInfo[0].Type == "smbios" && slices.Contains(d.SysInfo[0].Entries, want) {
		return doc, nil
	}
	if len(d.SMBIOS) > 0 || len(d.SysInfo) > 0 {
		return "", errHasSMBIOS
	}
	if n := strings.Count(doc, "</os>"); n != 1 {
		return "", fmt.Errorf("the domain XML has %d </os>, want 1", n)
	}
	entry, err := xmlText(want)
	if err != nil {
		return "", err
	}
	// libvirt lays the document out again when it defines it.
	end := strings.LastIndex(doc, "</domain>")
	doc = doc[:end] + "<sysinfo type='smbios'><oemStrings><entry>" + entry + "</entry></oemStrings></sysinfo>\n" + doc[end:]
	return strings.Replace(doc, "</os>", "<smbios mode='sysinfo'/></os>", 1), nil
}

// SetCredential gives the lab domain the systemd credential name=value
// (see WithCredential) in its persistent definition, which takes effect
// at its next start. It does nothing when the domain already has it.
func SetCredential(ctx context.Context, env labenv.Env, domain, name, value string) error {
	if err := checkName(domain); err != nil {
		return err
	}
	cur, err := virsh(ctx, env, "dumpxml", "--inactive", domain)
	if err != nil {
		return err
	}
	doc, err := WithCredential(cur, name, value)
	if err != nil {
		return fmt.Errorf("%s: %w", domain, err)
	}
	if doc == cur {
		return nil
	}
	dir := env.State.VMDir(shortName(domain))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return defineXML(ctx, env, dir, doc)
}
