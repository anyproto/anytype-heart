package peermanager

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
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

type subscribedStream struct {
	drpc.Stream
	ctx context.Context
}

func (s subscribedStream) Context() context.Context { return s.ctx }

type sentById struct {
	msg drpc.Message
	ids []string
}

// fakeStreamPool records what the manager sends: Send resolves its peers at
// once, as the pool's worker would.
type fakeStreamPool struct {
	streampool.StreamPool
	mu          sync.Mutex
	subscribers []string
	sent        [][]string
	byId        []sentById
}

func (f *fakeStreamPool) Streams(...string) []drpc.Stream {
	f.mu.Lock()
	defer f.mu.Unlock()
	streams := make([]drpc.Stream, 0, len(f.subscribers))
	for _, id := range f.subscribers {
		streams = append(streams, subscribedStream{ctx: peer.CtxWithPeerId(context.Background(), id)})
	}
	return streams
}

func (f *fakeStreamPool) Send(ctx context.Context, _ drpc.Message, target streampool.PeerGetter) error {
	peers, err := target(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(peers))
	for _, p := range peers {
		ids = append(ids, p.Id())
	}
	f.mu.Lock()
	f.sent = append(f.sent, ids)
	f.mu.Unlock()
	return nil
}

func (f *fakeStreamPool) SendById(_ context.Context, msg drpc.Message, peerIds ...string) error {
	f.mu.Lock()
	f.byId = append(f.byId, sentById{msg: msg, ids: peerIds})
	f.mu.Unlock()
	return nil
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
	f.cm.streamPool = f.streams
	f.cm.timeNow = func() time.Time { return f.clock }
	var err error
	f.cm.unsubscribeMessage, err = newSubscriptionMessage(deviceSpace, spacesyncproto.SpaceSubscriptionAction_Unsubscribe)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	f.cm.ctx = ctx
	t.Cleanup(cancel)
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
		assert.Empty(t, f.streams.byId, "the served device gets one copy")
	})
	t.Run("with a node, a broadcast is pushed to the devices that subscribed", func(t *testing.T) {
		// given: a LAN peer and two devices subscribed; one device did not
		f := newDeviceFixture(t)
		f.connect("subscribed")
		f.connect("other-subscribed")
		f.connect("silent")
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		f.streams.byId = nil
		f.streams.subscribers = []string{"lan", "subscribed", "other-subscribed", "subscribed"}
		// one call per device: SendById stops at the first peer it wrote to
		want := []sentById{{msg: headUpdate, ids: []string{"subscribed"}}, {msg: headUpdate, ids: []string{"other-subscribed"}}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(context.Background(), headUpdate))

		// then
		assert.Equal(t, [][]string{{"node"}}, f.streams.sent)
		assert.Equal(t, want, f.streams.byId)
	})
	t.Run("the keep-alive is not pushed to subscribers", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("subscribed")
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		f.streams.byId = nil
		f.streams.subscribers = []string{"subscribed"}

		// when
		f.cm.KeepAlive(context.Background())

		// then
		assert.Equal(t, [][]string{{"node"}}, f.streams.sent)
		assert.Empty(t, f.streams.byId)
	})
	t.Run("every device is unsubscribed when the node comes back", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.connect("other")
		f.cm.fetchDevicePeers()
		want := []sentById{{msg: f.cm.unsubscribeMessage, ids: []string{"device"}}, {msg: f.cm.unsubscribeMessage, ids: []string{"other"}}}

		// when: the node arrives, then a later lookup confirms it
		node := newTestPeer("node")
		f.cm.setNodePeer(node)
		f.cm.setNodePeer(node)

		// then
		assert.Equal(t, want, f.streams.byId)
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

func TestSpacesWithoutNode(t *testing.T) {
	// given: one space with a node served, one whose node is gone, one this
	// provider has no manager for
	withNode := newDeviceFixture(t)
	withNode.cm.spaceId = "with-node"
	withNode.cm.setNodePeer(newTestPeer("node"))
	withoutNode := newFixtureManager(t, "without-node")
	p := &provider{managers: map[*clientPeerManager]struct{}{withNode.cm: {}, withoutNode.cm: {}}}
	want := []string{"without-node", "unknown"}

	// when
	got := p.SpacesWithoutNode([]string{"with-node", "without-node", "unknown"})

	// then
	assert.Equal(t, want, got)
}
