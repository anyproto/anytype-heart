package peermanager

/*
AI generated

Name: Peer Manager Provider
Scope: global

## Responsibility
- Factory for creating per-space clientPeerManager instances
- Provides shared connection pool access (unary and stream)
- Bridges device connectivity signals to all per-space managers: on every
  connectivity recovery (network switch, wake, interface change) it signals an
  immediate responsible-peers rebuild; while the device is known offline the
  managers stretch their re-dial cadence
- Signals a re-fetch to the managers of the spaces a local (LAN) peer joins,
  so its connection is served without waiting for the next cadence tick
*/

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/net/streampool/streamhandler"
	"github.com/samber/lo"
	"go.uber.org/atomic"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

// DeviceNetworkStateCName mirrors core/device.CName; importing the package
// would create an import cycle (core/device's devices service reaches back
// into spacecore), so the component is looked up by name and the minimal
// networkConnectivity interface below. A drift test in core/device asserts
// the two constants stay equal.
const DeviceNetworkStateCName = "networkState"

func New() peermanager.PeerManagerProvider {
	return &provider{}
}

const CName = peermanager.CName

var log = logger.NewNamed(CName)

// networkConnectivity is the part of device.NetworkState the peer managers
// need; kept minimal so tests don't have to build the whole component.
type networkConnectivity interface {
	RegisterConnectivityHook(hook func(online bool))
	IsOffline() bool
}

type provider struct {
	pool         pool.Pool
	peerStore    peerstore.PeerStore
	connectivity networkConnectivity
	// devices is the own-device layer over iroh; nil when not registered
	devices       deviceSource
	headSyncStats *accountp2p.HeadSyncStats
	// rec counts the route of every Space and the head-sync rounds with own
	// devices (net/p2pstats); nil in tests that build the provider by hand
	rec p2pobs.Recorder
	// managerSeq numbers the managers, so the recorder can tell a Space's
	// current manager from one that closes late
	managerSeq atomic.Uint64
	// leases holds the asks of own devices for head updates (leases.go)
	leases *deviceLeases
	// ctx is the provider's lifetime: streams to devices are opened with
	// it (leases.go). openStream opens one; openingStreams holds the
	// devices a stream is being opened to.
	ctx            context.Context
	ctxCancel      context.CancelFunc
	openStream     func(ctx context.Context, pool streampool.StreamPool, p peer.Peer) (streamDone <-chan struct{}, err error)
	openingStreams map[string]struct{}
	// streamWg holds the goroutines of the streams opened to devices
	streamWg sync.WaitGroup
	// leaseStreamOpenTimeout and deviceCallTimeout replace the defaults in
	// tests; zero means the default
	leaseStreamOpenTimeout time.Duration
	deviceCallTimeout      time.Duration
	// deviceRounds is where each space's rotation over the devices stands,
	// kept across its managers (devices.go)
	deviceRounds map[string]uint64

	mu       sync.Mutex
	managers map[*clientPeerManager]struct{}

	// routeWatch runs one watcher per connection for the managers whose
	// route has to follow its close (clientPeerManager.watchRouteLocked),
	// however many Spaces the connection serves
	routeWatchMu sync.Mutex
	routeWatch   map[peer.Peer]*routeWatchers

	stats providerStats
}

// routeWatchers are the managers that wait for the close of one connection,
// and stop ends its watcher once none does.
type routeWatchers struct {
	managers map[*clientPeerManager]struct{}
	stop     chan struct{}
}

// watchRoute makes the close of conn reach n's route. The first manager
// starts the connection's one watcher.
func (p *provider) watchRoute(conn peer.Peer, n *clientPeerManager) {
	p.routeWatchMu.Lock()
	defer p.routeWatchMu.Unlock()
	w := p.routeWatch[conn]
	if w == nil {
		if p.routeWatch == nil {
			p.routeWatch = map[peer.Peer]*routeWatchers{}
		}
		w = &routeWatchers{managers: map[*clientPeerManager]struct{}{}, stop: make(chan struct{})}
		p.routeWatch[conn] = w
		go p.runRouteWatch(conn, w)
	}
	w.managers[n] = struct{}{}
}

// unwatchRoute takes n off the managers that wait for conn; the last one
// ends the watcher.
func (p *provider) unwatchRoute(conn peer.Peer, n *clientPeerManager) {
	p.routeWatchMu.Lock()
	defer p.routeWatchMu.Unlock()
	w := p.routeWatch[conn]
	if w == nil {
		return
	}
	delete(w.managers, n)
	if len(w.managers) == 0 {
		delete(p.routeWatch, conn)
		close(w.stop)
	}
}

// runRouteWatch is the one watcher of conn: on its close each manager that
// waits for it updates its route.
func (p *provider) runRouteWatch(conn peer.Peer, w *routeWatchers) {
	var done <-chan struct{}
	if p.ctx != nil {
		done = p.ctx.Done()
	}
	select {
	case <-conn.CloseChan():
	case <-w.stop:
		return
	case <-done:
		return
	}
	p.routeWatchMu.Lock()
	if p.routeWatch[conn] == w {
		delete(p.routeWatch, conn)
	}
	managers := make([]*clientPeerManager, 0, len(w.managers))
	for n := range w.managers {
		managers = append(managers, n)
	}
	clear(w.managers)
	p.routeWatchMu.Unlock()
	for _, n := range managers {
		n.Lock()
		delete(n.routeWatched, conn)
		n.reportRouteLocked()
		n.Unlock()
	}
}

// providerStats counts how the connectivity-driven peer machinery is
// exercised: single atomic ops on event-driven paths, snapshot built only
// when the debug stat endpoint asks.
type providerStats struct {
	connectivityEvents  atomic.Int64
	rebuildSignals      atomic.Int64
	reconnectDiffKicks  atomic.Int64
	closedPeersFiltered atomic.Int64
	localPeerSignals    atomic.Int64
}

type providerStat struct {
	Managers            int   `json:"managers"`
	Offline             bool  `json:"offline"`
	ConnectivityEvents  int64 `json:"connectivityEvents"`
	RebuildSignals      int64 `json:"rebuildSignals"`
	ReconnectDiffKicks  int64 `json:"reconnectDiffKicks"`
	ClosedPeersFiltered int64 `json:"closedPeersFiltered"`
	LocalPeerSignals    int64 `json:"localPeerSignals"`
}

func (p *provider) ProvideStat() any {
	p.mu.Lock()
	managers := len(p.managers)
	p.mu.Unlock()
	return providerStat{
		Managers:            managers,
		Offline:             p.isOffline(),
		ConnectivityEvents:  p.stats.connectivityEvents.Load(),
		RebuildSignals:      p.stats.rebuildSignals.Load(),
		ReconnectDiffKicks:  p.stats.reconnectDiffKicks.Load(),
		ClosedPeersFiltered: p.stats.closedPeersFiltered.Load(),
		LocalPeerSignals:    p.stats.localPeerSignals.Load(),
	}
}

func (p *provider) StatId() string { return CName }

func (p *provider) StatType() string { return CName }

func (p *provider) Init(a *app.App) (err error) {
	p.peerStore = a.MustComponent(peerstore.CName).(peerstore.PeerStore)
	poolService := a.MustComponent(pool.CName).(pool.Service)
	p.pool = poolService
	p.managers = make(map[*clientPeerManager]struct{})
	p.rec = p2pobs.FromApp(a)
	p.peerStore.AddObserver(p.onLocalPeerUpdated)
	if devices, ok := a.Component(accountp2p.CName).(*accountp2p.Service); ok {
		p.devices = devices
		p.leases = newDeviceLeases(DeviceLeaseExpiry)
		p.ctx, p.ctxCancel = context.WithCancel(context.Background())
		if handler, ok := a.Component(streamhandler.CName).(streamhandler.StreamHandler); ok {
			p.openStream = openStreamWith(handler)
		}
		p.headSyncStats, _ = a.Component(accountp2p.HeadSyncStatsCName).(*accountp2p.HeadSyncStats)
		p.peerStore.AddDeviceObserver(p.onDevicePeerUpdated)
		devices.AddObserver(p)
	}
	// optional: absent in some test apps
	if c := a.Component(DeviceNetworkStateCName); c != nil {
		if nc, ok := c.(networkConnectivity); ok {
			p.connectivity = nc
			nc.RegisterConnectivityHook(p.onConnectivityChange)
		} else {
			// the component exists but no longer satisfies our interface — the
			// rebuild/backoff feature is silently off, which must not go unnoticed
			log.Warn("networkState component does not implement networkConnectivity; connectivity-driven peer rebuild disabled")
		}
	}
	if statService, err := app.GetComponent[debugstat.StatService](a); err == nil {
		statService.AddProvider(p)
	}
	return nil
}

func (p *provider) Name() (name string) {
	return CName
}

func (p *provider) Run(context.Context) error { return nil }

// Close ends the streams the provider opened to devices, and waits for the
// goroutines that opened them.
func (p *provider) Close(context.Context) error {
	if p.ctxCancel != nil {
		p.ctxCancel()
	}
	p.streamWg.Wait()
	return nil
}

// onConnectivityChange kicks every space's responsible-peers rebuild so a
// reconnect re-dials immediately (instead of waiting for the periodic tick)
// and a disconnect flips node status to ConnectionError right away.
func (p *provider) onConnectivityChange(online bool) {
	p.stats.connectivityEvents.Inc()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.rebuildSignals.Add(int64(len(p.managers)))
	for m := range p.managers {
		m.signalRebuild()
	}
}

// onLocalPeerUpdated signals a fetch to the managers of the spaces a local peer
// has just joined (an mDNS discovery, an inbound space exchange, a return
// after eviction), so their local pass serves it now instead of at the next
// cadence tick (up to 20s). The store notifies only on a real change, so
// periodic re-exchanges with an unchanged list cost nothing. Removals are
// ignored: only a manager's own failed dial removes a peer, and a connection
// that closes signals its own fetch through watchPeer.
func (p *provider) onLocalPeerUpdated(_ string, before, after []string, removed bool) {
	if removed {
		return
	}
	_, joined := lo.Difference(before, after)
	if len(joined) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for m := range p.managers {
		if slices.Contains(joined, m.spaceId) {
			p.stats.localPeerSignals.Inc()
			m.signalFetch()
		}
	}
}

// onDevicePeerUpdated signals a fetch to the managers of the spaces an own
// device joined or left: its connection is served, or dropped, now instead of
// at the next cadence tick.
func (p *provider) onDevicePeerUpdated(_ string, before, after []string, _ bool) {
	left, joined := lo.Difference(before, after)
	if len(left)+len(joined) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for m := range p.managers {
		if slices.Contains(joined, m.spaceId) || slices.Contains(left, m.spaceId) {
			m.signalFetch()
			if slices.Contains(joined, m.spaceId) {
				// a device that holds the space is asked for its head
				// updates now
				m.wakeLeaseAsk()
			}
		}
	}
}

func (p *provider) isOffline() bool {
	if p.connectivity == nil {
		return false
	}
	return p.connectivity.IsOffline()
}

func (p *provider) registerManager(m *clientPeerManager) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.managers != nil {
		p.managers[m] = struct{}{}
	}
}

func (p *provider) unregisterManager(m *clientPeerManager) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.managers != nil {
		delete(p.managers, m)
	}
}

func (p *provider) NewPeerManager(ctx context.Context, spaceId string) (peermanager.PeerManager, error) {
	pm := &clientPeerManager{
		p:         p,
		spaceId:   spaceId,
		peerStore: p.peerStore,
		// a pull of the space gets a manager of its own every time
		deviceRound: p.deviceRoundOf(spaceId),
		managerId:   p.managerSeq.Inc(),
	}
	return pm, nil
}

func (p *provider) UnaryPeerPool() pool.Pool {
	return p.pool
}

func (p *provider) StreamPeerPool() pool.Pool {
	return p.pool
}
