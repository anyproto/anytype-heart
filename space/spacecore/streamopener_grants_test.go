package spacecore

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

// writeDeniedNotice is the notice of a node as the stream delivers it.
func writeDeniedNotice(t *testing.T, spaceId string, perm authproto.Permission) *objectmessages.HeadUpdate {
	notice := &objectmessages.HeadUpdate{}
	require.NoError(t, notice.SetProtoMessage(spacesyncproto.NewWriteDenied(spaceId, perm)))
	return notice
}

func TestWriteDeniedNotice(t *testing.T) {
	newFixture := func(t *testing.T) (*streamOpenerFixture, *syncgrantstest.Fixture) {
		fx := newStreamOpenerFixture(t, nil)
		grants := syncgrantstest.New(t)
		fx.grants = grants.Service
		return fx, grants
	}
	for _, mode := range []struct {
		name    string
		refused bool
	}{
		{"the space is writable so far", false},
		{"the space is refused already", true},
	} {
		t.Run("a write-denied notice is passed to the client and is not read as a subscription: "+mode.name, func(t *testing.T) {
			// given
			fx, grants := newFixture(t)
			if mode.refused {
				grants.SetWritable(authproto.Permission_SyncWrite, "space1", false)
			}
			grants.Client.EXPECT().WriteDenied("peer1", authproto.Permission_SyncWrite, "space1").Times(1)

			// when
			err := fx.HandleMessage(lanCtx(), "peer1", writeDeniedNotice(t, "space1", authproto.Permission_SyncWrite))

			// then
			require.NoError(t, err)
			assert.Empty(t, fx.tags.added)
			assert.Empty(t, fx.tags.removed)
			assert.Empty(t, fx.leases.calls)
		})
	}
	t.Run("a notice that also carries a subscription tags nothing", func(t *testing.T) {
		// given
		fx, grants := newFixture(t)
		grants.Client.EXPECT().WriteDenied("peer1", authproto.Permission_SyncWrite, "space1").Times(1)
		payload, err := (&spacesyncproto.SpaceSubscription{SpaceIds: []string{"s1"}, Action: spacesyncproto.SpaceSubscriptionAction_Subscribe}).MarshalVT()
		require.NoError(t, err)
		msg := spacesyncproto.NewWriteDenied("space1", authproto.Permission_SyncWrite)
		msg.Payload = payload
		notice := &objectmessages.HeadUpdate{}
		require.NoError(t, notice.SetProtoMessage(msg))

		// when
		err = fx.HandleMessage(lanCtx(), "peer1", notice)

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.tags.added)
	})
	t.Run("the permission of the notice is passed on", func(t *testing.T) {
		// given
		fx, grants := newFixture(t)
		grants.Client.EXPECT().WriteDenied("peer1", authproto.Permission_FileWrite, "space1").Times(1)

		// when
		err := fx.HandleMessage(lanCtx(), "peer1", writeDeniedNotice(t, "space1", authproto.Permission_FileWrite))

		// then
		require.NoError(t, err)
	})
	t.Run("an unspecified permission counts as SyncWrite", func(t *testing.T) {
		// given
		fx, grants := newFixture(t)
		grants.Client.EXPECT().WriteDenied("peer1", authproto.Permission_SyncWrite, "space1").Times(1)

		// when
		err := fx.HandleMessage(lanCtx(), "peer1", writeDeniedNotice(t, "space1", authproto.Permission_PermUnspecified))

		// then
		require.NoError(t, err)
	})
	t.Run("an empty peer id is taken from the context", func(t *testing.T) {
		// given
		fx, grants := newFixture(t)
		grants.Client.EXPECT().WriteDenied("peerOfTheStream", authproto.Permission_SyncWrite, "space1").Times(1)
		peerCtx := peer.CtxWithPeerId(context.Background(), "peerOfTheStream")

		// when
		err := fx.HandleMessage(peerCtx, "", writeDeniedNotice(t, "space1", authproto.Permission_SyncWrite))

		// then
		require.NoError(t, err)
	})
	t.Run("a given peer id is not replaced by the one of the context", func(t *testing.T) {
		// given
		fx, grants := newFixture(t)
		grants.Client.EXPECT().WriteDenied("peer1", authproto.Permission_SyncWrite, "space1").Times(1)
		peerCtx := peer.CtxWithPeerId(context.Background(), "peerOfTheStream")

		// when
		err := fx.HandleMessage(peerCtx, "peer1", writeDeniedNotice(t, "space1", authproto.Permission_SyncWrite))

		// then
		require.NoError(t, err)
	})
	t.Run("a notice from an own device over iroh is no lease", func(t *testing.T) {
		// given
		fx, grants := newFixture(t)
		grants.Client.EXPECT().WriteDenied("device", authproto.Permission_SyncWrite, "space1").Times(1)

		// when
		err := fx.HandleMessage(irohCtx(), "device", writeDeniedNotice(t, "space1", authproto.Permission_SyncWrite))

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.leases.calls)
	})
	t.Run("a subscription is still read as one", func(t *testing.T) {
		// given: no WriteDenied is expected
		fx, _ := newFixture(t)
		want := [][]string{{"s1"}}

		// when
		err := fx.HandleMessage(lanCtx(), "lan", subscriptionMessage(t, spacesyncproto.SpaceSubscriptionAction_Subscribe, "s1"))

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.tags.added)
	})
	t.Run("without syncgrants a notice is dropped, not read as a subscription", func(t *testing.T) {
		// given
		fx := newStreamOpenerFixture(t, nil)

		// when
		err := fx.HandleMessage(lanCtx(), "peer1", writeDeniedNotice(t, "space1", authproto.Permission_SyncWrite))

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.tags.added)
		assert.Empty(t, fx.tags.removed)
	})
}
