//go:build integration

package p2pstats

import (
	"sync"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

// integrationSender stands in for the analytics service in the acceptance
// tests: it gives consent, and keeps what is sent instead of sending it.
type integrationSender struct {
	mu   sync.Mutex
	sent []anymetry.Event
}

func (s *integrationSender) IsEnabled() bool       { return true }
func (s *integrationSender) GetAppVersion() string { return "integration" }
func (s *integrationSender) Send(ev anymetry.Event) {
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
