package accountp2p

import (
	"context"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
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

func TestStopEndsTheSessionBeforeItCancelsTheDial(t *testing.T) {
	// given: an open session, and a dial that waits for its device
	fx, rec := recordingFixture(t, "a-self")
	fx.markOpen()
	fx.reportSessionStarted()
	fx.know("z-device")
	var dialing sync.Once
	started := make(chan struct{})
	var endedFirst bool
	fx.dialer.dial = func(ctx context.Context, _ string) (peer.Peer, error) {
		dialing.Do(func() { close(started) })
		<-ctx.Done()
		// what the recorder heard when the dial was cancelled
		endedFirst = slices.Contains(rec.got(), "session-ended:stopped")
		return nil, ctx.Err()
	}
	id, ticket, _ := fx.nextDial(time.Now())
	done := make(chan struct{})
	go func() {
		defer close(done)
		fx.dial(fx.ctx, id, ticket)
	}()
	<-started

	// when: the account stops
	require.NoError(t, fx.Close(context.Background()))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the dial did not end")
	}

	// then: the session ended with the dial pending, and the dial was
	// cancelled after that
	assert.True(t, endedFirst, "the dial was cancelled before the session ended")
	assert.Equal(t, []string{"session-ended:stopped", "dial:canceled:timed=false"}, only(rec.got(), "session-ended", "dial:"))
}
