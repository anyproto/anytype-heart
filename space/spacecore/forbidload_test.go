package spacecore

import (
	"context"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/spacepayloads"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/wallet/mock_wallet"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/mock_storage"
)

func TestForbidLoad(t *testing.T) {
	t.Run("a space forbidden to load is not loaded, and is missing to a peer", func(t *testing.T) {
		// given: a space being offloaded
		s := &service{}
		s.spaceCache = ocache.New(s.loadSpace)
		t.Cleanup(func() { _ = s.spaceCache.Close() })
		s.ForbidLoad("space1")

		// when: a sync node's request loads it
		_, err := s.Get(context.Background(), "space1")

		// then
		require.ErrorIs(t, err, ErrSpaceOffloaded)
		assert.Equal(t, rpcerr.Code(spacesyncproto.ErrSpaceMissing), rpcerr.Code(err))
		assert.Empty(t, s.getOpenedSpaceIds())
	})

	t.Run("a space allowed to load again is not forbidden", func(t *testing.T) {
		// given: a space left and then joined again
		s := &service{}
		s.ForbidLoad("space1")
		s.ForbidLoad("space2")

		// when
		s.AllowLoad("space1")

		// then
		assert.False(t, s.IsLoadForbidden("space1"))
		assert.True(t, s.IsLoadForbidden("space2"))
	})
}

func TestSpacePullOfASpaceForbiddenToLoad(t *testing.T) {
	// given: a space being offloaded, its storage still on disk
	store := mock_storage.NewMockClientStorage(t)
	store.EXPECT().SpaceExists("space1").Return(true)
	s := &service{spaceStorageProvider: store}
	s.spaceCache = ocache.New(s.loadSpace)
	t.Cleanup(func() { _ = s.spaceCache.Close() })
	s.ForbidLoad("space1")
	handler := &rpcHandler{s: s}

	// when
	resp, err := handler.SpacePull(context.Background(), &spacesyncproto.SpacePullRequest{Id: "space1"})

	// then: the peer reads it as missing
	assert.Nil(t, resp)
	assert.Equal(t, spacesyncproto.ErrSpaceMissing, err)
}

// parkedSpaceService builds a space only when released, when building is set: a peer's load that
// is still running
type parkedSpaceService struct {
	space      commonspace.Space
	oneToOneId string
	building   chan struct{}
	release    chan struct{}
}

func (p *parkedSpaceService) Init(*app.App) error { return nil }
func (p *parkedSpaceService) Name() string        { return commonspace.CName }
func (p *parkedSpaceService) DeriveSpace(context.Context, spacepayloads.SpaceDerivePayload) (string, error) {
	return "", nil
}
func (p *parkedSpaceService) DeriveId(context.Context, spacepayloads.SpaceDerivePayload) (string, error) {
	return "", nil
}
func (p *parkedSpaceService) CreateSpace(context.Context, spacepayloads.SpaceCreatePayload) (string, error) {
	return "", nil
}
func (p *parkedSpaceService) DeriveOneToOneSpace(context.Context, crypto.PrivKey, crypto.PubKey) (string, error) {
	return p.oneToOneId, nil
}
func (p *parkedSpaceService) NewSpace(context.Context, string, commonspace.Deps) (commonspace.Space, error) {
	if p.building != nil {
		close(p.building)
		<-p.release
	}
	return p.space, nil
}

func TestForbidLoadAndCloseOfASpaceStillLoading(t *testing.T) {
	// given: a sync node's request is loading the space when its offload starts
	ctrl := gomock.NewController(t)
	loaded := mock_commonspace.NewMockSpace(ctrl)
	loaded.EXPECT().Init(gomock.Any()).Return(nil)
	loaded.EXPECT().Close().Return(nil)
	spaces := &parkedSpaceService{space: loaded, building: make(chan struct{}), release: make(chan struct{})}
	s := &service{commonSpace: spaces}
	s.spaceCache = ocache.New(s.loadSpace)
	t.Cleanup(func() { _ = s.spaceCache.Close() })
	peerLoad := make(chan error, 1)
	go func() {
		_, err := s.Get(context.Background(), "space1")
		peerLoad <- err
	}()
	<-spaces.building

	// when: the offload forbids loading the space and closes it
	s.ForbidLoad("space1")

	// then: the close waits for the load to end
	waitCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err := s.CloseSpace(waitCtx, "space1")
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	closed := make(chan error, 1)
	go func() { closed <- s.CloseSpace(context.Background(), "space1") }()
	close(spaces.release)

	// then: the loaded space is closed once, and it does not load again
	require.NoError(t, <-peerLoad)
	require.NoError(t, <-closed)
	assert.Empty(t, s.getOpenedSpaceIds())
	_, err = s.Get(context.Background(), "space1")
	require.ErrorIs(t, err, ErrSpaceOffloaded)
}

func TestCreateOneToOneSpaceDeletedEarlier(t *testing.T) {
	// given: the one-to-one chat with this identity was deleted earlier in this run
	ctrl := gomock.NewController(t)
	created := mock_commonspace.NewMockSpace(ctrl)
	created.EXPECT().Init(gomock.Any()).Return(nil)
	created.EXPECT().Close().Return(nil).AnyTimes()
	myKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	_, bobKey, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	w := mock_wallet.NewMockWallet(t)
	w.EXPECT().GetAccountPrivkey().Return(myKey)
	s := &service{commonSpace: &parkedSpaceService{space: created, oneToOneId: "space1"}, wallet: w}
	s.spaceCache = ocache.New(s.loadSpace)
	t.Cleanup(func() { _ = s.spaceCache.Close() })
	s.ForbidLoad("space1")

	// when: it is created again
	got, err := s.CreateOneToOneSpace(context.Background(), bobKey)

	// then
	require.NoError(t, err)
	assert.Equal(t, created, got.Space)
	assert.False(t, s.IsLoadForbidden("space1"))
}
