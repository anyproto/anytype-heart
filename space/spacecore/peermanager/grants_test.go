package peermanager

import (
	"context"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

const (
	grantsNode = "treeNode"
	grantsLan  = "lanPeer"
)

type grantsFixture struct {
	*deviceFixture
	grants *syncgrantstest.Fixture
}

// newGrantsFixture serves the node and one LAN peer of deviceSpace, with the real
// syncgrants service on the provider.
func newGrantsFixture(t *testing.T) *grantsFixture {
	f := &grantsFixture{deviceFixture: newDeviceFixture(t), grants: syncgrantstest.New(t)}
	f.cm.p.grants = f.grants.Service
	f.cm.p.nodeConf = f.conf
	f.conf.EXPECT().NodeTypes(gomock.Any()).DoAndReturn(func(peerId string) []nodeconf.NodeType {
		if peerId == grantsNode {
			return []nodeconf.NodeType{nodeconf.NodeTypeTree}
		}
		return nil
	}).AnyTimes()
	f.cm.setNodePeer(newTestPeer(grantsNode))
	f.store.UpdateLocalPeer(grantsLan, []string{deviceSpace})
	f.cm.serveLocalPeer(newTestPeer(grantsLan))
	f.streams.reset()
	return f
}

func (f *grantsFixture) refuse() {
	f.grants.SetWritable(authproto.Permission_SyncWrite, deviceSpace, false)
}

func headUpdateOf(spaceId string) *objectmessages.HeadUpdate {
	return &objectmessages.HeadUpdate{Meta: objectmessages.ObjectMeta{SpaceId: spaceId, ObjectId: "object1"}}
}

func TestClientPeerManager_HeadUpdatesAndGrants(t *testing.T) {
	t.Run("not enforced: a head update is broadcast to the node", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		want := [][]string{{grantsNode, grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused: a space head update is broadcast to LAN peers and not to the node", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		want := [][]string{{grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused, the node is the only peer: the broadcast goes to nobody and does not wait", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		f.store.RemoveLocalPeer(grantsLan)
		f.cm.Lock()
		f.cm.localPeers = nil
		f.cm.publishLocked()
		f.cm.Unlock()
		f.streams.reset()
		want := [][]string{{}}
		started := time.Now()

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
		assert.Less(t, time.Since(started), broadcastPeerFindDeadline/2)
	})
	t.Run("refused: a subscription message still goes to the node", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		want := [][]string{{grantsNode, grantsLan}, {grantsNode, grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, f.cm.keepAliveMessage))
		f.cm.KeepAlive(ctx)

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused in another space only: the head update goes to the node", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.grants.SetWritable(authproto.Permission_SyncWrite, "otherSpace", false)
		f.grants.SetWritable(authproto.Permission_FileWrite, deviceSpace, false)
		want := [][]string{{grantsNode, grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused: a head update without a space is not withheld", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		want := [][]string{{grantsNode, grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf("")))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused: SendMessage of a head update to the node is dropped", func(t *testing.T) {
		// given: the pool is not asked for the peer
		f := newGrantsFixture(t)
		f.refuse()

		// when
		err := f.cm.SendMessage(ctx, grantsNode, headUpdateOf(deviceSpace))

		// then
		require.NoError(t, err)
		assert.Empty(t, f.streams.sent)
	})
	t.Run("refused: SendMessage of a head update to a LAN peer is sent", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		f.pool.EXPECT().Get(gomock.Any(), grantsLan).Return(newTestPeer(grantsLan), nil)
		want := [][]string{{grantsLan}}

		// when
		require.NoError(t, f.cm.SendMessage(ctx, grantsLan, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused: SendMessage of another message to the node is sent", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		f.pool.EXPECT().Get(gomock.Any(), grantsNode).Return(newTestPeer(grantsNode), nil)
		want := [][]string{{grantsNode}}

		// when
		require.NoError(t, f.cm.SendMessage(ctx, grantsNode, f.cm.keepAliveMessage))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("not enforced: SendMessage of a head update to the node is sent", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.pool.EXPECT().Get(gomock.Any(), grantsNode).Return(newTestPeer(grantsNode), nil)
		want := [][]string{{grantsNode}}

		// when
		require.NoError(t, f.cm.SendMessage(ctx, grantsNode, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused: lease holders still get the head update", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		f.connect("asked")
		f.cm.p.RecordDeviceAsk("asked", []string{deviceSpace})
		f.streams.reset()
		want := [][]string{{grantsLan}, {"asked"}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused: a tree node that is no longer among the responsible ids is still left out", func(t *testing.T) {
		// given: the cached responsible ids name another node
		f := newGrantsFixture(t)
		f.refuse()
		require.NotContains(t, f.cm.getNodeIds(), grantsNode)
		want := [][]string{{grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("refused, a provider without the network configuration: the responsible ids tell the node", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.refuse()
		f.cm.p.nodeConf = nil
		f.cm.setNodePeer(newTestPeer(f.cm.getNodeIds()[0]))
		f.streams.reset()
		want := [][]string{{grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("a provider without syncgrants withholds nothing", func(t *testing.T) {
		// given
		f := newGrantsFixture(t)
		f.cm.p.grants = nil
		want := [][]string{{grantsNode, grantsLan}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(ctx, headUpdateOf(deviceSpace)))

		// then
		assert.Equal(t, want, f.streams.sent)
		var none *provider
		assert.True(t, none.canWrite(authproto.Permission_SyncWrite, deviceSpace))
	})
}

var ctx = context.Background()
