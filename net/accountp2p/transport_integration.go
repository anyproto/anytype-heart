//go:build integration

package accountp2p

import (
	"github.com/anyproto/any-sync/net/transport/iroh"
	goiroh "github.com/tmc/go-iroh/iroh"
)

// UseIntegrationEndpoint configures an isolated process before its account starts.
func UseIntegrationEndpoint(relayOnly bool, observe func(*goiroh.Conn)) {
	newTransport = func() iroh.Iroh { return iroh.NewIntegrationEndpoint(relayOnly, observe) }
}

// IntegrationHomeRelay reports readiness for the foreign-account admission
// fixture. The test constructs a relay-only ticket for a second, known device.
func (t *Transport) IntegrationHomeRelay() string { return homeRelay(t.inner.Ticket()) }
