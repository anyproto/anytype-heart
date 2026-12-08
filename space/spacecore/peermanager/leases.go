package peermanager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/net/streampool/streamhandler"
	"go.uber.org/zap"
	"storj.io/drpc"
)

// Head updates to own devices over iroh are pushed on leases.
//
// A device that has no node for a space asks its connected siblings for the
// space's head updates, and keeps asking on a cadence. A sibling that has
// the space remembers the ask for a while and sends its head updates to the
// asker, next to its own responsible peers. Nothing else ties the two
// together: not the stream the ask came on, not its tags, not whether the
// space is open on the sibling when the ask arrives.
//
// Both messages may be lost. A lost ask is sent again at the next refresh. A
// lost withdrawal (the asker's node came back) costs duplicate head updates
// until the ask expires. No state has to be repaired by either side.
//
// The wire is the existing SpaceSubscription message, unchanged: Subscribe
// is the ask, Unsubscribe the withdrawal. Only what the receiver does with
// one that arrives from an own device over iroh is different. On a LAN or
// node stream the message tags the stream, as it always did.
//
// The two timings below are a contract between versions of the app, not
// tunables. A sender must ask again well within the expiry of every receiver
// it may meet; a receiver must never expire an ask sooner than three times
// the cadence of the slowest sender it may meet. So the refresh may only
// ever get shorter and the expiry only longer, and a change of either has to
// consider the versions already installed.
const (
	// DeviceLeaseRefresh is how often a device without a node for a space
	// asks its siblings again.
	DeviceLeaseRefresh = 30 * time.Second
	// DeviceLeaseExpiry is how long an ask is honoured without being asked
	// again: three refreshes, so two lost asks in a row cost nothing.
	DeviceLeaseExpiry = 3 * DeviceLeaseRefresh
)

const (
	// maxLeaseSpaceIds bounds the spaces of one ask or withdrawal: the ids
	// are remote input, and each one costs a lookup and may cost an entry.
	maxLeaseSpaceIds = 64
	// maxLeaseSpaceIdLen bounds a space id (a cid, a dot, a replication key).
	maxLeaseSpaceIdLen = 128
)

// validLeaseSpaceId reports a well-formed space id: the alphabets of a cid
// and a replication key, and the dot between them.
func validLeaseSpaceId(id string) bool {
	if id == "" || len(id) > maxLeaseSpaceIdLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '.':
		default:
			return false
		}
	}
	return true
}

// ValidLeaseSpaceIds keeps the well-formed ids of a control message, at most
// maxLeaseSpaceIds of them. Nothing is allocated for what is dropped.
func ValidLeaseSpaceIds(ids []string) []string {
	if len(ids) > maxLeaseSpaceIds {
		ids = ids[:maxLeaseSpaceIds]
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if validLeaseSpaceId(id) {
			out = append(out, id)
		}
	}
	return out
}

// deviceLeases records which own devices asked this device for the head
// updates of which spaces, and when they last asked.
type deviceLeases struct {
	mu   sync.Mutex
	asks map[string]map[string]time.Time // spaceId → peerId → last ask
	ttl  time.Duration
	now  func() time.Time
}

func newDeviceLeases(ttl time.Duration) *deviceLeases {
	return &deviceLeases{asks: map[string]map[string]time.Time{}, ttl: ttl, now: time.Now}
}

// add records or renews peerId's ask for spaceIds.
func (l *deviceLeases) add(peerId string, spaceIds []string) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, spaceId := range spaceIds {
		peers := l.asks[spaceId]
		if peers == nil {
			peers = map[string]time.Time{}
			l.asks[spaceId] = peers
		}
		peers[peerId] = now
	}
}

// remove withdraws peerId's ask for spaceIds.
func (l *deviceLeases) remove(peerId string, spaceIds []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, spaceId := range spaceIds {
		peers := l.asks[spaceId]
		if peers == nil {
			continue
		}
		delete(peers, peerId)
		if len(peers) == 0 {
			delete(l.asks, spaceId)
		}
	}
}

// subscribers lists the peers whose ask for spaceId is alive, sorted. The
// expired ones are dropped on the way.
func (l *deviceLeases) subscribers(spaceId string) []string {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	peers := l.asks[spaceId]
	var out []string
	for peerId, at := range peers {
		if now.Sub(at) > l.ttl {
			delete(peers, peerId)
			continue
		}
		out = append(out, peerId)
	}
	if len(peers) == 0 {
		delete(l.asks, spaceId)
	}
	slices.Sort(out)
	return out
}

// sweep drops every expired ask: a space nobody broadcasts in is never read.
func (l *deviceLeases) sweep() {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for spaceId, peers := range l.asks {
		for peerId, at := range peers {
			if now.Sub(at) > l.ttl {
				delete(peers, peerId)
			}
		}
		if len(peers) == 0 {
			delete(l.asks, spaceId)
		}
	}
}

// size is the number of asks held, expired or not.
func (l *deviceLeases) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, peers := range l.asks {
		n += len(peers)
	}
	return n
}

// RecordDeviceAsk records or renews an own device's ask for the head updates
// of spaceIds. The caller has checked that the ask came from an own device
// over iroh and that this device holds the spaces.
func (p *provider) RecordDeviceAsk(peerId string, spaceIds []string) {
	if p.leases == nil || peerId == "" || len(spaceIds) == 0 {
		return
	}
	p.leases.add(peerId, spaceIds)
}

// WithdrawDeviceAsk drops an own device's ask for spaceIds.
func (p *provider) WithdrawDeviceAsk(peerId string, spaceIds []string) {
	if p.leases == nil || peerId == "" || len(spaceIds) == 0 {
		return
	}
	p.leases.remove(peerId, spaceIds)
}

// wakeLeaseAsk makes the ask loop plan now: the node state changed, or a
// device connected.
func (n *clientPeerManager) wakeLeaseAsk() {
	if n.leaseAskWake == nil {
		return
	}
	select {
	case n.leaseAskWake <- struct{}{}:
	default:
	}
}

// leaseAskLoop keeps the connected own devices asked for this space's head
// updates while no node is served: on the refresh cadence, when the node
// state changes and when a device connects.
func (n *clientPeerManager) leaseAskLoop(tick <-chan time.Time) {
	for {
		n.leaseAskStep()
		select {
		case <-n.ctx.Done():
			return
		case <-n.leaseAskWake:
		case <-tick:
		}
	}
}

// leaseAskStep sends one round: the ask to the connected devices while no
// node is served, one withdrawal when a node is served again after an ask.
func (n *clientPeerManager) leaseAskStep() {
	if n.p == nil || n.p.devices == nil {
		return
	}
	n.Lock()
	nodeUp := n.nodeServedLocked()
	asked := n.leaseAsked
	n.leaseAsked = !nodeUp
	n.Unlock()
	switch {
	case !nodeUp:
		n.sendToLeaseTargets(n.keepAliveMessage, "ask devices for head updates")
	case asked:
		n.sendToLeaseTargets(n.unsubscribeMessage, "withdraw the ask for head updates")
	}
	if n.p.leases != nil {
		n.p.leases.sweep()
	}
}

// leaseTargets lists the own devices this space's ask goes to: connected
// over iroh, hinted to hold the space, and not reachable over the LAN, where
// the stream's subscription does the same job.
func (n *clientPeerManager) leaseTargets() []peer.Peer {
	ids := n.peerStore.DevicePeerIds(n.spaceId)
	if len(ids) == 0 {
		return nil
	}
	local := n.peerStore.LocalPeerIds(n.spaceId)
	targets := make([]peer.Peer, 0, len(ids))
	for _, id := range ids {
		if slices.Contains(local, id) {
			continue
		}
		if p, ok := n.p.devices.ConnectedDevice(id); ok {
			targets = append(targets, p)
		}
	}
	return targets
}

// sendToLeaseTargets sends a control message to every lease target, each on
// its own. Nothing is dialed: the targets are live connections.
func (n *clientPeerManager) sendToLeaseTargets(msg drpc.Message, what string) {
	if msg == nil {
		return
	}
	for _, target := range n.leaseTargets() {
		n.sendToDevice(msg, target, what)
	}
}

// sendToDevice sends msg to one device over the stream that is open to it.
//
// It never goes through the stream pool's Send: that runs on the few workers
// every Space shares for its nodes and LAN peers, and opens the stream on
// one of them with no deadline, so one device that does not answer the
// stream's handshake would hold a worker for good. Without a stream the
// message is handed to the provider, which opens one in the background
// (openDeviceStream) and sends it then.
func (n *clientPeerManager) sendToDevice(msg drpc.Message, device peer.Peer, what string) {
	err := n.streamPool.SendById(n.p.streamCtx(), msg, device.Id())
	if err == nil {
		return
	}
	if !errors.Is(err, net.ErrUnableToConnect) {
		log.Debug(what, zap.String("spaceId", n.spaceId), zap.String("peerId", device.Id()), zap.Error(err))
		return
	}
	n.p.openDeviceStream(n.streamPool, device, msg)
}

// leaseStreamOpenTimeout bounds the opening of a stream to a device.
var leaseStreamOpenTimeout = 10 * time.Second

// streamCtx is the context streams to devices are opened and written with:
// the provider's. A sync stream is shared by every Space, so it must not end
// with the manager of the Space that happened to open it (a Space that is
// closed, a pull attempt that is over).
func (p *provider) streamCtx() context.Context {
	if p.ctx != nil {
		return p.ctx
	}
	return context.Background()
}

// openDeviceStream opens the sync stream to a device in the background and
// then sends msg on it. One opening runs per device at a time: a message
// that arrives meanwhile is dropped, as it would be with no stream at all
// (an ask is sent again at the next refresh, a head update is covered by the
// next diff). The opening has a deadline, and ends with the connection.
func (p *provider) openDeviceStream(pool streampool.StreamPool, device peer.Peer, msg drpc.Message) {
	id := device.Id()
	p.mu.Lock()
	if _, opening := p.openingStreams[id]; opening || p.openStream == nil {
		p.mu.Unlock()
		return
	}
	if p.openingStreams == nil {
		p.openingStreams = map[string]struct{}{}
	}
	p.openingStreams[id] = struct{}{}
	p.mu.Unlock()
	go func() {
		defer func() {
			p.mu.Lock()
			delete(p.openingStreams, id)
			p.mu.Unlock()
		}()
		// the stream lives as long as this context: the provider's, not
		// the deadline's
		ctx, cancel := context.WithCancel(p.streamCtx())
		opened := make(chan error, 1)
		go func() { opened <- p.openStream(ctx, pool, device) }()
		timer := time.NewTimer(leaseStreamOpenTimeout)
		defer timer.Stop()
		select {
		case err := <-opened:
			if err != nil {
				cancel()
				log.Debug("open stream to a device", zap.String("peerId", id), zap.Error(err))
				return
			}
		case <-timer.C:
			cancel()
			log.Debug("open stream to a device: no answer", zap.String("peerId", id))
			return
		case <-device.CloseChan():
			cancel()
			return
		}
		go func() {
			<-device.CloseChan()
			cancel()
		}()
		if err := pool.SendById(ctx, msg, id); err != nil {
			log.Debug("send on a new stream to a device", zap.String("peerId", id), zap.Error(err))
		}
	}()
}

// openStreamWith opens the sync stream to a peer with the app's stream
// handler and gives it to the pool, as the pool does for its own sends.
func openStreamWith(handler streamhandler.StreamHandler) func(ctx context.Context, pool streampool.StreamPool, p peer.Peer) error {
	return func(ctx context.Context, pool streampool.StreamPool, p peer.Peer) error {
		ctx = peer.CtxWithPeerId(ctx, p.Id())
		protoVersion, err := peer.CtxProtoVersion(p.Context())
		if err != nil {
			protoVersion = secureservice.ProtoVersion
		}
		ctx = peer.CtxWithProtoVersion(ctx, protoVersion)
		stream, tags, queueSize, err := handler.OpenStream(ctx, p)
		if err != nil {
			return fmt.Errorf("open stream: %w", err)
		}
		if err = pool.AddStream(stream, queueSize, tags...); err != nil {
			return fmt.Errorf("add stream: %w", err)
		}
		return nil
	}
}

// leaseSubscribers lists the devices a head update of this space is pushed
// to: those with a live ask that are connected over iroh, not reachable over
// the LAN and not among the peers the broadcast went to already.
func (n *clientPeerManager) leaseSubscribers() []peer.Peer {
	if n.p == nil || n.p.devices == nil || n.p.leases == nil {
		return nil
	}
	asked := n.p.leases.subscribers(n.spaceId)
	if len(asked) == 0 {
		return nil
	}
	n.Lock()
	served := make(map[string]struct{}, len(n.responsiblePeers)+1)
	for _, p := range n.responsiblePeers {
		served[p.Id()] = struct{}{}
	}
	if d := n.deviceOfRoundLocked(n.now()); d != nil {
		served[d.Id()] = struct{}{}
	}
	n.Unlock()
	local := n.peerStore.LocalPeerIds(n.spaceId)
	out := make([]peer.Peer, 0, len(asked))
	for _, id := range asked {
		if _, skip := served[id]; skip || slices.Contains(local, id) {
			continue
		}
		if p, ok := n.p.devices.ConnectedDevice(id); ok {
			out = append(out, p)
		}
	}
	return out
}

// pushToLeaseholders sends a head update to the own devices that asked for
// this space's updates, each on its own.
func (n *clientPeerManager) pushToLeaseholders(msg drpc.Message) {
	for _, device := range n.leaseSubscribers() {
		n.sendToDevice(msg, device, "push to a device that asked")
	}
}

func newSubscriptionMessage(spaceId string, action spacesyncproto.SpaceSubscriptionAction) (drpc.Message, error) {
	sub := &spacesyncproto.SpaceSubscription{SpaceIds: []string{spaceId}, Action: action}
	payload, err := sub.MarshalVT()
	if err != nil {
		return nil, err
	}
	return &spacesyncproto.ObjectSyncMessage{Payload: payload}, nil
}
