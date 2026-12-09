package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/domain"
)

// fakePeer is a pooled connection: addr decides the transport it claims.
type fakePeer struct {
	id     string
	ctx    context.Context
	once   sync.Once
	closed chan struct{}
}

func newFakePeer(id, addr string) *fakePeer {
	return &fakePeer{id: id, ctx: peer.CtxWithPeerAddr(context.Background(), addr), closed: make(chan struct{})}
}

func irohPeer(id string) *fakePeer { return newFakePeer(id, IrohPrefix+"ticket") }
func lanPeer(id string) *fakePeer  { return newFakePeer(id, "yamux://192.168.1.2:4000") }

func (p *fakePeer) Id() string               { return p.id }
func (p *fakePeer) Context() context.Context { return p.ctx }
func (p *fakePeer) AcquireDrpcConn(context.Context) (drpc.Conn, error) {
	return nil, errors.New("fake")
}
func (p *fakePeer) ReleaseDrpcConn(context.Context, drpc.Conn)          {}
func (p *fakePeer) DoDrpc(context.Context, func(drpc.Conn) error) error { return errors.New("fake") }
func (p *fakePeer) IsClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}
func (p *fakePeer) CloseChan() <-chan struct{}           { return p.closed }
func (p *fakePeer) SetTTL(time.Duration)                 {}
func (p *fakePeer) TryClose(time.Duration) (bool, error) { return false, nil }
func (p *fakePeer) Close() error                         { p.once.Do(func() { close(p.closed) }); return nil }

// fakePool keeps one connection per peer id, as the pool's incoming cache
// does: adding a second one closes the first.
type fakePool struct {
	mu    sync.Mutex
	peers map[string]peer.Peer
	added []string
	// onPick, when set, runs before every lookup: a test changes what the
	// pool holds at an exact point of the code under test
	onPick func(id string)
}

func newFakePool() *fakePool { return &fakePool{peers: map[string]peer.Peer{}} }

// put places a connection in the pool without closing the one it replaces.
func (f *fakePool) put(p peer.Peer) {
	f.mu.Lock()
	f.peers[p.Id()] = p
	f.mu.Unlock()
}

// drop takes a peer's connection out of the pool.
func (f *fakePool) drop(id string) {
	f.mu.Lock()
	delete(f.peers, id)
	f.mu.Unlock()
}

func (f *fakePool) Pick(_ context.Context, id string) (peer.Peer, error) {
	f.mu.Lock()
	onPick := f.onPick
	f.mu.Unlock()
	if onPick != nil {
		onPick(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.peers[id]; ok && !p.IsClosed() {
		return p, nil
	}
	return nil, ocache.ErrNotExists
}

func (f *fakePool) AddPeer(_ context.Context, p peer.Peer) error {
	f.mu.Lock()
	old := f.peers[p.Id()]
	f.peers[p.Id()] = p
	f.added = append(f.added, p.Id())
	f.mu.Unlock()
	if old != nil && old != p {
		_ = old.Close()
	}
	return nil
}

func (f *fakePool) addedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.added)
}

type fakeDialer struct {
	mu    sync.Mutex
	dial  func(ctx context.Context, peerId string) (peer.Peer, error)
	calls []string
}

func (f *fakeDialer) Dial(ctx context.Context, peerId string) (peer.Peer, error) {
	f.mu.Lock()
	f.calls = append(f.calls, peerId)
	dial := f.dial
	f.mu.Unlock()
	return dial(ctx, peerId)
}

func (f *fakeDialer) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeInner is a stock iroh endpoint that binds nothing.
type fakeInner struct {
	iroh.Iroh
	shared *fakeEndpoints
}

type fakeEndpoints struct {
	// the filters the transport gave the last endpoint
	filterMu  sync.Mutex
	incoming  func(string) bool
	handshake func(string, crypto.PubKey) bool
	failBinds atomic.Int32
	runs      atomic.Int32
	closes    atomic.Int32
	relayUp   atomic.Bool
	updates   chan struct{}
}

func newFakeEndpoints() *fakeEndpoints {
	e := &fakeEndpoints{updates: make(chan struct{}, 1)}
	e.relayUp.Store(true)
	return e
}

func (e *fakeEndpoints) open() int32 { return e.runs.Load() - e.closes.Load() }

func (f *fakeInner) Init(*app.App) error            { return nil }
func (f *fakeInner) Name() string                   { return transport.IrohCName }
func (f *fakeInner) SetAccepter(transport.Accepter) {}
func (f *fakeInner) SetIncomingFilter(filter func(string) bool) {
	f.shared.filterMu.Lock()
	f.shared.incoming = filter
	f.shared.filterMu.Unlock()
}
func (f *fakeInner) SetHandshakeFilter(filter func(string, crypto.PubKey) bool) {
	f.shared.filterMu.Lock()
	f.shared.handshake = filter
	f.shared.filterMu.Unlock()
}
func (f *fakeInner) Run(context.Context) error {
	if f.shared.failBinds.Load() > 0 {
		f.shared.failBinds.Add(-1)
		// a failed open is closed once by the transport
		f.shared.closes.Add(-1)
		return errors.New("injected bind failure")
	}
	f.shared.runs.Add(1)
	return nil
}
func (f *fakeInner) Close(context.Context) error    { f.shared.closes.Add(1); return nil }
func (f *fakeInner) Ticket() string                 { return "" }
func (f *fakeInner) TicketUpdates() <-chan struct{} { return f.shared.updates }
func (f *fakeInner) RelayConnected() bool           { return f.shared.relayUp.Load() }

type fakeConf struct {
	mu       sync.Mutex
	optedOut bool
	// published: the relay sets this device's entry may be on
	published map[string]bool
	cfg       config.GlobalP2P
	cfgErr    error
}

func (c *fakeConf) GlobalP2PConfig() config.GlobalP2P { return c.cfg }
func (c *fakeConf) GlobalP2POptedOut() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.optedOut
}
func (c *fakeConf) SetGlobalP2POptOut(optOut bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.optedOut = optOut
	return nil
}
func (c *fakeConf) GlobalP2PPublishedOn(scope string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.published[scope]
}
func (c *fakeConf) SetGlobalP2PPublishedOn(scope string, published bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.published == nil {
		c.published = map[string]bool{}
	}
	if published {
		c.published[scope] = true
	} else {
		delete(c.published, scope)
	}
	return nil
}
func (c *fakeConf) GlobalP2PConfigError() error { return c.cfgErr }
func (c *fakeConf) GetNodeConf() nodeconf.Configuration {
	return nodeconf.Configuration{NetworkId: "test"}
}
func (c *fakeConf) GetRepoPath() string { return "" }

type recordedPeerAddrs struct {
	mu    sync.Mutex
	addrs map[string][]string
}

func (r *recordedPeerAddrs) SetPeerAddrs(peerId string, addrs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.addrs == nil {
		r.addrs = map[string][]string{}
	}
	r.addrs[peerId] = addrs
}

func (r *recordedPeerAddrs) get(peerId string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.addrs[peerId]
}

type deviceEvents struct {
	mu           sync.Mutex
	connected    []string
	disconnected []string
}

func (d *deviceEvents) DeviceConnected(p peer.Peer) {
	d.mu.Lock()
	d.connected = append(d.connected, p.Id())
	d.mu.Unlock()
}

func (d *deviceEvents) DeviceDisconnected(p peer.Peer) {
	d.mu.Lock()
	d.disconnected = append(d.disconnected, p.Id())
	d.mu.Unlock()
}

func (d *deviceEvents) counts() (connected, disconnected int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.connected), len(d.disconnected)
}

type fixture struct {
	*Service
	conf      *fakeConf
	pool      *fakePool
	dialer    *fakeDialer
	endpoints *fakeEndpoints
	addrs     *recordedPeerAddrs
	events    *deviceEvents
}

// newFixture builds the service by hand around fakes: no endpoint is bound
// and no relay is asked. self is this device's peer id, which decides the
// tie-break.
func newFixture(t *testing.T, self string) *fixture {
	t.Helper()
	store := httptest.NewServer(dnsserver.New())
	t.Cleanup(store.Close)
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)

	book, tr, s := New()
	fx := &fixture{
		Service:   s,
		conf:      &fakeConf{cfg: config.GlobalP2P{Enabled: true, RelayURLs: []string{testRelay}, PkarrRelayURLs: []string{store.URL}}},
		pool:      newFakePool(),
		dialer:    &fakeDialer{},
		endpoints: newFakeEndpoints(),
		addrs:     &recordedPeerAddrs{},
		events:    &deviceEvents{},
	}
	book.ps = fx.addrs
	tr.cfg = fx.conf.cfg
	tr.newInner = func() iroh.Iroh { return &fakeInner{shared: fx.endpoints} }
	tr.SetAccepter(acceptNothing{})
	s.conf, s.cfg = fx.conf, fx.conf.cfg
	s.pool, s.dialer = fx.pool, fx.dialer
	s.self = self
	s.mobile = false
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.layer, err = newAccountLayer(identity, self, s.cfg, "test", "", tr.ticket, s.onDevices)
	require.NoError(t, err)
	s.layer.ready = s.accountReady.Load
	s.layer.beforeOwnEntry = func() error { return fx.conf.SetGlobalP2PPublishedOn(s.layer.scope, true) }
	book.setOnChange(s.peerAddrChanged)
	s.AddObserver(fx.events)
	// the account is ready on this device, unless a test says otherwise
	s.accountReady.Store(true)
	fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return nil, errors.New("unreachable") }
	t.Cleanup(func() { require.NoError(t, s.Close(context.Background())) })
	return fx
}

type acceptNothing struct{}

func (acceptNothing) Accept(transport.MultiConn) error { return errors.New("not accepted") }

// opened marks the endpoint open without the lifecycle goroutine, for tests
// that drive the connector by hand.
func (fx *fixture) markOpen() {
	if err := fx.transport.open(fx.ctx); err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(fx.ctx)
	fx.mu.Lock()
	fx.opened = true
	// the session the adoption workers belong to
	fx.adopting = &session{ctx: ctx, cancel: cancel}
	fx.mu.Unlock()
}

// endSession closes the session of markOpen, as closing the endpoint does,
// and waits for its workers.
func (fx *fixture) endSession() {
	fx.mu.Lock()
	ss := fx.adopting
	fx.adopting = nil
	fx.mu.Unlock()
	ss.cancel()
	ss.wg.Wait()
}

func (fx *fixture) know(ids ...string) {
	devices := make([]deviceTicket, 0, len(ids))
	for _, id := range ids {
		devices = append(devices, deviceTicket{peerId: id, ticket: "ticket-" + id})
	}
	fx.book.setTickets(devices)
}

func (fx *fixture) retryOf(id string) retry {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.retry[id]
}

func TestAddrBook(t *testing.T) {
	t.Run("peer without a ticket keeps its LAN list, also after it left", func(t *testing.T) {
		// given
		addrs := &recordedPeerAddrs{}
		book := NewAddrBook()
		book.ps = addrs
		want := []string{"yamux://192.168.1.2:4000"}

		// when
		book.SetLAN("lan", want)
		book.SetLANActive("lan", true)
		book.SetLANActive("lan", false)

		// then
		assert.Equal(t, want, addrs.get("lan"))
	})
	t.Run("LAN wins while active and the ticket takes over when it leaves", func(t *testing.T) {
		// given
		addrs := &recordedPeerAddrs{}
		book := NewAddrBook()
		book.ps = addrs
		var changed []string
		book.setOnChange(func(peerId string) { changed = append(changed, peerId) })
		lan := []string{"yamux://192.168.1.2:4000"}
		ticket := []string{IrohPrefix + "t1"}

		// when / then
		book.setTickets([]deviceTicket{{peerId: "dev", ticket: "t1"}})
		assert.Equal(t, ticket, addrs.get("dev"))

		book.SetLAN("dev", lan)
		assert.Equal(t, ticket, addrs.get("dev"), "a stored list alone does not take over")

		book.SetLANActive("dev", true)
		assert.Equal(t, lan, addrs.get("dev"))
		assert.Empty(t, book.dialable())

		book.SetLANActive("dev", false)
		assert.Equal(t, ticket, addrs.get("dev"))
		assert.Equal(t, []string{"dev"}, book.dialable())

		book.setTickets(nil)
		assert.Equal(t, lan, addrs.get("dev"), "without a ticket the list is installed as before")
		assert.Equal(t, []string{"dev", "dev", "dev", "dev"}, changed)
	})
}

func TestConnectorDial(t *testing.T) {
	t.Run("a dialed connection goes to the pool and is reported", func(t *testing.T) {
		// given
		fx := newFixture(t, "b-self")
		fx.markOpen()
		fx.know("a-device")
		dialed := irohPeer("a-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return dialed, nil }

		// when
		id, ticket, _ := fx.nextDial(time.Now())
		require.Equal(t, "a-device", id)
		go fx.dial(fx.ctx, id, ticket)

		// then
		require.Eventually(t, func() bool { _, ok := fx.ConnectedDevice("a-device"); return ok }, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, 1, fx.pool.addedCount())
		// the observers are told after the connection is listed
		require.Eventually(t, func() bool { connected, _ := fx.events.counts(); return connected > 0 }, 2*time.Second, 5*time.Millisecond)
		connected, disconnected := fx.events.counts()
		assert.Equal(t, 1, connected)
		assert.Zero(t, disconnected)
	})
	t.Run("the tie-break loser keeps the winner's connection and counts no failure", func(t *testing.T) {
		// given: "z-self" loses against "a-device"; the winner's inbound
		// connection lands while the own dial is in flight
		fx := newFixture(t, "z-self")
		fx.markOpen()
		fx.know("a-device")
		inbound := irohPeer("a-device")
		own := irohPeer("a-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			require.NoError(t, fx.pool.AddPeer(context.Background(), inbound))
			return own, nil
		}

		// when
		id, ticket, _ := fx.nextDial(time.Now())
		fx.dial(fx.ctx, id, ticket)

		// then
		live, ok := fx.ConnectedDevice("a-device")
		require.True(t, ok)
		assert.Same(t, peer.Peer(inbound), live)
		assert.True(t, own.IsClosed(), "the own dial is given up")
		assert.False(t, inbound.IsClosed())
		assert.Equal(t, retry{}, fx.retryOf("a-device"))
	})
	t.Run("a dial the winner refused is no failure once its connection arrives", func(t *testing.T) {
		// given
		fx := newFixture(t, "z-self")
		fx.markOpen()
		fx.know("a-device")
		inbound := irohPeer("a-device")
		fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
			time.AfterFunc(200*time.Millisecond, func() { _ = fx.pool.AddPeer(context.Background(), inbound) })
			return nil, errors.New("refused")
		}

		// when
		id, ticket, _ := fx.nextDial(time.Now())
		fx.dial(fx.ctx, id, ticket)

		// then
		_, ok := fx.ConnectedDevice("a-device")
		assert.True(t, ok)
		assert.Equal(t, retry{}, fx.retryOf("a-device"))
	})
	t.Run("a device that does not answer backs off, doubling", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")

		// when
		id, ticket, _ := fx.nextDial(time.Now())
		fx.dial(fx.ctx, id, ticket)
		first := fx.retryOf("z-device")
		none, _, wait := fx.nextDial(time.Now())
		fx.dialFailed(fx.ctx, "z-device", "ticket-z-device", 0, time.Now(), errors.New("unreachable"))
		second := fx.retryOf("z-device")

		// then
		assert.Equal(t, backoffMin, first.delay)
		assert.Empty(t, none, "no dial while backing off")
		assert.Greater(t, wait, time.Duration(0))
		assert.Equal(t, 2*backoffMin, second.delay)
	})
	t.Run("failures caused by this device do not back the sibling off", func(t *testing.T) {
		for name, tc := range map[string]struct {
			err     error
			relayUp bool
		}{
			"endpoint not running": {iroh.ErrNotRunning, true},
			"address moved to LAN": {peerservice.ErrAddrsNotFound, true},
			"home relay away":      {errors.New("iroh: home relay not connected"), false},
		} {
			t.Run(name, func(t *testing.T) {
				// given
				fx := newFixture(t, "a-self")
				fx.markOpen()
				fx.know("z-device")
				fx.endpoints.relayUp.Store(tc.relayUp)

				// when
				fx.dialFailed(fx.ctx, "z-device", "ticket-z-device", 0, time.Now(), tc.err)

				// then
				got := fx.retryOf("z-device")
				assert.Zero(t, got.delay)
				assert.WithinDuration(t, time.Now().Add(ownSideRetry), got.next, time.Second)
			})
		}
	})
	t.Run("nothing is dialed while the home relay is away", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.endpoints.relayUp.Store(false)

		// when
		id, _, _ := fx.nextDial(time.Now())

		// then
		assert.Empty(t, id)
		assert.Zero(t, fx.dialer.callCount())
	})
	t.Run("backoff is cleared by a network change, a relay recovery and an address change", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fail := func() {
			fx.mu.Lock()
			generation := fx.generation
			fx.mu.Unlock()
			fx.dialFailed(fx.ctx, "z-device", "ticket-z-device", generation, time.Now(), errors.New("unreachable"))
			require.Equal(t, backoffMin, fx.retryOf("z-device").delay)
		}

		// when / then
		fail()
		fx.connectivityChanged(true)
		assert.Equal(t, retry{}, fx.retryOf("z-device"))

		fail()
		fx.endpoints.relayUp.Store(false)
		fx.ticketChanged()
		fx.endpoints.relayUp.Store(true)
		fx.ticketChanged()
		assert.Equal(t, retry{}, fx.retryOf("z-device"))

		fail()
		fx.book.SetLANActive("z-device", true)
		assert.Equal(t, retry{}, fx.retryOf("z-device"))
	})
	t.Run("a dial that failed on the previous network is not counted", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.connectivityChanged(true)

		// when: the dial started on generation 0
		fx.dialFailed(fx.ctx, "z-device", "ticket-z-device", 0, time.Now(), errors.New("unreachable"))

		// then
		assert.Equal(t, retry{}, fx.retryOf("z-device"))
	})
	t.Run("a device on the LAN is not dialed over iroh", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.book.SetLAN("z-device", []string{"yamux://192.168.1.2:4000"})
		fx.book.SetLANActive("z-device", true)

		// when
		id, _, _ := fx.nextDial(time.Now())

		// then
		assert.Empty(t, id)
	})
}

func TestAdmission(t *testing.T) {
	t.Run("only a device that proved the account is admitted", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()

		// when / then
		assert.False(t, fx.allowHandshake("stranger", false))
		assert.True(t, fx.allowHandshake("sibling", true))
	})
	t.Run("the tie-break winner refuses the inbound only around its own dial", func(t *testing.T) {
		// given: "a-self" wins against "z-device"
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")

		// when / then: own dial in flight
		fx.mu.Lock()
		fx.dialing = "z-device"
		fx.mu.Unlock()
		assert.False(t, fx.allowHandshake("z-device", true))

		// own dial just connected
		own := irohPeer("z-device")
		fx.addLive(own, true)
		fx.dialDone("z-device")
		assert.False(t, fx.allowHandshake("z-device", true))

		// the tie window is over: an inbound is a reconnect and replaces
		fx.mu.Lock()
		fx.outbound["z-device"] = time.Now().Add(-tieWindow)
		fx.mu.Unlock()
		assert.True(t, fx.allowHandshake("z-device", true))
	})
	t.Run("the loser never refuses the winner", func(t *testing.T) {
		// given
		fx := newFixture(t, "z-self")
		fx.markOpen()
		fx.mu.Lock()
		fx.dialing = "a-device"
		fx.mu.Unlock()

		// when / then
		assert.True(t, fx.allowHandshake("a-device", true))
	})
	t.Run("a same-direction reconnect is not refused by its stale connection", func(t *testing.T) {
		// given: an accepted connection is still open on this side
		fx := newFixture(t, "a-self")
		fx.markOpen()
		fx.know("z-device")
		fx.addLive(irohPeer("z-device"), false)

		// when / then
		assert.True(t, fx.allowIncoming("z-device"))
		assert.True(t, fx.allowHandshake("z-device", true))
	})
	t.Run("the connection cap does not count a device against itself", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		for i := range maxConnections {
			fx.addLive(irohPeer(string(rune('a'+i))+"-device"), false)
		}

		// when / then
		assert.False(t, fx.allowHandshake("one-more", true))
		assert.True(t, fx.allowHandshake("a-device", true))
	})
	t.Run("no iroh connection from a device with a live LAN connection", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		fx.know("z-device")
		require.NoError(t, fx.pool.AddPeer(context.Background(), lanPeer("z-device")))

		// when / then
		assert.False(t, fx.allowIncoming("z-device"))
	})
	t.Run("an accepted connection is adopted and its close is reported", func(t *testing.T) {
		// given
		fx := newFixture(t, "m-self")
		fx.markOpen()
		inbound := irohPeer("sibling")

		// when: the event comes before the pool has the connection
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: "sibling", Scheme: transport.Iroh, Inbound: true})
		require.NoError(t, fx.pool.AddPeer(context.Background(), inbound))

		// then
		require.Eventually(t, func() bool { _, ok := fx.ConnectedDevice("sibling"); return ok }, 2*time.Second, 5*time.Millisecond)
		require.NoError(t, inbound.Close())
		require.Eventually(t, func() bool { _, d := fx.events.counts(); return d == 1 }, 2*time.Second, 5*time.Millisecond)
		_, ok := fx.ConnectedDevice("sibling")
		assert.False(t, ok)
	})
}

func shortLifecycle(t *testing.T) {
	t.Helper()
	grace, retryMin := backgroundGrace, bindRetryMin
	backgroundGrace, bindRetryMin = 150*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { backgroundGrace, bindRetryMin = grace, retryMin })
}

func TestLifecycle(t *testing.T) {
	t.Run("a failed bind is retried on the service's own context", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx := newFixture(t, "m-self")
		fx.endpoints.failBinds.Store(2)

		// when: Run gets a context that is already done, as the app's start
		// context is once the start returned
		startCtx, cancel := context.WithCancel(context.Background())
		cancel()
		require.NoError(t, fx.Run(startCtx))

		// then: a failed bind is counted open for a moment, between the
		// fake's own bookkeeping and the transport closing it, so the bind
		// that succeeded is waited for as well
		require.Eventually(t, func() bool { return fx.endpoints.runs.Load() == 1 && fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)
		assert.EqualValues(t, 1, fx.endpoints.runs.Load())
	})
	t.Run("the toggle closes and reopens the endpoint at runtime and is persisted", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx := newFixture(t, "m-self")
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)

		// when / then
		require.NoError(t, fx.SetEnabled(false))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 0 }, 5*time.Second, 5*time.Millisecond)
		assert.True(t, fx.conf.GlobalP2POptedOut())
		assert.False(t, fx.Enabled())

		require.NoError(t, fx.SetEnabled(true))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)
		assert.EqualValues(t, 2, fx.endpoints.runs.Load())
		assert.True(t, fx.Enabled())
	})
	t.Run("an opted-out device never binds", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx := newFixture(t, "m-self")
		require.NoError(t, fx.conf.SetGlobalP2POptOut(true))
		woke := make(chan struct{})

		// when: the lifecycle goroutine has handled a wake-up
		require.NoError(t, fx.Run(context.Background()))
		go func() { fx.kick <- struct{}{}; fx.kick <- struct{}{}; close(woke) }()
		<-woke

		// then
		assert.Zero(t, fx.endpoints.runs.Load())
	})
	t.Run("mobile: a short background keeps the endpoint", func(t *testing.T) {
		// given
		shortLifecycle(t)
		backgroundGrace = time.Hour
		fx := newFixture(t, "m-self")
		fx.mobile = true
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)
		woke := make(chan struct{})

		// when
		fx.StateChange(int(domain.CompStateAppWentBackground))
		fx.StateChange(int(domain.CompStateAppWentForeground))
		go func() { fx.kick <- struct{}{}; fx.kick <- struct{}{}; close(woke) }()
		<-woke

		// then: the lifecycle goroutine ran and changed nothing
		assert.EqualValues(t, 1, fx.endpoints.runs.Load())
		assert.Zero(t, fx.endpoints.closes.Load())
	})
	t.Run("mobile: a long background closes once and the foreground reopens once", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx := newFixture(t, "m-self")
		fx.mobile = true
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)
		live := irohPeer("sibling")
		fx.addLive(live, false)

		// when / then
		fx.StateChange(int(domain.CompStateAppWentBackground))
		fx.StateChange(int(domain.CompStateAppWentBackground))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 0 }, 5*time.Second, 5*time.Millisecond)
		assert.True(t, live.IsClosed(), "the connections go with the endpoint")

		fx.StateChange(int(domain.CompStateAppWentForeground))
		fx.StateChange(int(domain.CompStateAppWentForeground))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)
		assert.EqualValues(t, 2, fx.endpoints.runs.Load())
		assert.EqualValues(t, 1, fx.endpoints.closes.Load())
	})
	t.Run("mobile: a foreground after a suspension gets a fresh endpoint", func(t *testing.T) {
		// given: the process was suspended before the grace timer fired, so
		// the endpoint is still open with dead sockets under it
		shortLifecycle(t)
		fx := newFixture(t, "m-self")
		fx.mobile = true
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)
		fx.mu.Lock()
		fx.foreground = false
		fx.backgroundSince = time.Now().Add(-time.Hour)
		fx.mu.Unlock()

		// when
		fx.StateChange(int(domain.CompStateAppWentForeground))

		// then
		require.Eventually(t, func() bool { return fx.endpoints.runs.Load() == 2 }, 5*time.Second, 5*time.Millisecond)
		assert.EqualValues(t, 1, fx.endpoints.closes.Load())
		assert.EqualValues(t, 1, fx.endpoints.open())
	})
	t.Run("closing takes the tickets out of the address book", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx := newFixture(t, "m-self")
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.endpoints.open() == 1 }, 5*time.Second, 5*time.Millisecond)
		fx.know("sibling")
		require.Equal(t, []string{IrohPrefix + "ticket-sibling"}, fx.addrs.get("sibling"))

		// when
		require.NoError(t, fx.SetEnabled(false))

		// then
		require.Eventually(t, func() bool { return fx.endpoints.open() == 0 }, 5*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool { return len(fx.addrs.get("sibling")) == 0 }, 5*time.Second, 5*time.Millisecond)
	})
}

func TestAccountReady(t *testing.T) {
	// given
	fx := newFixture(t, "m-self")

	// when / then
	fx.accountReady.Store(false)
	assert.False(t, fx.layer.ready(), "a device publishes nothing before its account is ready")
	fx.AccountReady()
	fx.AccountReady()
	assert.True(t, fx.layer.ready())
}

func TestTransportDialValidation(t *testing.T) {
	relay := "https://relay.example"
	_, pub, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	valid, err := iroh.TicketForPeer(pub.PeerId(), relay, false)
	require.NoError(t, err)
	foreign, err := iroh.TicketForPeer(pub.PeerId(), "https://other.example", false)
	require.NoError(t, err)

	tr := newTransport()
	tr.cfg = config.GlobalP2P{Enabled: true, RelayURLs: []string{relay}, PkarrRelayURLs: []string{relay}}

	t.Run("closed endpoint", func(t *testing.T) {
		_, err := tr.Dial(context.Background(), valid)
		assert.ErrorIs(t, err, iroh.ErrNotRunning)
	})
	for name, tc := range map[string]struct {
		ticket string
		want   error
	}{
		"relay on the allowlist":     {valid, nil},
		"relay not on the allowlist": {foreign, errUnconfiguredRelay},
		"not a ticket":               {"garbage", errUnconfiguredRelay},
		"oversized":                  {string(make([]byte, maxTicketSize+1)), errUnconfiguredRelay},
	} {
		t.Run(name, func(t *testing.T) {
			got := tr.validateTicket(tc.ticket)
			if tc.want == nil {
				assert.NoError(t, got)
				return
			}
			assert.ErrorIs(t, got, tc.want)
		})
	}
}

func TestHeadSyncStats(t *testing.T) {
	// given
	stats := NewHeadSyncStats()
	want := []HeadSyncStat{{
		SpaceId:                "space",
		PeerId:                 "device",
		InitiatedRounds:        2,
		InitiatedNoDifference:  1,
		InitiatedRPCs:          4,
		InitiatedBytesSent:     40,
		InitiatedBytesReceived: 400,
		TreesHandedToSync:      3,
		ReceivedRounds:         3,
		ReceivedNoDifference:   1,
		ReceivedRPCs:           5,
		ReceivedBytesSent:      500,
		ReceivedBytesReceived:  50,
	}}

	// when
	stats.Initiated("space", "device", 1, 0, 10, 100)
	stats.Initiated("space", "device", 3, 0, 30, 300)
	stats.Initiated("space", "device", 0, 0, 0, 0)
	stats.TreesHandedToSync("space", "device", 3)
	clock := time.Now()
	stats.now = func() time.Time { return clock }
	// a round without a difference: the hash check alone
	stats.Received("space", "device", true, 10, 100)
	// a round with one: the hash check, the whole range again, two sub-ranges
	clock = clock.Add(20 * time.Second)
	stats.Received("space", "device", true, 10, 100)
	stats.Received("space", "device", true, 10, 100)
	stats.Received("space", "device", false, 10, 100)
	// the next round starts; it is still open
	clock = clock.Add(20 * time.Second)
	stats.Received("space", "device", true, 10, 100)
	got := stats.snapshot()

	// then
	assert.Equal(t, want, got)
}

func TestHeadSyncStatsFailedRoundsAndBound(t *testing.T) {
	t.Run("a round with a failed request is not a round without a difference", func(t *testing.T) {
		// given
		stats := NewHeadSyncStats()
		want := []HeadSyncStat{{SpaceId: "space", PeerId: "device", InitiatedRounds: 1, InitiatedFailed: 1, InitiatedRPCs: 1, InitiatedBytesSent: 10}}

		// when: the hash check itself failed
		stats.Initiated("space", "device", 1, 1, 10, 0)

		// then
		assert.Equal(t, want, stats.snapshot())
	})
	t.Run("the pairs kept are bounded, the oldest goes first", func(t *testing.T) {
		// given
		stats := NewHeadSyncStats()
		clock := time.Now()
		stats.now = func() time.Time { return clock }

		// when
		for i := range maxHeadSyncEntries + 10 {
			clock = clock.Add(time.Second)
			stats.Initiated("space", fmt.Sprintf("device-%04d", i), 1, 0, 1, 1)
		}
		got := stats.snapshot()

		// then
		require.Len(t, got, maxHeadSyncEntries)
		assert.Equal(t, "device-0010", got[0].PeerId)
	})
}

// published says whether the device's entry may be on the relay set the
// fixture's layer uses.
func (fx *fixture) published() bool { return fx.conf.GlobalP2PPublishedOn(fx.layer.scope) }
