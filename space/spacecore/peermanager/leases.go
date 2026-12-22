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

	"github.com/anyproto/anytype-heart/space/spacedomain"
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
)

// ValidLeaseSpaceIds keeps the well-formed ids of a control message, at most
// maxLeaseSpaceIds of them. Nothing is allocated for what is dropped.
func ValidLeaseSpaceIds(ids []string) []string {
	if len(ids) > maxLeaseSpaceIds {
		ids = ids[:maxLeaseSpaceIds]
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if spacedomain.ValidSpaceId(id) {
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
// node that takes the writes of the account is served, one withdrawal when
// such a node is served again after an ask.
func (n *clientPeerManager) leaseAskStep() {
	if n.p == nil || n.p.devices == nil {
		return
	}
	n.Lock()
	nodeUp := n.nodeWritableLocked()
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

// leaseStreamOpenTimeoutDefault bounds the opening of a stream to a device.
const leaseStreamOpenTimeoutDefault = 10 * time.Second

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

func (p *provider) streamOpenTimeout() time.Duration {
	if p.leaseStreamOpenTimeout > 0 {
		return p.leaseStreamOpenTimeout
	}
	return leaseStreamOpenTimeoutDefault
}

// openDeviceStream opens the sync stream to a device in the background and
// then sends msg on it. One opening runs per device at a time: a message
// that arrives meanwhile is dropped, as it would be with no stream at all
// (an ask is sent again at the next refresh, a head update is covered by the
// next diff). The opening has a deadline. Its goroutine stays until the
// stream is over, and no longer: it ends when the stream closes, when the
// connection closes and when the provider closes, which waits for it.
func (p *provider) openDeviceStream(pool streampool.StreamPool, device peer.Peer, msg drpc.Message) {
	id := device.Id()
	p.mu.Lock()
	if _, opening := p.openingStreams[id]; opening || p.openStream == nil || p.streamCtx().Err() != nil {
		p.mu.Unlock()
		return
	}
	if p.openingStreams == nil {
		p.openingStreams = map[string]struct{}{}
	}
	p.openingStreams[id] = struct{}{}
	p.streamWg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.streamWg.Done()
		// the stream lives as long as this context: the provider's, not
		// the deadline's
		ctx, cancel := context.WithCancel(p.streamCtx())
		defer cancel()
		streamDone, err := p.openWithDeadline(ctx, pool, device)
		p.mu.Lock()
		delete(p.openingStreams, id)
		p.mu.Unlock()
		if err != nil {
			log.Debug("open stream to a device", zap.String("peerId", id), zap.Error(err))
			return
		}
		if err = pool.SendById(ctx, msg, id); err != nil {
			log.Debug("send on a new stream to a device", zap.String("peerId", id), zap.Error(err))
		}
		// the context is released with the stream
		select {
		case <-streamDone:
		case <-device.CloseChan():
		case <-ctx.Done():
		}
	}()
}

var errStreamOpenTimeout = errors.New("no answer to the stream's handshake")

// openWithDeadline opens the stream and gives up at the deadline. The
// opening itself runs under ctx, which the caller cancels when this returns
// an error; streamDone closes when the stream that was opened is over.
func (p *provider) openWithDeadline(ctx context.Context, pool streampool.StreamPool, device peer.Peer) (streamDone <-chan struct{}, err error) {
	type opened struct {
		done <-chan struct{}
		err  error
	}
	result := make(chan opened, 1)
	p.streamWg.Add(1)
	go func() {
		defer p.streamWg.Done()
		done, openErr := p.openStream(ctx, pool, device)
		result <- opened{done, openErr}
	}()
	timer := time.NewTimer(p.streamOpenTimeout())
	defer timer.Stop()
	select {
	case r := <-result:
		return r.done, r.err
	case <-timer.C:
		return nil, errStreamOpenTimeout
	case <-device.CloseChan():
		return nil, fmt.Errorf("open stream: %w", net.ErrUnableToConnect)
	case <-ctx.Done():
		return nil, fmt.Errorf("open stream: %w", ctx.Err())
	}
}

// openStreamWith opens the sync stream to a peer with the app's stream
// handler and gives it to the pool, as the pool does for its own sends.
// streamDone closes when the stream is over.
func openStreamWith(handler streamhandler.StreamHandler) func(ctx context.Context, pool streampool.StreamPool, p peer.Peer) (streamDone <-chan struct{}, err error) {
	return func(ctx context.Context, pool streampool.StreamPool, p peer.Peer) (<-chan struct{}, error) {
		ctx = peer.CtxWithPeerId(ctx, p.Id())
		protoVersion, err := peer.CtxProtoVersion(p.Context())
		if err != nil {
			protoVersion = secureservice.ProtoVersion
		}
		ctx = peer.CtxWithProtoVersion(ctx, protoVersion)
		stream, tags, queueSize, err := handler.OpenStream(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("open stream: %w", err)
		}
		if err = pool.AddStream(stream, queueSize, tags...); err != nil {
			return nil, fmt.Errorf("add stream: %w", err)
		}
		return stream.Context().Done(), nil
	}
}

// leaseSubscribers lists the devices a head update of this space is pushed
// to: those with a live ask that are connected over iroh, not reachable over
// the LAN and not among the peers the broadcast went to already.
//
// direct is the device the message of this push was sent to on its own, if any: exactly
// that one is left out, whatever the round has become meanwhile. Without one, the
// device of the round is left out while no node is served: the broadcast went to it.
func (n *clientPeerManager) leaseSubscribers(direct peer.Peer) []peer.Peer {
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
	switch {
	case direct != nil:
		served[direct.Id()] = struct{}{}
	case !n.nodeServedLocked():
		if d := n.deviceOfRoundLocked(n.now()); d != nil {
			served[d.Id()] = struct{}{}
		}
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
func (n *clientPeerManager) pushToLeaseholders(msg drpc.Message, direct peer.Peer) {
	for _, device := range n.leaseSubscribers(direct) {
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
