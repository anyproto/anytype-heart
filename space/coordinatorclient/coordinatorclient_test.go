package coordinatorclient

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	anycoordinatorclient "github.com/anyproto/any-sync/coordinator/coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient/mock_coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/util/crypto"
	blocks "github.com/ipfs/go-block-format"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/space/deletioncontroller"
)

const spaceId = "space1"

var ctx = context.Background()

// updatedStatus is the deletion controller as far as the wrapper uses it.
type updatedStatus struct {
	deletioncontroller.DeletionController
	calls int
}

func (u *updatedStatus) UpdateCoordinatorStatus() { u.calls++ }

type fixture struct {
	*coordinatorClient
	grants  *syncgrantstest.Fixture
	inner   *mock_coordinatorclient.MockCoordinatorClient
	invite  crypto.PubKey
	block   blocks.Block
	updated *updatedStatus
}

func newFixture(t *testing.T) *fixture {
	_, invite, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	fx := &fixture{
		grants:  syncgrantstest.New(t),
		inner:   mock_coordinatorclient.NewMockCoordinatorClient(gomock.NewController(t)),
		invite:  invite,
		block:   blocks.NewBlock([]byte("invite")),
		updated: &updatedStatus{},
	}
	fx.coordinatorClient = &coordinatorClient{
		limiter:           make(chan struct{}, 1),
		CoordinatorClient: fx.inner,
		grants:            fx.grants,
	}
	return fx
}

func TestCoordinatorClient_Gated(t *testing.T) {
	t.Run("not enforced: both calls reach the coordinator", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.inner.EXPECT().SpaceMakeShareable(gomock.Any(), spaceId).Return(nil)
		fx.inner.EXPECT().AclUploadInvite(gomock.Any(), spaceId, fx.invite, fx.block).Return(nil)

		// when, then
		require.NoError(t, fx.SpaceMakeShareable(ctx, spaceId))
		require.NoError(t, fx.AclUploadInvite(ctx, spaceId, fx.invite, fx.block))
	})
	t.Run("refused: SpaceMakeShareable and AclUploadInvite do not reach the coordinator", func(t *testing.T) {
		// given: the coordinator expects no call
		fx := newFixture(t)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)

		// when, then
		require.ErrorIs(t, fx.SpaceMakeShareable(ctx, spaceId), auth.ErrGrantRequired)
		require.ErrorIs(t, fx.AclUploadInvite(ctx, spaceId, fx.invite, fx.block), auth.ErrGrantRequired)
	})
	t.Run("the coordinator denies: the receipt is refreshed and the denial returns", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.inner.EXPECT().SpaceMakeShareable(gomock.Any(), spaceId).Return(auth.ErrGrantRequired)
		fx.grants.Client.EXPECT().Refresh()

		// when
		err := fx.SpaceMakeShareable(ctx, spaceId)

		// then
		require.ErrorIs(t, err, auth.ErrGrantRequired)
	})
	t.Run("the coordinator denies the invite: the same", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.inner.EXPECT().AclUploadInvite(gomock.Any(), spaceId, fx.invite, fx.block).Return(auth.ErrGrantRequired)
		fx.grants.Client.EXPECT().Refresh()

		// when
		err := fx.AclUploadInvite(ctx, spaceId, fx.invite, fx.block)

		// then
		require.ErrorIs(t, err, auth.ErrGrantRequired)
	})
	t.Run("another error of the coordinator refreshes nothing", func(t *testing.T) {
		// given: Refresh has no expectation
		fx := newFixture(t)
		coordErr := errors.New("the coordinator is busy")
		fx.inner.EXPECT().SpaceMakeShareable(gomock.Any(), spaceId).Return(coordErr)

		// when
		err := fx.SpaceMakeShareable(ctx, spaceId)

		// then
		require.ErrorIs(t, err, coordErr)
	})
	t.Run("SpaceSign is not gated", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, "", false)
		fx.delController = fx.updated
		payload := anycoordinatorclient.SpaceSignPayload{SpaceId: spaceId}
		want := &coordinatorproto.SpaceReceiptWithSignature{Signature: []byte("signed")}
		fx.inner.EXPECT().SpaceSign(gomock.Any(), payload).Return(want, nil)

		// when
		got, err := fx.SpaceSign(ctx, payload)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, 1, fx.updated.calls)
	})
}
