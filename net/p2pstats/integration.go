//go:build integration

package p2pstats

import (
	"sync"
	"time"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

// integrationSender stands in for the analytics service in the acceptance
// tests: it gives consent, and keeps what is sent instead of sending it.
type integrationSender struct {
	mu   sync.Mutex
	sent []anymetry.Event
}

func (s *integrationSender) IsEnabled() bool         { return true }
func (s *integrationSender) GetAppVersion() string   { return "integration:1/middle:test" }
func (s *integrationSender) GetStartVersion() string { return "1" }
func (s *integrationSender) GetPlatform() string     { return "integration" }
func (s *integrationSender) SendWithEnvelope(ev anymetry.Event, _ anymetry.Envelope) {
	s.mu.Lock()
	s.sent = append(s.sent, ev)
	s.mu.Unlock()
}

// CollectForIntegration makes every collector that is made from now on
// count, with no analytics consent asked and nothing sent anywhere: the
// devices of the acceptance tests must count, and must not reach the
// analytics backend. Call it before the process starts its application.
func CollectForIntegration() {
	keep := &integrationSender{}
	newSender = func() sender { return keep }
}

// Counters returns a copy of the open window's counters, brought up to now:
// exact, before anything is rounded for the wire. For the debug surface and
// the acceptance tests.
func (s *Service) Counters() Counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active.Load() {
		s.accrueLocked(s.now())
		s.foldHotLocked()
	}
	return s.win.Counters
}

// UseClock replaces the collector's clock, for an acceptance test that wants
// exact durations: from here on time passes only when that clock says so.
func (s *Service) UseClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active.Load() {
		s.accrueLocked(s.now())
	}
	// every interval the test adds counts: there is no heartbeat to miss
	s.heartbeat = 0
	s.now = now
	s.last = now()
}
