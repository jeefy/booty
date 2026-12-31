package zfslab

import (
	"errors"
	"fmt"
	"strings"
)

// HostKeyLine returns the known_hosts line for host and keyType from
// ssh-keyscan output ("<host> <type> <base64>"; comment lines start
// with #).
func HostKeyLine(keyscan, host, keyType string) (string, error) {
	for _, l := range strings.Split(keyscan, "\n") {
		f := strings.Fields(l)
		if len(f) == 3 && f[0] == host && f[1] == keyType {
			return strings.Join(f, " "), nil
		}
	}
	return "", fmt.Errorf("ssh-keyscan: no %s key for %s", keyType, host)
}

// SwapHostKey replaces the key of a known_hosts line with the key of an
// OpenSSH public key line ("<type> <base64> [comment]"), giving a
// known_hosts entry the real host cannot match.
func SwapHostKey(line, pubKey string) (string, error) {
	h := strings.Fields(line)
	if len(h) != 3 {
		return "", fmt.Errorf("known_hosts line %q: want host, type and key", line)
	}
	k := strings.Fields(pubKey)
	if len(k) < 2 {
		return "", fmt.Errorf("public key %q: want type and key", pubKey)
	}
	if k[0] != h[1] {
		return "", fmt.Errorf("public key type %s does not match host key type %s", k[0], h[1])
	}
	if k[1] == h[2] {
		return "", errors.New("public key is the host key itself")
	}
	return h[0] + " " + h[1] + " " + k[1], nil
}

// HostKeyRefused reports whether an ssh failure message is OpenSSH
// refusing a host key that does not match known_hosts. The agent
// truncates the condition message at 1024 bytes, so either marker counts.
func HostKeyRefused(msg string) bool {
	return strings.Contains(msg, "Host key verification failed") ||
		strings.Contains(msg, "REMOTE HOST IDENTIFICATION HAS CHANGED")
}
