package rpcstore

import (
	"errors"
	"sync"
	"testing"

	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

// deniedWrite is one report of a refused file write to the receipt client.
type deniedWrite struct {
	perm    authproto.Permission
	spaceId string
}

type grantsFixture struct {
	*fixture
	mu      sync.Mutex
	denied  []deniedWrite
	peerIds []string
	// nodePeerId is the one file node the pool has a peer for
	nodePeerId string
	grants     *syncgrantstest.Fixture
}

// newGrantsFixture is a store whose service found the grants; every report of a
// denied write is recorded.
func newGrantsFixture(t *testing.T) *grantsFixture {
	grants := syncgrantstest.New(t)
	fx := &grantsFixture{grants: grants}
	grants.Client.EXPECT().WriteDenied(gomock.Any(), gomock.Any(), gomock.Any()).
		Do(func(peerId string, perm authproto.Permission, spaceId string) {
			fx.mu.Lock()
			defer fx.mu.Unlock()
			fx.peerIds = append(fx.peerIds, peerId)
			fx.denied = append(fx.denied, deniedWrite{perm: perm, spaceId: spaceId})
		}).AnyTimes()
	fx.fixture = newFixture(t, withGrants(grants))
	t.Cleanup(func() { fx.Finish(t) })
	fx.nodePeerId = fx.useNodePeer(t)
	return fx
}

// useNodePeer gives the pool one real peer for a file node whose id is not the first.
// rpctest's pool otherwise dials a fresh, untracked peer on every call for an unknown
// id, always under the first of the ids, and never closes it. With the peer registered
// every node call goes through it, and it is closed with the test.
func (fx *fixture) useNodePeer(t *testing.T) (peerId string) {
	peerId = fx.filePeers[deniedNodeIndex]
	p, err := fx.rserv.Dial(peerId)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	require.NoError(t, fx.store.pool.AddPeer(ctx, p))
	return peerId
}

// deniedNodeIndex is the place of the node the store is given, among the file peers.
const deniedNodeIndex = 5

func (fx *grantsFixture) reports() (denied []deniedWrite, peerIds []string) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.denied, fx.peerIds
}

func TestStore_DeniedWrites(t *testing.T) {
	block := blocks.NewBlock([]byte{'1'})
	t.Run("a denied bind is reported with the node's peer id and returned", func(t *testing.T) {
		// given
		fx := newGrantsFixture(t)
		fx.serv.answerWith(auth.ErrGrantRequired, nil)
		want := []deniedWrite{{perm: authproto.Permission_FileWrite, spaceId: "space1"}}

		// when
		err := fx.BindCids(ctx, "space1", "file1", []cid.Cid{block.Cid()})

		// then
		require.Error(t, err)
		assert.True(t, syncgrants.IsDenied(err))
		denied, peerIds := fx.reports()
		assert.Equal(t, want, denied)
		assert.Equal(t, []string{fx.nodePeerId}, peerIds)
		assert.NotEqual(t, fx.filePeers[0], fx.nodePeerId)
	})
	t.Run("a denied block push is reported and returned", func(t *testing.T) {
		// given
		fx := newGrantsFixture(t)
		fx.serv.answerWith(auth.ErrGrantRequired, nil)
		want := []deniedWrite{{perm: authproto.Permission_FileWrite, spaceId: "space1"}}

		// when
		err := fx.AddToFile(ctx, "space1", "file1", []blocks.Block{block})

		// then
		assert.True(t, syncgrants.IsDenied(err))
		denied, peerIds := fx.reports()
		assert.Equal(t, want, denied)
		assert.Equal(t, []string{fx.nodePeerId}, peerIds)
	})
	t.Run("a denied batch is reported once per space of the batch", func(t *testing.T) {
		// given: three files in two spaces
		fx := newGrantsFixture(t)
		fx.serv.answerWith(auth.ErrGrantRequired, nil)
		fileBlocks := []*fileproto.Block{{Cid: block.Cid().Bytes(), Data: block.RawData()}}
		req := &fileproto.BlockPushManyRequest{FileBlocks: []*fileproto.FileBlocks{
			{SpaceId: "space1", FileId: "file1", Blocks: fileBlocks},
			{SpaceId: "space2", FileId: "file2", Blocks: fileBlocks},
			{SpaceId: "space1", FileId: "file3", Blocks: fileBlocks},
		}}
		want := []deniedWrite{
			{perm: authproto.Permission_FileWrite, spaceId: "space1"},
			{perm: authproto.Permission_FileWrite, spaceId: "space2"},
		}

		// when
		err := fx.AddToFileMany(ctx, req)

		// then
		assert.True(t, syncgrants.IsDenied(err))
		denied, peerIds := fx.reports()
		assert.Equal(t, want, denied)
		assert.Equal(t, []string{fx.nodePeerId, fx.nodePeerId}, peerIds)
	})
	t.Run("another error is not reported", func(t *testing.T) {
		// given
		fx := newGrantsFixture(t)
		fx.serv.answerWith(fileprotoerr.ErrSpaceLimitExceeded, nil)

		// when
		err := fx.BindCids(ctx, "space1", "file1", []cid.Cid{block.Cid()})

		// then
		require.ErrorIs(t, err, fileprotoerr.ErrSpaceLimitExceeded)
		denied, _ := fx.reports()
		assert.Empty(t, denied)
	})
	t.Run("a write that succeeds is not reported", func(t *testing.T) {
		// given
		fx := newGrantsFixture(t)

		// when
		err := fx.BindCids(ctx, "space1", "file1", []cid.Cid{block.Cid()})

		// then
		require.NoError(t, err)
		denied, _ := fx.reports()
		assert.Empty(t, denied)
	})
	t.Run("reads are never reported", func(t *testing.T) {
		// given: a node that answers a read with the grant error
		fx := newGrantsFixture(t)
		fx.serv.answerWith(nil, auth.ErrGrantRequired)

		// when
		_, err := fx.CheckAvailability(ctx, "space1", []cid.Cid{block.Cid()})

		// then
		require.Error(t, err)
		denied, _ := fx.reports()
		assert.Empty(t, denied)
	})
	t.Run("a file deletion is never reported", func(t *testing.T) {
		// given
		fx := newGrantsFixture(t)
		fx.serv.mu.Lock()
		fx.serv.deleteErr = auth.ErrGrantRequired
		fx.serv.mu.Unlock()

		// when
		err := fx.DeleteFiles(ctx, "space1", "file1")

		// then
		require.Error(t, err)
		denied, _ := fx.reports()
		assert.Empty(t, denied)
	})
	t.Run("the client knows the space is refused: reads and a deletion still reach the node, and nothing is reported", func(t *testing.T) {
		// given: the store gates nothing itself; a file the node took earlier
		fx := newGrantsFixture(t)
		require.NoError(t, fx.AddToFile(ctx, "space1", "file1", []blocks.Block{block}))
		fx.grants.SetWritable(authproto.Permission_FileWrite, "space1", false)
		fx.grants.SetWritable(authproto.Permission_FileWrite, "", false)

		// when
		availability, checkErr := fx.CheckAvailability(ctx, "space1", []cid.Cid{block.Cid()})
		got, getErr := fx.Get(ctx, block.Cid())
		deleteErr := fx.DeleteFiles(ctx, "space1", "file1")

		// then
		require.NoError(t, checkErr)
		require.Len(t, availability, 1)
		assert.Equal(t, fileproto.AvailabilityStatus_Exists, availability[0].Status)
		require.NoError(t, getErr)
		assert.Equal(t, block.RawData(), got.RawData())
		require.NoError(t, deleteErr)
		fx.serv.mu.Lock()
		assert.Empty(t, fx.serv.files)
		fx.serv.mu.Unlock()
		denied, _ := fx.reports()
		assert.Empty(t, denied)
	})
	t.Run("without the grants a denied write is returned as it is", func(t *testing.T) {
		// given: an app without the component
		fx := newFixture(t)
		defer fx.Finish(t)
		fx.useNodePeer(t)
		fx.serv.answerWith(auth.ErrGrantRequired, nil)

		// when
		err := fx.BindCids(ctx, "space1", "file1", []cid.Cid{block.Cid()})

		// then
		assert.True(t, errors.Is(err, auth.ErrGrantRequired))
	})
}
