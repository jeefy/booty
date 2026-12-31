package zfslab

import (
	"strings"
	"testing"
)

const keyscan = `# 10.77.0.12:22 SSH-2.0-OpenSSH_9.9
10.77.0.12 ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQC
# 10.77.0.12:22 SSH-2.0-OpenSSH_9.9
10.77.0.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostKey
`

func TestHostKeyLine(t *testing.T) {
	got, err := HostKeyLine(keyscan, "10.77.0.12", "ssh-ed25519")
	if err != nil || got != "10.77.0.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostKey" {
		t.Errorf("HostKeyLine = %q, %v", got, err)
	}
	if _, err := HostKeyLine(keyscan, "node2", "ssh-ed25519"); err == nil || !strings.Contains(err.Error(), "no ssh-ed25519 key for node2") {
		t.Errorf("wrong host: err = %v", err)
	}
	if _, err := HostKeyLine("", "10.77.0.12", "ssh-ed25519"); err == nil {
		t.Error("empty keyscan: no error")
	}
}

func TestSwapHostKey(t *testing.T) {
	line := "10.77.0.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostKey"
	got, err := SwapHostKey(line, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOther booty-lab-zfs-fake\n")
	if err != nil || got != "10.77.0.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOther" {
		t.Errorf("SwapHostKey = %q, %v", got, err)
	}
	for _, tc := range []struct{ line, pub, want string }{
		{"10.77.0.12 ssh-ed25519", "ssh-ed25519 AAAAX", "want host, type and key"},
		{line, "ssh-ed25519", "want type and key"},
		{line, "ssh-rsa AAAAB3", "does not match host key type"},
		{line, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostKey", "is the host key itself"},
	} {
		if _, err := SwapHostKey(tc.line, tc.pub); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("SwapHostKey(%q, %q) err = %v, want %q", tc.line, tc.pub, err, tc.want)
		}
	}
}

func TestHostKeyRefused(t *testing.T) {
	for msg, want := range map[string]bool{
		"ssh -i /run/x/id -- 10.77.0.12 zfs get: exit status 255: Host key verification failed.":             true,
		"ssh ...: exit status 255: @@@@@@@@\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @...": true,
		"ssh ...: exit status 255: ssh: connect to host 10.77.0.12 port 22: Connection refused":              false,
		"ssh ...: exit status 255: root@10.77.0.12: Permission denied (publickey).":                          false,
	} {
		if got := HostKeyRefused(msg); got != want {
			t.Errorf("HostKeyRefused(%q) = %v, want %v", msg, got, want)
		}
	}
}
