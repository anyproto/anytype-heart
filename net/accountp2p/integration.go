//go:build integration

package accountp2p

// IntegrationTicket is the endpoint's own ticket, for the acceptance tests
// that dial a device the account record does not name.
func (t *Transport) IntegrationTicket() string { return t.ticket() }
