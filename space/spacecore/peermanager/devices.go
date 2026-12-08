package peermanager

import (
	"context"
	"slices"
	"time"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/peer"
	"go.uber.org/zap"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

// Own devices connected over iroh take part in a space's sync only while no
// node connection is up. Nodes stay the main path, and LAN peers behave as
// they always did.
//
// One device joins per round, rotating: deviceSlot is the head-sync period,
// so the diff, its KeepAlive and the broadcasts of one round go to the same
// device. Devices are never dialed from here: the connector owns that, and
// the manager only reads its live connections.
//
// Head updates:
//   - a device without a node broadcasts to the served list, which holds the
//     device of the round;
//   - a device WITH a node would never tell a sibling without one, which
//     would then learn of a change only from its own next diff. So a
//     broadcast is also sent to the devices that subscribed to the space: a
//     device without a node already sends SpaceSubscription to the device it
//     serves (the stream opener, and KeepAlive after every diff), and the
//     receiver already tags that stream. When its node comes back it
//     unsubscribes.

// deviceSlot is how long one device stays the device of the round: the
// head-sync period (SyncPeriod in the space config).
const deviceSlot = 20 * time.Second

// deviceSource is the part of accountp2p.Service the managers need.
type deviceSource interface {
	ConnectedDevice(peerId string) (peer.Peer, bool)
}

// DeviceConnected implements accountp2p.DeviceObserver: a device that
// reconnects keeps its space list, so the peer store reports no change, and
// the managers serving it must still pick the new connection up.
func (p *provider) DeviceConnected(device peer.Peer) {
	spaceIds := map[string]struct{}{}
	p.mu.Lock()
	for m := range p.managers {
		spaceIds[m.spaceId] = struct{}{}
	}
	p.mu.Unlock()
	served := map[string]struct{}{}
	for spaceId := range spaceIds {
		if slices.Contains(p.peerStore.DevicePeerIds(spaceId), device.Id()) {
			served[spaceId] = struct{}{}
		}
	}
	if len(served) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for m := range p.managers {
		if _, ok := served[m.spaceId]; ok {
			m.signalFetch()
		}
	}
}

// DeviceDisconnected implements accountp2p.DeviceObserver. The peer store
// drops the device and reports it; nothing more to do here.
func (p *provider) DeviceDisconnected(peer.Peer) {}

// headSyncRPC is the diff request of a head-sync round.
const headSyncRPC = "/spacesync.SpaceSync/HeadSync"

// fetchDevicePeers reads the live iroh connections of the devices hinted for
// the space. It never dials and never blocks.
func (n *clientPeerManager) fetchDevicePeers() {
	if n.p == nil || n.p.devices == nil {
		return
	}
	ids := n.peerStore.DevicePeerIds(n.spaceId)
	peers := make([]peer.Peer, 0, len(ids))
	for _, id := range ids {
		if p, ok := n.p.devices.ConnectedDevice(id); ok {
			peers = append(peers, p)
		}
	}
	n.Lock()
	defer n.Unlock()
	n.devicePeers = peers
	n.publishLocked()
}

// nodeServedLocked reports whether a live node connection is served. While
// one is, no device takes part; a node lookup still in flight does not count,
// since offline it can take a minute to give its verdict.
func (n *clientPeerManager) nodeServedLocked() bool {
	return n.nodePeer != nil && !n.nodePeer.IsClosed()
}

// liveDevicesLocked lists the open device connections not already served as
// a LAN peer.
func (n *clientPeerManager) liveDevicesLocked() []peer.Peer {
	if len(n.devicePeers) == 0 {
		return nil
	}
	live := make([]peer.Peer, 0, len(n.devicePeers))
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
			live = append(live, p)
		}
	}
	return live
}

// deviceOfRoundLocked picks the device that joins the round at now, nil when
// a node is served or no device is connected.
func (n *clientPeerManager) deviceOfRoundLocked(now time.Time) peer.Peer {
	if n.nodeServedLocked() {
		return nil
	}
	live := n.liveDevicesLocked()
	if len(live) == 0 {
		return nil
	}
	return live[int(n.deviceRound%uint64(len(live)))]
}

// advanceDeviceRoundLocked moves on to the next device for a new head-sync
// round. The round is a counter, not the clock: a device that holds its
// connection open and never answers costs a round its whole deadline, and a
// deadline that is a multiple of the slot would land on the same device every
// time. The counter still moves at most once per deviceSlot, so the reads of
// one round (the diff, its keep-alive, the broadcasts) see one device.
func (n *clientPeerManager) advanceDeviceRoundLocked(now time.Time) {
	if n.deviceRoundAt.IsZero() {
		n.deviceRoundAt = now
		return
	}
	if now.Sub(n.deviceRoundAt) >= deviceSlot {
		n.deviceRound++
		n.deviceRoundAt = now
	}
}

// pushToSubscribedDevices sends a head update to the devices that subscribed
// to the space and are not served already.
func (n *clientPeerManager) pushToSubscribedDevices(ctx context.Context, msg drpc.Message) {
	if n.p == nil || n.p.devices == nil {
		return
	}
	streams := n.streamPool.Streams(n.spaceId)
	if len(streams) == 0 {
		return
	}
	n.Lock()
	served := make(map[string]struct{}, len(n.responsiblePeers)+1)
	for _, p := range n.responsiblePeers {
		served[p.Id()] = struct{}{}
	}
	if d := n.deviceOfRoundLocked(time.Now()); d != nil {
		served[d.Id()] = struct{}{}
	}
	n.Unlock()
	var ids []string
	for _, stream := range streams {
		id, err := peer.CtxPeerId(stream.Context())
		if err != nil {
			continue
		}
		if _, skip := served[id]; skip {
			continue
		}
		if _, ok := n.p.devices.ConnectedDevice(id); !ok {
			// a LAN peer's subscription: it is served as it always was
			continue
		}
		served[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return
	}
	n.sendToEach(ctx, msg, ids, "push to subscribed devices")
}

// sendToEach sends msg on the existing stream of every peer. The stream
// pool's SendById stops at the first peer it could write to, so it is called
// once per peer.
func (n *clientPeerManager) sendToEach(ctx context.Context, msg drpc.Message, peerIds []string, what string) {
	for _, id := range peerIds {
		if err := n.streamPool.SendById(ctx, msg, id); err != nil {
			log.Debug(what, zap.String("spaceId", n.spaceId), zap.String("peerId", id), zap.Error(err))
		}
	}
}

// unsubscribeFromDevices tells the devices that this space has its node back:
// they stop pushing head updates the node delivers anyway. Best effort: a
// lost message only costs duplicate head updates until the stream closes.
func (n *clientPeerManager) unsubscribeFromDevices(devices []peer.Peer) {
	if len(devices) == 0 || n.unsubscribeMessage == nil {
		return
	}
	ids := make([]string, 0, len(devices))
	for _, p := range devices {
		if !p.IsClosed() {
			ids = append(ids, p.Id())
		}
	}
	if len(ids) == 0 {
		return
	}
	n.sendToEach(n.ctx, n.unsubscribeMessage, ids, "unsubscribe from devices")
}

// SpacesWithoutNode keeps the spaces whose manager serves no node connection
// right now. A space without a manager here is kept: nothing says it has one.
func (p *provider) SpacesWithoutNode(spaceIds []string) []string {
	served := map[string]struct{}{}
	p.mu.Lock()
	managers := make([]*clientPeerManager, 0, len(p.managers))
	for m := range p.managers {
		managers = append(managers, m)
	}
	p.mu.Unlock()
	for _, m := range managers {
		m.Lock()
		if m.nodeServedLocked() {
			served[m.spaceId] = struct{}{}
		}
		m.Unlock()
	}
	out := make([]string, 0, len(spaceIds))
	for _, id := range spaceIds {
		if _, ok := served[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}

func newSubscriptionMessage(spaceId string, action spacesyncproto.SpaceSubscriptionAction) (drpc.Message, error) {
	sub := &spacesyncproto.SpaceSubscription{SpaceIds: []string{spaceId}, Action: action}
	payload, err := sub.MarshalVT()
	if err != nil {
		return nil, err
	}
	return &spacesyncproto.ObjectSyncMessage{Payload: payload}, nil
}

// countedPeer is a device connection handed to head sync: it counts the diff
// requests of each round for the head-sync statistics. Everything else goes
// straight to the connection.
type countedPeer struct {
	peer.Peer
	spaceId string
	stats   *accountp2p.HeadSyncStats
}

func (c *countedPeer) AcquireDrpcConn(ctx context.Context) (drpc.Conn, error) {
	conn, err := c.Peer.AcquireDrpcConn(ctx)
	if err != nil {
		return nil, err
	}
	return &countedConn{Conn: conn}, nil
}

// ReleaseDrpcConn closes the round: head sync acquires one sub-connection
// per diff with a peer and releases it when the diff is done.
func (c *countedPeer) ReleaseDrpcConn(ctx context.Context, conn drpc.Conn) {
	counted, ok := conn.(*countedConn)
	if !ok {
		c.Peer.ReleaseDrpcConn(ctx, conn)
		return
	}
	c.stats.Initiated(c.spaceId, c.Id(), counted.rpcs, counted.failed, counted.sent, counted.received)
	c.Peer.ReleaseDrpcConn(ctx, counted.Conn)
}

// ObserveTreesSynced is called by the tree syncer with the trees a round
// handed to tree sync.
func (c *countedPeer) ObserveTreesSynced(trees int) {
	c.stats.TreesHandedToSync(c.spaceId, c.Id(), trees)
}

// countedConn counts the head-sync requests on one sub-connection. A
// sub-connection carries one call at a time, so the counters need no lock.
type countedConn struct {
	drpc.Conn
	rpcs     int
	failed   int
	sent     int64
	received int64
}

type sizedMessage interface {
	SizeVT() int
}

func (c *countedConn) Invoke(ctx context.Context, rpc string, enc drpc.Encoding, in, out drpc.Message) error {
	err := c.Conn.Invoke(ctx, rpc, enc, in, out)
	if rpc != headSyncRPC {
		return err
	}
	c.rpcs++
	if err != nil {
		c.failed++
	}
	if m, ok := in.(sizedMessage); ok {
		c.sent += int64(m.SizeVT())
	}
	if m, ok := out.(sizedMessage); ok && err == nil {
		c.received += int64(m.SizeVT())
	}
	return err
}
