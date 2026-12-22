package pubsub

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/pubsub/pubsubproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

// dialLog records the peers the pool was asked to dial.
type dialLog struct {
	mu  sync.Mutex
	ids []string
}

func (d *dialLog) add(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ids = append(d.ids, id)
}

func (d *dialLog) all() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.ids...)
}

// testNodeTypes is the network configuration: the types of each node.
type testNodeTypes map[string][]nodeconf.NodeType

func (n testNodeTypes) NodeTypes(nodeId string) []nodeconf.NodeType { return n[nodeId] }

func publishCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), publishCtxKey{}, true), time.Second)
	t.Cleanup(cancel)
	return ctx
}

func peerIdsOf(peers []peer.Peer) []string {
	ids := make([]string, 0, len(peers))
	for _, p := range peers {
		ids = append(ids, p.Id())
	}
	return ids
}

func TestSpacePeers_Grants(t *testing.T) {
	// connected serves the node and the LAN peer from the pool, without a dial
	connected := func(t *testing.T) (*service, *syncgrantstest.Fixture) {
		s, p := newPeerService(t, testDialer{dial: func(context.Context, string) (peer.Peer, error) {
			return nil, errors.New("unexpected dial")
		}})
		for _, id := range []string{"node", "lan"} {
			require.NoError(t, p.AddPeer(context.Background(), &testPoolPeer{id: id, closed: make(chan struct{})}))
		}
		grants := syncgrantstest.New(t)
		s.grants = grants.Service
		return s, grants
	}
	// cold has no connection: every peer the lookup wants is dialed
	cold := func(t *testing.T) (*service, *syncgrantstest.Fixture, *dialLog) {
		dials := &dialLog{}
		s, _ := newPeerService(t, testDialer{dial: func(_ context.Context, id string) (peer.Peer, error) {
			dials.add(id)
			return &testPoolPeer{id: id, closed: make(chan struct{})}, nil
		}})
		grants := syncgrantstest.New(t)
		s.grants = grants.Service
		return s, grants, dials
	}
	t.Run("not enforced: publish resolves the node", func(t *testing.T) {
		// given
		s, _ := connected(t)
		want := []string{"node", "lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("publish while refused resolves LAN peers only", func(t *testing.T) {
		// given
		s, grants := connected(t)
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("refused: a lookup that is no publish still returns the node", func(t *testing.T) {
		// given
		s, grants := connected(t)
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"node", "lan"}

		// when
		peers, err := s.SpacePeers(context.Background(), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("refused in another space only: publish resolves the node", func(t *testing.T) {
		// given
		s, grants := connected(t)
		grants.SetWritable(authproto.Permission_SyncWrite, "otherSpace", false)
		grants.SetWritable(authproto.Permission_FileWrite, testSpaceId, false)
		want := []string{"node", "lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("publish while refused, nothing connected: the node is not dialed", func(t *testing.T) {
		// given
		s, grants, dials := cold(t)
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
		assert.Equal(t, want, dials.all())
	})
	t.Run("publish while refused: a node that is also listed as a local peer is left out", func(t *testing.T) {
		// given
		s, grants := connected(t)
		s.peerStore = testPeerStore{nodes: []string{"node"}, locals: []string{"node", "lan"}}
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("publish while refused, nothing connected: a node listed as a local peer is not dialed", func(t *testing.T) {
		// given
		s, grants, dials := cold(t)
		s.peerStore = testPeerStore{nodes: []string{"node"}, locals: []string{"node", "lan"}}
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
		assert.Equal(t, want, dials.all())
	})
	t.Run("publish while refused: a tree node kept as a local peer after the space moved to another node is left out", func(t *testing.T) {
		// given: the node is no longer among the responsible ones
		s, grants := connected(t)
		s.peerStore = testPeerStore{nodes: []string{"node2"}, locals: []string{"node", "lan"}}
		s.nodeTypes = testNodeTypes{"node": {nodeconf.NodeTypeTree}, "node2": {nodeconf.NodeTypeTree}}
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("publish while refused, nothing connected: such a node is not dialed", func(t *testing.T) {
		// given
		s, grants, dials := cold(t)
		s.peerStore = testPeerStore{nodes: []string{"node2"}, locals: []string{"node", "lan"}}
		s.nodeTypes = testNodeTypes{"node": {nodeconf.NodeTypeTree}, "node2": {nodeconf.NodeTypeTree}}
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
		assert.Equal(t, want, dials.all())
	})
	t.Run("publish while refused: a local peer that is a node of another type stays", func(t *testing.T) {
		// given
		s, grants := connected(t)
		s.nodeTypes = testNodeTypes{"node": {nodeconf.NodeTypeTree}, "lan": {nodeconf.NodeTypeFile}}
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
		want := []string{"lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("not enforced: a tree node kept as a local peer is a candidate as before", func(t *testing.T) {
		// given
		s, _ := connected(t)
		s.peerStore = testPeerStore{nodes: []string{"node2"}, locals: []string{"node", "lan"}}
		s.nodeTypes = testNodeTypes{"node": {nodeconf.NodeTypeTree}, "node2": {nodeconf.NodeTypeTree}}
		want := []string{"node", "lan"}

		// when
		peers, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, peerIdsOf(peers))
	})
	t.Run("publish while refused, no LAN peer: nobody to publish to", func(t *testing.T) {
		// given
		s, grants, dials := cold(t)
		s.peerStore = testPeerStore{nodes: []string{"node"}}
		grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)

		// when
		_, err := s.SpacePeers(publishCtx(t), testSpaceId)

		// then
		require.ErrorContains(t, err, "no pubsub peers")
		assert.Empty(t, dials.all())
	})
}

// namedNodeTypes is a component with the name of the network configuration.
type namedNodeTypes struct{ testNodeTypes }

func (namedNodeTypes) Init(*app.App) error { return nil }
func (namedNodeTypes) Name() string        { return nodeconf.CName }

func TestNodeTypesFromApp(t *testing.T) {
	t.Run("the network configuration of the app tells the tree nodes", func(t *testing.T) {
		// given
		a := new(app.App)
		a.Register(namedNodeTypes{testNodeTypes{"node": {nodeconf.NodeTypeTree}}})
		s := New().(*service)
		t.Cleanup(func() { require.NoError(t, s.Close(context.Background())) })

		// when
		s.nodeTypes = nodeTypesFromApp(a)

		// then
		assert.True(t, s.isTreeNode("node"))
		assert.False(t, s.isTreeNode("lan"))
	})
	t.Run("an app without it knows no tree node", func(t *testing.T) {
		// given
		s := New().(*service)
		t.Cleanup(func() { require.NoError(t, s.Close(context.Background())) })

		// when
		s.nodeTypes = nodeTypesFromApp(new(app.App))

		// then
		assert.Nil(t, s.nodeTypes)
		assert.False(t, s.isTreeNode("node"))
	})
}

func TestPublish_Grants(t *testing.T) {
	t.Run("the engine gets the publish context, which ends with the service", func(t *testing.T) {
		// given
		fx := newFixture(t)
		var got context.Context
		fx.engine.publish = func(ctx context.Context, _, _ string, _ []byte) error {
			got = ctx
			return nil
		}

		// when
		require.NoError(t, fx.Publish(context.Background(), testSpaceId, "typing/obj1", []byte("x")))

		// then
		require.NotNil(t, got)
		assert.Equal(t, true, got.Value(publishCtxKey{}))
		require.NoError(t, got.Err())
		require.NoError(t, fx.Close(context.Background()))
		assert.ErrorIs(t, got.Err(), context.Canceled)
	})
}

func TestOnStatus_Grants(t *testing.T) {
	for _, mode := range []struct {
		name    string
		refused bool
	}{
		{"the space is writable so far", false},
		{"the space is refused already", true},
	} {
		t.Run("a GrantRequired status is passed to the client: "+mode.name, func(t *testing.T) {
			// given
			fx := newFixture(t)
			grants := syncgrantstest.New(t)
			fx.grants = grants.Service
			if mode.refused {
				grants.SetWritable(authproto.Permission_SyncWrite, "s", false)
			}
			grants.Client.EXPECT().WriteDenied("node1", authproto.Permission_SyncWrite, "s").Times(1)

			// when
			fx.onStatus("node1", &pubsubproto.Status{SpaceId: "s", Code: pubsubproto.ErrCodes_GrantRequired})
		})
	}
	t.Run("another status is not", func(t *testing.T) {
		// given: no WriteDenied is expected
		fx := newFixture(t)
		grants := syncgrantstest.New(t)
		fx.grants = grants.Service

		// when
		fx.onStatus("node1", &pubsubproto.Status{SpaceId: "s", Code: pubsubproto.ErrCodes_NotAMember})
		fx.onStatus("node1", &pubsubproto.Status{SpaceId: "s"})
	})
	t.Run("a service built without syncgrants takes a status", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when / then: no panic
		fx.onStatus("node1", &pubsubproto.Status{SpaceId: "s", Code: pubsubproto.ErrCodes_GrantRequired})
	})
}
