//go:build integration

package accountp2p

// IntegrationHomeRelay reports readiness for the foreign-account admission
// fixture. The test constructs a relay-only ticket for a second, known device.
func (t *Transport) IntegrationHomeRelay() string { return homeRelay(t.inner.Ticket()) }
