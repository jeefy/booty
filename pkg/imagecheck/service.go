package imagecheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultTTL is how long a finished check is reused before a new one runs.
const DefaultTTL = 6 * time.Hour

// DefaultErrorTTL is how long a failed check is reused before a new one
// runs: every gated write in that window gets the same error (and can
// override it) instead of restarting the check, and a transient scanner
// failure still clears soon. Start with force runs a new check at once.
const DefaultErrorTTL = 5 * time.Minute

// maxReports bounds the in-memory cache.
const maxReports = 256

// DefaultMaxRunning caps concurrent checks (each one is a scanner pod).
const DefaultMaxRunning = 4

// Service runs checks in the background and caches the reports per
// image and policy (in memory: a restart forgets them).
type Service struct {
	Scanner Scanner
	TTL     time.Duration
	// ErrorTTL is how long a failed check is reused; 0 means
	// DefaultErrorTTL.
	ErrorTTL time.Duration
	Now      func() time.Time
	// MaxRunning caps concurrent checks; 0 means DefaultMaxRunning.
	MaxRunning int

	mu      sync.Mutex
	reports map[string]*Report
}

func (s *Service) maxRunning() int {
	if s.MaxRunning > 0 {
		return s.MaxRunning
	}
	return DefaultMaxRunning
}

// running counts checks in flight (mu held).
func (s *Service) running() int {
	n := 0
	for _, r := range s.reports {
		if r.State == StateRunning {
			n++
		}
	}
	return n
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return DefaultTTL
}

func (s *Service) errorTTL() time.Duration {
	if s.ErrorTTL > 0 {
		return s.ErrorTTL
	}
	return DefaultErrorTTL
}

// fresh reports whether a finished report is still reused: a done one
// for TTL, a failed one for ErrorTTL (mu held).
func (s *Service) fresh(r *Report) bool {
	switch r.State {
	case StateDone:
		return s.now().Sub(r.CheckedAt) <= s.ttl()
	case StateError:
		return s.now().Sub(r.CheckedAt) <= s.errorTTL()
	}
	return false
}

func key(image string, p Policy) string {
	b, _ := json.Marshal(p)
	h := sha256.Sum256(append([]byte(image+"\x00"), b...))
	return hex.EncodeToString(h[:])
}

// Get returns the current report for image under p (running, or
// finished and fresh), if any. It answers what Start would reuse: an
// expired report, done or failed, is not returned.
func (s *Service) Get(image string, p Policy) (Report, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reports[key(image, p)]
	if !ok {
		return Report{}, false
	}
	if r.State != StateRunning && !s.fresh(r) {
		return Report{}, false
	}
	return *r, true
}

// Start returns the current report or starts a new check. force runs a
// new check even when a fresh finished one, done or failed, exists (never
// while running).
func (s *Service) Start(image string, p Policy, force bool) Report {
	image = strings.TrimSpace(image)
	k := key(image, p)
	s.mu.Lock()
	if s.reports == nil {
		s.reports = map[string]*Report{}
	}
	if r, ok := s.reports[k]; ok {
		if r.State == StateRunning || (s.fresh(r) && !force) {
			out := *r
			s.mu.Unlock()
			return out
		}
	}
	r := &Report{Image: image, State: StateRunning, StartedAt: s.now().UTC(), Policy: redacted(p)}
	if s.running() >= s.maxRunning() {
		s.mu.Unlock()
		r.State, r.CheckedAt = StateError, r.StartedAt
		r.Error = fmt.Sprintf("too many image checks running (max %d); retry shortly", s.maxRunning())
		return *r
	}
	s.reports[k] = r
	s.prune()
	out := *r
	s.mu.Unlock()

	go s.run(k, image, p)
	return out
}

func (s *Service) run(k, image string, p Policy) {
	var (
		vs  VulnSummary
		sig SignatureResult
		err error
	)
	if s.Scanner == nil {
		err = ErrNoScanner
	} else {
		vs, sig, err = s.Scanner.Run(context.Background(), image, p)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reports[k]
	if !ok {
		return
	}
	r.CheckedAt = s.now().UTC()
	if err != nil {
		r.State, r.Error = StateError, err.Error()
		slog.Warn("image check failed", "image", image, "err", err)
		return
	}
	r.State = StateDone
	r.Vulnerabilities, r.Signature = vs, sig
	if Pinned(vs.Digest) {
		r.PinnedImage = vs.Digest
	}
	r.Decision = Evaluate(p, vs, sig)
	slog.Info("image check finished", "image", image, "blocked", r.Decision.Blocked, "vulns", vs.Total, "signed", sig.Verified)
}

// prune drops the oldest finished reports beyond maxReports (mu held).
func (s *Service) prune() {
	if len(s.reports) <= maxReports {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	var done []kv
	for k, r := range s.reports {
		if r.State != StateRunning {
			done = append(done, kv{k, r.StartedAt})
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].t.Before(done[j].t) })
	for i := 0; i < len(done) && len(s.reports) > maxReports; i++ {
		delete(s.reports, done[i].k)
	}
}

// redacted keeps the policy shown in reports short: key fingerprints
// instead of PEM blocks.
func redacted(p Policy) Policy {
	out := p
	out.PublicKeys = nil
	for _, k := range p.PublicKeys {
		h := sha256.Sum256([]byte(strings.TrimSpace(k)))
		out.PublicKeys = append(out.PublicKeys, "sha256:"+hex.EncodeToString(h[:8]))
	}
	return out
}
