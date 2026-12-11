package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/net/accountp2p/internal/account"
)

func (fx *fixture) attemptCount() int {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return len(fx.attempts)
}

func woken(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Right after two devices leave the LAN, each still holds the other's LAN
// connection for a moment. A dial then is refused by design, and used to be
// repeated at once: six of them in ten milliseconds used up the dial budget
// of the minute, for every device.
func TestDialsWhileALANConnectionIsPooled(t *testing.T) {
	t.Run("a device with a pooled LAN connection is not dialed and costs no attempt", func(t *testing.T) {
		// given: the address book no longer says "LAN" (the device left
		// it), and its LAN connection is still in the pool
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.pool.put(lanPeer("z-device"))

		// when
		id, _, delay := fx.nextDial(time.Now())

		// then: looked at again shortly, and nothing was spent
		assert.Empty(t, id)
		assert.LessOrEqual(t, delay, lanHandoverRetry)
		assert.Zero(t, fx.attemptCount())
	})
	t.Run("the next device in line is dialed instead", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-on-lan", "y-device")
		fx.pool.put(lanPeer("z-on-lan"))

		// when
		id, _, _ := fx.nextDial(time.Now())

		// then
		assert.Equal(t, "y-device", id)
	})
	t.Run("a run of dials that give way to the LAN never uses up the budget", func(t *testing.T) {
		// given: every dial finds, when it comes back, that a LAN connection
		// to the device was pooled meanwhile. Between two plans that
		// connection is gone again, so the plan cannot see it.
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			fx.pool.put(lanPeer("z-device"))
			return nil, errors.New("refused: the device is on the LAN")
		}
		now := time.Now()

		// when: many more of them than the budget of a minute holds
		for i := 0; i < 3*dialsPerMinute; i++ {
			fx.pool.drop("z-device")
			fx.mu.Lock()
			delete(fx.retry, "z-device")
			fx.mu.Unlock()
			id, ticket, _ := fx.nextDial(now)
			require.Equal(t, "z-device", id, "dial %d was held back by the budget", i)
			fx.dial(fx.ctx, id, ticket)
		}

		// then
		assert.Zero(t, fx.attemptCount())
		assert.Equal(t, 3*dialsPerMinute, fx.dialer.callCount())
	})
	t.Run("a dial that gave way to the LAN waits a moment, without a backoff", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		dialed := irohPeer("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			fx.pool.put(lanPeer("z-device"))
			return dialed, nil
		}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then
		got := fx.retryOf("z-device")
		assert.True(t, dialed.IsClosed())
		assert.Zero(t, got.delay)
		assert.True(t, got.next.After(time.Now()), "the device was planned again at once")
		assert.LessOrEqual(t, time.Until(got.next), lanHandoverRetry)
		assert.Zero(t, fx.attemptCount())
	})
	t.Run("a connection that closes wakes the connector", func(t *testing.T) {
		// given: the plan skipped a device because of its LAN connection
		fx := newFixture(t, "a-self")
		fx.markOpen()
		woken(fx.wake)

		// when
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: "z-device"})

		// then
		assert.True(t, woken(fx.wake))
	})
}

// ownTicket makes the fixture's device publishable: the endpoint of a
// fixture has no ticket.
func (fx *fixture) ownTicket(t *testing.T) {
	t.Helper()
	ticket, err := iroh.TicketForPeer(fx.self, testRelay, false)
	require.NoError(t, err)
	fx.layer.ticket = func() string { return ticket }
}

// ownEntry reads this device's entry from the account record on the relay.
func (fx *fixture) ownEntry(t *testing.T) (account.Device, bool) {
	t.Helper()
	results := fx.layer.client.ResolveAll(context.Background(), fx.layer.keys.Public(), func(*account.SignedPacket) {})
	require.NotEmpty(t, results)
	require.NoError(t, results[0].Err)
	if results[0].Packet == nil {
		return account.Device{}, false
	}
	rec, err := account.Open(fx.layer.keys, results[0].Packet)
	require.NoError(t, err)
	for _, d := range rec.Devices {
		if d.PeerId == fx.self {
			return d, true
		}
	}
	return account.Device{}, false
}

func shortWithdrawRetry(t *testing.T) {
	t.Helper()
	retryMin, retryMax := withdrawRetryMin, withdrawRetryMax
	withdrawRetryMin, withdrawRetryMax = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { withdrawRetryMin, withdrawRetryMax = retryMin, retryMax })
}

func TestOptOutAtStartupWithdrawsTheDevice(t *testing.T) {
	t.Run("a device that starts opted out withdraws the entry it published before", func(t *testing.T) {
		// given: the device published itself in an earlier run
		shortLifecycle(t)
		fx := newFixture(t, deviceID(t))
		fx.ownTicket(t)
		require.NoError(t, fx.layer.cycle(context.Background()))
		entry, ok := fx.ownEntry(t)
		require.True(t, ok)
		require.Equal(t, homeRelay(fx.layer.ticket()), entry.Relay)
		require.True(t, fx.published(), "publishing was not recorded")

		// when: it is started opted out, as by AccountSelect with the
		// preference disabled. No SetEnabled is called in this run.
		require.NoError(t, fx.conf.SetGlobalP2POptOut(true))
		require.NoError(t, fx.Run(context.Background()))

		// then: the entry is a tombstone, with the endpoint never bound
		require.Eventually(t, func() bool { return !fx.published() },
			10*time.Second, 5*time.Millisecond, "the withdrawal never ran")
		entry, ok = fx.ownEntry(t)
		require.True(t, ok)
		assert.Equal(t, withdrawnRelay, entry.Relay)
		assert.Zero(t, fx.endpoints.runs.Load())
	})
	t.Run("a device that never published withdraws nothing", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx := newFixture(t, deviceID(t))
		lookups := make(chan struct{}, 8)
		fx.layer.client = &countingRelay{relayClient: fx.layer.client, resolved: lookups}
		require.NoError(t, fx.conf.SetGlobalP2POptOut(true))

		// when: the lifecycle runs, and is over
		require.NoError(t, fx.Run(context.Background()))
		require.NoError(t, fx.Close(context.Background()))

		// then: the record was not even read
		assert.Empty(t, lookups)
		assert.Zero(t, fx.endpoints.runs.Load())
	})
	t.Run("a withdrawal that failed offline stays owed and goes through later", func(t *testing.T) {
		// given: the device published itself, then opted out while its
		// relays could not be reached
		shortLifecycle(t)
		shortWithdrawRetry(t)
		var offline atomic.Bool
		relay := dnsserver.New()
		store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if offline.Load() {
				http.Error(w, "unreachable", http.StatusServiceUnavailable)
				return
			}
			relay.ServeHTTP(w, r)
		}))
		t.Cleanup(store.Close)
		fx := newFixture(t, deviceID(t))
		var err error
		fx.layer.client, err = account.NewClient([]string{store.URL})
		require.NoError(t, err)
		fx.ownTicket(t)
		require.NoError(t, fx.layer.cycle(context.Background()))
		offline.Store(true)
		attempts := make(chan struct{}, 64)
		inner := fx.layer.client
		fx.layer.client = &countingRelay{relayClient: inner, resolved: attempts}
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)

		// when
		require.NoError(t, fx.SetEnabled(false))
		// two attempts ran and failed: the second one is a retry
		for i := 0; i < 2; i++ {
			select {
			case <-attempts:
			case <-time.After(10 * time.Second):
				t.Fatal("the withdrawal was not tried again")
			}
		}
		require.True(t, fx.published(), "a failed withdrawal was taken for done")
		offline.Store(false)

		// then
		require.Eventually(t, func() bool { return !fx.published() },
			10*time.Second, 5*time.Millisecond, "the withdrawal was given up")
		entry, ok := fx.ownEntry(t)
		require.True(t, ok)
		assert.Equal(t, withdrawnRelay, entry.Relay)
	})
	t.Run("the network coming back wakes the withdrawal", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		woken(fx.kick)

		// when
		fx.connectivityChanged(true)

		// then
		assert.True(t, woken(fx.kick))
	})
}

// countingRelay reports every lookup.
type countingRelay struct {
	relayClient
	resolved chan struct{}
}

func (c *countingRelay) ResolveAll(ctx context.Context, key account.PublicKey, early func(*account.SignedPacket)) []account.RelayResult {
	results := c.relayClient.ResolveAll(ctx, key, early)
	select {
	case c.resolved <- struct{}{}:
	default:
	}
	return results
}

// orderedObserver records the connections it is told about, in order.
type orderedObserver struct {
	mu     sync.Mutex
	events []deviceEvent
}

func (o *orderedObserver) DeviceConnected(p peer.Peer) {
	o.mu.Lock()
	o.events = append(o.events, deviceEvent{peer: p, connected: true})
	o.mu.Unlock()
}

func (o *orderedObserver) DeviceDisconnected(p peer.Peer) {
	o.mu.Lock()
	o.events = append(o.events, deviceEvent{peer: p})
	o.mu.Unlock()
}

func (o *orderedObserver) got() []deviceEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]deviceEvent(nil), o.events...)
}

func TestDeviceNotificationsFollowTheLiveSet(t *testing.T) {
	t.Run("a connection that was slow to be reported is not reported after its replacement", func(t *testing.T) {
		// given: the goroutine that made the old connection live is held
		// between changing the live set and calling the observers
		fx := newFixture(t, "a-self")
		fx.markOpen()
		observer := &orderedObserver{}
		fx.AddObserver(observer)
		old, replacement := irohPeer("z-device"), irohPeer("z-device")
		held, release := make(chan struct{}), make(chan struct{})
		fx.beforeDeviceNotify = func(p peer.Peer) {
			if p == peer.Peer(old) {
				close(held)
				<-release
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			fx.addLive(old, false)
		}()
		<-held
		want := []deviceEvent{{peer: old, connected: true}, {peer: replacement, connected: true}}

		// when: the replacement becomes live and is reported meanwhile
		fx.addLive(replacement, false)
		got := observer.got()
		close(release)
		<-done

		// then: the observers heard of both, the old one first, so the
		// connection they hold for the device is the live one
		assert.Equal(t, want, got)
		assert.Equal(t, want, observer.got(), "the old connection was reported again")
		live, ok := fx.ConnectedDevice("z-device")
		require.True(t, ok)
		assert.Same(t, peer.Peer(replacement), live)
	})
	t.Run("the close of a replaced connection is reported after its replacement", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		observer := &orderedObserver{}
		fx.AddObserver(observer)
		old, replacement := irohPeer("z-device"), irohPeer("z-device")
		fx.addLive(old, false)
		fx.addLive(replacement, false)
		want := []deviceEvent{{peer: old, connected: true}, {peer: replacement, connected: true}, {peer: old}}

		// when
		require.NoError(t, old.Close())

		// then
		require.Eventually(t, func() bool { return len(observer.got()) == 3 }, 5*time.Second, time.Millisecond)
		assert.Equal(t, want, observer.got())
	})
}

func TestRefusalOrReplacement(t *testing.T) {
	t.Run("a close right after the handshake is no refusal when the device shows up on the LAN", func(t *testing.T) {
		// given: the device closes the dialed connection as soon as it is
		// live, because its own LAN connection to this device replaced it
		// there. That LAN connection reaches this device's pool a moment
		// later: the first look after the close finds nothing (E2).
		window := refusedWindow
		refusedWindow = 10 * pickTimeout
		t.Cleanup(func() { refusedWindow = window })
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		dialed := irohPeer("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return dialed, nil }
		fx.beforeDeviceNotify = func(p peer.Peer) {
			if p == peer.Peer(dialed) {
				_ = dialed.Close()
			}
		}
		// the connector looks from more than one goroutine: the dial and
		// the live connection's watcher
		var looksAfterClose atomic.Int32
		fx.pool.onPick = func(id string) {
			if id != "z-device" || !dialed.IsClosed() {
				return
			}
			if looksAfterClose.Add(1) == 2 {
				fx.pool.put(lanPeer("z-device"))
			}
		}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then: no backoff, and no attempt
		assert.GreaterOrEqual(t, looksAfterClose.Load(), int32(2))
		assert.Zero(t, fx.retryOf("z-device").delay, "the replacement on the device's side was counted as a refusal")
		assert.Zero(t, fx.attemptCount())
	})
	t.Run("a close right after the handshake with nothing in its place is a refusal", func(t *testing.T) {
		// given
		shortRefusedWindow(t)
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		dialed := irohPeer("z-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return dialed, nil }
		fx.beforeDeviceNotify = func(p peer.Peer) {
			if p == peer.Peer(dialed) {
				_ = dialed.Close()
			}
		}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then
		assert.Equal(t, backoffMin, fx.retryOf("z-device").delay)
		assert.Equal(t, 1, fx.attemptCount())
	})
}

func TestProvenSiblingIsKnown(t *testing.T) {
	fillSlots := func(fx *fixture) {
		fx.mu.Lock()
		for i := 0; i < maxConnections; i++ {
			fx.pending[deviceIDFor(i)] = time.Now().Add(time.Minute)
		}
		fx.mu.Unlock()
	}
	seenUnknown := func(fx *fixture) int {
		fx.admission.mu.Lock()
		defer fx.admission.mu.Unlock()
		return len(fx.admission.seen)
	}

	t.Run("a device that proved the account is admitted again within the minute without the unknown budget", func(t *testing.T) {
		// given: a sibling the record does not name connected once, on the
		// budget of unknown peers
		fx := newFixture(t, "m-self")
		fx.markOpen()
		require.True(t, fx.allowIncoming("unlisted"))
		require.True(t, fx.allowHandshake("unlisted", true))
		require.Equal(t, 1, seenUnknown(fx))
		// its connection is gone again
		fx.mu.Lock()
		delete(fx.pending, "unlisted")
		fx.mu.Unlock()
		// and the budget has nothing left for the id: a second attempt of an
		// unknown id within the minute is refused
		require.False(t, fx.admission.allow(time.Now(), "unlisted"))

		// when: it connects again a moment later
		admitted := fx.allowIncoming("unlisted") && fx.allowHandshake("unlisted", true)

		// then
		assert.True(t, admitted)
		assert.Equal(t, 1, seenUnknown(fx), "the reconnect was charged to the unknown budget")
	})
	t.Run("a proof given while no slot was free counts when a slot opens", func(t *testing.T) {
		// given: the sibling passed the incoming filter, and the last slot
		// was taken while its handshake ran (E3)
		fx := newFixture(t, "m-self")
		fx.markOpen()
		require.True(t, fx.allowIncoming("unlisted"))
		fillSlots(fx)
		require.False(t, fx.allowHandshake("unlisted", true), "there is no slot")

		// when: a slot opens seconds later and it tries again
		fx.mu.Lock()
		delete(fx.pending, deviceIDFor(0))
		fx.mu.Unlock()
		admitted := fx.allowIncoming("unlisted") && fx.allowHandshake("unlisted", true)

		// then: it is a known sibling, not an unknown id on its second try
		assert.True(t, admitted)
		assert.Equal(t, 1, seenUnknown(fx))
	})
	t.Run("a handshake that proved another account makes nobody known", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		require.True(t, fx.allowIncoming("stranger"))

		// when
		require.False(t, fx.allowHandshake("stranger", false))

		// then
		assert.False(t, fx.allowIncoming("stranger"))
	})
}

func deviceIDFor(i int) string { return "slot-" + string(rune('a'+i)) }

func TestNodeIdsAreNoDevices(t *testing.T) {
	// given: a peer id that is one of the network's nodes
	fx := newFixture(t, "m-self")
	fx.markOpen()
	fx.nodeIds = func(peerId string) bool { return peerId == "node" }
	fx.know("node")

	// when / then: refused before the handshake, and after one that proved
	// the account
	assert.False(t, fx.allowIncoming("node"))
	assert.False(t, fx.allowHandshake("node", true))
	fx.mu.Lock()
	_, sibling := fx.siblings["node"]
	fx.mu.Unlock()
	assert.False(t, sibling)
}

func TestDialedConnectionAdoptedEarlyStaysOutbound(t *testing.T) {
	// given: three connections this device dialed, and a fourth in the
	// middle of its handoff. Its backoff is not cleared yet.
	fx := newFixture(t, "a-self")
	fx.markOpen()
	fx.know("w", "x", "y", "z", "next")
	for _, id := range []string{"w", "x", "y"} {
		fx.addLive(irohPeer(id), true)
	}
	dialed := irohPeer("z")
	// the home relay is up, and was seen up
	fx.sampleRelay(time.Now())
	fx.mu.Lock()
	fx.retry["z"] = retry{delay: backoffMin}
	fx.mu.Unlock()
	adopted := make(chan struct{})
	fx.beforePoolAdd = func(p peer.Peer) {
		// a watcher of the device's old connection finds the new one in the
		// pool before the dial has recorded it
		fx.pool.put(p)
		fx.addLive(p, false)
		close(adopted)
	}

	// when
	outcome, err := fx.handOff(fx.ctx, "z", dialed, false)
	require.NoError(t, err)
	require.Equal(t, handedOff, outcome)
	<-adopted
	fx.addLive(dialed, true)
	id, _, _ := fx.nextDial(time.Now())

	// then: it counts as the fourth outbound connection, and keeps its
	// backoff until it outlived the refusal window
	assert.Empty(t, id, "a fifth connection was dialed")
	assert.Equal(t, backoffMin, fx.retryOf("z").delay)
}

func TestLosingHandoffDoesNotHoldOtherHandshakes(t *testing.T) {
	// given: this device lost the tie-break, and the winner's connection is
	// admitted and not pooled yet, so the loser waits for it
	window := refusedWindow
	refusedWindow = 5 * time.Second
	t.Cleanup(func() { refusedWindow = window })
	fx := newFixture(t, "z-self")
	fx.markOpen()
	fx.mu.Lock()
	fx.pending["a-device"] = time.Now().Add(pendingInbound)
	fx.mu.Unlock()
	own := irohPeer("a-device")
	ctx, cancel := context.WithCancel(fx.ctx)
	done := make(chan handoffOutcome, 1)

	// when
	go func() {
		outcome, _ := fx.handOff(ctx, "a-device", own, true)
		done <- outcome
	}()
	// its own connection is closed once it gave way
	<-own.CloseChan()

	// then: while it waits, the handshake of another device is not held
	admitted := make(chan bool, 1)
	go func() { admitted <- fx.allowHandshake("b-device", true) }()
	select {
	case ok := <-admitted:
		assert.True(t, ok)
	case <-time.After(2 * time.Second):
		t.Fatal("another device's handshake waits behind the losing handoff")
	}
	cancel()
	assert.Equal(t, gaveWayToWinner, <-done)
}

// recordedPeerEvents collects what the connector reports to the peer
// observer.
type recordedPeerEvents struct {
	mu    sync.Mutex
	kinds []peerobserver.Kind
}

func (r *recordedPeerEvents) ObservePeerEvent(ev peerobserver.Event) {
	r.mu.Lock()
	r.kinds = append(r.kinds, ev.Kind)
	r.mu.Unlock()
}

func (r *recordedPeerEvents) got() []peerobserver.Kind {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]peerobserver.Kind(nil), r.kinds...)
}

func observePeerEvents(t *testing.T, fx *fixture) *recordedPeerEvents {
	t.Helper()
	events := &recordedPeerEvents{}
	a := new(app.App)
	a.Register(peerobserver.New(events))
	fx.observer = peerobserver.FromApp(a)
	return events
}

func TestDialEventsAlwaysEnd(t *testing.T) {
	t.Run("a dial that is handed to the pool reports its connection before the pool can report the close", func(t *testing.T) {
		// given
		shortRefusedWindow(t)
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		events := observePeerEvents(t, fx)
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return irohPeer("z-device"), nil }
		var atHandoff []peerobserver.Kind
		fx.beforePoolAdd = func(peer.Peer) { atHandoff = events.got() }
		want := []peerobserver.Kind{peerobserver.KindDialStarted, peerobserver.KindConnected}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then
		assert.Equal(t, want, atHandoff)
		assert.Equal(t, want, events.got())
	})
	t.Run("a dial that gave way reports the close of the connection the pool never had", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		events := observePeerEvents(t, fx)
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			fx.pool.put(lanPeer("z-device"))
			return irohPeer("z-device"), nil
		}
		want := []peerobserver.Kind{peerobserver.KindDialStarted, peerobserver.KindConnected, peerobserver.KindClosed}
		id, ticket, _ := fx.nextDial(time.Now())

		// when
		fx.dial(fx.ctx, id, ticket)

		// then
		assert.Equal(t, want, events.got())
	})
}

func TestServiceStartsFromTheAppState(t *testing.T) {
	before := appInBackground.Load()
	t.Cleanup(func() { appInBackground.Store(before) })

	t.Run("an account restarted while the app is in the background does not open the endpoint", func(t *testing.T) {
		// given: the app went to the background; the report reached the
		// service of the account's first app
		NoteAppState(int(domain.CompStateAppWentBackground))

		// when: the account's new service is made
		fx := newFixture(t, "m-self")
		fx.mobile = true
		want, _ := fx.wantOpen(time.Now())

		// then: it does not wait for a grace that is long over
		assert.False(t, want)

		// and the foreground report opens the endpoint
		fx.StateChange(int(domain.CompStateAppWentForeground))
		want, _ = fx.wantOpen(time.Now())
		assert.True(t, want)
	})
	t.Run("an account started in the foreground opens it", func(t *testing.T) {
		// given
		NoteAppState(int(domain.CompStateAppWentForeground))

		// when
		fx := newFixture(t, "m-self")
		fx.mobile = true
		want, _ := fx.wantOpen(time.Now())

		// then
		assert.True(t, want)
	})
	t.Run("the state is kept for the process, also on a platform that ignores it", func(t *testing.T) {
		// given: a desktop service
		fx := newFixture(t, "m-self")

		// when
		fx.StateChange(int(domain.CompStateAppWentBackground))

		// then
		assert.True(t, appInBackground.Load())
		want, _ := fx.wantOpen(time.Now())
		assert.True(t, want, "a desktop endpoint stays open in the background")
	})
}

func TestAddrBookForgetsListsItDoesNotNeed(t *testing.T) {
	// given: more LAN ids than the book keeps, one of them on the LAN right
	// now and one an own device
	addrs := &recordedPeerAddrs{}
	book := NewAddrBookWith(addrs)
	book.SetLAN("present", []string{"yamux://192.168.1.2:4000"})
	book.SetLANActive("present", true)
	book.SetLAN("own-device", []string{"yamux://192.168.1.3:4000"})
	book.setTickets([]deviceTicket{{peerId: "own-device", ticket: "ticket"}})

	// when
	for i := 0; i < 2*maxLANLists; i++ {
		book.SetLAN(deviceIDFor(i%26)+string(rune('0'+i/26)), []string{"yamux://10.0.0.1:1"})
	}

	// then
	book.mu.Lock()
	kept := len(book.lan)
	_, present := book.lan["present"]
	_, own := book.lan["own-device"]
	book.mu.Unlock()
	assert.LessOrEqual(t, kept, maxLANLists)
	assert.True(t, present)
	assert.True(t, own)
	assert.Equal(t, []string{"yamux://192.168.1.2:4000"}, addrs.get("present"), "what is installed stays")
}

func TestNodeWithoutAddressesIsANode(t *testing.T) {
	// the predicate is built in Init from the node configuration; here: an
	// id the configuration lists is refused whether or not it has addresses
	fx := newFixture(t, "m-self")
	fx.markOpen()
	listed := map[string]bool{"file-node-without-addresses": true}
	fx.nodeIds = func(peerId string) bool { return listed[peerId] }

	assert.False(t, fx.allowIncoming("file-node-without-addresses"))
	assert.False(t, fx.allowHandshake("file-node-without-addresses", true))
}

func TestAdoptionWorkersEndWithTheSession(t *testing.T) {
	t.Run("a worker stops when the endpoint closes", func(t *testing.T) {
		// given: an accepted connection that never reaches the pool
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: "sibling", Scheme: "iroh", Inbound: true})
		done := make(chan struct{})

		// when: the endpoint closes; its workers are joined
		go func() {
			defer close(done)
			fx.endSession()
		}()

		// then: long before the worker's own twelve seconds are over
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the adoption worker outlived its session")
		}
	})
	t.Run("no worker starts without an open session", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.endSession()
		picks := 0
		fx.pool.onPick = func(string) { picks++ }

		// when
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: "sibling", Scheme: "iroh", Inbound: true})

		// then: nothing was started that could look into the pool
		assert.Zero(t, picks)
	})
	t.Run("a worker stops once the connection is live, whoever adopted it", func(t *testing.T) {
		// given: the sweep adopted the accepted connection first
		fx := newFixture(t, "m-self")
		fx.markOpen()
		accepted := irohPeer("sibling")
		fx.pool.put(accepted)
		fx.addLive(accepted, false)
		done := make(chan struct{})

		// when: the worker of the event runs, knowing no connection was live
		// when the event came
		go func() {
			defer close(done)
			fx.adoptInbound(fx.ctx, "sibling", nil)
		}()

		// then
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the worker keeps polling for a connection that is live")
		}
	})
}

func TestHandoffNeverDiscardsAWorkingConnection(t *testing.T) {
	t.Run("a dialed connection is kept while the LAN is only announced", func(t *testing.T) {
		// given: discovery marked the device, and no LAN connection exists
		// (a network on which devices see each other and cannot connect)
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.book.SetLAN("z-device", []string{"yamux://192.168.1.2:4000"})
		fx.book.SetLANActive("z-device", true)
		dialed := irohPeer("z-device")

		// when
		outcome, err := fx.handOff(fx.ctx, "z-device", dialed, false)

		// then: it is the only path, and it stays
		require.NoError(t, err)
		assert.Equal(t, handedOff, outcome)
		assert.False(t, dialed.IsClosed())
	})
	t.Run("the tie-break loser does not add its connection over a LAN connection", func(t *testing.T) {
		// given: a LAN connection reached the pool before the loser's look
		fx := newFixture(t, "z-self")
		fx.markOpen()
		lan := lanPeer("a-device")
		fx.pool.put(lan)
		dialed := irohPeer("a-device")

		// when
		outcome, err := fx.handOff(fx.ctx, "a-device", dialed, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, gaveWayToLAN, outcome)
		assert.True(t, dialed.IsClosed())
		assert.False(t, lan.IsClosed())
		assert.Zero(t, fx.pool.addedCount())
		assert.True(t, fx.handoffMu.TryLock(), "the handoff lock was left held")
	})
}

func TestEarlyRefusalWaitsForTheLAN(t *testing.T) {
	// given: the device refuses the dial before the handshake, because it
	// already holds a LAN connection to this device. That connection
	// reaches this device's pool a moment later.
	window := refusedWindow
	refusedWindow = 10 * pickTimeout
	t.Cleanup(func() { refusedWindow = window })
	fx := newFixture(t, "a-self")
	fx.markOpen()
	fx.know("z-device")
	fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
		return nil, errors.New("iroh dial: refused")
	}
	looks := 0
	fx.pool.onPick = func(id string) {
		if id != "z-device" {
			return
		}
		// the plan looks once; the second look after the refusal finds it
		if looks++; looks == 3 {
			fx.pool.put(lanPeer("z-device"))
		}
	}
	id, ticket, _ := fx.nextDial(time.Now())
	require.Equal(t, "z-device", id)

	// when
	fx.dial(fx.ctx, id, ticket)

	// then: no backoff and no attempt
	assert.GreaterOrEqual(t, looks, 3)
	assert.Zero(t, fx.retryOf("z-device").delay, "an early refusal was charged although the device came up on the LAN")
	assert.Zero(t, fx.attemptCount())
}

func TestWithdrawalIsSettledOnlyByATombstoneOnItsRelaySet(t *testing.T) {
	t.Run("a record of a later layout leaves the withdrawal owed", func(t *testing.T) {
		// given: the relay holds a record of a later layout, which this
		// version reads and does not overwrite
		identity, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		store := httptest.NewServer(dnsserver.New())
		t.Cleanup(store.Close)
		a := testLayer(t, identity, "", store.URL)
		a.online(t)
		plain, err := account.Encode(account.Record{Devices: []account.Device{{PeerId: a.id, Relay: testRelay, LastSeen: time.Now()}}})
		require.NoError(t, err)
		plain[0]++
		newer, err := account.SealRaw(a.keys, plain, 0)
		require.NoError(t, err)
		require.NoError(t, a.client.PublishAll(t.Context(), newer, []bool{true})[0])

		// when
		err = a.withdrawOnce(t.Context())

		// then: nothing was written, and the caller is told so
		require.ErrorIs(t, err, errWithdrawalNotWritten)
	})
	t.Run("a withdrawal that wrote its tombstone reports success", func(t *testing.T) {
		// given
		identity, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		store := httptest.NewServer(dnsserver.New())
		t.Cleanup(store.Close)
		a := testLayer(t, identity, "", store.URL)
		a.online(t)
		require.NoError(t, a.cycle(t.Context()))

		// when / then: also when asked a second time, with the tombstone
		// already there
		require.NoError(t, a.withdrawOnce(t.Context()))
		require.NoError(t, a.withdrawOnce(t.Context()))
	})
	t.Run("the service keeps the marker when the withdrawal was not written", func(t *testing.T) {
		// given: an opted-out device that published before; its relay holds
		// a record of a later layout
		shortLifecycle(t)
		shortWithdrawRetry(t)
		fx := newFixture(t, deviceID(t))
		plain, err := account.Encode(account.Record{Devices: []account.Device{{PeerId: fx.self, Relay: testRelay, LastSeen: time.Now()}}})
		require.NoError(t, err)
		plain[0]++
		newer, err := account.SealRaw(fx.layer.keys, plain, 0)
		require.NoError(t, err)
		require.NoError(t, fx.layer.client.PublishAll(t.Context(), newer, []bool{true})[0])
		require.NoError(t, fx.conf.SetGlobalP2PPublishedOn(fx.layer.scope, true))
		require.NoError(t, fx.conf.SetGlobalP2POptOut(true))
		attempts := make(chan struct{}, 64)
		fx.layer.client = &countingRelay{relayClient: fx.layer.client, resolved: attempts}

		// when: the withdrawal ran, twice
		require.NoError(t, fx.Run(context.Background()))
		for i := 0; i < 2; i++ {
			select {
			case <-attempts:
			case <-time.After(10 * time.Second):
				t.Fatal("the withdrawal was not tried")
			}
		}
		require.NoError(t, fx.Close(context.Background()))

		// then: it is still owed
		assert.True(t, fx.published(), "the marker was cleared although no tombstone was written")
	})
	t.Run("a withdrawal on one relay set does not settle another", func(t *testing.T) {
		// given: the device published on another relay set, and on the one
		// this run is configured with
		shortLifecycle(t)
		fx := newFixture(t, deviceID(t))
		fx.ownTicket(t)
		require.NoError(t, fx.layer.cycle(context.Background()))
		require.NoError(t, fx.conf.SetGlobalP2PPublishedOn("another-relay-set", true))
		require.NoError(t, fx.conf.SetGlobalP2POptOut(true))

		// when
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return !fx.published() },
			10*time.Second, 5*time.Millisecond, "the withdrawal never ran")

		// then: the other set is still owed its withdrawal
		assert.True(t, fx.conf.GlobalP2PPublishedOn("another-relay-set"))
	})
	t.Run("nothing is withdrawn on a relay set the device never published on", func(t *testing.T) {
		// given: it published on another relay set only
		shortLifecycle(t)
		fx := newFixture(t, deviceID(t))
		lookups := make(chan struct{}, 8)
		fx.layer.client = &countingRelay{relayClient: fx.layer.client, resolved: lookups}
		require.NoError(t, fx.conf.SetGlobalP2PPublishedOn("another-relay-set", true))
		require.NoError(t, fx.conf.SetGlobalP2POptOut(true))

		// when
		require.NoError(t, fx.Run(context.Background()))
		require.NoError(t, fx.Close(context.Background()))

		// then
		assert.Empty(t, lookups)
		assert.True(t, fx.conf.GlobalP2PPublishedOn("another-relay-set"))
	})
}

// One relay of the set takes the tombstone and the other refuses it. That
// must not settle the withdrawal on the relay that refused, whatever the
// retry finds there.
func TestWithdrawalNeedsTheTombstoneOnEveryRelay(t *testing.T) {
	newSplit := func(t *testing.T, laterLayoutOnSecond bool) (*testDevice, *conflictRelay) {
		identity, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		a := testLayer(t, identity, "", "https://pkarr-a.example", "https://pkarr-b.example")
		a.online(t)
		own := account.Record{Devices: []account.Device{{PeerId: a.id, Relay: testRelay, LastSeen: time.Now()}}}
		relays := new(conflictRelay)
		relays.first, err = account.Seal(a.keys, own)
		require.NoError(t, err)
		plain, err := account.Encode(own)
		require.NoError(t, err)
		if laterLayoutOnSecond {
			plain[0]++
		}
		relays.second, err = account.SealRaw(a.keys, plain, 0)
		require.NoError(t, err)
		a.client = relays
		return a, relays
	}

	t.Run("the first relay took it, the second refused and then shows a later layout", func(t *testing.T) {
		// given: the retry after the split PUT reads a record of a later
		// layout from the second relay, which is not overwritten
		a, relays := newSplit(t, true)

		// when
		err := a.withdrawOnce(t.Context())

		// then: the second relay still advertises the device
		require.ErrorIs(t, err, errWithdrawalNotWritten)
		assert.Equal(t, 1, relays.puts, "only the split PUT was made")
		assert.Equal(t, 2, relays.reads)
	})
	t.Run("the first relay took it, the second took it on the retry", func(t *testing.T) {
		// given
		a, relays := newSplit(t, false)

		// when
		err := a.withdrawOnce(t.Context())

		// then
		require.NoError(t, err)
		assert.Equal(t, 2, relays.puts)
	})
}

func TestOnlyAnAnsweredDialGetsTheRefusalWindow(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"a refusal before the handshake":       {errors.New("iroh dial: refused"), true},
		"a close after the handshake":          {errRefusedAfterHandshake, true},
		"the dial's own deadline":              {fmt.Errorf("iroh dial: %w", context.DeadlineExceeded), false},
		"the transport's idle timeout":         {fmt.Errorf("iroh dial: %w", net.ErrClosed), false},
		"a timeout of the network":             {fmt.Errorf("iroh dial: %w", os.ErrDeadlineExceeded), false},
		"an endpoint that is not running":      {fmt.Errorf("iroh dial: %w", iroh.ErrNotRunning), false},
		"a ticket this network does not allow": {errUnconfiguredRelay, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, dialWasAnswered(tc.err))
		})
	}
	t.Run("an offline sibling does not hold the next dial for the window", func(t *testing.T) {
		// given: a long window, and a sibling whose dial ends in the
		// transport's idle timeout
		window := refusedWindow
		refusedWindow = time.Hour
		t.Cleanup(func() { refusedWindow = window })
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-offline")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			return nil, fmt.Errorf("iroh dial: %w", net.ErrClosed)
		}
		id, ticket, _ := fx.nextDial(time.Now())
		done := make(chan struct{})

		// when
		go func() {
			defer close(done)
			fx.dial(fx.ctx, id, ticket)
		}()

		// then: the dial is settled at once, as a failure of the device
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the connector waits the refusal window for a dial that got no answer")
		}
		assert.Equal(t, backoffMin, fx.retryOf("z-offline").delay)
	})
}

// listedNodes is a node configuration with a fixed list of nodes.
type listedNodes struct{ nodes []nodeconf.Node }

func (l listedNodes) Configuration() nodeconf.Configuration {
	return nodeconf.Configuration{Nodes: l.nodes}
}

func (l listedNodes) NodeTypes(nodeId string) []nodeconf.NodeType {
	for _, n := range l.nodes {
		if n.PeerId == nodeId {
			return n.Types
		}
	}
	return nil
}

func (l listedNodes) PeerAddresses(peerId string) ([]string, bool) {
	for _, n := range l.nodes {
		if n.PeerId == peerId && len(n.Addresses) > 0 {
			return n.Addresses, true
		}
	}
	return nil, false
}

func TestEveryConfiguredNodeIdIsANode(t *testing.T) {
	nodes := listedNodes{nodes: []nodeconf.Node{
		{PeerId: "tree-node", Addresses: []string{"1.2.3.4:443"}, Types: []nodeconf.NodeType{nodeconf.NodeTypeTree}},
		{PeerId: "file-node-without-addresses", Types: []nodeconf.NodeType{nodeconf.NodeTypeFile}},
		{PeerId: "entry-with-nothing"},
	}}
	for id, want := range map[string]bool{
		"tree-node":                   true,
		"file-node-without-addresses": true,
		"entry-with-nothing":          true,
		"a-device":                    false,
	} {
		t.Run(id, func(t *testing.T) {
			assert.Equal(t, want, isConfiguredNode(nodes, id))
		})
	}
}
