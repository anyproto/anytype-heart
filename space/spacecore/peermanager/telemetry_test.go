package peermanager

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	//nolint:misspell
	"github.com/anyproto/any-sync/commonspace/headsync"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/core/syncstatus/nodestatus"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/space/spacecore/peermanager/mock_peermanager"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

// recordedRounds and recordedRoutes write down what the manager reports.
type recordedStats struct {
	p2pobs.Nop
	mu    sync.Mutex
	lines []string
}

func (r *recordedStats) add(format string, args ...any) {
	r.mu.Lock()
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
	r.mu.Unlock()
}

func (r *recordedStats) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.lines...)
}

func (r *recordedStats) HeadSyncRound(result p2pobs.HeadSyncResult, bytes int64) {
	r.add("round:%s:bytes=%d", result, bytes)
}

func (r *recordedStats) SpaceRoute(spaceId string, manager uint64, route p2pobs.Coverage) {
	r.add("route:%s:%d:%s", spaceId, manager, route)
}

func (r *recordedStats) SpaceClosed(spaceId string, manager uint64) {
	r.add("closed:%s:%d", spaceId, manager)
}

// failingAcquire is a device whose sub-connections cannot be opened.
type failingAcquire struct{ *testPeer }

func (failingAcquire) AcquireDrpcConn(context.Context) (drpc.Conn, error) {
	return nil, errors.New("no sub-connection")
}

func TestHeadSyncRoundResult(t *testing.T) {
	request := &spacesyncproto.HeadSyncRequest{SpaceId: deviceSpace}
	response := &spacesyncproto.HeadSyncResponse{Results: []*spacesyncproto.HeadSyncResult{{Hash: []byte("hash")}}}
	answered := int64(request.SizeVT() + response.SizeVT())
	// round runs one head-sync round on the device: its requests, then, when
	// the diff completed, the hand-over of its result to the tree syncer.
	round := func(counted *countedPeer, requests int, completed bool, trees int) {
		conn, err := counted.AcquireDrpcConn(context.Background())
		if err != nil {
			return
		}
		for range requests {
			_ = conn.Invoke(context.Background(), headSyncRPC, nil, request, response)
		}
		if completed {
			counted.ObserveTreesSynced(trees)
		}
		counted.ReleaseDrpcConn(context.Background(), conn)
	}
	for _, tc := range []struct {
		name      string
		fail      error
		requests  int
		completed bool
		trees     int
		want      string
	}{
		{name: "the hashes are equal", requests: 1, completed: true, want: fmt.Sprintf("round:equal:bytes=%d", answered)},
		{name: "trees differ", requests: 3, completed: true, trees: 5, want: fmt.Sprintf("round:differ:bytes=%d", 3*answered)},
		{name: "only the ACL or the key-value store differs: no tree, and no equality", requests: 3, completed: true, want: fmt.Sprintf("round:differ:bytes=%d", 3*answered)},
		{
			name: "one request was answered and the diff did not complete: an answer in a diff type that is not read, or a deadline", requests: 1,
			want: fmt.Sprintf("round:failed:bytes=%d", answered),
		},
		{name: "a request failed", fail: errors.New("closed"), requests: 1, want: "round:failed:bytes=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			rec := &recordedStats{}
			device := &connPeer{testPeer: newTestPeer("device"), conn: headSyncConn{fail: tc.fail}}
			counted := &countedPeer{Peer: device, spaceId: deviceSpace, stats: accountp2p.NewHeadSyncStats(), rec: rec}
			want := []string{tc.want}

			// when
			round(counted, tc.requests, tc.completed, tc.trees)

			// then: one result for the round
			assert.Equal(t, want, rec.got())
		})
	}
	t.Run("a round whose sub-connection could not be opened failed", func(t *testing.T) {
		// given
		rec := &recordedStats{}
		counted := &countedPeer{Peer: failingAcquire{newTestPeer("device")}, spaceId: deviceSpace, stats: accountp2p.NewHeadSyncStats(), rec: rec}
		want := []string{"round:failed:bytes=0"}

		// when: head sync asks for its sub-connection, and something else
		// asks for one after it
		round(counted, 1, false, 0)
		round(counted, 1, false, 0)

		// then: the round is counted once
		assert.Equal(t, want, rec.got())
	})
	t.Run("a sub-connection that carried no head-sync request is no round", func(t *testing.T) {
		// given: a round, then the key-value sync that follows it on a
		// sub-connection of its own
		rec := &recordedStats{}
		device := &connPeer{testPeer: newTestPeer("device"), conn: headSyncConn{}}
		counted := &countedPeer{Peer: device, spaceId: deviceSpace, stats: accountp2p.NewHeadSyncStats(), rec: rec}
		want := []string{fmt.Sprintf("round:equal:bytes=%d", answered)}

		// when
		round(counted, 1, true, 0)
		round(counted, 0, false, 0)

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("the result of one round does not carry over to the next", func(t *testing.T) {
		// given
		rec := &recordedStats{}
		device := &connPeer{testPeer: newTestPeer("device"), conn: headSyncConn{}}
		counted := &countedPeer{Peer: device, spaceId: deviceSpace, stats: accountp2p.NewHeadSyncStats(), rec: rec}
		want := []string{
			fmt.Sprintf("round:differ:bytes=%d", answered),
			fmt.Sprintf("round:failed:bytes=%d", answered),
		}

		// when: a round that completed, then one that did not
		round(counted, 1, true, 2)
		round(counted, 1, false, 0)

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("the manager hands the device out with the recorder", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		rec := &recordedStats{}
		f.cm.p.rec = rec
		f.connect("device")
		f.cm.fetchDevicePeers()

		// when
		peers, err := f.cm.GetResponsiblePeers(context.Background())

		// then
		require.NoError(t, err)
		require.Len(t, peers, 1)
		counted, ok := peers[0].(*countedPeer)
		require.True(t, ok)
		assert.Same(t, p2pobs.Recorder(rec), counted.rec)
	})
}

// routeFixture is a manager of an opened Space that reports its route.
func routeFixture(t *testing.T) (*deviceFixture, *recordedStats) {
	t.Helper()
	f := newDeviceFixture(t)
	rec := &recordedStats{}
	f.cm.p.rec = rec
	f.cm.covered = true
	f.cm.managerId = 7
	return f, rec
}

// withoutGrant puts the real syncgrants service on the provider of the fixture, for an
// account whose sync writes the nodes do not take, and waits for its first pass.
func withoutGrant(t *testing.T, f *deviceFixture) *syncgrantstest.Fixture {
	t.Helper()
	grants := syncgrantstest.New(t)
	grants.SetWritable(authproto.Permission_SyncWrite, "", false)
	f.cm.p.grants = grants.Service
	f.cm.headSync = newCountingHeadSync()
	f.cm.p.subscribeGrants()
	grants.Start(t)
	require.True(t, f.cm.p.nodeReadOnly.Load())
	return grants
}

func TestSpaceRouteIsReported(t *testing.T) {
	route := func(name string) string { return "route:" + deviceSpace + ":7:" + name }

	t.Run("unknown until the first node verdict, then none", func(t *testing.T) {
		// given
		f, rec := routeFixture(t)
		want := []string{route("unknown"), route("none")}

		// when: a fetch that finds nothing, then the node lookup fails
		f.cm.fetchDevicePeers()
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(nil)
		f.cm.setNodePeer(nil)

		// then: reported when it changes, not on every publish
		assert.Equal(t, want, rec.got())
	})
	t.Run("a device that is live during the lookup counts as the device", func(t *testing.T) {
		// given
		f, rec := routeFixture(t)
		f.connect("device")
		want := []string{route("device")}

		// when: no node verdict yet
		f.cm.fetchDevicePeers()

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("node over LAN over device, and back down as each one closes", func(t *testing.T) {
		// given
		f, rec := routeFixture(t)
		device := f.connect("device")
		lan, node := newTestPeer("lan"), newTestPeer("node")
		want := []string{
			route("device"), route("lan"), route("node"),
			route("lan"), route("device"), route("none"),
		}

		// when: they come up one after the other
		f.cm.fetchDevicePeers()
		f.cm.setLocalPeers([]peer.Peer{lan})
		f.cm.setNodePeer(node)
		// and close in the reverse order; every close is reported by the
		// connection's watcher, before any fetch replaces it
		for _, p := range []*testPeer{node, lan, device} {
			require.NoError(t, p.Close())
			f.waitFetchSignal(t)
		}

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("node served and writable is node", func(t *testing.T) {
		// given: a LAN peer and a device are live too
		f, rec := routeFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		f.cm.setLocalPeers([]peer.Peer{newTestPeer("lan")})
		want := route("node")

		// when
		f.cm.setNodePeer(newTestPeer("node"))

		// then
		got := rec.got()
		require.NotEmpty(t, got)
		assert.Equal(t, want, got[len(got)-1])
	})
	// readOnly serves a node that takes no writes of the account: the account loses
	// its grant in the receipt client, and a pass of the grants tells the provider
	readOnly := func(t *testing.T, f *deviceFixture) {
		withoutGrant(t, f)
		f.cm.setNodePeer(newTestPeer("node"))
	}
	t.Run("node read-only with a LAN peer is lan", func(t *testing.T) {
		// given: a device is live too
		f, rec := routeFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		f.cm.setLocalPeers([]peer.Peer{newTestPeer("lan")})
		want := route("lan")

		// when
		readOnly(t, f)

		// then
		got := rec.got()
		assert.Equal(t, want, got[len(got)-1])
		assert.NotContains(t, got, route("node"))
	})
	t.Run("node read-only with a live device is device", func(t *testing.T) {
		// given
		f, rec := routeFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		want := []string{route("device")}

		// when
		readOnly(t, f)

		// then: the node changes nothing about the route
		assert.Equal(t, want, rec.got())
	})
	t.Run("node read-only with neither is node_read_only", func(t *testing.T) {
		// given
		f, rec := routeFixture(t)
		// the pass of the grants publishes before the node is looked up
		want := []string{route("unknown"), route("node_read_only")}

		// when
		readOnly(t, f)

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("a read-only node that closes leaves none", func(t *testing.T) {
		// given
		f, rec := routeFixture(t)
		node := newTestPeer("node")
		withoutGrant(t, f)
		f.cm.setNodePeer(node)
		want := []string{route("unknown"), route("node_read_only"), route("none")}

		// when
		require.NoError(t, node.Close())
		f.waitFetchSignal(t)

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("the grant of the account changes the route that is reported", func(t *testing.T) {
		// given: a served node and nothing else
		f := newRoutesFixture(t, false)
		rec := &recordedStats{}
		f.cm.p.rec = rec
		f.cm.covered = true
		f.cm.managerId = 7
		f.cm.devicePeers = nil
		f.devices.mu.Lock()
		clear(f.devices.live)
		f.devices.mu.Unlock()
		f.cm.setNodePeer(newTestPeer("node"))
		want := []string{route("node"), route("node_read_only"), route("node")}

		// when
		f.refuseAccount()
		f.grants.Fire(t)
		f.allowAccount()
		f.grants.Fire(t)

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("a connection that replaces another keeps the route", func(t *testing.T) {
		// given: a LAN peer is served
		f, rec := routeFixture(t)
		old := newTestPeer("lan")
		f.cm.serveLocalPeer(old)
		want := []string{route("lan")}

		// when: its reconnect is served before the old connection closes
		f.cm.serveLocalPeer(newTestPeer("lan"))
		require.NoError(t, old.Close())
		f.waitFetchSignal(t)

		// then: the old connection's close changes nothing
		assert.Equal(t, want, rec.got())
	})
	t.Run("a manager that closes reports it, and nothing after", func(t *testing.T) {
		// given
		f, rec := routeFixture(t)
		f.peerToPeerStatus.EXPECT().UnregisterSpace(deviceSpace)
		f.cm.fetchDevicePeers()
		want := []string{route("unknown"), "closed:" + deviceSpace + ":7"}

		// when
		require.NoError(t, f.cm.Close(context.Background()))
		f.cm.setNodePeer(newTestPeer("node"))

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("the manager of a pull attempt reports nothing", func(t *testing.T) {
		// given: a manager that is not the one of an opened Space
		f, rec := routeFixture(t)
		f.cm.covered = false
		f.peerToPeerStatus.EXPECT().UnregisterSpace(deviceSpace)
		f.connect("device")

		// when
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		require.NoError(t, f.cm.Close(context.Background()))

		// then
		assert.Empty(t, rec.got())
	})
}

// openedSpaceHeadSync is the head sync of an opened Space, under the name
// the Space registers it with.
type openedSpaceHeadSync struct{ *headSyncStub }

func (openedSpaceHeadSync) Name() string { return headsync.CName }

func TestOnlyTheManagerOfAnOpenedSpaceIsCovered(t *testing.T) {
	newManager := func(t *testing.T, opened bool) *clientPeerManager {
		ctrl := gomock.NewController(t)
		conf := mock_nodeconf.NewMockService(ctrl)
		conf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
		conf.EXPECT().NodeIds(gomock.Any()).Return([]string{"nodeId"}).AnyTimes()
		store := peerstore.New()
		updater := mock_peermanager.NewMockUpdater(t)
		updater.EXPECT().Name().Return("updater").Maybe()
		a := &app.App{}
		a.Register(conf).
			Register(store).
			Register(nodestatus.NewNodeStatus()).
			Register(streamPoolStub{}).
			Register(updater).
			Register(p2pStatusStub{})
		if opened {
			a.Register(openedSpaceHeadSync{&headSyncStub{kicked: make(chan struct{}, 1)}})
		}
		require.NoError(t, store.Init(a))
		p := &provider{peerStore: store, managers: map[*clientPeerManager]struct{}{}}
		first, err := p.NewPeerManager(context.Background(), "spaceId")
		require.NoError(t, err)
		pm, err := p.NewPeerManager(context.Background(), "spaceId")
		require.NoError(t, err)
		cm := pm.(*clientPeerManager)
		require.NoError(t, cm.Init(a))
		assert.Greater(t, cm.managerId, first.(*clientPeerManager).managerId, "every manager gets a number of its own")
		return cm
	}
	t.Run("a Space that is opened has its head sync next to its peer manager", func(t *testing.T) {
		assert.True(t, newManager(t, true).covered)
	})
	t.Run("the manager a pull starts for one attempt is alone in its app", func(t *testing.T) {
		assert.False(t, newManager(t, false).covered)
	})
}

// firstFails is a sub-connection whose first request fails and whose later
// ones are answered: a device that does not have the Space yet.
type firstFails struct {
	drpc.Conn
	calls int
}

func (c *firstFails) Invoke(context.Context, string, drpc.Encoding, drpc.Message, drpc.Message) error {
	c.calls++
	if c.calls == 1 {
		return errors.New("space missing")
	}
	return nil
}

func TestEqualComparisonAfterASpacePushIsEqual(t *testing.T) {
	// given
	request := &spacesyncproto.HeadSyncRequest{SpaceId: deviceSpace}
	response := &spacesyncproto.HeadSyncResponse{Results: []*spacesyncproto.HeadSyncResult{{Hash: []byte("hash")}}}
	rec := &recordedStats{}
	device := &connPeer{testPeer: newTestPeer("device"), conn: &firstFails{}}
	counted := &countedPeer{Peer: device, spaceId: deviceSpace, stats: accountp2p.NewHeadSyncStats(), rec: rec}
	want := []string{fmt.Sprintf("round:equal:bytes=%d", request.SizeVT()+response.SizeVT())}

	// when: the root request fails, the Space is pushed, the root is asked
	// for again and is equal: no tree, and nothing below the root
	conn, err := counted.AcquireDrpcConn(context.Background())
	require.NoError(t, err)
	require.Error(t, conn.Invoke(context.Background(), headSyncRPC, nil, request, response))
	require.NoError(t, conn.Invoke(context.Background(), "/spacesync.SpaceSync/SpacePush", nil, request, response))
	require.NoError(t, conn.Invoke(context.Background(), headSyncRPC, nil, request, response))
	counted.ObserveTreesSynced(0)
	counted.ReleaseDrpcConn(context.Background(), conn)

	// then
	assert.Equal(t, want, rec.got())
}

func TestReplacementLANConnectionClosingUpdatesTheRoute(t *testing.T) {
	// given: a LAN connection is served and watched, and a second one
	// replaces it under the same peer id while the first is still open
	f, rec := routeFixture(t)
	first, second := newTestPeer("lan"), newTestPeer("lan")
	f.cm.serveLocalPeer(first)
	f.cm.serveLocalPeer(second)
	f.cm.setNodePeer(nil)
	route := func(name string) string { return "route:" + deviceSpace + ":7:" + name }
	want := []string{route("lan"), route("none")}

	// when: the replacement closes first
	require.NoError(t, second.Close())

	// then: the route follows at once, with no fetch in between
	require.Eventually(t, func() bool { return len(rec.got()) == len(want) }, 10*time.Second, time.Millisecond)
	assert.Equal(t, want, rec.got())
}

func TestUnchangedRouteIsCheckedWithoutAllocating(t *testing.T) {
	// given: a Space that only a device covers
	f, _ := routeFixture(t)
	f.connect("device")
	f.cm.fetchDevicePeers()

	// when
	allocs := testing.AllocsPerRun(100, func() {
		f.cm.Lock()
		f.cm.reportRouteLocked()
		f.cm.Unlock()
	})

	// then
	assert.Zero(t, allocs)
}
