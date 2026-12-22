package treemanager

import (
	"context"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/objecttreebuilder/mock_objecttreebuilder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

const (
	testTechSpaceId     = "techSpaceId"
	testAccountObjectId = "accountObjectId"
)

// startingService is a space service whose account is not ready: Get waits
// until its context ends, as it does while a start waits for the account
// Object.
type startingService struct {
	space.Service
	starting clientspace.Space
}

func (s *startingService) Get(ctx context.Context, _ string) (clientspace.Space, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *startingService) StartingTechSpace(spaceId, objectId string) (clientspace.Space, bool) {
	if spaceId != testTechSpaceId || objectId != testAccountObjectId || s.starting == nil {
		return nil, false
	}
	return s.starting, true
}

type fixture struct {
	*treeManager
	techSpace *mock_clientspace.MockSpace
}

func newFixture(t *testing.T) *fixture {
	techSpace := mock_clientspace.NewMockSpace(t)
	m := newTreeManager(nil)
	m.spaceService = &startingService{starting: techSpace}
	return &fixture{treeManager: m, techSpace: techSpace}
}

func TestGetTreeWhileTheAccountIsNotReady(t *testing.T) {
	t.Run("the account object is reached without waiting for the account to be ready", func(t *testing.T) {
		// given: a start waits for the account Object, whose changes tree
		// sync is about to apply
		fx := newFixture(t)
		accountObject := smarttest.New(testAccountObjectId)
		fx.techSpace.EXPECT().GetObject(mock.Anything, testAccountObjectId).Return(accountObject, nil)
		want := accountObject.Tree()

		// when: asked the way tree sync asks, without a deadline
		got, err := fx.GetTree(context.Background(), testTechSpaceId, testAccountObjectId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("every other tree of the tech space waits for the account", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		// when
		_, err := fx.GetTree(ctx, testTechSpaceId, "spaceViewId")

		// then
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

// loadedService is a space service that has the space.
type loadedService struct {
	space.Service
	spc clientspace.Space
}

func (s *loadedService) Get(context.Context, string) (clientspace.Space, error) {
	return s.spc, nil
}

func TestValidateAndPutTree(t *testing.T) {
	t.Run("a tree from a peer is stored whatever the write gate of the space says", func(t *testing.T) {
		// given: a space that takes no question about its write gate
		spc := mock_clientspace.NewMockSpace(t)
		builder := mock_objecttreebuilder.NewMockTreeBuilder(gomock.NewController(t))
		spc.EXPECT().TreeBuilder().Return(builder)
		payload := treestorage.TreeStorageCreatePayload{RootRawChange: &treechangeproto.RawTreeChangeWithId{Id: "tree1"}}
		builder.EXPECT().PutTree(gomock.Any(), payload, nil).Return(nil, nil)
		m := newTreeManager(nil)
		m.spaceService = &loadedService{spc: spc}

		// when
		err := m.ValidateAndPutTree(context.Background(), "space1", payload)

		// then
		require.NoError(t, err)
	})
}
