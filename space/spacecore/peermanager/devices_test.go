package peermanager

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

const deviceSpace = "spaceId"

// fakeDevices is the connector's live set.
type fakeDevices struct {
	mu   sync.Mutex
	live map[string]peer.Peer
}

func (f *fakeDevices) ConnectedDevice(peerId string) (peer.Peer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.live[peerId]
	if !ok || p.IsClosed() {
		return nil, false
	}
	return p, true
}

// sentTo is one Send: the message and the peers its getter resolved to.
type sentTo struct {
	msg drpc.Message
	ids []string
}

// fakeStreamPool records what the manager sends: Send resolves its peers at
// once, as the pool's worker would.
type fakeStreamPool struct {
	streampool.StreamPool
	mu   sync.Mutex
	sent [][]string
	msgs []sentTo
	// notify, when set, receives every Send: a test waits on it for what a
	// background loop sends
	notify chan sentTo
	// open holds the peers a stream is open to: SendById reaches no other
	open map[string]bool
	// viaWorkers counts the sends that went through Send, which runs on the
	// workers every Space shares
	viaWorkers int
	added      int
	// beforeTarget, when set, runs before Send asks for the peers of a message
	beforeTarget func()
}

// SendById writes on the stream that is open to the peer, as the pool does:
// without one it reports that, and opens nothing.
func (f *fakeStreamPool) SendById(_ context.Context, msg drpc.Message, peerIds ...string) error {
	f.mu.Lock()
	var ids []string
	for _, id := range peerIds {
		if f.open[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		f.mu.Unlock()
		return net.ErrUnableToConnect
	}
	f.sent = append(f.sent, ids)
	f.msgs = append(f.msgs, sentTo{msg: msg, ids: ids})
	notify := f.notify
	f.mu.Unlock()
	if notify != nil {
		notify <- sentTo{msg: msg, ids: ids}
	}
	return nil
}

func (f *fakeStreamPool) AddStream(drpc.Stream, int, ...string) error {
	f.mu.Lock()
	f.added++
	f.mu.Unlock()
	return nil
}

func (f *fakeStreamPool) setOpen(id string) {
	f.mu.Lock()
	if f.open == nil {
		f.open = map[string]bool{}
	}
	f.open[id] = true
	f.mu.Unlock()
}

func (f *fakeStreamPool) workerSends() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.viaWorkers
}

func (f *fakeStreamPool) Send(ctx context.Context, msg drpc.Message, target streampool.PeerGetter) error {
	// a worker gets to the message later than it was queued: what a test lets happen
	// in between happens here
	f.mu.Lock()
	beforeTarget := f.beforeTarget
	f.mu.Unlock()
	if beforeTarget != nil {
		beforeTarget()
	}
	peers, err := target(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(peers))
	for _, p := range peers {
		ids = append(ids, p.Id())
	}
	f.mu.Lock()
	f.viaWorkers++
	f.sent = append(f.sent, ids)
	f.msgs = append(f.msgs, sentTo{msg: msg, ids: ids})
	notify := f.notify
	f.mu.Unlock()
	if notify != nil {
		notify <- sentTo{msg: msg, ids: ids}
	}
	return nil
}

// reset forgets what was sent so far.
func (f *fakeStreamPool) reset() {
	f.mu.Lock()
	f.sent, f.msgs = nil, nil
	f.mu.Unlock()
}

func (f *fakeStreamPool) sentMsgs() []sentTo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentTo(nil), f.msgs...)
}

type deviceFixture struct {
	*fixture
	devices *fakeDevices
	streams *fakeStreamPool
	stats   *accountp2p.HeadSyncStats
	clock   time.Time
}

func newDeviceFixture(t *testing.T) *deviceFixture {
	t.Helper()
	f := &deviceFixture{
		fixture: newFixtureManager(t, deviceSpace),
		devices: &fakeDevices{live: map[string]peer.Peer{}},
		streams: &fakeStreamPool{},
		stats:   accountp2p.NewHeadSyncStats(),
		// the start of a slot, and of a rotation over one, two or three devices
		clock: time.Unix(60_000_000, 0),
	}
	f.cm.p.devices = f.devices
	f.cm.p.headSyncStats = f.stats
	f.cm.p.peerStore = f.store
	f.cm.p.leases = newDeviceLeases(DeviceLeaseExpiry)
	f.cm.p.leases.now = func() time.Time { return f.clock }
	f.cm.p.managers = map[*clientPeerManager]struct{}{f.cm: {}}
	f.cm.leaseAskWake = make(chan struct{}, 1)
	f.cm.streamPool = f.streams
	f.cm.timeNow = func() time.Time { return f.clock }
	var err error
	f.cm.keepAliveMessage, err = newSubscriptionMessage(deviceSpace, spacesyncproto.SpaceSubscriptionAction_Subscribe)
	require.NoError(t, err)
	f.cm.unsubscribeMessage, err = newSubscriptionMessage(deviceSpace, spacesyncproto.SpaceSubscriptionAction_Unsubscribe)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	f.cm.ctx = ctx
	f.cm.ctxCancel = cancel
	t.Cleanup(cancel)
	// the provider's lifetime: what it starts in the background ends, and
	// is waited for, with the test
	f.cm.p.ctx, f.cm.p.ctxCancel = context.WithCancel(context.Background())
	t.Cleanup(func() { _ = f.cm.p.Close(context.Background()) })
	return f
}

// connect makes a device connected over iroh and hinted for the space.
func (f *deviceFixture) connect(id string) *testPeer {
	p := newTestPeer(id)
	p.ctx = peer.CtxWithPeerAddr(context.Background(), accountp2p.IrohPrefix+"ticket")
	f.devices.mu.Lock()
	f.devices.live[id] = p
	f.devices.mu.Unlock()
	f.store.UpdateDevicePeer(id, []string{deviceSpace})
	// the sync stream to it is open, unless a test says otherwise
	f.streams.setOpen(id)
	return p
}

func (f *deviceFixture) served(t *testing.T) []string {
	t.Helper()
	ctx := context.WithValue(context.Background(), ContextPeerFindDeadlineKey, time.Now().Add(-time.Second))
	peers, err := f.cm.GetResponsiblePeers(ctx)
	if err != nil {
		require.ErrorIs(t, err, ErrPeerFindDeadlineExceeded)
		return nil
	}
	return peerIds(peers)
}

func TestDevicePeersInResponsiblePeers(t *testing.T) {
	t.Run("no device while a node is served", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		want := []string{"node"}

		// when
		f.cm.setNodePeer(newTestPeer("node"))

		// then
		assert.Equal(t, want, f.served(t))
	})
	t.Run("one device while no node is served, next to the LAN peers", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.setLocalPeers([]peer.Peer{newTestPeer("lan")})
		want := []string{"lan", "device"}

		// when
		f.cm.fetchDevicePeers()

		// then
		assert.Equal(t, want, f.served(t))
	})
	t.Run("the device leaves when the node comes back and returns when it closes", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		require.Equal(t, []string{"device"}, f.served(t))
		node := newTestPeer("node")

		// when / then
		f.cm.setNodePeer(node)
		assert.Equal(t, []string{"node"}, f.served(t))

		require.NoError(t, node.Close())
		assert.Equal(t, []string{"device"}, f.served(t), "a closed node is not served, whatever the next lookup says")
	})
	t.Run("one device per round, rotating over the connected ones", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("a")
		f.connect("b")
		f.connect("c")
		f.cm.fetchDevicePeers()
		want := [][]string{{"a"}, {"a"}, {"b"}, {"c"}, {"a"}}

		// when: two reads in the first round, then one per round
		var got [][]string
		got = append(got, f.served(t))
		f.clock = f.clock.Add(deviceSlot - time.Second)
		got = append(got, f.served(t))
		for range 3 {
			f.clock = f.clock.Add(deviceSlot)
			got = append(got, f.served(t))
		}

		// then
		assert.Equal(t, want, got)
	})
	t.Run("a round that used up its deadline moves on by one device", func(t *testing.T) {
		// given: three devices; the first holds its connection and never
		// answers, so its round takes the whole minute, three slots
		f := newDeviceFixture(t)
		f.connect("a")
		f.connect("b")
		f.connect("c")
		f.cm.fetchDevicePeers()
		want := [][]string{{"a"}, {"b"}, {"c"}}

		// when
		var got [][]string
		got = append(got, f.served(t))
		f.clock = f.clock.Add(3 * deviceSlot)
		got = append(got, f.served(t))
		f.clock = f.clock.Add(3 * deviceSlot)
		got = append(got, f.served(t))

		// then: not the same device again
		assert.Equal(t, want, got)
	})
	t.Run("a broadcast follows the round and does not advance it", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("a")
		f.connect("b")
		f.cm.fetchDevicePeers()
		require.Equal(t, []string{"a"}, f.served(t))
		f.clock = f.clock.Add(deviceSlot)

		// when
		peers, err := f.cm.responsible(context.Background(), false)

		// then
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, peerIds(peers))
		assert.Equal(t, []string{"b"}, f.served(t))
	})
	t.Run("a device that is not hinted for the space is not served", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		p := f.connect("device")
		f.store.UpdateDevicePeer(p.Id(), []string{"other"})

		// when
		f.cm.fetchDevicePeers()

		// then
		assert.Empty(t, f.served(t))
	})
	t.Run("a closed device connection is not served", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		p := f.connect("device")
		f.cm.fetchDevicePeers()

		// when
		require.NoError(t, p.Close())

		// then
		assert.Empty(t, f.served(t))
	})
	t.Run("a device already served as a LAN peer is served once", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.setLocalPeers([]peer.Peer{newTestPeer("device")})
		want := []string{"device"}

		// when
		f.cm.fetchDevicePeers()

		// then
		assert.Equal(t, want, f.served(t))
	})
	t.Run("a waiter wakes when a device connects", func(t *testing.T) {
		// given: nothing to serve
		f := newDeviceFixture(t)
		f.cm.fetchDevicePeers()
		got := make(chan []string, 1)
		waiting := make(chan struct{})
		go func() {
			f.cm.Lock()
			f.cm.availableResponsiblePeers = make(chan struct{})
			f.cm.Unlock()
			close(waiting)
			peers, err := f.cm.GetResponsiblePeers(context.Background())
			if err != nil {
				got <- nil
				return
			}
			got <- peerIds(peers)
		}()
		<-waiting

		// when
		f.connect("device")
		f.cm.fetchDevicePeers()

		// then
		select {
		case ids := <-got:
			assert.Equal(t, []string{"device"}, ids)
		case <-time.After(5 * time.Second):
			t.Fatal("the waiter was not woken")
		}
	})
	t.Run("a LAN peer whose connection runs over iroh is dropped from the LAN list", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		overIroh := newTestPeer("device")
		overIroh.ctx = peer.CtxWithPeerAddr(context.Background(), accountp2p.IrohPrefix+"ticket")
		f.store.UpdateLocalPeer("device", []string{deviceSpace})
		f.pool.EXPECT().Get(gomock.Any(), "device").Return(overIroh, nil)

		// when
		f.cm.fetchLocalPeers()

		// then
		assert.Empty(t, f.store.LocalPeerIds(deviceSpace))
		assert.Empty(t, f.served(t))
	})
}

func TestHeadUpdatesToDevices(t *testing.T) {
	headUpdate := &spacesyncproto.ObjectSyncMessage{SpaceId: deviceSpace}

	t.Run("a broadcast reaches the device of the round while no node is served", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		want := [][]string{{"device"}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(context.Background(), headUpdate))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("the keep-alive goes to the responsible peers only", func(t *testing.T) {
		// given: a device asked for this space's head updates
		f := newDeviceFixture(t)
		f.connect("asked")
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		f.cm.p.RecordDeviceAsk("asked", []string{deviceSpace})
		f.streams.reset()

		// when
		f.cm.KeepAlive(context.Background())

		// then: pushed to the device, it would ask the device for its own
		assert.Equal(t, [][]string{{"node"}}, f.streams.sent)
	})
}

// headSyncConn answers every call and counts nothing itself.
type headSyncConn struct {
	drpc.Conn
	fail error
}

func (c headSyncConn) Invoke(context.Context, string, drpc.Encoding, drpc.Message, drpc.Message) error {
	return c.fail
}

type connPeer struct {
	*testPeer
	conn     drpc.Conn
	released []drpc.Conn
}

func (p *connPeer) AcquireDrpcConn(context.Context) (drpc.Conn, error) { return p.conn, nil }
func (p *connPeer) ReleaseDrpcConn(_ context.Context, conn drpc.Conn) {
	p.released = append(p.released, conn)
}

func TestHeadSyncIsCounted(t *testing.T) {
	request := &spacesyncproto.HeadSyncRequest{SpaceId: deviceSpace}
	response := &spacesyncproto.HeadSyncResponse{Results: []*spacesyncproto.HeadSyncResult{{Hash: []byte("hash")}}}

	t.Run("head sync gets the device behind a counter, a broadcast does not", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		device := f.connect("device")
		f.cm.fetchDevicePeers()

		// when
		forHeadSync, err := f.cm.GetResponsiblePeers(context.Background())
		require.NoError(t, err)
		forBroadcast, err := f.cm.responsible(context.Background(), false)
		require.NoError(t, err)

		// then
		require.Len(t, forHeadSync, 1)
		assert.IsType(t, &countedPeer{}, forHeadSync[0])
		assert.Equal(t, []peer.Peer{device}, forBroadcast)
	})
	t.Run("a round is recorded when its sub-connection is released", func(t *testing.T) {
		// given
		stats := accountp2p.NewHeadSyncStats()
		inner := headSyncConn{}
		device := &connPeer{testPeer: newTestPeer("device"), conn: inner}
		counted := &countedPeer{Peer: device, spaceId: deviceSpace, stats: stats}
		want := []accountp2p.HeadSyncStat{{
			SpaceId:                deviceSpace,
			PeerId:                 "device",
			InitiatedRounds:        2,
			InitiatedNoDifference:  1,
			InitiatedRPCs:          4,
			InitiatedBytesSent:     int64(4 * request.SizeVT()),
			InitiatedBytesReceived: int64(4 * response.SizeVT()),
			TreesHandedToSync:      5,
		}}

		// when: a round of one request, then a round of three that syncs
		// five trees; another call on the connection is not a diff request
		for _, rpcs := range []int{1, 3} {
			conn, err := counted.AcquireDrpcConn(context.Background())
			require.NoError(t, err)
			for range rpcs {
				require.NoError(t, conn.Invoke(context.Background(), headSyncRPC, nil, request, response))
			}
			require.NoError(t, conn.Invoke(context.Background(), "/spacesync.SpaceSync/SpacePush", nil, request, response))
			counted.ReleaseDrpcConn(context.Background(), conn)
		}
		counted.ObserveTreesSynced(5)

		// then
		assert.Equal(t, want, stats.ProvideStat())
		assert.Equal(t, []drpc.Conn{inner, inner}, device.released, "the connection itself is released, not the counter")
	})
	t.Run("a failed request counts what was sent and is no round without a difference", func(t *testing.T) {
		// given
		stats := accountp2p.NewHeadSyncStats()
		device := &connPeer{testPeer: newTestPeer("device"), conn: headSyncConn{fail: fmt.Errorf("closed")}}
		counted := &countedPeer{Peer: device, spaceId: deviceSpace, stats: stats}
		want := []accountp2p.HeadSyncStat{{
			SpaceId:            deviceSpace,
			PeerId:             "device",
			InitiatedRounds:    1,
			InitiatedFailed:    1,
			InitiatedRPCs:      1,
			InitiatedBytesSent: int64(request.SizeVT()),
		}}

		// when
		conn, err := counted.AcquireDrpcConn(context.Background())
		require.NoError(t, err)
		require.Error(t, conn.Invoke(context.Background(), headSyncRPC, nil, request, response))
		counted.ReleaseDrpcConn(context.Background(), conn)

		// then
		assert.Equal(t, want, stats.ProvideStat())
	})
}

// A space that is not on this device is pulled with a peer manager made for
// that one attempt. Every attempt asks the device of the manager's round, so
// the round has to go on from one manager to the next.
func TestSpacePullRotatesOverDevices(t *testing.T) {
	// pullAttempt is what one stock pull does: make a manager, read its
	// responsible peers once, close it
	pullAttempt := func(t *testing.T, f *deviceFixture) []string {
		pm, err := f.cm.p.NewPeerManager(context.Background(), deviceSpace)
		require.NoError(t, err)
		cm := pm.(*clientPeerManager)
		ctx, cancel := context.WithCancel(context.Background())
		cm.ctx, cm.ctxCancel = ctx, cancel
		cm.watchingPeers = map[string]struct{}{}
		cm.peerToPeerStatus = f.peerToPeerStatus
		cm.timeNow = func() time.Time { return f.clock }
		cm.fetchDevicePeers()
		peers, err := cm.GetResponsiblePeers(context.Background())
		require.NoError(t, err)
		require.NoError(t, cm.Close(context.Background()))
		ids := make([]string, 0, len(peers))
		for _, p := range peers {
			ids = append(ids, p.Id())
		}
		return ids
	}

	t.Run("each attempt asks the next device, so the one that holds the space is reached", func(t *testing.T) {
		// given: two connected devices; the first in order lacks the space
		f := newDeviceFixture(t)
		f.peerToPeerStatus.EXPECT().UnregisterSpace(deviceSpace)
		f.connect("a-lacks-it")
		f.connect("b-holds-it")
		want := [][]string{{"a-lacks-it"}, {"b-holds-it"}, {"a-lacks-it"}}

		// when: three attempts in a row, within one head-sync period
		got := [][]string{pullAttempt(t, f), pullAttempt(t, f), pullAttempt(t, f)}

		// then
		assert.Equal(t, want, got)
	})
	t.Run("the rotation of other spaces is not touched, and the table is bounded", func(t *testing.T) {
		// given
		p := &provider{}

		// when
		p.keepDeviceRound("s1", 4)
		for i := 0; i < maxDeviceRounds+10; i++ {
			p.keepDeviceRound(fmt.Sprintf("space%d", i), 0)
		}

		// then
		assert.LessOrEqual(t, len(p.deviceRounds), maxDeviceRounds)
		assert.Zero(t, p.deviceRoundOf("never-pulled"))
	})
}

// stalledConn is a sub-connection on which no request is ever answered: a
// request returns when its context ends.
type stalledConn struct {
	drpc.Conn
	invoked chan struct{}
}

func (c *stalledConn) Invoke(ctx context.Context, _ string, _ drpc.Encoding, _, _ drpc.Message) error {
	c.invoked <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

// stalledPeer keeps its connection open, grants a sub-connection and never
// answers on it. It tells whether a call is still running.
type stalledPeer struct {
	*testPeer
	conn    *stalledConn
	running atomic.Int32
}

func (p *stalledPeer) DoDrpc(_ context.Context, do func(conn drpc.Conn) error) error {
	p.running.Add(1)
	defer p.running.Add(-1)
	return do(p.conn)
}

func TestPullFromAStalledDeviceMovesOn(t *testing.T) {
	// given: two devices; the first keeps its connection open and never
	// answers. The pull runs under the context of the whole account start.
	f := newDeviceFixture(t)
	f.cm.p.deviceCallTimeout = 20 * time.Millisecond
	f.peerToPeerStatus.EXPECT().UnregisterSpace(deviceSpace)
	stalled := &stalledPeer{testPeer: f.connect("a-stalled"), conn: &stalledConn{invoked: make(chan struct{}, 4)}}
	f.devices.mu.Lock()
	f.devices.live["a-stalled"] = stalled
	f.devices.mu.Unlock()
	f.connect("b-healthy")
	// attempt is one stock pull: a manager of its own, its responsible
	// peers read once, one call with the caller's own context, closed
	attempt := func() (peerId string, callErr error, stillRunning int32) {
		pm, err := f.cm.p.NewPeerManager(context.Background(), deviceSpace)
		require.NoError(t, err)
		cm := pm.(*clientPeerManager)
		ctx, cancel := context.WithCancel(context.Background())
		cm.ctx, cm.ctxCancel = ctx, cancel
		cm.watchingPeers = map[string]struct{}{}
		cm.peerToPeerStatus = f.peerToPeerStatus
		cm.timeNow = func() time.Time { return f.clock }
		cm.fetchDevicePeers()
		peers, err := cm.GetResponsiblePeers(context.Background())
		require.NoError(t, err)
		require.Len(t, peers, 1)
		// as the stock pull does: the request is made with the start's
		// context, which has no deadline, not with the one DoDrpc was given
		start := context.Background()
		callErr = peers[0].DoDrpc(start, func(conn drpc.Conn) error {
			return conn.Invoke(start, "/spacesync.SpaceSync/SpacePull", nil, nil, nil)
		})
		stillRunning = stalled.running.Load()
		require.NoError(t, cm.Close(context.Background()))
		return peers[0].Id(), callErr, stillRunning
	}

	// when
	first, firstErr, running := attempt()
	second, _, _ := attempt()

	// then: the request at the stalled device was made, ended at its own
	// deadline, and was over when the call returned to the pull
	assert.Equal(t, "a-stalled", first)
	assert.Len(t, stalled.conn.invoked, 1)
	require.ErrorIs(t, firstErr, context.DeadlineExceeded)
	assert.Zero(t, running, "the call returned while its request was still running")
	// and the next attempt asks the other device
	assert.Equal(t, "b-healthy", second)
}

// A callback may make its request with a context of its own. The request
// must still end at the caller's deadline when that comes before the call's
// own bound.
func TestDeviceCallEndsAtTheEarlierDeadline(t *testing.T) {
	// given: a device that never answers, a bound of ten seconds per call,
	// and a caller whose deadline is much nearer
	stalled := &stalledPeer{testPeer: newTestPeer("a-stalled"), conn: &stalledConn{invoked: make(chan struct{}, 1)}}
	device := &countedPeer{Peer: stalled, spaceId: deviceSpace, callTimeout: 10 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	// when
	start := time.Now()
	err := device.DoDrpc(ctx, func(conn drpc.Conn) error {
		return conn.Invoke(context.Background(), "/spacesync.SpaceSync/SpacePull", nil, nil, nil)
	})
	took := time.Since(start)

	// then: the request ended at the caller's deadline, and was over when
	// the call returned
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, took, 5*time.Second, "the request outlived the caller's deadline")
	assert.Len(t, stalled.conn.invoked, 1)
	assert.Zero(t, stalled.running.Load())
}

// stalledStream is a stream on which nothing ever arrives: a receive returns
// when the stream's context ends.
type stalledStream struct {
	drpc.Stream
	ctx context.Context
}

func (s *stalledStream) Context() context.Context { return s.ctx }

func (s *stalledStream) MsgRecv(drpc.Message, drpc.Encoding) error {
	<-s.ctx.Done()
	return s.ctx.Err()
}

func (c *stalledConn) NewStream(ctx context.Context, _ string, _ drpc.Encoding) (drpc.Stream, error) {
	c.invoked <- struct{}{}
	return &stalledStream{ctx: ctx}, nil
}

// A caller that is cancelled, as a start is by AccountStop, ends the call at
// once, also when the callback makes its request with a context of its own.
func TestDeviceCallEndsWhenTheCallerIsCancelled(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(conn drpc.Conn) error
	}{
		{name: "a request", call: func(conn drpc.Conn) error {
			return conn.Invoke(context.Background(), "/spacesync.SpaceSync/SpacePull", nil, nil, nil)
		}},
		{name: "a stream", call: func(conn drpc.Conn) error {
			stream, err := conn.NewStream(context.Background(), "/spacesync.SpaceSync/ObjectSyncStream", nil)
			if err != nil {
				return err
			}
			return stream.MsgRecv(nil, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: a device that never answers, a bound of ten seconds per
			// call, and a caller with no deadline
			stalled := &stalledPeer{testPeer: newTestPeer("a-stalled"), conn: &stalledConn{invoked: make(chan struct{}, 1)}}
			device := &countedPeer{Peer: stalled, spaceId: deviceSpace, callTimeout: 10 * time.Second}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- device.DoDrpc(ctx, tc.call) }()
			select {
			case <-stalled.conn.invoked:
			case <-time.After(5 * time.Second):
				t.Fatal("the request was not made")
			}

			// when
			cancel()

			// then: the call ends at once, and nothing of it is left running
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("the call outlived its cancelled caller")
			}
			assert.Zero(t, stalled.running.Load())
		})
	}
}
