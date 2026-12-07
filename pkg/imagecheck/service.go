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

// maxReports bounds the in-memory cache.
const maxReports = 256

// DefaultMaxRunning caps concurrent checks (each one is a scanner pod).
const DefaultMaxRunning = 4

// Service runs checks in the background and caches the reports per
// image and policy (in memory: a restart forgets them).
type Service struct {
	Scanner Scanner
	TTL     time.Duration
	Now     func() time.Time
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

func key(image string, p Policy) string {
	b, _ := json.Marshal(p)
	h := sha256.Sum256(append([]byte(image+"\x00"), b...))
	return hex.EncodeToString(h[:])
}

// Get returns the current report for image under p (running, fresh or
// failed), if any. Expired finished reports are not returned.
func (s *Service) Get(image string, p Policy) (Report, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reports[key(image, p)]
	if !ok {
		return Report{}, false
	}
	if r.State != StateRunning && s.now().Sub(r.CheckedAt) > s.ttl() {
		return Report{}, false
	}
	return *r, true
}

// Start returns the current report or starts a new check. force runs a
// new check even when a fresh finished one exists (never while running).
func (s *Service) Start(image string, p Policy, force bool) Report {
	image = strings.TrimSpace(image)
	k := key(image, p)
	s.mu.Lock()
	if s.reports == nil {
		s.reports = map[string]*Report{}
	}
	if r, ok := s.reports[k]; ok {
		fresh := r.State == StateDone && s.now().Sub(r.CheckedAt) <= s.ttl()
		if r.State == StateRunning || (fresh && !force) {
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
