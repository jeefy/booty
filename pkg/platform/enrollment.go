package platform

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jeefy/booty/pkg/config"
)

const (
	// DefaultEnrollmentTTL is the default lifetime of a fleet enrollment token
	// handed to `bootyctl join`.
	DefaultEnrollmentTTL = 24 * time.Hour
	// MaxEnrollmentTTL bounds caller-requested token lifetimes.
	MaxEnrollmentTTL = 7 * 24 * time.Hour

	enrollmentTokenBytes = 24
	enrollmentPrefix     = "btj_"
)

// ErrInvalidEnrollmentToken is returned when a join request presents an
// unknown, malformed, or expired enrollment token.
var ErrInvalidEnrollmentToken = errors.New("invalid or expired fleet enrollment token")

type enrollmentRecord struct {
	Hash      string `json:"hash"`
	CreatedAt string `json:"createdAt"`
	ExpiresAt string `json:"expiresAt"`
	Note      string `json:"note,omitempty"`
}

// EnrollmentTokenInfo describes an active enrollment token without exposing
// the secret value.
type EnrollmentTokenInfo struct {
	CreatedAt string `json:"createdAt"`
	ExpiresAt string `json:"expiresAt"`
	Note      string `json:"note,omitempty"`
}

// MintEnrollmentToken creates a new enrollment token valid for ttl. It is
// refused unless the platform is in fleet mode.
func (m *Manager) MintEnrollmentToken(ttl time.Duration, note string) (string, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Mode != ModeFleet {
		return "", time.Time{}, ErrNotFleetMode
	}
	return m.mintEnrollmentTokenLocked(ttl, note)
}

func (m *Manager) mintEnrollmentTokenLocked(ttl time.Duration, note string) (string, time.Time, error) {
	if ttl > MaxEnrollmentTTL {
		ttl = MaxEnrollmentTTL
	}
	if ttl <= 0 {
		ttl = DefaultEnrollmentTTL
	}
	buf := make([]byte, enrollmentTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, fmt.Errorf("generating enrollment token: %w", err)
	}
	raw := enrollmentPrefix + hex.EncodeToString(buf)
	now := m.nowFunc().UTC()
	exp := now.Add(ttl)

	m.pruneExpiredTokensLocked(now)
	m.tokens = append(m.tokens, enrollmentRecord{
		Hash:      hashToken(raw),
		CreatedAt: now.Format(time.RFC3339),
		ExpiresAt: exp.Format(time.RFC3339),
		Note:      strings.TrimSpace(note),
	})
	if err := m.saveTokensLocked(); err != nil {
		return "", time.Time{}, err
	}
	return raw, exp, nil
}

// ValidateEnrollmentToken checks raw against active, unexpired enrollment
// tokens. It fails with ErrNotFleetMode when not in fleet mode.
func (m *Manager) ValidateEnrollmentToken(raw string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.state.Mode != ModeFleet {
		return ErrNotFleetMode
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ErrInvalidEnrollmentToken
	}
	want := hashToken(raw)
	now := m.nowFunc().UTC()
	for _, rec := range m.tokens {
		exp, err := time.Parse(time.RFC3339, rec.ExpiresAt)
		if err != nil || !now.Before(exp) {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(want)) == 1 {
			return nil
		}
	}
	return ErrInvalidEnrollmentToken
}

// ConsumeEnrollmentToken validates raw and removes it, making tokens
// single-use. Only one concurrent caller can consume a given token.
func (m *Manager) ConsumeEnrollmentToken(raw string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Mode != ModeFleet {
		return ErrNotFleetMode
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ErrInvalidEnrollmentToken
	}
	want := hashToken(raw)
	now := m.nowFunc().UTC()
	for i, rec := range m.tokens {
		exp, err := time.Parse(time.RFC3339, rec.ExpiresAt)
		if err != nil || !now.Before(exp) {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(want)) == 1 {
			m.tokens = append(m.tokens[:i:i], m.tokens[i+1:]...)
			return m.saveTokensLocked()
		}
	}
	return ErrInvalidEnrollmentToken
}

// ActiveEnrollmentTokens returns metadata for unexpired tokens (never secrets).
func (m *Manager) ActiveEnrollmentTokens() []EnrollmentTokenInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := m.nowFunc().UTC()
	out := make([]EnrollmentTokenInfo, 0, len(m.tokens))
	for _, rec := range m.tokens {
		exp, err := time.Parse(time.RFC3339, rec.ExpiresAt)
		if err != nil || !now.Before(exp) {
			continue
		}
		out = append(out, EnrollmentTokenInfo{
			CreatedAt: rec.CreatedAt,
			ExpiresAt: rec.ExpiresAt,
			Note:      rec.Note,
		})
	}
	return out
}

// RevokeEnrollmentTokens clears all active enrollment tokens.
func (m *Manager) RevokeEnrollmentTokens() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = nil
	return m.saveTokensLocked()
}

func (m *Manager) pruneExpiredTokensLocked(now time.Time) {
	kept := m.tokens[:0]
	for _, rec := range m.tokens {
		exp, err := time.Parse(time.RFC3339, rec.ExpiresAt)
		if err == nil && now.Before(exp) {
			kept = append(kept, rec)
		}
	}
	m.tokens = kept
}

func (m *Manager) loadTokensLocked() error {
	path := filepath.Join(m.dir, EnrollmentFileName)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	var loaded []enrollmentRecord
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	m.tokens = loaded
	return nil
}

func (m *Manager) saveTokensLocked() error {
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return fmt.Errorf("creating platform dir %s: %w", m.dir, err)
	}
	data, err := json.MarshalIndent(m.tokens, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding enrollment tokens: %w", err)
	}
	data = append(data, '\n')
	return config.WriteFileAtomic(filepath.Join(m.dir, EnrollmentFileName), data, 0o600)
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
