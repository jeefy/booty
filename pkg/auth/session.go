package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// session is what the signed session cookie carries. The role is not
// stored: it is recomputed from the groups on every request so a mapping
// change applies to existing sessions.
type session struct {
	Subject  string   `json:"sub"`
	Username string   `json:"u"`
	Email    string   `json:"e,omitempty"`
	Groups   []string `json:"g,omitempty"`
	CSRF     string   `json:"c"`
	Expires  int64    `json:"x"`
}

// loginState is the short-lived cookie between /auth/login and the
// callback.
type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Return   string `json:"r"`
	Expires  int64  `json:"x"`
}

var errBadCookie = errors.New("invalid or expired cookie")

// codec signs cookie payloads with HMAC-SHA256. Payloads are not
// encrypted; they hold nothing a user cannot see about themselves.
type codec struct{ key []byte }

func (c codec) encode(purpose string, v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	p := base64.RawURLEncoding.EncodeToString(data)
	return p + "." + base64.RawURLEncoding.EncodeToString(c.mac(purpose, p)), nil
}

func (c codec) decode(purpose, raw string, v any) error {
	p, sig, ok := strings.Cut(raw, ".")
	if !ok {
		return errBadCookie
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, c.mac(purpose, p)) {
		return errBadCookie
	}
	data, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return errBadCookie
	}
	if err := json.Unmarshal(data, v); err != nil {
		return errBadCookie
	}
	return nil
}

func (c codec) mac(purpose, payload string) []byte {
	h := hmac.New(sha256.New, c.key)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write([]byte(payload))
	return h.Sum(nil)
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func expired(unix int64, now time.Time) bool { return now.Unix() >= unix }

// LoadOrCreateKey reads the hex session key at path, creating a random
// 32-byte key (0600, parent 0700) when the file does not exist. Deleting
// the file logs every session out at the next restart.
func LoadOrCreateKey(path string) ([]byte, error) {
	if data, err := os.ReadFile(path); err == nil {
		key, err := hex.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(key) < 32 {
			return nil, fmt.Errorf("session key %s: want at least 32 hex-encoded bytes", path)
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(hex.EncodeToString(key) + "\n"); err != nil {
		_ = f.Close()
		return nil, err
	}
	return key, f.Close()
}
