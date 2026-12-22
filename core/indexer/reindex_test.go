package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-store/v2/anyenc"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage/mock_headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage/mock_statestorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/block/editor"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/storestate"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache/mock_objectcache"
	"github.com/anyproto/anytype-heart/core/block/source"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/pkg/lib/threads"
	"github.com/anyproto/anytype-heart/space/clientspace"
	mock_space "github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/anystorage/mock_anystorage"
)

func TestReindexMarketplaceSpace(t *testing.T) {
	spaceId := addr.AnytypeMarketplaceWorkspace
	getMockSpace := func(fx *fixture) *clientspace.VirtualSpace {
		virtualSpace := clientspace.NewVirtualSpace(spaceId, clientspace.VirtualSpaceDeps{
			Indexer: fx,
		})
		mockCache := mock_objectcache.NewMockCache(t)
		smartTest := smarttest.New(addr.MissingObject)
		smartTest.SetSpace(virtualSpace)

		smartTest.SetType(coresb.SmartBlockTypePage)
		smartTest.SetSpaceId("spaceId")
		mockCache.EXPECT().GetObject(context.Background(), addr.MissingObject).Return(editor.NewMissingObject(smartTest), nil)
		mockCache.EXPECT().GetObject(context.Background(), addr.AnytypeProfileId).Return(smartTest, nil)
		virtualSpace.Cache = mockCache

		return virtualSpace
	}

	t.Run("reindex missing object", func(t *testing.T) {
		// given
		indexerFx := newFixture(t)
		checksums := indexerFx.getLatestChecksums(true)
		err := indexerFx.store.SaveChecksums(spaceId, &checksums)
		assert.Nil(t, err)

		virtualSpace := getMockSpace(indexerFx)

		// when
		err = indexerFx.ReindexMarketplaceSpace(virtualSpace)

		// then
		details, err := indexerFx.store.SpaceIndex("space1").GetDetails(addr.MissingObject)
		assert.Nil(t, err)
		assert.NotNil(t, details)
	})

	t.Run("do not reindex links in marketplace", func(t *testing.T) {
		// given
		fx := newFixture(t)

		store := fx.store.SpaceIndex("space1")

		favs := []string{"fav1", "fav2"}
		trash := []string{"trash1", "trash2"}
		err := store.UpdateObjectLinks(ctx, "home", favs)
		require.NoError(t, err)
		err = store.UpdateObjectLinks(ctx, "bin", trash)
		require.NoError(t, err)

		homeLinks, err := store.GetOutboundLinksById("home")
		require.Equal(t, favs, homeLinks)

		archiveLinks, err := store.GetOutboundLinksById("bin")
		require.Equal(t, trash, archiveLinks)

		checksums := fx.getLatestChecksums(true)
		checksums.LinksErase = checksums.LinksErase - 1

		err = fx.objectStore.SaveChecksums(spaceId, &checksums)
		require.NoError(t, err)

		// when
		err = fx.ReindexMarketplaceSpace(getMockSpace(fx))
		assert.NoError(t, err)

		// then
		homeLinks, err = store.GetOutboundLinksById("home")
		assert.NoError(t, err)
		assert.Equal(t, favs, homeLinks)

		archiveLinks, err = store.GetOutboundLinksById("bin")
		assert.NoError(t, err)
		assert.Equal(t, trash, archiveLinks)

		storeChecksums, err := fx.store.GetChecksums(spaceId)
		assert.Equal(t, ForceLinksReindexCounter, storeChecksums.LinksErase)
	})

	t.Run("full marketplace reindex on force flag update", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:      domain.String("relationThatWillBeDeleted"),
			bundle.RelationKeyName:    domain.String("Relation-That-Will-Be-Deleted"),
			bundle.RelationKeySpaceId: domain.String(spaceId),
		}})

		checksums := fx.getLatestChecksums(true)
		checksums.MarketplaceForceReindexCounter = checksums.MarketplaceForceReindexCounter - 1

		err := fx.objectStore.SaveChecksums(spaceId, &checksums)
		require.NoError(t, err)

		fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).Return(idsLister{Ids: []string{}}, nil).Maybe()

		// when
		err = fx.ReindexMarketplaceSpace(getMockSpace(fx))
		assert.NoError(t, err)

		// then
		det, err := fx.store.SpaceIndex("space1").GetDetails("relationThatWillBeDeleted")
		assert.NoError(t, err)
		assert.True(t, det.Len() == 0)
	})
}

func TestIndexer_ReindexSpace_RemoveParticipants(t *testing.T) {
	const (
		spaceId1 = "space1"
		spaceId2 = "space2"
	)
	fx := newFixture(t)

	fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
		{
			bundle.RelationKeyId:             domain.String("_part1"),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
			bundle.RelationKeySpaceId:        domain.String(spaceId1),
		},
		{
			bundle.RelationKeyId:             domain.String("rand1"),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.SmartBlockType_Page),
			bundle.RelationKeySpaceId:        domain.String(spaceId1),
		},
	})
	fx.objectStore.AddObjects(t, spaceId2, []objectstore.TestObject{
		{
			bundle.RelationKeyId:             domain.String("_part2"),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
			bundle.RelationKeySpaceId:        domain.String(spaceId2),
		},
		{
			bundle.RelationKeyId:             domain.String("_part21"),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
			bundle.RelationKeySpaceId:        domain.String(spaceId2),
		},
		{
			bundle.RelationKeyId:             domain.String("rand2"),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.SmartBlockType_Page),
			bundle.RelationKeySpaceId:        domain.String(spaceId1),
		},
	})

	checksums := fx.getLatestChecksums(false)
	checksums.ReindexParticipants = checksums.ReindexParticipants - 1

	err := fx.objectStore.SaveChecksums(spaceId1, &checksums)
	require.NoError(t, err)
	err = fx.objectStore.SaveChecksums(spaceId2, &checksums)
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
	storage := mock_anystorage.NewMockClientSpaceStorage(t)
	storage.EXPECT().HeadStorage().Return(headStorage)
	headStorage.EXPECT().IterateEntries(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(ctx context.Context, opts headstorage.IterOpts, entryIter headstorage.EntryIterator) error {
			return nil
		})

	for _, space := range []string{spaceId1, spaceId2} {
		t.Run("reindex - participants deleted - when flag doesn't match", func(t *testing.T) {
			// given
			store := fx.store.SpaceIndex(space)

			spc := mock_space.NewMockSpace(t)
			spc.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe() // reconcileLinkDerivedDetails: nothing to check
			spc.EXPECT().Id().Return(space)
			spc.EXPECT().Storage().Return(storage).Maybe()
			spc.EXPECT().FilterNotExists(mock.Anything).Return(nil).Maybe() // addSyncDetails: nothing to backfill in this test
			fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).Return(idsLister{Ids: []string{}}, nil).Maybe()

			// when
			err = fx.ReindexSpace(spc)
			assert.NoError(t, err)

			// then
			ids, err := store.ListIds()
			assert.NoError(t, err)
			assert.Len(t, ids, 1)

			storeChecksums, err := fx.store.GetChecksums(space)
			assert.Equal(t, ForceReindexParticipantsCounter, storeChecksums.ReindexParticipants)
		})
	}

}

func TestIndexer_ReindexSpace_EraseLinks(t *testing.T) {
	const (
		spaceId1 = "space1"
		spaceId2 = "space2"
	)
	fx := newFixture(t)

	fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).RunAndReturn(
		func(_ source.Space, sbt coresb.SmartBlockType) (source.IDsLister, error) {
			switch sbt {
			case coresb.SmartBlockTypeHome:
				return idsLister{Ids: []string{"home"}}, nil
			case coresb.SmartBlockTypeArchive:
				return idsLister{Ids: []string{"bin"}}, nil
			default:
				return idsLister{Ids: []string{}}, nil
			}
		},
	)

	fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
		{
			bundle.RelationKeyId:      domain.String("fav1"),
			bundle.RelationKeySpaceId: domain.String(spaceId1),
		},
		{
			bundle.RelationKeyId:      domain.String("fav2"),
			bundle.RelationKeySpaceId: domain.String(spaceId1),
		},
		{
			bundle.RelationKeyId:      domain.String("trash1"),
			bundle.RelationKeySpaceId: domain.String(spaceId1),
		},
		{
			bundle.RelationKeyId:      domain.String("trash2"),
			bundle.RelationKeySpaceId: domain.String(spaceId1),
		},
	})
	fx.objectStore.AddObjects(t, spaceId2, []objectstore.TestObject{
		{
			bundle.RelationKeyId:      domain.String("obj1"),
			bundle.RelationKeySpaceId: domain.String(spaceId2),
		},
		{
			bundle.RelationKeyId:      domain.String("obj2"),
			bundle.RelationKeySpaceId: domain.String(spaceId2),
		},
		{
			bundle.RelationKeyId:      domain.String("obj3"),
			bundle.RelationKeySpaceId: domain.String(spaceId2),
		},
	})

	checksums := fx.getLatestChecksums(false)
	checksums.LinksErase = checksums.LinksErase - 1

	err := fx.objectStore.SaveChecksums(spaceId1, &checksums)
	require.NoError(t, err)
	err = fx.objectStore.SaveChecksums(spaceId2, &checksums)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
	storage := mock_anystorage.NewMockClientSpaceStorage(t)
	storage.EXPECT().HeadStorage().Return(headStorage).Maybe()
	headStorage.EXPECT().IterateEntries(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(ctx context.Context, opts headstorage.IterOpts, entryIter headstorage.EntryIterator) error {
			return nil
		})

	t.Run("links from archive and home are deleted", func(t *testing.T) {
		// given
		favs := []string{"fav1", "fav2"}
		trash := []string{"trash1", "trash2"}
		store := fx.store.SpaceIndex("space1")

		err = store.UpdateObjectLinks(ctx, "home", favs)
		require.NoError(t, err)
		err = store.UpdateObjectLinks(ctx, "bin", trash)
		require.NoError(t, err)

		homeLinks, err := store.GetOutboundLinksById("home")
		require.Equal(t, favs, homeLinks)

		archiveLinks, err := store.GetOutboundLinksById("bin")
		require.Equal(t, trash, archiveLinks)

		space1 := mock_space.NewMockSpace(t)
		space1.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe() // reconcileLinkDerivedDetails: nothing to check
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().Storage().Return(storage).Maybe()
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil).Maybe() // addSyncDetails: nothing to backfill in this test

		// when
		err = fx.ReindexSpace(space1)
		assert.NoError(t, err)

		// then
		homeLinks, err = store.GetOutboundLinksById("home")
		assert.NoError(t, err)
		assert.Empty(t, homeLinks)

		archiveLinks, err = store.GetOutboundLinksById("bin")
		assert.NoError(t, err)
		assert.Empty(t, archiveLinks)

		storeChecksums, err := fx.store.GetChecksums(spaceId1)
		assert.Equal(t, ForceLinksReindexCounter, storeChecksums.LinksErase)
	})

	t.Run("links from plain objects are deleted as well", func(t *testing.T) {
		// given
		obj1links := []string{"obj2", "obj3"}
		obj2links := []string{"obj1"}
		obj3links := []string{"obj2"}
		store := fx.store.SpaceIndex(spaceId2)
		err = store.UpdateObjectLinks(ctx, "obj1", obj1links)
		require.NoError(t, err)
		err = store.UpdateObjectLinks(ctx, "obj2", obj2links)
		require.NoError(t, err)
		err = store.UpdateObjectLinks(ctx, "obj3", obj3links)
		require.NoError(t, err)

		storedObj1links, err := store.GetOutboundLinksById("obj1")
		require.Equal(t, obj1links, storedObj1links)
		storedObj2links, err := store.GetOutboundLinksById("obj2")
		require.Equal(t, obj2links, storedObj2links)
		storedObj3links, err := store.GetOutboundLinksById("obj3")
		require.Equal(t, obj3links, storedObj3links)

		space1 := mock_space.NewMockSpace(t)
		space1.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe() // reconcileLinkDerivedDetails: nothing to check
		space1.EXPECT().Id().Return(spaceId2)
		space1.EXPECT().Storage().Return(storage).Maybe()
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil).Maybe() // addSyncDetails: nothing to backfill in this test
		// when
		err = fx.ReindexSpace(space1)
		assert.NoError(t, err)

		// then
		storedObj1links, err = store.GetOutboundLinksById("obj1")
		assert.NoError(t, err)
		assert.Empty(t, storedObj1links)
		storedObj2links, err = store.GetOutboundLinksById("obj2")
		assert.NoError(t, err)
		assert.Empty(t, storedObj2links)
		storedObj3links, err = store.GetOutboundLinksById("obj3")
		assert.NoError(t, err)
		assert.Empty(t, storedObj3links)

		storeChecksums, err := fx.store.GetChecksums(spaceId2)
		assert.NoError(t, err)
		assert.Equal(t, ForceLinksReindexCounter, storeChecksums.LinksErase)
	})
}

func TestReindex_addSyncRelations(t *testing.T) {
	const spaceId1 = "spaceId1"

	// newSpace returns a space whose FilterNotExists treats every id as
	// not-in-cache (so writes hit the store) and which therefore must never
	// be asked to take the per-object cache lock: DoLockedIfNotExists is left
	// unexpected on purpose so a regression that re-nests the cache lock
	// inside the write tx (the GO-7291 ABBA deadlock) fails the test.
	newSpace := func(t *testing.T) *mock_space.MockSpace {
		space1 := mock_space.NewMockSpace(t)
		space1.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe() // reconcileLinkDerivedDetails: nothing to check
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().StoredIds().Return([]string{}).Maybe()
		space1.EXPECT().FilterNotExists(mock.Anything).
			RunAndReturn(func(ids []string) []string { return ids }).Maybe()
		return space1
	}

	t.Run("first run writes sync details for objects missing them", func(t *testing.T) {
		fx := newFixture(t)
		fx.config.NetworkMode = pb.RpcAccount_DefaultConfig
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			{bundle.RelationKeyId: domain.String("1"), bundle.RelationKeyName: domain.String("a")},
			{bundle.RelationKeyId: domain.String("2"), bundle.RelationKeyName: domain.String("b")},
		})

		fx.addSyncDetails(newSpace(t))

		for _, id := range []string{"1", "2"} {
			got, err := fx.objectStore.GetDetails(spaceId1, id)
			require.NoError(t, err)
			assert.True(t, got.Has(bundle.RelationKeySyncStatus))
			assert.Equal(t, int64(domain.ObjectSyncStatusSynced), got.GetInt64(bundle.RelationKeySyncStatus))
			assert.Equal(t, int64(domain.SyncErrorNull), got.GetInt64(bundle.RelationKeySyncError))
			assert.NotZero(t, got.GetInt64(bundle.RelationKeySyncDate))
		}
	})

	t.Run("local only mode writes error status", func(t *testing.T) {
		fx := newFixture(t) // default fixture config is LocalOnly
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			{bundle.RelationKeyId: domain.String("1"), bundle.RelationKeyName: domain.String("a")},
		})

		fx.addSyncDetails(newSpace(t))

		got, err := fx.objectStore.GetDetails(spaceId1, "1")
		require.NoError(t, err)
		assert.Equal(t, int64(domain.ObjectSyncStatusError), got.GetInt64(bundle.RelationKeySyncStatus))
		assert.Equal(t, int64(domain.SyncErrorNetworkError), got.GetInt64(bundle.RelationKeySyncError))
	})

	t.Run("repeat run is a no-op when sync details already present", func(t *testing.T) {
		fx := newFixture(t)
		fx.config.NetworkMode = pb.RpcAccount_DefaultConfig
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			{
				bundle.RelationKeyId:         domain.String("1"),
				bundle.RelationKeyName:       domain.String("a"),
				bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusSynced)),
				bundle.RelationKeySyncDate:   domain.Int64(123), // sentinel; must not be bumped
				bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorNull)),
			},
		})

		space1 := mock_space.NewMockSpace(t)
		space1.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe() // reconcileLinkDerivedDetails: nothing to check
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().StoredIds().Return([]string{}).Maybe()
		// Nothing is missing, so the filtered set must be empty and no
		// object must be touched. DoLockedIfNotExists is left unexpected:
		// addSyncDetails must never take the per-object cache lock.
		space1.EXPECT().FilterNotExists(mock.Anything).
			RunAndReturn(func(ids []string) []string {
				assert.Empty(t, ids, "repeat run must find nothing missing")
				return ids
			}).Maybe()

		fx.addSyncDetails(space1)

		got, err := fx.objectStore.GetDetails(spaceId1, "1")
		require.NoError(t, err)
		assert.Equal(t, int64(123), got.GetInt64(bundle.RelationKeySyncDate))
	})

	t.Run("missing relation is added without overwriting existing ones", func(t *testing.T) {
		fx := newFixture(t)
		fx.config.NetworkMode = pb.RpcAccount_DefaultConfig
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			{
				bundle.RelationKeyId:         domain.String("1"),
				bundle.RelationKeyName:       domain.String("a"),
				bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusSyncing)),
				bundle.RelationKeySyncDate:   domain.Int64(777),
				// SyncError is missing
			},
		})

		fx.addSyncDetails(newSpace(t))

		got, err := fx.objectStore.GetDetails(spaceId1, "1")
		require.NoError(t, err)
		// Existing values preserved: InjectsSyncDetails is only-if-absent.
		assert.Equal(t, int64(domain.ObjectSyncStatusSyncing), got.GetInt64(bundle.RelationKeySyncStatus))
		assert.Equal(t, int64(777), got.GetInt64(bundle.RelationKeySyncDate))
		// Missing one is added.
		assert.True(t, got.Has(bundle.RelationKeySyncError))
		assert.Equal(t, int64(domain.SyncErrorNull), got.GetInt64(bundle.RelationKeySyncError))
	})

	t.Run("re-filters every batch so an id cached mid-run is skipped", func(t *testing.T) {
		// Two single-id batches. The first id is not cached and must be
		// written; the second becomes cached between batches (it gets
		// loaded by a concurrent object load) and must be skipped. This
		// only holds if FilterNotExists is called per batch, after the
		// previous batch's write tx has been committed and released.
		old := addSyncDetailsBatchSize
		addSyncDetailsBatchSize = 1
		t.Cleanup(func() { addSyncDetailsBatchSize = old })

		fx := newFixture(t)
		fx.config.NetworkMode = pb.RpcAccount_DefaultConfig
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			{bundle.RelationKeyId: domain.String("1"), bundle.RelationKeyName: domain.String("a")},
			{bundle.RelationKeyId: domain.String("2"), bundle.RelationKeyName: domain.String("b")},
		})

		space1 := mock_space.NewMockSpace(t)
		space1.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe() // reconcileLinkDerivedDetails: nothing to check
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().StoredIds().Return([]string{}).Maybe()
		var calls int
		space1.EXPECT().FilterNotExists(mock.Anything).
			RunAndReturn(func(ids []string) []string {
				calls++
				require.Len(t, ids, 1, "must be filtered one batch at a time")
				if ids[0] == "2" {
					return nil // "2" got loaded into the cache before its batch
				}
				return ids
			})

		fx.addSyncDetails(space1)

		assert.Equal(t, 2, calls, "FilterNotExists must be called once per batch")

		got1, err := fx.objectStore.GetDetails(spaceId1, "1")
		require.NoError(t, err)
		assert.True(t, got1.Has(bundle.RelationKeySyncStatus), "uncached id is written")

		got2, err := fx.objectStore.GetDetails(spaceId1, "2")
		require.NoError(t, err)
		assert.False(t, got2.Has(bundle.RelationKeySyncStatus), "id cached mid-run is skipped")
	})

	t.Run("stops between batches once the indexer is closing", func(t *testing.T) {
		// given: two single-id batches; the indexer starts closing during the first
		old := addSyncDetailsBatchSize
		addSyncDetailsBatchSize = 1
		t.Cleanup(func() { addSyncDetailsBatchSize = old })

		fx := newFixture(t)
		fx.config.NetworkMode = pb.RpcAccount_DefaultConfig
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			{bundle.RelationKeyId: domain.String("1"), bundle.RelationKeyName: domain.String("a")},
			{bundle.RelationKeyId: domain.String("2"), bundle.RelationKeyName: domain.String("b")},
		})
		space1 := mock_space.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		var batches int
		space1.EXPECT().FilterNotExists(mock.Anything).RunAndReturn(func(ids []string) []string {
			batches++
			fx.runCtxCancel()
			return ids
		})

		// when
		fx.addSyncDetails(space1)

		// then: the batch in progress is written, the next is left for the next start
		assert.Equal(t, 1, batches)
		written := 0
		for _, id := range []string{"1", "2"} {
			got, err := fx.objectStore.GetDetails(spaceId1, id)
			require.NoError(t, err)
			if got.Has(bundle.RelationKeySyncStatus) {
				written++
			}
		}
		assert.Equal(t, 1, written)
	})
}

func TestIndexerClose(t *testing.T) {
	t.Run("waits for the background work, and starts none after", func(t *testing.T) {
		// given: background work that runs until released
		runCtx, cancel := context.WithCancel(context.Background())
		i := &indexer{runCtx: runCtx, runCtxCancel: cancel}
		running := make(chan struct{})
		release := make(chan struct{})
		i.goBackground(func() {
			close(running)
			<-release
		})
		<-running

		// when
		closed := make(chan struct{})
		go func() {
			assert.NoError(t, i.Close(context.Background()))
			close(closed)
		}()

		// then: the run context is canceled, and Close waits for the work to end
		select {
		case <-closed:
			t.Fatal("closed while background work runs")
		case <-time.After(50 * time.Millisecond):
		}
		assert.ErrorIs(t, runCtx.Err(), context.Canceled)
		close(release)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("close did not return")
		}
		i.goBackground(func() { t.Error("background work started after Close") })
	})

	t.Run("close when the full-text indexer was not started", func(t *testing.T) {
		// given
		runCtx, cancel := context.WithCancel(context.Background())
		i := &indexer{runCtx: runCtx, runCtxCancel: cancel}

		// when
		closed := make(chan error, 1)
		go func() { closed <- i.Close(context.Background()) }()

		// then
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("close did not return")
		}
	})
}

func (fx *fixture) queryDeletedObjectIds(t *testing.T, spaceId string) []string {
	ids, _, err := fx.objectStore.SpaceIndex(spaceId).QueryObjectIds(database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeySpaceId,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.String(spaceId),
			},
			{
				RelationKey: bundle.RelationKeyIsDeleted,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.Bool(true),
			},
		},
	})
	require.NoError(t, err)
	return ids
}

type idsLister struct {
	Ids []string
}

func (l idsLister) ListIds() ([]string, error) {
	return l.Ids, nil
}

func TestReconcileLinkDerivedDetails(t *testing.T) {
	const (
		spaceId   = "space1"
		homeId    = "home1"
		archiveId = "archive1"
	)
	derivedIds := threads.DerivedSmartblockIds{Home: homeId, Archive: archiveId}
	headsEntries := map[string]headstorage.HeadsEntry{
		homeId:    {Id: homeId, Heads: []string{"homeHead1", "homeHead2"}, CommonSnapshot: "cs"},
		archiveId: {Id: archiveId, Heads: []string{"archiveHead1"}, CommonSnapshot: "cs"},
	}

	newSpaceMock := func(t *testing.T, entries map[string]headstorage.HeadsEntry) *mock_space.MockSpace {
		ctrl := gomock.NewController(t)
		headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
		headStorage.EXPECT().GetEntry(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
			func(_ context.Context, id string) (headstorage.HeadsEntry, error) {
				entry, ok := entries[id]
				if !ok {
					return headstorage.HeadsEntry{}, anystore.ErrDocNotFound
				}
				return entry, nil
			})
		storage := mock_anystorage.NewMockClientSpaceStorage(t)
		storage.EXPECT().HeadStorage().Return(headStorage).Maybe()
		spc := mock_space.NewMockSpace(t)
		spc.EXPECT().Id().Return(spaceId).Maybe()
		spc.EXPECT().DerivedIDs().Return(derivedIds).Maybe()
		spc.EXPECT().Storage().Return(storage).Maybe()
		return spc
	}

	t.Run("in sync: no objects are opened", func(t *testing.T) {
		// given
		fx := newFixture(t)
		store := fx.store.SpaceIndex(spaceId)
		// marker is order-insensitive over heads
		require.NoError(t, store.SaveReconcileMarker(ctx, homeId, spaceindex.HashIds([]string{"homeHead2", "homeHead1"})))
		require.NoError(t, store.SaveReconcileMarker(ctx, archiveId, spaceindex.HashIds([]string{"archiveHead1"})))
		// no DoCtx expectation: any open fails the test
		spc := newSpaceMock(t, headsEntries)

		// when
		fx.reconcileLinkDerivedDetails(spc)
	})

	t.Run("stale marker triggers reconcile of that object only", func(t *testing.T) {
		// given
		fx := newFixture(t)
		store := fx.store.SpaceIndex(spaceId)
		require.NoError(t, store.SaveReconcileMarker(ctx, homeId, spaceindex.HashIds([]string{"oldHead"})))
		require.NoError(t, store.SaveReconcileMarker(ctx, archiveId, spaceindex.HashIds([]string{"archiveHead1"})))
		spc := newSpaceMock(t, headsEntries)
		spc.EXPECT().DoCtx(mock.Anything, homeId, mock.Anything).Return(nil).Once()

		// when
		fx.reconcileLinkDerivedDetails(spc)
	})

	t.Run("absent marker triggers reconcile", func(t *testing.T) {
		// given
		fx := newFixture(t)
		spc := newSpaceMock(t, headsEntries)
		spc.EXPECT().DoCtx(mock.Anything, homeId, mock.Anything).Return(nil).Once()
		spc.EXPECT().DoCtx(mock.Anything, archiveId, mock.Anything).Return(nil).Once()

		// when
		fx.reconcileLinkDerivedDetails(spc)
	})

	t.Run("tree not local: skipped, mandatory load path reconciles instead", func(t *testing.T) {
		// given
		fx := newFixture(t)
		spc := newSpaceMock(t, nil)

		// when
		fx.reconcileLinkDerivedDetails(spc)
	})

	t.Run("deleted tree: skipped", func(t *testing.T) {
		// given
		fx := newFixture(t)
		spc := newSpaceMock(t, map[string]headstorage.HeadsEntry{
			homeId:    {Id: homeId, Heads: []string{"homeHead1"}, DeletedStatus: headstorage.DeletedStatusDeleted},
			archiveId: {Id: archiveId, Heads: []string{"archiveHead1"}, DeletedStatus: headstorage.DeletedStatusQueued},
		})

		// when
		fx.reconcileLinkDerivedDetails(spc)
	})
}

func TestReindexOutdatedObjects(t *testing.T) {
	const spaceId = "space1"

	t.Run("only objects with stale or missing indexed hash are reindexed", func(t *testing.T) {
		// given
		fx := newFixture(t)
		store := fx.store.SpaceIndex(spaceId)

		require.NoError(t, store.SaveLastIndexedHeadsHash(ctx, "objUpToDate", headsHash([]string{"head1"})))
		require.NoError(t, store.SaveLastIndexedHeadsHash(ctx, "objStale", "staleHash"))

		entries := []headstorage.HeadsEntry{
			{Id: "objUpToDate", Heads: []string{"head1"}, CommonSnapshot: "cs"},
			{Id: "objStale", Heads: []string{"head2"}, CommonSnapshot: "cs"},
			{Id: "objNeverIndexed", Heads: []string{"head3"}, CommonSnapshot: "cs"},
			{Id: "settingsId", Heads: []string{"head4"}, CommonSnapshot: "cs"},
			{Id: "aclId", Heads: []string{"head5"}},
		}

		ctrl := gomock.NewController(t)
		headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
		headStorage.EXPECT().IterateEntries(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ headstorage.IterOpts, iter headstorage.EntryIterator) error {
				for _, entry := range entries {
					if cont, err := iter(entry); !cont || err != nil {
						return err
					}
				}
				return nil
			})
		stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
		stateStorage.EXPECT().SettingsId().AnyTimes().Return("settingsId")
		storage := mock_anystorage.NewMockClientSpaceStorage(t)
		storage.EXPECT().HeadStorage().Return(headStorage).Maybe()
		storage.EXPECT().StateStorage().Return(stateStorage).Maybe()

		fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).Return(idsLister{Ids: []string{}}, nil).Maybe()
		var reindexed []string
		spc := mock_space.NewMockSpace(t)
		spc.EXPECT().Id().Return(spaceId).Maybe()
		spc.EXPECT().Storage().Return(storage).Maybe()
		spc.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(id string, _ func(smartblock.SmartBlock) error) error {
			reindexed = append(reindexed, id)
			return nil
		})

		// when
		total, success, err := fx.reindexOutdatedObjects(ctx, spc)

		// then
		require.NoError(t, err)
		assert.Equal(t, 2, total)
		assert.Equal(t, 2, success)
		assert.ElementsMatch(t, []string{"objStale", "objNeverIndexed"}, reindexed)
	})

	t.Run("nothing to reindex when all hashes match", func(t *testing.T) {
		// given
		fx := newFixture(t)
		store := fx.store.SpaceIndex(spaceId)

		require.NoError(t, store.SaveLastIndexedHeadsHash(ctx, "obj1", headsHash([]string{"head1"})))

		ctrl := gomock.NewController(t)
		headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
		headStorage.EXPECT().IterateEntries(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ headstorage.IterOpts, iter headstorage.EntryIterator) error {
				_, err := iter(headstorage.HeadsEntry{Id: "obj1", Heads: []string{"head1"}, CommonSnapshot: "cs"})
				return err
			})
		stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
		stateStorage.EXPECT().SettingsId().AnyTimes().Return("settingsId")
		storage := mock_anystorage.NewMockClientSpaceStorage(t)
		storage.EXPECT().HeadStorage().Return(headStorage).Maybe()
		storage.EXPECT().StateStorage().Return(stateStorage).Maybe()

		fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).Return(idsLister{Ids: []string{}}, nil).Maybe()
		spc := mock_space.NewMockSpace(t)
		spc.EXPECT().Id().Return(spaceId).Maybe()
		spc.EXPECT().Storage().Return(storage).Maybe()

		// when
		total, success, err := fx.reindexOutdatedObjects(ctx, spc)

		// then
		require.NoError(t, err)
		assert.Zero(t, total)
		assert.Zero(t, success)
	})

	t.Run("a chat whose store was not replayed is reopened, though its indexed heads match", func(t *testing.T) {
		// given: two chats and a discussion indexed at their current heads; the CRDT database holds
		// the replayed store of one chat only (it was reset, or rebuilt from a v1 database)
		fx := newFixture(t)
		provider, err := anystoreprovider.NewInPath(t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { _ = provider.Close(ctx) })
		fx.indexer.dbProvider = provider
		store := fx.store.SpaceIndex(spaceId)
		entries := []headstorage.HeadsEntry{
			{Id: "chatReplayed", Heads: []string{"h1"}, CommonSnapshot: "cs"},
			{Id: "chatReset", Heads: []string{"h2"}, CommonSnapshot: "cs"},
			{Id: "discussionHalfDone", Heads: []string{"h3"}, CommonSnapshot: "cs"},
		}
		for _, e := range entries {
			require.NoError(t, store.SaveLastIndexedHeadsHash(ctx, e.Id, headsHash(e.Heads)))
		}
		crdtDb, err := provider.GetCrdtDb(spaceId).Wait()
		require.NoError(t, err)
		meta, err := crdtDb.Collection(ctx, storestate.CollMeta)
		require.NoError(t, err)
		require.NoError(t, meta.Insert(ctx, anyenc.MustParseJson(`{"id":"chatReplayed","q":7,"r":true}`)))
		// a replay that was cut short: the watermark without the fully-replayed mark
		require.NoError(t, meta.Insert(ctx, anyenc.MustParseJson(`{"id":"discussionHalfDone","q":3}`)))
		fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).RunAndReturn(
			func(_ source.Space, sbt coresb.SmartBlockType) (source.IDsLister, error) {
				switch sbt {
				case coresb.SmartBlockTypeChatDerivedObject:
					return idsLister{Ids: []string{"chatReplayed", "chatReset"}}, nil
				case coresb.SmartBlockTypeDiscussionObject:
					return idsLister{Ids: []string{"discussionHalfDone"}}, nil
				default:
					return idsLister{Ids: []string{}}, nil
				}
			})

		var reindexed []string
		spc := mock_space.NewMockSpace(t)
		spc.EXPECT().Id().Return(spaceId).Maybe()
		spc.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(id string, _ func(smartblock.SmartBlock) error) error {
			reindexed = append(reindexed, id)
			return nil
		})

		// when
		total, success, err := fx.reopenUnreplayedStoreObjects(ctx, spc)

		// then: opened, nothing removed
		require.NoError(t, err)
		assert.Equal(t, 2, total)
		assert.Equal(t, 2, success)
		assert.ElementsMatch(t, []string{"chatReset", "discussionHalfDone"}, reindexed)
		count, err := meta.Count(ctx)
		require.NoError(t, err)
		assert.Equal(t, 2, count)
	})
}

func TestReindexOutdatedConcurrencyLimit(t *testing.T) {
	// each mock space has one never-indexed object whose space.Do blocks on
	// proceed, so a space's outdated pass stays "running" until released
	newBlockedSpace := func(t *testing.T, spaceId string, started chan<- string, proceed <-chan struct{}) *mock_space.MockSpace {
		ctrl := gomock.NewController(t)
		headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
		headStorage.EXPECT().IterateEntries(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
			func(_ context.Context, _ headstorage.IterOpts, iter headstorage.EntryIterator) error {
				_, err := iter(headstorage.HeadsEntry{Id: spaceId + "/obj", Heads: []string{"head"}, CommonSnapshot: "cs"})
				return err
			})
		stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
		stateStorage.EXPECT().SettingsId().AnyTimes().Return("settingsId")
		storage := mock_anystorage.NewMockClientSpaceStorage(t)
		storage.EXPECT().HeadStorage().Return(headStorage).Maybe()
		storage.EXPECT().StateStorage().Return(stateStorage).Maybe()

		spc := mock_space.NewMockSpace(t)
		spc.EXPECT().Id().Return(spaceId).Maybe()
		spc.EXPECT().Storage().Return(storage).Maybe()
		spc.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe()
		spc.EXPECT().FilterNotExists(mock.Anything).Return(nil).Maybe()
		spc.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(string, func(smartblock.SmartBlock) error) error {
			started <- spaceId
			<-proceed
			return nil
		}).Maybe()
		return spc
	}

	t.Run("at most width spaces run the outdated pass concurrently", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).Return(idsLister{Ids: []string{}}, nil).Maybe()
		fx.reindexLimiter = newReindexLimiter(2, nil)
		started := make(chan string, 9)
		proceed := make(chan struct{})
		defer close(proceed)

		for _, spaceId := range []string{"space1", "space2", "space3"} {
			checksums := fx.getLatestChecksums(false)
			require.NoError(t, fx.store.SaveChecksums(spaceId, &checksums))

			// when
			require.NoError(t, fx.ReindexSpace(newBlockedSpace(t, spaceId, started, proceed)))
		}

		// then
		for i := 0; i < 2; i++ {
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatalf("only %d outdated passes started, expected 2", i)
			}
		}
		select {
		case spaceId := <-started:
			t.Fatalf("%s started an outdated pass beyond the concurrency limit", spaceId)
		case <-time.After(150 * time.Millisecond):
		}
	})

	t.Run("queued space starts once a slot frees", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).Return(idsLister{Ids: []string{}}, nil).Maybe()
		fx.reindexLimiter = newReindexLimiter(2, nil)
		started := make(chan string, 9)
		proceed := make(chan struct{})

		for _, spaceId := range []string{"space1", "space2", "space3"} {
			checksums := fx.getLatestChecksums(false)
			require.NoError(t, fx.store.SaveChecksums(spaceId, &checksums))
			require.NoError(t, fx.ReindexSpace(newBlockedSpace(t, spaceId, started, proceed)))
		}
		for i := 0; i < 2; i++ {
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatalf("only %d outdated passes started, expected 2", i)
			}
		}

		// when
		close(proceed)

		// then
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("queued space never started after a slot freed")
		}
	})

	t.Run("freed slot goes to the space the user has opened, not the earlier waiter", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).Return(idsLister{Ids: []string{}}, nil).Maybe()
		fx.reindexLimiter = newReindexLimiter(1, func() map[string]struct{} {
			return map[string]struct{}{"spaceOpened": {}}
		})
		started := make(chan string, 9)
		proceedRunning := make(chan struct{})
		proceedRest := make(chan struct{})
		defer close(proceedRest)

		for _, spaceId := range []string{"spaceRunning", "spaceBackground", "spaceOpened"} {
			checksums := fx.getLatestChecksums(false)
			require.NoError(t, fx.store.SaveChecksums(spaceId, &checksums))
		}

		// spaceRunning takes the only slot
		require.NoError(t, fx.ReindexSpace(newBlockedSpace(t, "spaceRunning", started, proceedRunning)))
		select {
		case spaceId := <-started:
			require.Equal(t, "spaceRunning", spaceId)
		case <-time.After(2 * time.Second):
			t.Fatal("first space never started")
		}

		// the background space queues before the opened one
		require.NoError(t, fx.ReindexSpace(newBlockedSpace(t, "spaceBackground", started, proceedRest)))
		require.Eventually(t, func() bool { return fx.reindexLimiter.waitingCount() == 1 }, 2*time.Second, 5*time.Millisecond)
		require.NoError(t, fx.ReindexSpace(newBlockedSpace(t, "spaceOpened", started, proceedRest)))
		require.Eventually(t, func() bool { return fx.reindexLimiter.waitingCount() == 2 }, 2*time.Second, 5*time.Millisecond)

		// when the running pass finishes
		close(proceedRunning)

		// then
		select {
		case spaceId := <-started:
			assert.Equal(t, "spaceOpened", spaceId)
		case <-time.After(2 * time.Second):
			t.Fatal("no queued space started after the slot freed")
		}
	})
}

func TestSaveLatestChecksums(t *testing.T) {
	const spaceId = "space1"

	t.Run("writes checksums when none are stored", func(t *testing.T) {
		// given
		fx := newFixture(t)
		want := fx.getLatestChecksums(false)

		// when
		err := fx.saveLatestChecksums(spaceId)

		// then
		require.NoError(t, err)
		got, err := fx.store.GetChecksums(spaceId)
		require.NoError(t, err)
		assert.Equal(t, &want, got)
	})

	t.Run("idempotent when stored checksums are up to date", func(t *testing.T) {
		// given
		fx := newFixture(t)
		want := fx.getLatestChecksums(false)
		require.NoError(t, fx.saveLatestChecksums(spaceId))

		// when
		err := fx.saveLatestChecksums(spaceId)

		// then
		require.NoError(t, err)
		got, err := fx.store.GetChecksums(spaceId)
		require.NoError(t, err)
		assert.Equal(t, &want, got)
	})

	t.Run("overwrites stale checksums", func(t *testing.T) {
		// given
		fx := newFixture(t)
		stale := fx.getLatestChecksums(false)
		stale.ObjectsForceReindexCounter--
		require.NoError(t, fx.store.SaveChecksums(spaceId, &stale))
		want := fx.getLatestChecksums(false)

		// when
		err := fx.saveLatestChecksums(spaceId)

		// then
		require.NoError(t, err)
		got, err := fx.store.GetChecksums(spaceId)
		require.NoError(t, err)
		assert.Equal(t, &want, got)
	})
}

func TestCleanChatCollection(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts anystore.CollectionOptions
	}{
		{name: "a collection keyed by id", opts: anystore.CollectionOptions{}},
		// chat messages are keyed by their storage key: the documents are deleted by it, not by id
		{name: "a collection keyed by another field", opts: anystore.CollectionOptions{PrimaryKey: "_k"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			ctx := context.Background()
			db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "crdt.db"), nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			coll, err := db.CreateCollection(ctx, "chat1chats", tc.opts)
			require.NoError(t, err)
			arena := &anyenc.Arena{}
			for _, id := range []string{"msg1", "msg2"} {
				arena.Reset()
				doc := arena.NewObject()
				doc.Set("id", arena.NewString(id))
				doc.Set("_k", arena.NewString("order\x01"+id))
				require.NoError(t, coll.Insert(ctx, doc))
			}

			// when
			err = (&indexer{}).cleanChatCollection(ctx, db, "chat1", "chats")

			// then
			require.NoError(t, err)
			count, err := coll.Count(ctx)
			require.NoError(t, err)
			assert.Zero(t, count)
		})
	}
}

// A full objects reindex skips the outdated-objects pass, and its type list holds no chats: the
// chats whose store was not replayed are reopened all the same.
func TestReindexSpaceReopensUnreplayedChatsOnAFullObjectsReindex(t *testing.T) {
	// given: the objects reindex counter is behind; the CRDT database has no replayed store
	const spaceId = "space1"
	fx := newFixture(t)
	provider, err := anystoreprovider.NewInPath(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.Close(ctx) })
	fx.indexer.dbProvider = provider
	_, err = provider.GetCrdtDb(spaceId).Wait()
	require.NoError(t, err)
	checksums := fx.getLatestChecksums(false)
	checksums.ObjectsForceReindexCounter--
	require.NoError(t, fx.store.SaveChecksums(spaceId, &checksums))
	fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).RunAndReturn(
		func(_ source.Space, sbt coresb.SmartBlockType) (source.IDsLister, error) {
			switch sbt {
			case coresb.SmartBlockTypeChatDerivedObject:
				return idsLister{Ids: []string{"chatReset"}}, nil
			case coresb.SmartBlockTypePage:
				return idsLister{Ids: []string{"page"}}, nil
			default:
				return idsLister{Ids: []string{}}, nil
			}
		})
	opened := make(chan string, 10)
	spc := mock_space.NewMockSpace(t)
	spc.EXPECT().Id().Return(spaceId).Maybe()
	spc.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe()
	spc.EXPECT().FilterNotExists(mock.Anything).Return(nil).Maybe()
	spc.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(id string, _ func(smartblock.SmartBlock) error) error {
		opened <- id
		return nil
	}).Maybe()

	// when
	require.NoError(t, fx.ReindexSpace(spc))

	// then: the full reindex opens the page, the background pass the chat
	var got []string
	for len(got) < 2 {
		select {
		case id := <-opened:
			got = append(got, id)
		case <-time.After(5 * time.Second):
			t.Fatalf("opened %v, want the page and the chat", got)
		}
	}
	assert.ElementsMatch(t, []string{"page", "chatReset"}, got)
}

// Without a full objects reindex, the background pass runs the outdated-objects check, then reopens
// the chats whose store was not replayed.
func TestReindexSpaceReopensUnreplayedChats(t *testing.T) {
	// given: current counters, nothing outdated, a CRDT database without the chat's store
	const spaceId = "space1"
	fx := newFixture(t)
	provider, err := anystoreprovider.NewInPath(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.Close(ctx) })
	fx.indexer.dbProvider = provider
	_, err = provider.GetCrdtDb(spaceId).Wait()
	require.NoError(t, err)
	checksums := fx.getLatestChecksums(false)
	require.NoError(t, fx.store.SaveChecksums(spaceId, &checksums))
	fx.sourceFx.EXPECT().IDsListerBySmartblockType(mock.Anything, mock.Anything).RunAndReturn(
		func(_ source.Space, sbt coresb.SmartBlockType) (source.IDsLister, error) {
			if sbt == coresb.SmartBlockTypeChatDerivedObject {
				return idsLister{Ids: []string{"chatReset"}}, nil
			}
			return idsLister{Ids: []string{}}, nil
		})
	var (
		eventsLock sync.Mutex
		events     []string
	)
	record := func(event string) {
		eventsLock.Lock()
		defer eventsLock.Unlock()
		events = append(events, event)
	}
	ctrl := gomock.NewController(t)
	headStorage := mock_headstorage.NewMockHeadStorage(ctrl)
	headStorage.EXPECT().IterateEntries(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, headstorage.IterOpts, headstorage.EntryIterator) error {
			record("outdated check")
			return nil
		})
	stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
	stateStorage.EXPECT().SettingsId().AnyTimes().Return("settingsId")
	storage := mock_anystorage.NewMockClientSpaceStorage(t)
	storage.EXPECT().HeadStorage().Return(headStorage).Maybe()
	storage.EXPECT().StateStorage().Return(stateStorage).Maybe()
	opened := make(chan string, 10)
	spc := mock_space.NewMockSpace(t)
	spc.EXPECT().Id().Return(spaceId).Maybe()
	spc.EXPECT().Storage().Return(storage).Maybe()
	spc.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe()
	spc.EXPECT().FilterNotExists(mock.Anything).Return(nil).Maybe()
	spc.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(id string, _ func(smartblock.SmartBlock) error) error {
		record("open " + id)
		opened <- id
		return nil
	}).Maybe()

	// when
	require.NoError(t, fx.ReindexSpace(spc))

	// then
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("the chat was not reopened")
	}
	eventsLock.Lock()
	defer eventsLock.Unlock()
	assert.Equal(t, []string{"outdated check", "open chatReset"}, events)
}
