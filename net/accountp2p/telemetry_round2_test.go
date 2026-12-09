package accountp2p

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/net/accountp2p/internal/account"
)

func TestFailedLookupKeepsTheLastCountOfDevices(t *testing.T) {
	// given: a sibling is published; this device reads it in a lookup that
	// is cut after the answer, so the record is never cached
	ctx := context.Background()
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	relay := httptest.NewServer(dnsserver.New())
	defer relay.Close()
	sibling, _ := lookupDevice(t, identity, true, relay.URL)
	sibling.online(t)
	require.NoError(t, sibling.cycle(ctx))
	fx, rec := recordingFixture(t, "a-self")
	fx.markOpen()
	cfg := config.GlobalP2P{Enabled: true, RelayURLs: []string{testRelay}, PkarrRelayURLs: []string{relay.URL}}
	reader, err := newAccountLayer(identity, deviceID(t), cfg, "isolated", t.TempDir(), func() string { return "" }, fx.onDevices)
	require.NoError(t, err)
	cut, cancel := context.WithCancel(ctx)
	reader.client = &cancelAfterAnswers{relayClient: reader.client, cancel: cancel}
	require.Error(t, reader.cycle(cut))
	require.Equal(t, []string{"tickets:1"}, only(rec.got(), "tickets"))

	// when: no relay answers the next lookup
	down := httptest.NewServer(dnsserver.New())
	down.Close()
	reader.client, err = account.NewClient([]string{down.URL})
	require.NoError(t, err)
	require.Error(t, reader.cycle(ctx))

	// then: nothing was read, so the count of the last read stays
	assert.Equal(t, []string{"tickets:1"}, only(rec.got(), "tickets"))
}
