package filestorage

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/event/mock_event"
)

func TestBlockGetHandler(t *testing.T) {
	sender := mock_event.NewMockSender(t)
	sender.EXPECT().Broadcast(mock.Anything).Return().Maybe()
	store, err := newFlatStore(t.TempDir(), sender, 0)
	require.NoError(t, err)
	handler := &rpcHandler{store: store}
	held := generateTestBlocks(2)
	require.NoError(t, store.Add(context.Background(), held[:1]))

	t.Run("a held block is served", func(t *testing.T) {
		// given
		want := held[0].RawData()

		// when
		resp, err := handler.BlockGet(context.Background(), &fileproto.BlockGetRequest{SpaceId: "space", Cid: held[0].Cid().Bytes()})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, resp.Data)
	})
	t.Run("a missing block is answered as not found", func(t *testing.T) {
		// when
		_, err := handler.BlockGet(context.Background(), &fileproto.BlockGetRequest{SpaceId: "space", Cid: held[1].Cid().Bytes()})

		// then
		require.ErrorIs(t, err, fileprotoerr.ErrCIDNotFound)
	})
}

func TestFileHandlerBeforeTheStoreIsOpen(t *testing.T) {
	// given: the handler is registered, the store is not open yet
	handler := &rpcHandler{}
	held := generateTestBlocks(1)

	// when
	_, getErr := handler.BlockGet(context.Background(), &fileproto.BlockGetRequest{SpaceId: "space", Cid: held[0].Cid().Bytes()})
	_, checkErr := handler.BlocksCheck(context.Background(), &fileproto.BlocksCheckRequest{SpaceId: "space", Cids: [][]byte{held[0].Cid().Bytes()}})

	// then: an error, not a nil store
	require.ErrorIs(t, getErr, errFileStoreNotReady)
	require.ErrorIs(t, checkErr, errFileStoreNotReady)
}
