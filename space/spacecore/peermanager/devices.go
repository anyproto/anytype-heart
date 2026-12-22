package peermanager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// Own devices connected over iroh take part in a space's sync only while no
// node connection is up, or while the node that is up takes no sync writes of
// the account: then the node is still served, for reads, subscriptions and
// head sync, and the devices take part next to it. Nodes stay the main path,
// and LAN peers behave as they always did.
//
// One device joins per round, rotating: deviceSlot is the head-sync period,
// so the diff, its KeepAlive and the broadcasts of one round go to the same
// device. Devices are never dialed from here: the connector owns that, and
// the manager only reads its live connections.
//
// Head updates:
//   - a device without a node broadcasts to the served list, which holds the
//     device of the round;
//   - a device whose node takes no writes of the account broadcasts to the
//     node as ever, and sends to the device of the round on its own, over the
//     stream that is open to it (BroadcastMessage);
//   - a device WITH a node would never tell a sibling without one, which
//     would then learn of a change only from its own next diff. So a
//     broadcast is also sent to the devices that asked for the space's head
//     updates (leases.go).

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
			// and it is asked for head updates at once, not at the next
			// refresh
			m.wakeLeaseAsk()
		}
	}
}

// DeviceDisconnected implements accountp2p.DeviceObserver. The peer store
// drops the device and reports it; nothing more to do here.
func (p *provider) DeviceDisconnected(peer.Peer) {}

// maxDeviceRounds bounds the spaces whose rotation is remembered. The ids
// of spaces that failed to pull can come from a peer.
const maxDeviceRounds = 1024

// deviceRoundOf is where the rotation over the devices stands for a space.
//
// It outlives the manager. A space that is not on this device is pulled with
// a manager made for that one attempt, which asks the device of its round
// and is closed. A counter starting at zero in every one of them would ask
// the same first device for ever, while the second one holds the space.
func (p *provider) deviceRoundOf(spaceId string) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deviceRounds[spaceId]
}

// keepDeviceRound remembers where a closing manager's rotation stood, one
// further: the next manager of the space starts with the next device.
func (p *provider) keepDeviceRound(spaceId string, round uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deviceRounds == nil {
		p.deviceRounds = map[string]uint64{}
	}
	if _, known := p.deviceRounds[spaceId]; !known && len(p.deviceRounds) >= maxDeviceRounds {
		// starting over costs a space at most one repeated device
		clear(p.deviceRounds)
	}
	p.deviceRounds[spaceId] = round + 1
}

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
// one is, and takes the writes of the account (nodeWritableLocked), no device
// takes part; a node lookup still in flight does not count, since offline it
// can take a minute to give its verdict.
func (n *clientPeerManager) nodeServedLocked() bool {
	return n.nodePeer != nil && !n.nodePeer.IsClosed()
}

// nodeWritableLocked reports whether a served node takes the writes of the account.
// While it does not, the node is still served for reads, subscriptions and head sync,
// and the own devices take part as they do while no node is served: one of them joins
// each round, and they are asked for head updates.
func (n *clientPeerManager) nodeWritableLocked() bool {
	return n.nodeServedLocked() && (n.p == nil || !n.p.nodeReadOnly.Load())
}

// directDevice decides, once for a message, which device is sent to on its own: the
// device of the round while it takes part next to a served node, that is while the
// account's flag says that the node takes no writes. Nil otherwise: without the flag
// nothing changes about the sends, and while no node is served the device of the round
// is broadcast to with the other peers as ever. The flag and the node are read once,
// in one locked step.
func (n *clientPeerManager) directDevice() peer.Peer {
	if n.p == nil || !n.p.nodeReadOnly.Load() {
		return nil
	}
	n.Lock()
	defer n.Unlock()
	// the flag again, after the node and in the same step: the look above only spares
	// the lock while nothing is refused
	if !n.nodeServedLocked() || !n.p.nodeReadOnly.Load() {
		return nil
	}
	return n.roundDeviceLocked()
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
// a node that takes the writes of the account is served or no device is connected.
func (n *clientPeerManager) deviceOfRoundLocked(now time.Time) peer.Peer {
	if n.nodeWritableLocked() {
		return nil
	}
	return n.roundDeviceLocked()
}

// roundDeviceLocked picks the device of the current round among the live ones, whatever
// the node; nil when no device is connected.
func (n *clientPeerManager) roundDeviceLocked() peer.Peer {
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

// countedPeer is a device connection handed to head sync: it counts the diff
// requests of each round for the head-sync statistics. Everything else goes
// straight to the connection.
type countedPeer struct {
	peer.Peer
	spaceId string
	stats   *accountp2p.HeadSyncStats
	// callTimeout bounds a unary call; zero means the default
	callTimeout time.Duration

	// rec gets the result of each round (net/p2pstats); nil when nobody
	// counts
	rec p2pobs.Recorder
	// The round in progress (under mu). acquired: a sub-connection was asked
	// for on this wrapper before. compared: the diff of the round completed
	// and its result was handed on (ObserveTreesSynced); trees: with how many
	// trees.
	mu       sync.Mutex
	acquired bool
	compared bool
	trees    int
}

// reportRound tells the recorder how a round ended.
func (c *countedPeer) reportRound(result p2pobs.HeadSyncResult, bytes int64) {
	if c.rec != nil {
		c.rec.HeadSyncRound(result, bytes)
	}
}

// recording reports whether somebody counts the rounds: without that, what
// only the result of a round needs is not kept.
func (c *countedPeer) recording() bool { return p2pobs.Recording(c.rec) }

// deviceCallTimeoutDefault bounds one unary call to a device made through
// DoDrpc: a space pull, above all. The caller's context is the whole start
// of the account when the Tech Space is pulled, and a device that keeps its
// connection open and grants no stream, or no answer, would hold the pull
// until that start is cancelled, with the next device never asked. With the
// bound the attempt fails, and the next one goes to the next device
// (deviceRoundOf).
const deviceCallTimeoutDefault = 30 * time.Second

// DoDrpc runs the call under a deadline of its own, or the caller's when that
// comes first. The call is bound to the caller: it bounds the sub-connection
// being acquired, and every request and stream made on that sub-connection
// ends at the deadline, as soon as the caller is cancelled (a start that
// AccountStop cancelled), and at the latest when DoDrpc returns, whatever
// context the caller's function passes. So the call itself returns at once,
// and DoDrpc returns after it: nothing of the attempt is left running when
// the caller moves on.
func (c *countedPeer) DoDrpc(ctx context.Context, do func(conn drpc.Conn) error) error {
	timeout := c.callTimeout
	if timeout <= 0 {
		timeout = deviceCallTimeoutDefault
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := c.Peer.DoDrpc(ctx, func(conn drpc.Conn) error {
		return do(&callConn{Conn: conn, call: ctx})
	})
	if err != nil {
		return fmt.Errorf("call device: %w", err)
	}
	return nil
}

// callConn binds every request and stream made on a sub-connection to the
// call it was handed to.
type callConn struct {
	drpc.Conn
	// call ends at the earlier of the caller's deadline and the call's own,
	// when the caller is cancelled, and when DoDrpc returns
	call context.Context
}

// bind derives the context of one request or stream: it keeps what the
// request names, takes the call's deadline, and is cancelled with the call.
// release frees it.
func (c *callConn) bind(ctx context.Context) (bound context.Context, release func()) {
	// the earlier of the caller's deadline and the call's own
	deadline, _ := c.call.Deadline()
	bound, cancel := context.WithDeadline(ctx, deadline)
	stop := context.AfterFunc(c.call, func() {
		// at the deadline the request's own timer ends it, with the
		// deadline's error; otherwise the call was cancelled
		if !errors.Is(c.call.Err(), context.DeadlineExceeded) {
			cancel()
		}
	})
	return bound, func() {
		stop()
		cancel()
	}
}

func (c *callConn) Invoke(ctx context.Context, rpc string, enc drpc.Encoding, in, out drpc.Message) error {
	ctx, release := c.bind(ctx)
	defer release()
	return c.Conn.Invoke(ctx, rpc, enc, in, out)
}

// NewStream binds the stream to the call: it ends with the call, at the
// latest when DoDrpc returns, which also frees its context.
func (c *callConn) NewStream(ctx context.Context, rpc string, enc drpc.Encoding) (drpc.Stream, error) {
	ctx, release := c.bind(ctx)
	stream, err := c.Conn.NewStream(ctx, rpc, enc)
	if err != nil {
		release()
		return nil, err
	}
	return stream, nil
}

func (c *countedPeer) AcquireDrpcConn(ctx context.Context) (drpc.Conn, error) {
	conn, err := c.Peer.AcquireDrpcConn(ctx)
	counting := c.recording()
	first := false
	if counting {
		c.mu.Lock()
		first = !c.acquired
		c.acquired = true
		c.mu.Unlock()
	}
	if err != nil {
		if first {
			// Head sync asks for the sub-connection of its diff before
			// anything else is done with the wrapper. Without it the round
			// made no request, and it failed all the same.
			c.reportRound(p2pobs.HeadSyncFailed, 0)
		}
		return nil, err
	}
	return &countedConn{Conn: conn, counting: counting}, nil
}

// ReleaseDrpcConn closes the round: head sync acquires one sub-connection
// per diff with a peer and releases it when the diff is done.
func (c *countedPeer) ReleaseDrpcConn(ctx context.Context, conn drpc.Conn) {
	counted, ok := conn.(*countedConn)
	if !ok {
		c.Peer.ReleaseDrpcConn(ctx, conn)
		return
	}
	failed := counted.failed
	if failed == 0 && ctx.Err() != nil {
		// The round's deadline passed with every request answered. A diff
		// that saw unequal hashes in its first answer and ran out of time
		// before asking for the ranges looks exactly like one that found
		// the hashes equal: one request, no failure. It is counted as a
		// round that did not finish.
		failed = 1
	}
	c.stats.Initiated(c.spaceId, c.Id(), counted.rpcs, failed, counted.sent, counted.received)
	if counted.counting && counted.rpcs > 0 {
		c.reportRound(c.roundResult(counted), counted.okBytes)
	}
	c.Peer.ReleaseDrpcConn(ctx, counted.Conn)
}

// roundResult is the result of the round that ran on conn, taken from what
// the diff handed on, not from how many requests it took:
//   - the diff completed (the tree syncer was given its result) with trees
//     to sync: the Spaces differ;
//   - it completed with none: they are equal, unless the diff went below
//     the root hash, which it does only when the hashes differ (a difference
//     in the ACL or the key-value store, or in trees that are deleted here).
//     Going below the root shows as a second answered request. A request
//     that failed is none: a device that did not have the Space yet fails
//     the first one, is pushed the Space, and is asked for the root again;
//   - it did not complete: the round failed. That covers a request that
//     failed, a deadline, and an answer in a diff type this version does not
//     read, which is a request that was answered.
func (c *countedPeer) roundResult(conn *countedConn) p2pobs.HeadSyncResult {
	c.mu.Lock()
	compared, trees := c.compared, c.trees
	c.compared, c.trees = false, 0
	c.mu.Unlock()
	switch {
	case !compared:
		return p2pobs.HeadSyncFailed
	case trees > 0 || conn.answered > 1:
		return p2pobs.HeadSyncDiffer
	}
	return p2pobs.HeadSyncEqual
}

// ObserveTreesSynced is called by the tree syncer with the trees a round
// handed to tree sync.
func (c *countedPeer) ObserveTreesSynced(trees int) {
	if c.recording() {
		c.mu.Lock()
		c.compared = true
		c.trees += trees
		c.mu.Unlock()
	}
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
	// counting: somebody counts the round (countedPeer.recording). okBytes
	// is the request and response size of the requests that were answered,
	// and answered their number; both only while counting
	counting bool
	okBytes  int64
	answered int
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
		size := int64(m.SizeVT())
		c.sent += size
		if c.counting && err == nil {
			c.okBytes += size
		}
	}
	if m, ok := out.(sizedMessage); ok && err == nil {
		size := int64(m.SizeVT())
		c.received += size
		if c.counting {
			c.okBytes += size
		}
	}
	if c.counting && err == nil {
		c.answered++
	}
	return err
}
