package accountp2p

import (
	"context"
	"errors"
	"math"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"
	"github.com/tmc/go-iroh/endpointticket"
	"github.com/tmc/go-iroh/netaddr"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/net/accountp2p/internal/account"
)

func shortRefusedWindow(t *testing.T) {
	t.Helper()
	window := refusedWindow
	refusedWindow = 50 * time.Millisecond
	t.Cleanup(func() { refusedWindow = window })
}

func resolveRequested(fx *fixture) bool {
	select {
	case <-fx.resolve:
		return true
	default:
		return false
	}
}

func TestOnlyCheckedIrohConnectionsBecomeDevices(t *testing.T) {
	t.Run("a dial that returns a connection not over iroh adds no device", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		lan := lanPeer("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return lan, nil }

		// when
		id, ticket, _ := fx.nextDial(time.Now())
		fx.dial(fx.ctx, id, ticket)

		// then
		_, ok := fx.ConnectedDevice("z-device")
		assert.False(t, ok)
		assert.Zero(t, fx.pool.addedCount())
		assert.True(t, lan.IsClosed())
		assert.Empty(t, fx.ConnectedDevices())
	})
	t.Run("a pooled connection that is not over iroh is never adopted", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()

		// when
		fx.addLive(lanPeer("z-device"), false)

		// then
		assert.Empty(t, fx.ConnectedDevices())
	})
	t.Run("a record entry that names a node is never dialed", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("node")
		fx.nodeIds = func(peerId string) bool { return peerId == "node" }

		// when
		id, _, _ := fx.nextDial(time.Now())

		// then
		assert.Empty(t, id)
		assert.Zero(t, fx.dialer.callCount())
	})
}

func TestTieBreakHandoff(t *testing.T) {
	t.Run("the loser gives its dial up when the winner is admitted but not pooled yet", func(t *testing.T) {
		// given: "z-self" loses; the winner passed the handshake filter and
		// the stock accept path has not added its connection yet
		shortRefusedWindow(t)
		fx := newFixture(t, "z-self")
		fx.markOpen()
		fx.know("a-device")
		own := irohPeer("a-device")
		winner := irohPeer("a-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			require.True(t, fx.allowHandshake("a-device", true))
			return own, nil
		}

		// when: the winner's connection lands after the loser decided
		id, ticket, _ := fx.nextDial(time.Now())
		time.AfterFunc(10*time.Millisecond, func() { _ = fx.pool.AddPeer(context.Background(), winner) })
		fx.dial(fx.ctx, id, ticket)

		// then: the loser never added its own connection over the winner's
		assert.True(t, own.IsClosed())
		assert.False(t, winner.IsClosed())
		assert.Equal(t, []string{"a-device"}, fx.pool.added)
		live, ok := fx.ConnectedDevice("a-device")
		require.True(t, ok)
		assert.Same(t, peer.Peer(winner), live)
		assert.Equal(t, retry{}, fx.retryOf("a-device"))
	})
	t.Run("the handshake filter waits for the loser's handoff", func(t *testing.T) {
		// given: the loser is between its check and its AddPeer
		fx := newFixture(t, "z-self")
		fx.markOpen()
		fx.handoffMu.Lock()
		admitted := make(chan bool, 1)

		// when
		go func() { admitted <- fx.allowHandshake("a-device", true) }()

		// then: no verdict while the handoff runs, admission right after
		select {
		case <-admitted:
			t.Fatal("the winner was admitted in the middle of the loser's handoff")
		case <-time.After(50 * time.Millisecond):
		}
		fx.handoffMu.Unlock()
		assert.True(t, <-admitted)
	})
}

func TestInboundAndLAN(t *testing.T) {
	t.Run("a LAN connection that came up during the handshake is not evicted", func(t *testing.T) {
		// given: the incoming filter passed before the LAN connection existed
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.know("z-device")
		require.True(t, fx.allowIncoming("z-device"))
		require.NoError(t, fx.pool.AddPeer(context.Background(), lanPeer("z-device")))

		// when / then
		assert.False(t, fx.allowHandshake("z-device", true))
	})
	t.Run("the iroh connection replaced by a LAN connection is no refusal", func(t *testing.T) {
		// given: a dialed connection; the device then shows up on the LAN and
		// the exchange puts a LAN connection in its place (E2)
		shortRefusedWindow(t)
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		dialed := irohPeer("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			time.AfterFunc(10*time.Millisecond, func() {
				_ = fx.pool.AddPeer(context.Background(), lanPeer("z-device"))
			})
			return dialed, nil
		}

		// when
		id, ticket, _ := fx.nextDial(time.Now())
		fx.dial(fx.ctx, id, ticket)

		// then
		require.True(t, dialed.IsClosed())
		got := fx.retryOf("z-device")
		assert.Zero(t, got.delay, "our own pool replacement was counted as the device refusing")
		assert.LessOrEqual(t, time.Until(got.next), lanHandoverRetry, "a short wait, no backoff")
	})
}

func TestReconnectKeepsTheDeviceListed(t *testing.T) {
	// given: an accepted connection is live
	fx := newFixture(t, "m-self")
	fx.markOpen()
	old := irohPeer("sibling")
	require.NoError(t, fx.pool.AddPeer(context.Background(), old))
	fx.addLive(old, false)
	replacement := irohPeer("sibling")

	// when: the event for the reconnect comes while the old one is still
	// pooled, then the pool replaces it
	fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: "sibling", Scheme: transport.Iroh, Inbound: true})
	time.Sleep(2 * pickTimeout)
	require.NoError(t, fx.pool.AddPeer(context.Background(), replacement))

	// then
	require.Eventually(t, func() bool {
		live, ok := fx.ConnectedDevice("sibling")
		return ok && live == peer.Peer(replacement)
	}, 2*time.Second, 5*time.Millisecond, "the replacement is pooled but not listed")
}

func TestBackoffRules(t *testing.T) {
	t.Run("the home relay coming back clears the backoff without a ticket update", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.nextDial(time.Now())
		fx.dialDone("z-device")
		fx.dialFailed(fx.ctx, "z-device", "ticket-z-device", 0, time.Now(), errors.New("unreachable"))
		require.Equal(t, backoffMin, fx.retryOf("z-device").delay)

		// when: the same relay drops and reconnects; the ticket is unchanged
		fx.endpoints.relayUp.Store(false)
		none, _, _ := fx.nextDial(time.Now())
		fx.endpoints.relayUp.Store(true)
		id, _, _ := fx.nextDial(time.Now())

		// then
		assert.Empty(t, none)
		assert.Equal(t, "z-device", id)
	})
	t.Run("a failed dial to a replaced ticket does not back the new one off", func(t *testing.T) {
		// given: the record moved the device to another relay during the dial
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.book.setTickets([]deviceTicket{{peerId: "z-device", ticket: "new-ticket"}})

		// when
		fx.dialFailed(fx.ctx, "z-device", "ticket-z-device", 0, time.Now(), errors.New("unreachable"))

		// then
		assert.Equal(t, retry{}, fx.retryOf("z-device"))
	})
	t.Run("a device that keeps closing right after the handshake backs off further", func(t *testing.T) {
		// given
		shortRefusedWindow(t)
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			p := irohPeer("z-device")
			time.AfterFunc(5*time.Millisecond, func() { _ = p.Close() })
			return p, nil
		}

		// when
		fx.dial(fx.ctx, "z-device", "ticket-z-device")
		first := fx.retryOf("z-device").delay
		fx.dial(fx.ctx, "z-device", "ticket-z-device")
		second := fx.retryOf("z-device").delay

		// then
		assert.Equal(t, backoffMin, first)
		assert.Equal(t, 2*backoffMin, second)
	})
	t.Run("a connection that stays clears the backoff", func(t *testing.T) {
		// given
		shortRefusedWindow(t)
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.dialFailed(fx.ctx, "z-device", "ticket-z-device", 0, time.Now(), errors.New("unreachable"))
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return irohPeer("z-device"), nil }

		// when
		fx.dial(fx.ctx, "z-device", "ticket-z-device")

		// then
		assert.Equal(t, retry{}, fx.retryOf("z-device"))
	})
	t.Run("the dial in flight holds its connection slot", func(t *testing.T) {
		// given: one slot left, and a dial under way for it
		fx := newFixture(t, "zz-self")
		fx.markOpen()
		for i := range maxConnections - 1 {
			fx.addLive(irohPeer(string(rune('a'+i))+"-device"), false)
		}
		fx.know("z-device")
		id, _, _ := fx.nextDial(time.Now())
		require.Equal(t, "z-device", id)

		// when / then: another sibling cannot take the slot, the dialed one can
		assert.False(t, fx.allowHandshake("other", true))
		assert.True(t, fx.allowHandshake("z-device", true))
	})
}

func TestSiblingAdmission(t *testing.T) {
	t.Run("a device that is still restoring the account accepts nothing", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.know("sibling")
		fx.accountReady.Store(false)

		// when / then
		assert.False(t, fx.allowIncoming("sibling"))
		assert.False(t, fx.allowHandshake("sibling", true))
		fx.AccountReady()
		assert.True(t, fx.allowIncoming("sibling"))
	})
	t.Run("a device that proved the account is known from then on", func(t *testing.T) {
		// given: a sibling the record does not name connects (E3)
		fx := newFixture(t, "m-self")
		fx.markOpen()
		require.True(t, fx.allowIncoming("sibling"), "the unknown budget admits the first attempt")
		require.True(t, fx.allowHandshake("sibling", true))

		// when / then: its reconnect within the minute is no repeat unknown
		assert.True(t, fx.allowIncoming("sibling"))
		assert.True(t, fx.allowHandshake("sibling", true))
	})
	t.Run("a repeat unknown that proved nothing is still refused", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		require.True(t, fx.allowIncoming("stranger"))
		require.False(t, fx.allowHandshake("stranger", false))

		// when / then
		assert.False(t, fx.allowIncoming("stranger"))
	})
	t.Run("an inbound connection from a sibling clears its backoff", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.know("sibling")
		fx.dialFailed(fx.ctx, "sibling", "ticket-sibling", 0, time.Now(), errors.New("0-RTT rejected"))
		require.Equal(t, backoffMin, fx.retryOf("sibling").delay)

		// when
		require.True(t, fx.allowHandshake("sibling", true))

		// then
		assert.Equal(t, retry{}, fx.retryOf("sibling"))
	})
	t.Run("a sibling the record does not name asks for a lookup, rate-limited", func(t *testing.T) {
		// given (E1)
		fx := newFixture(t, "m-self")
		fx.markOpen()
		resolveRequested(fx)

		// when / then
		require.True(t, fx.allowHandshake("sibling", true))
		assert.True(t, resolveRequested(fx), "no lookup was asked for")
		require.True(t, fx.allowHandshake("sibling", true))
		assert.False(t, resolveRequested(fx), "a second lookup within the interval")

		// and again once the interval is over, while it is still not named
		fx.addLive(irohPeer("sibling"), false)
		fx.mu.Lock()
		fx.lastResolveKick = time.Now().Add(-resolveKickInterval)
		fx.mu.Unlock()
		fx.sweep()
		assert.True(t, resolveRequested(fx))
	})
	t.Run("a sibling the record names asks for no lookup", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.know("sibling")
		resolveRequested(fx)

		// when
		require.True(t, fx.allowHandshake("sibling", true))

		// then
		assert.False(t, resolveRequested(fx))
	})
	t.Run("a failed identity check bars the id even when the record names it", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.know("listed")
		require.True(t, fx.allowIncoming("listed"))

		// when: whoever answered there proved another account
		require.False(t, fx.allowHandshake("listed", false))

		// then
		assert.False(t, fx.allowIncoming("listed"))
	})
	t.Run("a reservation without a verdict becomes a denial", func(t *testing.T) {
		// given: the transport turned the handshake down before the filter
		var b unknownBudget
		now := time.Now()
		require.True(t, b.allow(now, "a"))

		// when: the reservation expired, and so did the one-minute window
		later := now.Add(2 * time.Minute)

		// then
		assert.True(t, b.isDenied(later, "a"))
		assert.False(t, b.allow(later, "a"))
		assert.False(t, b.isDenied(now.Add(unknownInflightTTL+unknownDenyFor+time.Second), "a"))
	})
}

func TestTicketsAreRelayOnly(t *testing.T) {
	relay := "https://relay.example"
	_, pub, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	valid, err := iroh.TicketForPeer(pub.PeerId(), relay, false)
	require.NoError(t, err)
	addr, err := endpointticket.Decode(valid)
	require.NoError(t, err)
	tr := newTransport()
	tr.cfg = config.GlobalP2P{Enabled: true, RelayURLs: []string{relay}, PkarrRelayURLs: []string{relay}}

	for name, extra := range map[string]netaddr.TransportAddr{
		"an IP address next to the relay":    netaddr.IPAddr{Addr: netip.MustParseAddrPort("203.0.113.7:4000")},
		"a custom address next to the relay": netaddr.CustomAddr{},
	} {
		t.Run(name, func(t *testing.T) {
			ticket := endpointticket.Encode(addr.WithAddrs(extra))
			if ticket == valid {
				t.Skip("the address did not survive encoding")
			}
			assert.ErrorIs(t, tr.validateTicket(ticket), errUnconfiguredRelay)
		})
	}
	t.Run("no address at all", func(t *testing.T) {
		assert.ErrorIs(t, tr.validateTicket(endpointticket.Encode(netaddr.NewEndpointAddr(addr.ID))), errUnconfiguredRelay)
	})
	assert.NoError(t, tr.validateTicket(valid))
}

func TestWithdrawnDeviceStaysWithdrawn(t *testing.T) {
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	store := httptest.NewServer(dnsserver.New())
	defer store.Close()

	// given: A and B both hold a record that lists A
	a := testLayer(t, identity, "", store.URL)
	a.online(t)
	b := testLayer(t, identity, "", store.URL)
	b.online(t)
	require.NoError(t, a.cycle(t.Context()))
	require.NoError(t, b.cycle(t.Context()))
	require.True(t, b.knows(a.id))

	// when: A withdraws, and B, with the old record in its cache, cycles
	require.NoError(t, a.withdrawOnce(t.Context()))
	require.NoError(t, b.cycle(t.Context()))
	require.NoError(t, b.cycle(t.Context()))

	// then: B did not write A back
	assert.False(t, b.knows(a.id))
	reader := testLayer(t, identity, "", store.URL)
	require.NoError(t, reader.cycle(t.Context()))
	assert.False(t, reader.knows(a.id), "a sibling republished a device that withdrew")
	assert.True(t, reader.knows(b.id))

	// and A coming back is listed again
	require.NoError(t, a.cycle(t.Context()))
	reader = testLayer(t, identity, "", store.URL)
	require.NoError(t, reader.cycle(t.Context()))
	assert.True(t, reader.knows(a.id))
}

// exhaustedRelay holds a packet with the largest timestamp there is.
type exhaustedRelay struct {
	packet *account.SignedPacket
	puts   int
}

func (r *exhaustedRelay) Close() {}
func (r *exhaustedRelay) ResolveAll(context.Context, account.PublicKey, func(*account.SignedPacket)) []account.RelayResult {
	return []account.RelayResult{{Packet: r.packet}}
}
func (r *exhaustedRelay) PublishAll(context.Context, *account.SignedPacket, []bool) []error {
	r.puts++
	return []error{nil}
}

func TestExhaustedPacketSequenceIsNotWrapped(t *testing.T) {
	// given
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a := testLayer(t, identity, "", "https://pkarr.example")
	a.online(t)
	other := deviceID(t)
	record := account.Record{Devices: []account.Device{{PeerId: other, Relay: testRelay, LastSeen: time.Now()}}}
	packet, err := account.SealAt(a.keys, record, account.Timestamp(math.MaxUint64))
	require.NoError(t, err)
	relay := &exhaustedRelay{packet: packet}
	a.client = relay

	// when
	err = a.cycle(context.Background())

	// then
	require.ErrorIs(t, err, errSequenceExhausted)
	assert.Zero(t, relay.puts)
	assert.True(t, a.knows(other), "the record is still read")
}

func TestPendingWithdrawalRunsWithoutASession(t *testing.T) {
	// given: a mobile app in the background has closed the endpoint already
	shortLifecycle(t)
	fx := newFixture(t, deviceID(t))
	fx.mobile = true
	fx.mu.Lock()
	fx.foreground = false
	fx.backgroundSince = time.Now().Add(-time.Hour)
	fx.mu.Unlock()
	// and it published itself while it was in the foreground
	require.NoError(t, fx.conf.SetGlobalP2PPublishedOn(fx.layer.scope, true))
	require.NoError(t, fx.Run(context.Background()))

	// when: the user opts out
	require.NoError(t, fx.SetEnabled(false))

	// then: the entry is withdrawn although no session was open
	require.Eventually(t, func() bool { return !fx.published() },
		10*time.Second, 10*time.Millisecond, "the withdrawal never ran")
	assert.Zero(t, fx.endpoints.runs.Load())
}

func TestEnablingAnUnusableNetworkBlockIsRefused(t *testing.T) {
	// given: the device opted out and started with a rejected p2p.global block
	fx := newFixture(t, "m-self")
	require.NoError(t, fx.conf.SetGlobalP2POptOut(true))
	fx.conf.cfgErr = errors.New("p2p.global.enabled requires relayUrls")

	// when
	err := fx.SetEnabled(true)

	// then
	require.ErrorIs(t, err, fx.conf.cfgErr)
	assert.True(t, fx.conf.GlobalP2POptedOut(), "the saved opt-out was cleared")
}

func TestSinceWithSleep(t *testing.T) {
	// a time whose monotonic reading says "just now" and whose wall reading
	// says an hour ago: what a phone that slept for the hour reports
	slept := time.Now().Add(-time.Hour).Round(0)
	assert.GreaterOrEqual(t, sinceWithSleep(slept), time.Hour)
	assert.Less(t, sinceWithSleep(time.Now()), time.Minute)
}
