package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goiroh "github.com/tmc/go-iroh/iroh"
	"github.com/tmc/go-iroh/netaddr"
	"github.com/tmc/go-iroh/relayserver"
)

// A device that already holds a LAN connection to this one refuses its iroh
// dial before the handshake: any-sync's iroh transport closes a connection
// its incoming filter refuses with an application close. go-iroh reports
// that close as an error that unwraps to net.ErrClosed, as it does an idle
// timeout, so the refusal has to be told apart from a dial that got no
// answer. These tests make a real refusal between two real endpoints.
func TestARealRefusalGetsTheRefusalWindow(t *testing.T) {
	refusal := realRefusal(t)

	t.Run("a refusal of the device is an answer", func(t *testing.T) {
		assert.True(t, dialWasAnswered(refusal), "%v (%s)", refusal, errorChain(refusal))
	})
	t.Run("the same close made by this device is no answer", func(t *testing.T) {
		// given
		closed := localClose(t)

		// when / then
		assert.False(t, dialWasAnswered(closed), "%v (%s)", closed, errorChain(closed))
	})
	t.Run("a LAN connection that arrives after the refusal replaces the dial", func(t *testing.T) {
		// given: the device refuses, and its LAN connection reaches the pool
		// a moment later. The window is long, so only a dial that gets no
		// window at all misses the LAN connection.
		window := refusedWindow
		refusedWindow = 10 * time.Second
		t.Cleanup(func() { refusedWindow = window })
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			time.AfterFunc(10*time.Millisecond, func() {
				_ = fx.pool.AddPeer(context.Background(), lanPeer("z-device"))
			})
			return nil, refusal
		}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then: given way to the LAN, without a backoff or an attempt
		got := fx.retryOf("z-device")
		assert.Zero(t, got.delay, "the refusal was settled as a failure of the device")
		assert.LessOrEqual(t, time.Until(got.next), lanHandoverRetry, "a short wait, no backoff")
		assert.Zero(t, fx.attemptCount())
	})
}

// realRefusal dials, through the real transport, a device whose incoming
// filter refuses everyone, and returns the error the dial ends with.
func realRefusal(t *testing.T) error {
	t.Helper()
	relay := httptest.NewServer(relayserver.New())
	t.Cleanup(relay.Close)
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a, b := startEndpoint(t, key, relay.URL), startEndpoint(t, key, relay.URL)
	var filtered atomic.Int32
	// the filter is set while B is closed, so the goroutines of the endpoint
	// that reads it start after it
	b.transport.close()
	b.transport.allowIncoming = func(string) bool {
		filtered.Add(1)
		return false
	}
	require.NoError(t, b.transport.open(context.Background()))
	require.Eventually(t, func() bool { return b.transport.ticket() != "" }, 10*time.Second, 10*time.Millisecond)

	mc, err := dialEndpoint(a, b)
	if err == nil {
		_ = mc.Close()
	}

	require.Error(t, err, "the dial to a device that refuses it went through")
	require.Positive(t, filtered.Load(), "the dial ended before B's incoming filter saw it: %v (%s)", err, errorChain(err))
	require.Empty(t, b.incoming)
	return err
}

// localClose returns what a go-iroh connection reports once this side
// closed it with the close of a refusal (code 2, "refused"), between two
// loopback endpoints without a relay.
func localClose(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	const alpn = "anytype-heart-test/local-close"
	loopback := netip.MustParseAddrPort("127.0.0.1:0")
	server, err := goiroh.Bind(ctx, goiroh.WithALPNs(alpn), goiroh.WithBindAddr(loopback))
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	client, err := goiroh.Bind(ctx, goiroh.WithBindAddr(loopback))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	// the server's side of the connection goes with its shutdown
	go func() { _, _ = server.Accept(ctx) }()
	conn, err := client.Connect(ctx, netaddr.NewEndpointAddr(server.ID()).WithIP(server.LocalAddr()), alpn)
	require.NoError(t, err)

	require.NoError(t, conn.CloseWithError(2, "refused"))
	_, err = conn.OpenStreamSync(ctx)
	require.Error(t, err)
	appErr, ok := goiroh.AsApplicationError(err)
	require.True(t, ok, "not an application close: %v (%s)", err, errorChain(err))
	require.False(t, appErr.Remote)
	return err
}

// errorChain names the type of each layer of err, for a failure message.
func errorChain(err error) string {
	var types []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		types = append(types, fmt.Sprintf("%T", e))
	}
	return strings.Join(types, " > ")
}
