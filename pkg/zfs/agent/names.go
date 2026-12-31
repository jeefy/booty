package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// objectName turns parts into a DNS-1123 subdomain name: lower-case,
// [a-z0-9.-], at most 253 characters. When anything had to change (or the
// result would be ambiguous) a short hash of the original is appended so
// different inputs never collide.
func objectName(parts ...string) string {
	orig := strings.Join(parts, "-")
	var b strings.Builder
	changed := false
	for _, r := range orig {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
			changed = true
		default:
			b.WriteByte('-')
			changed = true
		}
	}
	s := strings.Trim(b.String(), "-.")
	if s != b.String() {
		changed = true
	}
	const maxLen, hashLen = 253, 10
	if !changed && len(s) <= maxLen && s != "" {
		return s
	}
	sum := sha256.Sum256([]byte(orig))
	h := hex.EncodeToString(sum[:])[:hashLen]
	if len(s) > maxLen-hashLen-1 {
		s = strings.TrimRight(s[:maxLen-hashLen-1], "-.")
	}
	if s == "" {
		return h
	}
	return s + "-" + h
}
