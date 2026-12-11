package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"
	goiroh "github.com/tmc/go-iroh/iroh"
	"github.com/tmc/go-iroh/netaddr"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/net/accountp2p/internal/account"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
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

// remoteAppClose returns what a go-iroh connection reports once the other
// side closed it with code and reason, between two loopback endpoints
// without a relay, as the dial path wraps it.
func remoteAppClose(t *testing.T, code uint64, reason string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	const alpn = "anytype-heart-test/remote-close"
	loopback := netip.MustParseAddrPort("127.0.0.1:0")
	server, err := goiroh.Bind(ctx, goiroh.WithALPNs(alpn), goiroh.WithBindAddr(loopback))
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	client, err := goiroh.Bind(ctx, goiroh.WithBindAddr(loopback))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	go func() {
		if accepted, acceptErr := server.Accept(ctx); acceptErr == nil {
			_ = accepted.CloseWithError(code, reason)
		}
	}()
	conn, err := client.Connect(ctx, netaddr.NewEndpointAddr(server.ID()).WithIP(server.LocalAddr()), alpn)
	if err == nil {
		// the close may also come before the connect returns: then the
		// connect ends with it
		select {
		case <-conn.Context().Done():
		case <-ctx.Done():
			t.Fatal("the other side did not close the connection")
		}
		_, err = conn.OpenStreamSync(ctx)
	}
	require.Error(t, err)
	closed, ok := goiroh.AsApplicationError(err)
	require.True(t, ok, "not an application close: %v (%s)", err, errorChain(err))
	require.True(t, closed.Remote)
	return fmt.Errorf("iroh dial: %w", err)
}

func TestOnlyARefusalOfTheDeviceIsFailedRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		code   uint64
		reason string
		want   p2pobs.DialOutcome
	}{
		"a refusal":                             {2, "refused", p2pobs.DialFailedRefused},
		"a handshake that failed on the device": {3, "inbound handshake failed", p2pobs.DialFailedOther},
		"a device that is closing":              {0, "closing", p2pobs.DialFailedOther},
		"a device without a usable endpoint id": {2, "unusable endpoint id", p2pobs.DialFailedOther},
	} {
		t.Run(name, func(t *testing.T) {
			// given: the device closed the dialed connection
			err := remoteAppClose(t, tc.code, tc.reason)

			// when
			got := classifyDialFailure(context.Background(), err)

			// then: only a refusal is failed_refused, and every close of the
			// device still gets the refusal window
			assert.Equal(t, tc.want.String(), got.String(), "%v", err)
			assert.True(t, dialWasAnswered(err))
		})
	}
}

func TestFailedRefusedNeedsARefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		err  func(t *testing.T) error
		want p2pobs.DialOutcome
	}{
		"a refusal of the device": {
			func(t *testing.T) error { return remoteAppClose(t, 2, "refused") }, p2pobs.DialFailedRefused,
		},
		"a close of the device right after the handshake": {
			func(*testing.T) error { return errRefusedAfterHandshake }, p2pobs.DialFailedRefused,
		},
		"a close of the device whose reason reads as a 0-RTT rejection": {
			func(t *testing.T) error { return remoteAppClose(t, 3, "0-RTT rejected") }, p2pobs.DialFailedOther,
		},
		"a handshake in which no key was seen": {
			func(*testing.T) error { return errDifferentAccount }, p2pobs.DialFailedOther,
		},
		"an answer that is no close": {
			func(*testing.T) error { return fmt.Errorf("iroh dial: %w", errors.New("stream reset")) }, p2pobs.DialFailedOther,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// given
			err := tc.err(t)

			// when
			got := classifyDialFailure(context.Background(), err)

			// then
			assert.Equal(t, tc.want.String(), got.String(), "%v", err)
		})
	}
}

func TestOlderCacheDoesNotCountOverALiveRead(t *testing.T) {
	// given: this device published itself, so its cache is a valid record
	// with no sibling; then a sibling published, and this device read it in
	// a lookup that was cut after the answer, so the cache stayed as it was
	ctx := context.Background()
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	relay := httptest.NewServer(dnsserver.New())
	defer relay.Close()
	fx, rec := recordingFixture(t, "a-self")
	fx.markOpen()
	self := deviceID(t)
	ticket, err := iroh.TicketForPeer(self, testRelay, false)
	require.NoError(t, err)
	cfg := config.GlobalP2P{Enabled: true, RelayURLs: []string{testRelay}, PkarrRelayURLs: []string{relay.URL}}
	reader, err := newAccountLayer(identity, self, cfg, "isolated", t.TempDir(), func() string { return ticket }, fx.onDevices)
	require.NoError(t, err)
	require.NoError(t, reader.cycle(ctx))
	sibling, _ := lookupDevice(t, identity, true, relay.URL)
	sibling.online(t)
	require.NoError(t, sibling.cycle(ctx))
	cut, cancel := context.WithCancel(ctx)
	reader.client = &cancelAfterAnswers{relayClient: reader.client, cancel: cancel}
	require.Error(t, reader.cycle(cut))
	require.Equal(t, []string{"tickets:0", "tickets:1"}, only(rec.got(), "tickets"))

	// when: no relay answers the next lookup, and the cache is all there is
	down := httptest.NewServer(dnsserver.New())
	down.Close()
	reader.client, err = account.NewClient([]string{down.URL})
	require.NoError(t, err)
	require.Error(t, reader.cycle(ctx))

	// then: the cache is older than what this run read live, and counts
	// nothing over it
	assert.Equal(t, []string{"tickets:0", "tickets:1"}, only(rec.got(), "tickets"))
}
