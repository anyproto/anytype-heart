package peermanager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	stdatomic "sync/atomic"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/streampool"
	"go.uber.org/atomic"
	"storj.io/drpc"

	//nolint:misspell
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/headsync"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/nodeconf"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/syncstatus/nodestatus"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

type contextKey string

var errLocalPeerOverIroh = errors.New("local peer is connected over iroh")

var (
	ContextPeerFindDeadlineKey  contextKey = "peerFindDeadline"
	ErrPeerFindDeadlineExceeded            = errors.New("peer find deadline exceeded")
)

const (
	// responsiblePeersCheckInterval is the online re-dial/refresh cadence.
	responsiblePeersCheckInterval = time.Second * 20
	// responsiblePeersCheckIntervalOffline stretches the cadence while the
	// device is known offline: still probing (a wrong offline belief must
	// self-correct) but not burning the radio with doomed dials every 20s.
	// A reconnect signals an immediate rebuild, so this adds no recovery
	// latency.
	responsiblePeersCheckIntervalOffline = time.Minute * 2
	// broadcastPeerFindDeadline bounds how long a broadcast may wait for
	// responsible peers to appear. Broadcasts run inside the shared streampool
	// dial workers (only a few of them); without a deadline an offline device
	// parks a worker per broadcast indefinitely and freezes the send path.
	// Dropped broadcasts are recovered by the periodic head-sync.
	broadcastPeerFindDeadline = time.Second * 30
	// responsiblePeersRetryInterval is the re-fetch cadence right after a
	// failed node lookup while the device believes it is online: quick enough
	// to pick up a connection established by another space's dial in the
	// meantime, and not a dial storm — dials are single-flighted in the pool,
	// so concurrent retries share one attempt.
	responsiblePeersRetryInterval = time.Second * 5
	// fastRetryMaxAttempts bounds how many consecutive failed lookups keep the
	// fast cadence. The fast retry exists for the transient window right after
	// a network switch; when the node stays unreachable (LAN without internet,
	// captive portal — local-only P2P keeps syncing meanwhile), decaying back
	// to the normal cadence avoids permanent doomed-dial pressure every 5s.
	fastRetryMaxAttempts = 3
	// localPeerDialTimeout bounds ONE local (mDNS) peer dial. After a network
	// switch the peer store still lists peers from the previous network whose
	// addresses are unroutable; unbounded dials to them parked every manager
	// single-flight for the whole scheme x addr chain (~20-40s) while a healthy
	// node connection sat idle. A bounded failure also actually triggers the
	// stale peer's removal.
	//
	// Per dial, not one budget shared across the whole loop. A shared budget is
	// the same defect as GO-7409: the first stale entry consumes it, every peer
	// behind it then gets an already-expired context, and because the loop
	// reads any error as "stale" those peers are evicted from the peer store
	// without ever being tried. Worse, an already-connected peer hits a select
	// in ocache with both ctx.Done() and the loaded entry ready, so it is
	// dropped on a coin flip. In LocalOnly mode there are no nodes at all and
	// these peers are the only sync path, so that eviction costs sync outright.
	//
	// 2s, the same LAN budget as rpcstore's localPeerConnectTimeout: awake
	// LAN peers connect in well under 0.5s (measured 2026-10-09); a phone
	// still waking its radio can miss it and is evicted until its next mDNS
	// discovery or inbound exchange re-adds it.
	localPeerDialTimeout = time.Second * 2
)

type NodeStatus interface {
	app.Component
	SetNodesStatus(spaceId string, status nodestatus.ConnectionStatus)
	GetNodeStatus(string) nodestatus.ConnectionStatus
}

type Updater interface {
	app.ComponentRunnable
	Refresh(spaceId string)
}

type PeerToPeerStatus interface {
	RegisterSpace(spaceId string)
	UnregisterSpace(spaceId string)
}

type clientPeerManager struct {
	spaceId string

	responsibleNodeIds        []string
	responsibleNodeIdsUpdated atomic.Time
	responsibleNodeIdsMu      sync.Mutex

	p         *provider
	peerStore peerstore.PeerStore

	responsiblePeers          []peer.Peer
	watchingPeers             map[string]struct{}
	rebuildResponsiblePeers   chan struct{}
	availableResponsiblePeers chan struct{}
	nodeStatus                NodeStatus
	spaceSyncService          Updater
	streamPool                streampool.StreamPool
	headSync                  headsync.HeadSync
	// kickMu guards the single flight of the diff sync kicks: diffKickRunning
	// tells that a kick runs, diffKickAgain that it runs once more when its
	// round ends (a grant that arrived during a round which pushed nothing).
	// pushRefused is whether the nodes refused the space's sync writes at the
	// last look; the first look is the registration with the provider.
	kickMu          sync.Mutex
	diffKickRunning bool
	diffKickAgain   bool
	pushRefused     bool
	// nodePeer and localPeers are the two sources responsiblePeers is composed
	// of (under the mutex): the latest node verdict, nil after a failed lookup,
	// and what the local pass has found. Each publishes on its own, so neither
	// waits for the other (see fetchResponsiblePeers).
	nodePeer   peer.Peer
	localPeers []peer.Peer
	// devicePeers is the third source: the live iroh connections of the own
	// devices hinted for the space. One of them is served per round, and
	// only while no node is (see devices.go).
	devicePeers []peer.Peer
	// deviceRound picks the device of the round; deviceRoundAt is when it
	// last moved (see advanceDeviceRoundLocked)
	deviceRound   uint64
	deviceRoundAt time.Time
	// deviceServed: a device was handed out by this manager
	deviceServed bool
	// leaseAsked: the last ask round asked the devices for this space's
	// head updates (no node was served), so one withdrawal is due when a
	// node is served again. leaseAskWake makes the ask loop plan at once.
	leaseAsked   bool
	leaseAskWake chan struct{}
	// nodeLookupRunning keeps one node lookup in flight at a time: a fetch that
	// finds it set runs only the local pass. nodeLookupDone receives a signal
	// after each lookup, so the manage loop re-arms its cadence from the verdict.
	// rebuildGen counts rebuild signals; each lookup compares it with the value
	// it saw at its start (see refetchAfterLookup).
	nodeLookupRunning atomic.Bool
	nodeLookupDone    chan struct{}
	rebuildGen        stdatomic.Uint64
	// lookupReleased, when set (tests only), runs right after a lookup releases
	// the slot, before refetchAfterLookup
	lookupReleased func()
	// consecutiveFetchFailures counts failed node lookups since the last
	// success or rebuild signal. A rebuild signal resets it so every fresh
	// connectivity event gets its own fast-retry window, even when the
	// previous state was steady failure (LAN-only device walking out to
	// cellular).
	consecutiveFetchFailures atomic.Int32

	ctx       context.Context
	ctxCancel context.CancelFunc
	sync.Mutex

	peerToPeerStatus   PeerToPeerStatus
	keepAliveMessage   drpc.Message
	unsubscribeMessage drpc.Message
	// timeNow is a seam for tests
	timeNow func() time.Time

	// The route of the Space, for the P2P statistics (under the mutex).
	// managerId numbers this manager among all of them. covered: this is the
	// manager of an opened Space, not the one a pull of a missing Space makes
	// for a single attempt. nodeVerdict: a node lookup has completed, with or
	// without a node. routeReported, lastRoute: what the recorder was last
	// told; routeClosed: the manager closed and reports nothing more.
	managerId     uint64
	covered       bool
	nodeVerdict   bool
	routeReported bool
	routeClosed   bool
	lastRoute     p2pobs.Coverage
	// watchedConn is the connection the watcher of each peer id waits on;
	// routeWatched holds the connections that have a route-only watcher
	watchedConn  map[string]peer.Peer
	routeWatched map[peer.Peer]struct{}
}

// countsRouteLocked reports whether this manager tells the recorder the
// route of its Space: it belongs to an opened Space, and somebody counts.
// Without that it keeps no state for the route.
func (n *clientPeerManager) countsRouteLocked() bool {
	return n.covered && n.p != nil && p2pobs.Recording(n.p.rec)
}

// noteWatchedLocked remembers which connection the watcher of its peer id
// waits on, for the route only.
func (n *clientPeerManager) noteWatchedLocked(p peer.Peer) {
	if !n.countsRouteLocked() {
		return
	}
	if n.watchedConn == nil {
		n.watchedConn = map[string]peer.Peer{}
	}
	n.watchedConn[p.Id()] = p
}

// routeLocked is how the Space is reached right now: its node, else a LAN
// peer, else an own device over iroh that is hinted for it, else nothing.
// Until the first node lookup has answered, "nothing" is not known yet. A
// node that takes no sync writes of the account is no route for this device's
// changes: a LAN peer or a device counts before it, and alone it is a route
// of its own.
func (n *clientPeerManager) routeLocked() p2pobs.Coverage {
	if n.nodeWritableLocked() {
		return p2pobs.CoverageNode
	}
	for _, p := range n.localPeers {
		if !p.IsClosed() {
			return p2pobs.CoverageLAN
		}
	}
	if n.hasLiveDeviceLocked() {
		return p2pobs.CoverageDevice
	}
	if n.nodeServedLocked() {
		return p2pobs.CoverageNodeReadOnly
	}
	if !n.nodeVerdict {
		return p2pobs.CoverageUnknown
	}
	return p2pobs.CoverageNone
}

// hasLiveDeviceLocked is len(liveDevicesLocked()) > 0 without the list.
func (n *clientPeerManager) hasLiveDeviceLocked() bool {
	for _, p := range n.devicePeers {
		if p.IsClosed() {
			continue
		}
		served := false
		for _, lp := range n.localPeers {
			if lp.Id() == p.Id() && !lp.IsClosed() {
				served = true
				break
			}
		}
		if !served {
			return true
		}
	}
	return false
}

// watchRouteLocked makes sure the close of p is seen by the route. The
// manager's own watchers are one per peer id: a connection that replaces
// another under the same id while the old one's watcher still runs has none,
// and its close would leave the route as it was until something else
// publishes. Such a connection is watched for the route only, by one
// watcher of the provider for every Space it serves (provider.watchRoute).
func (n *clientPeerManager) watchRouteLocked(p peer.Peer) {
	if _, watched := n.routeWatched[p]; watched {
		return
	}
	if n.routeWatched == nil {
		n.routeWatched = map[peer.Peer]struct{}{}
	}
	n.routeWatched[p] = struct{}{}
	n.p.watchRoute(p, n)
}

// reportRouteLocked tells the recorder the Space's route when it changed.
func (n *clientPeerManager) reportRouteLocked() {
	if n.routeClosed || !n.countsRouteLocked() {
		return
	}
	for _, p := range n.localPeers {
		if !p.IsClosed() && n.watchedConn[p.Id()] != p {
			n.watchRouteLocked(p)
		}
	}
	route := n.routeLocked()
	if n.routeReported && route == n.lastRoute {
		return
	}
	n.routeReported, n.lastRoute = true, route
	n.p.rec.SpaceRoute(n.spaceId, n.managerId, route)
}

func (n *clientPeerManager) now() time.Time {
	if n.timeNow != nil {
		return n.timeNow()
	}
	return time.Now()
}

func (n *clientPeerManager) Init(a *app.App) (err error) {
	n.responsibleNodeIds = n.peerStore.ResponsibleNodeIds(n.spaceId)
	n.responsibleNodeIdsUpdated.Store(time.Now())
	n.ctx, n.ctxCancel = context.WithCancel(context.Background())
	n.rebuildResponsiblePeers = make(chan struct{}, 1)
	n.nodeLookupDone = make(chan struct{}, 1)
	n.leaseAskWake = make(chan struct{}, 1)
	n.watchingPeers = make(map[string]struct{})
	n.availableResponsiblePeers = make(chan struct{})
	n.nodeStatus = app.MustComponent[NodeStatus](a)
	n.streamPool = app.MustComponent[streampool.StreamPool](a)
	n.spaceSyncService = app.MustComponent[Updater](a)
	n.peerToPeerStatus = app.MustComponent[PeerToPeerStatus](a)
	// optional (absent in tests): used to kick an immediate diff round when the
	// node connection recovers, replacing the broadcasts dropped while offline
	if c := a.Component(headsync.CName); c != nil {
		n.headSync, _ = c.(headsync.HeadSync)
	}
	// A Space that is opened has its head sync next to its peer manager. The
	// manager that a pull of a missing Space starts for one attempt is alone
	// in its app, and its Space is not counted.
	n.covered = n.headSync != nil

	var keepAliveMsg = &spacesyncproto.SpaceSubscription{
		SpaceIds: []string{n.spaceId},
		Action:   spacesyncproto.SpaceSubscriptionAction_Subscribe,
	}
	payload, err := keepAliveMsg.MarshalVT()
	if err != nil {
		return
	}
	n.keepAliveMessage = &spacesyncproto.ObjectSyncMessage{
		Payload: payload,
	}
	n.unsubscribeMessage, err = newSubscriptionMessage(n.spaceId, spacesyncproto.SpaceSubscriptionAction_Unsubscribe)
	if err != nil {
		return fmt.Errorf("unsubscribe message: %w", err)
	}
	return
}

func (n *clientPeerManager) Name() (name string) {
	return peermanager.CName
}

func (n *clientPeerManager) Run(ctx context.Context) (err error) {
	if n.p != nil {
		n.p.registerManager(n)
	}
	n.Lock()
	n.reportRouteLocked()
	n.Unlock()
	go n.peerToPeerStatus.RegisterSpace(n.spaceId)
	go n.manageResponsiblePeers()
	if n.p != nil && n.p.devices != nil {
		go func() {
			ticker := time.NewTicker(DeviceLeaseRefresh)
			defer ticker.Stop()
			n.leaseAskLoop(ticker.C)
		}()
	}
	return
}

// signalRebuild requests an immediate responsible-peers re-fetch (non-blocking;
// coalesces with an already-pending request). It also opens a fresh fast-retry
// window: the signal means connectivity plausibly changed, so prior steady
// failures must not slow the retries that follow.
func (n *clientPeerManager) signalRebuild() {
	n.consecutiveFetchFailures.Store(0)
	n.rebuildGen.Add(1)
	n.signalFetch()
}

// signalFetch requests an immediate re-fetch without opening a fast-retry
// window: a served peer closing or a LAN peer joining the space says nothing
// about whether connectivity changed.
func (n *clientPeerManager) signalFetch() {
	select {
	case n.rebuildResponsiblePeers <- struct{}{}:
	default:
	}
}

func (n *clientPeerManager) GetNodePeers(ctx context.Context) (peers []peer.Peer, err error) {
	p, err := n.p.pool.GetOneOf(ctx, n.getNodeIds())
	if err == nil {
		peers = []peer.Peer{p}
	}
	return
}

func (n *clientPeerManager) BroadcastMessage(ctx context.Context, msg drpc.Message) (err error) {
	// one decision per message, which the three sends below share: the device that
	// is sent to on its own
	direct := n.directDevice()
	err = n.broadcast(ctx, msg, direct)
	if direct != nil {
		// over the stream that is open to it, not through the shared workers
		n.sendToDevice(msg, direct, "send to the device of the round")
	}
	// own devices that asked for this space's head updates and are not among
	// the responsible peers (this device has its node, they do not)
	n.pushToLeaseholders(msg, direct)
	return err
}

// broadcast sends msg to the responsible peers through the shared workers of the
// stream pool. direct is the device this message is sent to on its own, if any: it is
// never among the peers here. Nor is any device that would be served next to a node
// when the workers get to the message: an iroh device that does not answer the
// handshake of its stream must not hold a worker while a node is served through them.
func (n *clientPeerManager) broadcast(ctx context.Context, msg drpc.Message, direct peer.Peer) (err error) {
	// the context which comes here should not be used. It can be cancelled and thus kill the stream,
	// because the stream can be opened with this context
	ctx = logger.CtxWithFields(context.Background(), logger.CtxGetFields(ctx)...)
	// bound the wait for peers: this getter runs inside a shared streampool
	// dial worker and must not park it until reconnect
	ctx = context.WithValue(ctx, ContextPeerFindDeadlineKey, time.Now().Add(broadcastPeerFindDeadline))
	return n.streamPool.Send(ctx, msg, func(ctx context.Context) (peers []peer.Peer, err error) {
		peers, beside, err := n.responsibleSplit(ctx, false)
		if err != nil {
			return peers, err
		}
		peers = slices.DeleteFunc(peers, func(p peer.Peer) bool {
			return (beside != nil && p.Id() == beside.Id()) || (direct != nil && p.Id() == direct.Id())
		})
		if !n.withheldFromNode(msg) {
			return peers, nil
		}
		// the node would drop it: the others still get it, and nobody is waited for
		return slices.DeleteFunc(peers, func(p peer.Peer) bool { return n.isTreeNode(p.Id()) }), nil
	})
}

// withheldFromNode reports whether msg is a head update the space's node would refuse.
func (n *clientPeerManager) withheldFromNode(msg drpc.Message) bool {
	hu, ok := msg.(*objectmessages.HeadUpdate)
	return ok && hu.SpaceId() != "" && !n.p.canWrite(authproto.Permission_SyncWrite, n.spaceId)
}

// isTreeNode reports whether the peer is a tree node of the network, the rule the push
// gate of any-sync uses. The cached responsible ids are not asked: after a configuration
// change the node that is still served may no longer be among them.
func (n *clientPeerManager) isTreeNode(peerId string) bool {
	if n.p != nil && n.p.nodeConf != nil {
		return slices.Contains(n.p.nodeConf.NodeTypes(peerId), nodeconf.NodeTypeTree)
	}
	return slices.Contains(n.getNodeIds(), peerId)
}

func (n *clientPeerManager) SendMessage(ctx context.Context, peerId string, msg drpc.Message) (err error) {
	// the context which comes here should not be used. It can be cancelled and thus kill the stream,
	// because the stream can be opened with this context
	ctx = logger.CtxWithFields(context.Background(), logger.CtxGetFields(ctx)...)
	if n.withheldFromNode(msg) && n.isTreeNode(peerId) {
		return nil
	}
	return n.streamPool.Send(ctx, msg, func(ctx context.Context) (peers []peer.Peer, err error) {
		return n.getExactPeer(ctx, peerId)
	})
}

// GetResponsiblePeers serves the node, the LAN peers and, while no node is
// served that takes the writes of the account, the own device of the round. The device is handed out behind a
// counter of its head-sync requests (see countedPeer).
func (n *clientPeerManager) GetResponsiblePeers(ctx context.Context) (peers []peer.Peer, err error) {
	return n.responsible(ctx, true)
}

func (n *clientPeerManager) responsible(ctx context.Context, counted bool) (peers []peer.Peer, err error) {
	peers, _, err = n.responsibleSplit(ctx, counted)
	return peers, err
}

// responsibleSplit is responsible, and tells which of the peers, if any, is the
// device of the round served next to a node: read in the same locked step as the list.
func (n *clientPeerManager) responsibleSplit(ctx context.Context, counted bool) (peers []peer.Peer, beside peer.Peer, err error) {
	n.Lock()
	// Serve only live peers. Right after a connection-pool flush (foreground
	// resume, network switch) the cached list still holds the just-closed
	// peers until the rebuild swaps it; handing those out made the immediate
	// post-recovery head-sync and opened-object refresh silent no-ops that
	// waited for the next periodic tick (~20s). Filtering makes callers fall
	// into the wait below and sync the moment the fresh dial lands.
	for _, p := range n.responsiblePeers {
		if !p.IsClosed() {
			peers = append(peers, p)
		}
	}
	if dropped := len(n.responsiblePeers) - len(peers); dropped > 0 && n.p != nil {
		n.p.stats.closedPeersFiltered.Add(int64(dropped))
	}
	if counted {
		// a head-sync round, or another reader of the responsible peers:
		// broadcasts follow the round, they do not advance it
		n.advanceDeviceRoundLocked(n.now())
	}
	// one look at the node for both: whether a device takes part, and whether it does
	// so next to a node
	nodeUp := n.nodeServedLocked()
	var device peer.Peer
	if !nodeUp || (n.p != nil && n.p.nodeReadOnly.Load()) {
		device = n.roundDeviceLocked()
	}
	if device != nil {
		n.deviceServed = true
		if counted && n.p != nil {
			// behind a wrapper that counts its head-sync requests and bounds
			// its unary calls (devices.go)
			device = &countedPeer{Peer: device, spaceId: n.spaceId, stats: n.p.headSyncStats, callTimeout: n.p.deviceCallTimeout, rec: n.p.rec}
		}
		if nodeUp {
			beside = device
		}
		peers = append(peers, device)
	}
	if len(peers) == 0 {
		if n.availableResponsiblePeers == nil {
			n.availableResponsiblePeers = make(chan struct{})
		}
		ch := n.availableResponsiblePeers
		n.Unlock()
		if err = n.waitResponsiblePeers(ctx, ch); err != nil {
			return nil, nil, err
		}
		return n.responsibleSplit(ctx, counted)
	}
	n.Unlock()
	log.Debug("get responsible peers", zap.Int("peerCount", len(peers)), zap.String("spaceId", n.spaceId))
	return
}

// waitResponsiblePeers blocks until a rebuild publishes live peers (ch is
// closed), the optional peer-find deadline passes, or ctx is done.
func (n *clientPeerManager) waitResponsiblePeers(ctx context.Context, ch <-chan struct{}) error {
	deadline, _ := ctx.Value(ContextPeerFindDeadlineKey).(time.Time)
	if deadline.IsZero() {
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if time.Now().After(deadline) {
		return ErrPeerFindDeadlineExceeded
	}
	select {
	case <-ch:
		return nil
	case <-time.After(time.Until(deadline)):
		return ErrPeerFindDeadlineExceeded
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (n *clientPeerManager) getExactPeer(ctx context.Context, peerId string) (peers []peer.Peer, err error) {
	p, err := n.p.pool.Get(ctx, peerId)
	if err != nil {
		return nil, err
	}
	return []peer.Peer{p}, nil
}

func (n *clientPeerManager) getStreamResponsiblePeers(ctx context.Context) (peers []peer.Peer, err error) {
	var peerIds []string
	// lookup in common pool for existing connection
	p, nodeErr := n.p.pool.GetOneOf(ctx, n.getNodeIds())
	if nodeErr != nil {
		log.Warn("failed to get responsible peer from common pool", zap.Error(nodeErr))
	} else {
		peerIds = []string{p.Id()}
	}
	peerIds = append(peerIds, n.peerStore.LocalPeerIds(n.spaceId)...)
	for _, peerId := range peerIds {
		p, err := n.p.pool.Get(ctx, peerId)
		if err != nil {
			n.peerStore.RemoveLocalPeer(peerId)
			log.Warn("failed to get peer from stream pool", zap.String("peerId", peerId), zap.Error(err))
			continue
		}
		peers = append(peers, p)
	}

	// set node error if no local peers
	if len(peers) == 0 {
		err = fmt.Errorf("failed to get peers for stream")
	}
	return
}

func (n *clientPeerManager) manageResponsiblePeers() {
	for {
		n.fetchResponsiblePeers()
		if !n.waitNextFetch() {
			return
		}
	}
}

// waitNextFetch blocks until the next fetch is due, the cadence timer firing
// or a fetch being signalled, and reports false once the manager is closed. A
// node verdict landing meanwhile re-arms the timer: the verdict decides the
// cadence, and counting it from the verdict keeps "retry 5s after a failed
// lookup" what it was when the loop itself waited the lookup out.
func (n *clientPeerManager) waitNextFetch() bool {
	timer := time.NewTimer(n.nextCheckInterval())
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			return true
		case <-n.rebuildResponsiblePeers:
			return true
		case <-n.nodeLookupDone:
			timer.Reset(n.nextCheckInterval())
		case <-n.ctx.Done():
			return false
		}
	}
}

// nextCheckInterval stretches the re-dial cadence while the device is known
// offline — unless LAN peers are present: "no internet" does not mean "no
// sync" (local-only P2P must keep refreshing at full cadence). Conversely,
// for the first few failed node lookups it shortens the cadence: right after
// a network switch the failure was likely a bounded wait behind a slow dial,
// and another space's dial may land a usable connection any moment. Once the
// failures look steady-state (node genuinely unreachable, e.g. LAN-only
// setups) the cadence decays back to normal.
func (n *clientPeerManager) nextCheckInterval() time.Duration {
	if n.p != nil && n.p.isOffline() && len(n.peerStore.LocalPeerIds(n.spaceId)) == 0 {
		return responsiblePeersCheckIntervalOffline
	}
	if n.nodeStatus != nil && n.nodeStatus.GetNodeStatus(n.spaceId) == nodestatus.ConnectionError &&
		n.consecutiveFetchFailures.Load() <= fastRetryMaxAttempts {
		return responsiblePeersRetryInterval
	}
	return responsiblePeersCheckInterval
}

// fetchResponsiblePeers refreshes both sources of the served list at once: the
// node lookup on its own goroutine, the local pass here. Sequencing them, in
// either order, stalls one behind the other. Node first left every space
// without its reachable cable peer for 20-70s after an interface loss cut the
// internet: the walk blocked in DNS while the peer's live connection sat in
// the pool. Local first would hold a healthy node behind stale mDNS entries
// after a switch to cellular (GO-7379).
func (n *clientPeerManager) fetchResponsiblePeers() {
	n.startNodeLookup()
	n.fetchLocalPeers()
	n.fetchDevicePeers()
}

// startNodeLookup runs a node lookup in the background, unless one is already
// in flight: the pool would single-flight the dial anyway, but each waiter
// would hold a goroutine and could apply a stale verdict over a fresher one.
func (n *clientPeerManager) startNodeLookup() {
	if !n.nodeLookupRunning.CompareAndSwap(false, true) {
		return
	}
	// read before the dial: every rebuild counted so far is behind this lookup
	startGen := n.rebuildGen.Load()
	go func() {
		defer func() {
			n.nodeLookupRunning.Store(false)
			if n.lookupReleased != nil {
				n.lookupReleased()
			}
			n.refetchAfterLookup(startGen)
			select {
			case n.nodeLookupDone <- struct{}{}:
			default:
			}
		}()
		n.lookupNode()
	}()
}

// refetchAfterLookup asks for another fetch when the verdict just applied may
// already be out of date. A fetch requested meanwhile found the lookup in
// flight and ran only the local pass, so the space would otherwise wait for
// the next tick (5s-2min):
//   - a rebuild was signalled since this lookup started (startGen): a node
//     reachable again would wait for the fast retry, where the synchronous
//     loop took the pending rebuild at once;
//   - the node it served is closed already: closed on arrival (a flush raced
//     the lookup), it was never published, so no watcher reports it; closed
//     while the lookup was finishing, its watcher's fetch was spent.
//
// It runs after the slot is released and consumes nothing, so lookups whose
// tails overlap cannot take each other's requests: a lookup holding the slot
// when this fetch lands runs the same check when it ends, against what it saw
// at its own start. Plain fetch signals and cadence ticks are not replayed:
// after a long offline walk they would start another at once. At most once
// per lookup, and the next one replaces the node, so a closed node cannot spin
// the loop.
func (n *clientPeerManager) refetchAfterLookup(startGen uint64) {
	if n.ctx.Err() != nil {
		return
	}
	n.Lock()
	closed := n.nodePeer != nil && n.nodePeer.IsClosed()
	n.Unlock()
	if closed || n.rebuildGen.Load() != startGen {
		n.signalFetch()
	}
}

// lookupNode finds one responsible node connection and serves it, or serves
// none after a failure: GetOneOf returns a live connection before dialing, so
// a failure means there is none.
func (n *clientPeerManager) lookupNode() {
	prevStatus := n.nodeStatus.GetNodeStatus(n.spaceId)
	// Deliberately unbounded, as it was before GO-7379. GetOneOf walks every
	// responsible node x every scheme x every address, and each attempt is
	// already capped by the transports (yamux net.Dialer.Timeout, quic
	// HandshakeIdleTimeout), so the walk terminates on its own. A bound here
	// has to be larger than that whole product or it truncates the walk: a
	// single address that accepts UDP and never replies then consumes it all
	// and the yamux fallback is never attempted, which cost self-hosted users
	// sync entirely. See GO-7410 for the layered fix that lets a bound be
	// reintroduced safely. Nothing waits for the walk: the local peers are
	// served meanwhile.
	p, err := n.p.pool.GetOneOf(n.ctx, n.getNodeIds())
	if n.ctx.Err() != nil {
		// closed meanwhile
		return
	}
	if err == nil {
		n.consecutiveFetchFailures.Store(0)
		n.nodeStatus.SetNodesStatus(n.spaceId, nodestatus.Online)
		n.setNodePeer(p)
		if prevStatus == nodestatus.ConnectionError {
			// Node connection just recovered. Head-update broadcasts attempted
			// while offline were dropped (bounded by broadcastPeerFindDeadline),
			// so without a kick the changes made offline would only reach other
			// devices on the next periodic diff round (up to ~20s later than
			// pre-drop behavior). An immediate diff round restores — and beats —
			// the old "parked broadcast fires on reconnect" delivery latency,
			// and its trailing KeepAlive re-establishes the broadcast stream
			// and space subscription.
			n.kickDiffSyncOnReconnect()
		}
	} else {
		n.consecutiveFetchFailures.Inc()
		log.Info("can't get node peers", zap.Error(err))
		n.nodeStatus.SetNodesStatus(n.spaceId, nodestatus.ConnectionError)
		n.setNodePeer(nil)
	}
	n.spaceSyncService.Refresh(n.spaceId)
}

// fetchLocalPeers connects the space's local (mDNS) peers and serves each one
// the moment it lands; a peer already connected, inbound or outbound, comes
// from the pool without a dial. Peers the pass has not reached yet stay served
// until it ends, and then the list becomes exactly what it found. Each dial is
// bounded separately, so one stale entry costs only its own budget: on failure
// the stale peer is removed, so a Wi-Fi-era entry costs at most one bounded
// attempt after the switch instead of an unbounded dial chain per cycle.
func (n *clientPeerManager) fetchLocalPeers() {
	peerIds := n.peerStore.LocalPeerIds(n.spaceId)
	peers := make([]peer.Peer, 0, len(peerIds))
	for _, peerId := range peerIds {
		p, err := n.getLocalPeer(peerId)
		if err == nil && n.p != nil && n.p.devices != nil && accountp2p.IsIroh(p) {
			// The LAN connection is gone and the device came back over
			// iroh. It is no LAN peer then: dropping the entry hands its
			// address over to the ticket, and the device goes on as a
			// device peer. The next discovery puts it back on the LAN.
			err = errLocalPeerOverIroh
		}
		if err != nil {
			if n.ctx.Err() != nil {
				// closing: the failure says nothing about the peer, and the
				// store is shared by every space
				return
			}
			n.peerStore.RemoveLocalPeer(peerId)
			log.Warn("failed to get local from net pool", zap.String("peerId", peerId), zap.Error(err))
			continue
		}
		peers = append(peers, p)
		n.serveLocalPeer(p)
	}
	n.setLocalPeers(peers)
}

// getLocalPeer connects a local peer within one bounded budget. A failed dial
// is checked against the connections already in the pool before it counts:
// after a flush the dial races the peer's own reconnect, and the pool does not
// hand an inbound connection to a dial already under way, so a peer that
// connected to us meanwhile would be evicted with a live connection.
func (n *clientPeerManager) getLocalPeer(peerId string) (peer.Peer, error) {
	ctx, cancel := context.WithTimeout(n.ctx, localPeerDialTimeout)
	defer cancel()
	p, err := n.p.pool.Get(ctx, peerId)
	if err == nil {
		return p, nil
	}
	if n.ctx.Err() == nil {
		// Pick never dials, and it shares the dial's budget
		if p, pickErr := n.p.pool.Pick(ctx, peerId); pickErr == nil {
			return p, nil
		}
	}
	return nil, fmt.Errorf("get local peer: %w", err)
}

func (n *clientPeerManager) setNodePeer(p peer.Peer) {
	n.Lock()
	n.nodePeer = p
	// a lookup has answered: without a node, the Space now has none
	n.nodeVerdict = true
	n.publishLocked()
	n.Unlock()
	// the node is back, or gone: the ask to the devices follows it
	n.wakeLeaseAsk()
}

// serveLocalPeer serves p in place of the entry with its id, or in addition.
func (n *clientPeerManager) serveLocalPeer(p peer.Peer) {
	n.Lock()
	defer n.Unlock()
	if i := slices.IndexFunc(n.localPeers, func(lp peer.Peer) bool { return lp.Id() == p.Id() }); i >= 0 {
		n.localPeers[i] = p
	} else {
		n.localPeers = append(n.localPeers, p)
	}
	n.publishLocked()
	if p.IsClosed() {
		// closed before it could be served (the peer reconnecting): publishing
		// left it out, so no watcher reports it; the next pass, right after
		// this one, gets the new connection
		n.signalFetch()
	}
}

func (n *clientPeerManager) setLocalPeers(peers []peer.Peer) {
	n.Lock()
	defer n.Unlock()
	n.localPeers = peers
	n.publishLocked()
}

// publishLocked composes the served list from the live peers of its two
// sources, swaps it in and wakes the waiters; safe to call any number of times
// (watchers are registered once per peer). A source keeps a closed peer until
// its next result, e.g. the node until a lookup started after a flush returns;
// composing it in would hand it a fresh watcher, which would find it closed
// and signal yet another fetch, and wake the waiters with nothing to serve.
func (n *clientPeerManager) publishLocked() {
	peers := make([]peer.Peer, 0, 1+len(n.localPeers))
	if n.nodePeer != nil && !n.nodePeer.IsClosed() {
		peers = append(peers, n.nodePeer)
	}
	for _, p := range n.localPeers {
		if !p.IsClosed() {
			peers = append(peers, p)
		}
	}
	for _, p := range peers {
		if _, ok := n.watchingPeers[p.Id()]; !ok {
			n.watchingPeers[p.Id()] = struct{}{}
			n.noteWatchedLocked(p)
			go func(pr peer.Peer) {
				n.watchPeer(pr)
			}(p)
		}
	}
	log.Debug("set responsible peers", zap.Int("peerCount", len(peers)), zap.String("spaceId", n.spaceId))
	n.responsiblePeers = peers
	// the device of the round is picked when the list is read; here its
	// candidates get their watchers and wake the waiters
	devices := 0
	if !n.nodeWritableLocked() {
		for _, p := range n.liveDevicesLocked() {
			devices++
			if _, ok := n.watchingPeers[p.Id()]; !ok {
				n.watchingPeers[p.Id()] = struct{}{}
				go func(pr peer.Peer) {
					n.watchPeer(pr)
				}(p)
			}
		}
	}
	if len(peers)+devices > 0 && n.availableResponsiblePeers != nil {
		close(n.availableResponsiblePeers)
		n.availableResponsiblePeers = nil
	}
	n.reportRouteLocked()
}

// kickDiffSyncOnReconnect runs one immediate head-sync (diff) round in the
// background. Single-flight: a still-running kick from a rapid
// offline/online flap is not stacked.
func (n *clientPeerManager) kickDiffSyncOnReconnect() {
	var counter *stdatomic.Int64
	if n.p != nil {
		counter = &n.p.stats.reconnectDiffKicks
	}
	n.kickDiffSync(counter, false)
}

// onGrantsChanged is called after every change of the write grants. A space
// whose sync writes the nodes take again is synced at once: what was withheld
// goes out now, not at the next periodic round.
func (n *clientPeerManager) onGrantsChanged() {
	refused := !n.p.canWrite(authproto.Permission_SyncWrite, n.spaceId)
	n.kickMu.Lock()
	granted := n.pushRefused && !refused
	n.pushRefused = refused
	n.kickMu.Unlock()
	if !granted {
		return
	}
	var counter *stdatomic.Int64
	if n.p != nil {
		counter = &n.p.stats.grantDiffKicks
	}
	// a kick that runs began under the refusal and pushes nothing: it runs once more
	n.kickDiffSync(counter, true)
}

// kickDiffSync runs one head-sync (diff) round in the background, unless one
// started here still runs. With again set, a running kick runs once more when
// its round ends; a kick never queues more than that one round.
func (n *clientPeerManager) kickDiffSync(counter *stdatomic.Int64, again bool) {
	if n.headSync == nil {
		return
	}
	n.kickMu.Lock()
	if n.diffKickRunning {
		if again {
			n.diffKickAgain = true
		}
		n.kickMu.Unlock()
		return
	}
	n.diffKickRunning = true
	n.kickMu.Unlock()
	if counter != nil {
		counter.Add(1)
	}
	go func() {
		for {
			ctx, cancel := context.WithTimeout(n.ctx, time.Minute)
			err := n.headSync.DiffSync(ctx)
			cancel()
			if err != nil && n.ctx.Err() == nil {
				log.Info("diff sync kick", zap.String("spaceId", n.spaceId), zap.Error(err))
			}
			// one locked step: a grant that arrives now either finds the kick
			// running and is taken here, or finds it over and starts a new one
			n.kickMu.Lock()
			if n.diffKickAgain && n.ctx.Err() == nil {
				n.diffKickAgain = false
				n.kickMu.Unlock()
				continue
			}
			n.diffKickAgain = false
			n.diffKickRunning = false
			n.kickMu.Unlock()
			return
		}
	}()
}

// watchPeer signals a fetch once p closes. Its id is released first: the fetch
// may serve a new connection to the same peer at once, and that one must get
// a watcher of its own.
func (n *clientPeerManager) watchPeer(p peer.Peer) {
	select {
	case <-p.CloseChan():
	case <-n.ctx.Done():
	}
	n.Lock()
	delete(n.watchingPeers, p.Id())
	delete(n.watchedConn, p.Id())
	// the connection that closed takes its route with it, now and not at the
	// next fetch
	n.reportRouteLocked()
	n.Unlock()
	if n.ctx.Err() == nil {
		n.signalFetch()
		// the node may be the one that closed
		n.wakeLeaseAsk()
	}
}

func (n *clientPeerManager) getNodeIds() []string {
	if len(n.responsibleNodeIds) != 0 && time.Since(n.responsibleNodeIdsUpdated.Load()) < time.Minute {
		return n.responsibleNodeIds
	}
	n.responsibleNodeIdsMu.Lock()
	defer n.responsibleNodeIdsMu.Unlock()
	n.responsibleNodeIds = n.peerStore.ResponsibleNodeIds(n.spaceId)
	n.responsibleNodeIdsUpdated.Store(time.Now())
	return n.responsibleNodeIds
}

// KeepAlive renews the space subscription with the responsible peers only:
// pushed to a device that asked for head updates, it would ask that device
// for its own.
//
// Own devices over iroh are left out as well, the device of the round
// included. A device is asked for head updates by the lease path, on the
// stream that is open to it; here the message would be sent by the workers
// every Space shares, which open the stream with no deadline.
func (n *clientPeerManager) KeepAlive(ctx context.Context) {
	if n.onlyDevicesServed() {
		// nothing to renew: waiting for a node or a LAN peer would hold a
		// shared worker until the peer-find deadline, every round
		return
	}
	ctx = logger.CtxWithFields(context.Background(), logger.CtxGetFields(ctx)...)
	ctx = context.WithValue(ctx, ContextPeerFindDeadlineKey, time.Now().Add(broadcastPeerFindDeadline))
	_ = n.streamPool.Send(ctx, n.keepAliveMessage, func(ctx context.Context) ([]peer.Peer, error) {
		peers, err := n.responsible(ctx, false)
		if err != nil {
			return nil, err
		}
		return slices.DeleteFunc(peers, accountp2p.IsIroh), nil
	})
}

// onlyDevicesServed reports whether the served list is an own device and
// nothing else: no live node, no live LAN peer.
func (n *clientPeerManager) onlyDevicesServed() bool {
	n.Lock()
	defer n.Unlock()
	for _, p := range n.responsiblePeers {
		if !p.IsClosed() && !accountp2p.IsIroh(p) {
			return false
		}
	}
	return n.deviceOfRoundLocked(n.now()) != nil
}

func (n *clientPeerManager) Close(ctx context.Context) (err error) {
	if n.p != nil {
		n.p.unregisterManager(n)
		if n.p.devices != nil {
			n.Lock()
			round, served := n.deviceRound, n.deviceServed
			n.Unlock()
			if served {
				// the next manager of the space goes on with the next device
				n.p.keepDeviceRound(n.spaceId, round)
			}
		}
	}
	n.ctxCancel()
	n.Lock()
	reported := n.routeReported
	n.routeClosed = true
	watched := make([]peer.Peer, 0, len(n.routeWatched))
	for p := range n.routeWatched {
		watched = append(watched, p)
	}
	clear(n.routeWatched)
	n.Unlock()
	for _, p := range watched {
		n.p.unwatchRoute(p, n)
	}
	if reported {
		n.p.rec.SpaceClosed(n.spaceId, n.managerId)
	}
	n.peerToPeerStatus.UnregisterSpace(n.spaceId)
	return
}
