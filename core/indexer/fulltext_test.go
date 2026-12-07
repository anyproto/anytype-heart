package indexer

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/block/cache/mock_cache"
	"github.com/anyproto/anytype-heart/core/block/chats/chatmodel"
	"github.com/anyproto/anytype-heart/core/block/chats/chatrepository"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver/mock_idresolver"
	"github.com/anyproto/anytype-heart/core/block/source/mock_source"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/indexer/mock_indexer"
	"github.com/anyproto/anytype-heart/core/relationutils/mock_relationutils"
	"github.com/anyproto/anytype-heart/core/syncstatus/spacesyncstatus/mock_spacesyncstatus"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/core/wallet/mock_wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/ftsearch"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/mock_storage"
	"github.com/anyproto/anytype-heart/tests/blockbuilder"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

type fixture struct {
	*indexer
	pickerFx              *mock_cache.MockCachedObjectGetter
	storageServiceFx      *mock_storage.MockClientStorage
	objectStore           *objectstore.StoreFixture
	sourceFx              *mock_source.MockService
	techSpaceIdProviderFx *mock_spacesyncstatus.MockSpaceIdGetter
}

func newFixture(t *testing.T) *fixture {

	walletService := mock_wallet.NewMockWallet(t)
	walletService.EXPECT().Name().Return(wallet.CName)
	objectStore := objectstore.NewStoreFixture(t)
	clientStorage := mock_storage.NewMockClientStorage(t)

	sourceService := mock_source.NewMockService(t)

	ds, err := datastore.NewInMemory()
	require.NoError(t, err)

	idResolver := mock_idresolver.NewMockResolver(t)
	idResolver.EXPECT().ResolveSpaceID(mock.Anything).Return("spaceId", nil).Maybe()
	idResolver.EXPECT().Name().Return(idresolver.CName).Maybe()
	provider, err := anystoreprovider.NewInPath(t.TempDir())
	require.NoError(t, err)

	testApp := &app.App{}
	testApp.Register(ds)
	testApp.Register(walletService)
	testApp.Register(objectStore.FullText)
	testApp.Register(idResolver)
	testApp.Register(provider)

	hasher := mock_indexer.NewMockHasher(t)
	hasher.EXPECT().Hash().Return("5d41402abc4b2a76b9719d911017c592").Maybe()

	picker := mock_cache.NewMockCachedObjectGetter(t)
	picker.EXPECT().TryRemoveFromCache(mock.Anything, mock.Anything).Maybe().Return(true, nil)

	fetcher := mock_relationutils.NewMockRelationFormatFetcher(t)
	fetcher.EXPECT().GetRelationFormatByKey(mock.Anything, mock.Anything).RunAndReturn(func(_ string, key domain.RelationKey) (model.RelationFormat, error) {
		rel, err := bundle.GetRelation(key)
		if err != nil {
			return 0, err
		}
		return rel.Format, nil
	}).Maybe()

	techSpaceIdProvider := mock_spacesyncstatus.NewMockSpaceIdGetter(t)
	techSpaceIdProvider.EXPECT().TechSpaceId().Return("").Maybe()
	runCtx, cancel := context.WithCancel(ctx)

	chatRepo := chatrepository.New()
	require.NoError(t, chatRepo.Init(testApp))
	// err = testApp.Start(context.Background())
	// require.NoError(t, err)

	indxr := &indexer{
		store:               objectStore,
		source:              sourceService,
		picker:              picker,
		formatFetcher:       fetcher,
		ftsearch:            objectStore.FullText,
		chatRepository:      chatRepo,
		runCtx:              runCtx,
		runCtxCancel:        cancel,
		config:              &config.Config{NetworkMode: pb.RpcAccount_LocalOnly},
		btHash:              hasher,
		forceFt:             make(chan struct{}),
		reindexLimiter:      newReindexLimiter(maxConcurrentSpaceReindexFor(runtime.GOOS), nil),
		spaceIndexers:       make(map[string]*spaceIndexer),
		techSpaceIdProvider: techSpaceIdProvider,
		spaces:              make(map[string]struct{}),
	}

	// registered after the store fixture and the mocks so it runs first on cleanup: the background
	// reindex passes stop and are waited for instead of running against the closed store and
	// finished mocks
	t.Cleanup(indxr.stopBackground)

	indexerFx := &fixture{
		indexer:               indxr,
		pickerFx:              picker,
		storageServiceFx:      clientStorage,
		objectStore:           objectStore,
		sourceFx:              sourceService,
		techSpaceIdProviderFx: techSpaceIdProvider,
	}
	return indexerFx
}

func TestPrepareSearchDocument_Success(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.SetSpaceId("spaceId1")
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"to index",
				blockbuilder.ID("blockId1"),
			),
		)))

	// Set up the object details to return non-deleted status
	indexerFx.store.SpaceIndex("spaceId1").UpdateObjectDetails(context.Background(), "objectId1", domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyIsDeleted: domain.Bool(false),
	}))

	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)
	indexerFx.pickerFx.EXPECT().TryRemoveFromCache(mock.Anything, "objectId1").Return(true, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "objectId1/b/blockId1", docs[0].Id)
	assert.Equal(t, "spaceId1", docs[0].SpaceId)
}

func TestPrepareSearchDocument_ParticipantDetailsOnly(t *testing.T) {
	indexerFx := newFixture(t)
	participantId := domain.NewParticipantId("spaceId1", "identity1")
	err := indexerFx.store.SpaceIndex("spaceId1").UpdateObjectDetails(context.Background(), participantId, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyName:           domain.String("John"),
		bundle.RelationKeyDescription:    domain.String("desc"),
		bundle.RelationKeyGlobalName:     domain.String("john.any"),
		bundle.RelationKeyIdentity:       domain.String("identity1"),
		bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
	}))
	require.NoError(t, err)

	// no GetObjectByFullID expectation is set: loading the participant into the
	// object cache would fail the test
	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: participantId, SpaceId: "spaceId1"}, nil)
	require.NoError(t, err)
	require.Len(t, docs, 2)

	byId := make(map[string]ftsearch.SearchDoc, len(docs))
	for _, doc := range docs {
		byId[doc.Id] = doc
	}
	nameDoc, ok := byId[domain.NewObjectPathWithRelation(participantId, bundle.RelationKeyName.String()).String()]
	require.True(t, ok)
	assert.Equal(t, "John", nameDoc.Title)
	assert.Empty(t, nameDoc.Text)
	assert.Equal(t, "spaceId1", nameDoc.SpaceId)

	descDoc, ok := byId[domain.NewObjectPathWithRelation(participantId, bundle.RelationKeyDescription.String()).String()]
	require.True(t, ok)
	assert.Equal(t, "desc", descDoc.Text)
	assert.Empty(t, descDoc.Title)
}

func TestPrepareSearchDocument_ParticipantMissingRecord(t *testing.T) {
	indexerFx := newFixture(t)
	participantId := domain.NewParticipantId("spaceId1", "identity1")

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: participantId, SpaceId: "spaceId1"}, nil)

	require.NoError(t, err)
	assert.Empty(t, docs)
}

func TestPrepareSearchDocument_Empty_NotIndexing(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.SetSpaceId("spaceId1")
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"",
				blockbuilder.ID("blockId1"),
			),
		)))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 0)
}

func TestPrepareSearchDocument_NoIndexableType(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")

	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"to index",
				blockbuilder.ID("blockId1"),
			),
		)))
	smartTest.SetType(coresb.SmartBlockTypeDate)
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.Len(t, docs, 0)
	assert.NoError(t, err)
}

func TestPrepareSearchDocument_NoTextBlock(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	// Setting no text block
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
	))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.Len(t, docs, 0)
	assert.NoError(t, err)
}

func TestPrepareSearchDocument_RelationShortText_Success(t *testing.T) {
	indexerFx := newFixture(t)
	key := domain.RelationKey("shortName")
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		key: domain.String("Title Text"),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	fetcher := mock_relationutils.NewMockRelationFormatFetcher(t)
	fetcher.EXPECT().GetRelationFormatByKey(mock.Anything, mock.Anything).RunAndReturn(func(_ string, key domain.RelationKey) (model.RelationFormat, error) {
		return model.RelationFormat_shorttext, nil
	})
	indexerFx.formatFetcher = fetcher

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	assert.Len(t, docs, 1)
	assert.Equal(t, "objectId1/r/shortName", docs[0].Id)
	assert.Equal(t, "Title Text", docs[0].Text)
	assert.Equal(t, "", docs[0].Title)
}

func TestPrepareSearchDocument_System_Plural_Success(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).AddRelationLinks(&model.RelationLink{
		Key:    bundle.RelationKeyPluralName.String(),
		Format: model.RelationFormat_shorttext,
	})
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyPluralName: domain.String("Plural title Text"),
	}))
	smartTest.Doc.(*state.State).SetLocalDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyResolvedLayout: domain.Int64(0),
	}))
	smartTest.Doc.Layout()
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	assert.Len(t, docs, 1)
	assert.Equal(t, "objectId1/r/pluralName", docs[0].Id)
	assert.Equal(t, "", docs[0].Text)
	assert.Equal(t, "Plural title Text", docs[0].Title)
}

func TestPrepareSearchDocument_RelationLongText_Success(t *testing.T) {
	indexerFx := newFixture(t)
	key := domain.RelationKey("longName")
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		key: domain.String("Title Text"),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	fetcher := mock_relationutils.NewMockRelationFormatFetcher(t)
	fetcher.EXPECT().GetRelationFormatByKey(mock.Anything, mock.Anything).RunAndReturn(func(_ string, key domain.RelationKey) (model.RelationFormat, error) {
		return model.RelationFormat_longtext, nil
	})
	indexerFx.formatFetcher = fetcher

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	assert.Len(t, docs, 1)
	assert.Equal(t, "objectId1/r/longName", docs[0].Id)
	assert.Equal(t, "Title Text", docs[0].Text)
	assert.Equal(t, "", docs[0].Title)
}

func TestPrepareSearchDocument_RelationText_EmptyValue(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).AddRelationLinks(&model.RelationLink{
		Key:    bundle.RelationKeyName.String(),
		Format: model.RelationFormat_shorttext,
	})
	// Empty value for relation key
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyName: domain.String(""),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	require.NoError(t, err)
	require.Len(t, docs, 0)
}

func TestPrepareSearchDocument_RelationText_WrongFormat(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	// Relation with non-indexable format (date)
	smartTest.Doc.(*state.State).AddRelationLinks(&model.RelationLink{
		Key:    bundle.RelationKeyAddedDate.String(),
		Format: model.RelationFormat_date,
	})
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyAddedDate: domain.String("some value"),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 0)
}

func TestPrepareSearchDocument_RelationEmail_Indexable(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).AddRelationLinks(&model.RelationLink{
		Key:    "email",
		Format: model.RelationFormat_email,
	})
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		"email": domain.String("user@example.com"),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "user@example.com", docs[0].Text)
}

func TestPrepareSearchDocument_RelationNumber_Success(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).AddRelationLinks(&model.RelationLink{
		Key:    bundle.RelationKeyHeightInPixels.String(),
		Format: model.RelationFormat_number,
	})
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyHeightInPixels: domain.Float64(100),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "100", docs[0].Text)
}

func TestPrepareSearchDocument_RelationNumber_Decimal(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).AddRelationLinks(&model.RelationLink{
		Key:    bundle.RelationKeyHeightInPixels.String(),
		Format: model.RelationFormat_number,
	})
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyHeightInPixels: domain.Float64(3.5),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "3.5", docs[0].Text)
}

func TestPrepareSearchDocument_ReadonlyRelation_FileExt(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.Doc.(*state.State).AddRelationLinks(&model.RelationLink{
		Key:    bundle.RelationKeyFileExt.String(),
		Format: model.RelationFormat_longtext,
	})
	smartTest.Doc.(*state.State).SetDetails(domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyFileExt: domain.String("pdf"),
	}))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "pdf", docs[0].Text)
}

func TestPrepareSearchDocument_BlockText_LessThanMaxSize(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"Text content less than max size",
				blockbuilder.ID("blockId1"),
			),
		)))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "objectId1/b/blockId1", docs[0].Id)
	assert.Equal(t, "Text content less than max size", docs[0].Text)
}

func TestPrepareSearchDocument_BlockText_EqualToMaxSize(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	maxSize := ftBlockMaxSize
	textContent := strings.Repeat("a", maxSize) // Text content equal to max size
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				textContent,
				blockbuilder.ID("blockId1"),
			),
		)))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "objectId1/b/blockId1", docs[0].Id)
	assert.Equal(t, textContent, docs[0].Text)
}

func TestPrepareSearchDocument_BlockText_GreaterThanMaxSize(t *testing.T) {
	indexerFx := newFixture(t)
	smartTest := smarttest.New("objectId1")
	maxSize := ftBlockMaxSize
	textContent := strings.Repeat("a", maxSize+1) // Text content greater than max size
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				textContent,
				blockbuilder.ID("blockId1"),
			),
		)))
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: "objectId1", SpaceId: "spaceId1"}, nil)
	assert.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "objectId1/b/blockId1", docs[0].Id)
	assert.Equal(t, maxSize, len(docs[0].Text))
}

func TestRunFullTextIndexer(t *testing.T) {
	indexerFx := newFixture(t)
	for i := range 10 {
		objectId := "objectId" + strconv.Itoa(i)

		// Set up object details to mark as not deleted
		indexerFx.store.SpaceIndex("spaceId1").UpdateObjectDetails(context.Background(), objectId, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:        domain.String(objectId),
			bundle.RelationKeyIsDeleted: domain.Bool(false),
		}))

		smartTest := smarttest.New(objectId)
		smartTest.SetSpaceId("spaceId1")
		smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text(
					"Text content",
					blockbuilder.ID("blockId1"),
				),
			)))
		indexerFx.store.AddToIndexQueue(context.Background(), domain.FullID{ObjectID: objectId, SpaceID: "spaceId1"})
		indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil).Once()
	}

	indexerFx.OnSpaceLoad("spaceId1")
	// Verify that the space was loaded
	spaces := indexerFx.activeSpaces()
	assert.Contains(t, spaces, "spaceId1", "Space should be in active spaces")

	// Check queue before processing
	queuedIds, err := indexerFx.store.ListIdsFromFullTextQueue([]string{"spaceId1"}, 0)
	require.NoError(t, err)
	assert.Len(t, queuedIds, 10, "Should have 10 items in queue")

	indexerFx.runFullTextIndexer(context.Background())

	// Check queue after processing
	queuedIds, err = indexerFx.store.ListIdsFromFullTextQueue([]string{"spaceId1"}, 0)
	require.NoError(t, err)
	assert.Len(t, queuedIds, 0, "Queue should be empty after processing")

	count, _ := indexerFx.ftsearch.DocCount()
	assert.Equal(t, 10, int(count))
	count, _ = indexerFx.ftsearch.DocCount()
	assert.Equal(t, 10, int(count))

	for i := range 10 {
		content := "Text content"
		if i <= 3 {
			content = "Text content new"
		}
		objectId := "objectId" + strconv.Itoa(i)

		// Object details are already set from the first run, no need to update

		smartTest := smarttest.New(objectId)
		smartTest.SetSpaceId("spaceId1")
		smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text(
					content,
					blockbuilder.ID("blockId1"),
				),
			)))
		indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil).Once()
		indexerFx.store.AddToIndexQueue(context.Background(), domain.FullID{ObjectID: objectId, SpaceID: "spaceId1"})

	}

	indexerFx.runFullTextIndexer(context.Background())

	count, _ = indexerFx.ftsearch.DocCount()
	assert.Equal(t, 10, int(count))

}

func TestRunFullTextIndexer_Minimal(t *testing.T) {
	indexerFx := newFixture(t)

	// Set up a single object
	objectId := "testObject1"
	indexerFx.store.SpaceIndex("spaceId1").UpdateObjectDetails(context.Background(), objectId, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:        domain.String(objectId),
		bundle.RelationKeyIsDeleted: domain.Bool(false),
	}))

	smartTest := smarttest.New(objectId)
	smartTest.SetSpaceId("spaceId1")
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"Hello World",
				blockbuilder.ID("blockId1"),
			),
		)))

	// Add to queue
	_, _, err := indexerFx.store.AddToIndexQueue(context.Background(), domain.FullID{ObjectID: objectId, SpaceID: "spaceId1"})
	require.NoError(t, err)

	// Set up mock expectations
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil).Once()
	// TryRemoveFromCache is already mocked with a wildcard in the fixture

	// Load space
	indexerFx.OnSpaceLoad("spaceId1")

	// Check queue before indexing
	queuedBefore, err := indexerFx.store.ListIdsFromFullTextQueue([]string{"spaceId1"}, 0)
	require.NoError(t, err)
	assert.Len(t, queuedBefore, 1, "Should have 1 item in queue before indexing")

	// Run indexer
	err = indexerFx.runFullTextIndexer(context.Background())
	require.NoError(t, err)

	// Check queue after indexing
	queuedAfter, err := indexerFx.store.ListIdsFromFullTextQueue([]string{"spaceId1"}, 0)
	require.NoError(t, err)
	assert.Len(t, queuedAfter, 0, "Queue should be empty after indexing")

	// Check if document was indexed
	count, err := indexerFx.ftsearch.DocCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count, "Should have indexed 1 document")

	// Also verify that we can iterate over the indexed document
	var foundDoc bool
	err = indexerFx.ftsearch.Iterate(objectId, []string{"Title", "Text"}, func(doc *ftsearch.SearchDoc) bool {
		foundDoc = true
		t.Logf("Found document: %+v", doc)
		return true
	})
	require.NoError(t, err)
	assert.True(t, foundDoc, "Should find the indexed document")
}

func TestFTSearchDirect(t *testing.T) {
	indexerFx := newFixture(t)

	// Test direct indexing
	err := indexerFx.ftsearch.Index(ftsearch.SearchDoc{
		Id:      "testId",
		SpaceId: "spaceId1",
		Text:    "Hello World",
	})
	require.NoError(t, err)

	count, err := indexerFx.ftsearch.DocCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count, "Should have 1 document after direct index")
}

func TestPrepareSearchDocumentWithDetails(t *testing.T) {
	indexerFx := newFixture(t)

	objectId := "testObject1"
	// Set up object details to mark as not deleted
	err := indexerFx.store.SpaceIndex("spaceId1").UpdateObjectDetails(context.Background(), objectId, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:        domain.String(objectId),
		bundle.RelationKeyIsDeleted: domain.Bool(false),
	}))
	require.NoError(t, err)

	smartTest := smarttest.New(objectId)
	smartTest.SetSpaceId("spaceId1")
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"Hello World",
				blockbuilder.ID("blockId1"),
			),
		)))

	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)
	indexerFx.pickerFx.EXPECT().TryRemoveFromCache(mock.Anything, objectId).Return(true, nil)

	docs, _, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{ObjectId: objectId, SpaceId: "spaceId1"}, nil)
	require.NoError(t, err)
	require.Len(t, docs, 1, "Should prepare 1 document")
	assert.Equal(t, "testObject1/b/blockId1", docs[0].Id)
	assert.Equal(t, "spaceId1", docs[0].SpaceId)
	assert.Equal(t, "Hello World", docs[0].Text)
}

func TestAutoBatcherSimple(t *testing.T) {
	indexerFx := newFixture(t)

	// First, verify that the index is working with direct indexing
	err := indexerFx.ftsearch.Index(ftsearch.SearchDoc{
		Id:      "direct1",
		SpaceId: "space1",
		Text:    "Direct Index",
	})
	require.NoError(t, err)

	count, err := indexerFx.ftsearch.DocCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count, "Direct indexing should work")

	// Now test the batcher
	batcher := indexerFx.ftsearch.NewAutoBatcher()

	// Add a document
	err = batcher.UpsertDoc(ftsearch.SearchDoc{
		Id:      "test1",
		SpaceId: "space1",
		Text:    "Hello World",
	})
	require.NoError(t, err)

	// Finish batch
	ftIndexSeq, err := batcher.Finish()
	require.NoError(t, err)
	t.Logf("Batcher returned ftIndexSeq: %d", ftIndexSeq)
	assert.NotEqual(t, uint64(0), ftIndexSeq, "ftIndexSeq should not be 0 after indexing a document")

	var foundDoc bool
	err = indexerFx.ftsearch.Iterate("test1", []string{"Text"}, func(doc *ftsearch.SearchDoc) bool {
		t.Logf("Found document in batch: %+v", doc)
		foundDoc = true
		assert.Equal(t, "Hello World", doc.Text, "Document text should match")
		return true
	})
	require.NoError(t, err)
	assert.True(t, foundDoc, "Should find the indexed document in the batch")
	// Check if document was indexed
	count, err = indexerFx.ftsearch.DocCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(2), count, "Should have 2 documents after batch (1 direct + 1 batched)")
}

func TestAutoBatcherUpdate(t *testing.T) {
	indexerFx := newFixture(t)

	// First, index a document with initial content
	err := indexerFx.ftsearch.Index(ftsearch.SearchDoc{
		Id:      "updateTest1",
		SpaceId: "space1",
		Text:    "Initial Content",
		Title:   "Initial Title",
	})
	require.NoError(t, err)

	// Verify initial content
	var foundInitial bool
	err = indexerFx.ftsearch.Iterate("updateTest1", []string{"Text", "Title"}, func(doc *ftsearch.SearchDoc) bool {
		foundInitial = true
		assert.Equal(t, "Initial Content", doc.Text)
		assert.Equal(t, "Initial Title", doc.Title)
		return true
	})
	require.NoError(t, err)
	assert.True(t, foundInitial, "Should find the initial document")

	// Now update the document using the batcher
	batcher := indexerFx.ftsearch.NewAutoBatcher()

	err = batcher.UpsertDoc(ftsearch.SearchDoc{
		Id:      "updateTest1",
		SpaceId: "space1",
		Text:    "Updated Content",
		Title:   "Updated Title",
	})
	require.NoError(t, err)

	// Finish batch
	ftIndexSeq, err := batcher.Finish()
	require.NoError(t, err)
	assert.NotEqual(t, uint64(0), ftIndexSeq, "ftIndexSeq should not be 0 after updating a document")

	// Verify updated content
	var foundUpdated bool
	err = indexerFx.ftsearch.Iterate("updateTest1", []string{"Text", "Title"}, func(doc *ftsearch.SearchDoc) bool {
		foundUpdated = true
		assert.Equal(t, "Updated Content", doc.Text, "Text should be updated")
		assert.Equal(t, "Updated Title", doc.Title, "Title should be updated")
		return true
	})
	require.NoError(t, err)
	assert.True(t, foundUpdated, "Should find the updated document")

	// Verify still only one document (not duplicated)
	count, err := indexerFx.ftsearch.DocCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count, "Should still have only 1 document after update")
}

func TestPrepareSearchDocument_Reindex_Removed(t *testing.T) {
	indexerFx := newFixture(t)
	indexerFx.ftsearch.Index(ftsearch.SearchDoc{Id: "objectId1/r/blockId1", SpaceId: "spaceId1"})
	indexerFx.ftsearch.Index(ftsearch.SearchDoc{Id: "objectId1/r/blockId2", SpaceId: "spaceId1"})

	count, _ := indexerFx.ftsearch.DocCount()
	assert.Equal(t, uint64(2), count)

	// Set up object details to mark as not deleted
	indexerFx.store.SpaceIndex("spaceId1").UpdateObjectDetails(context.Background(), "objectId1", domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:        domain.String("objectId1"),
		bundle.RelationKeyIsDeleted: domain.Bool(false),
	}))

	smartTest := smarttest.New("objectId1")
	smartTest.SetSpaceId("spaceId1")
	smartTest.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"to index",
				blockbuilder.ID("blockId1"),
			),
		)))
	indexerFx.store.AddToIndexQueue(context.Background(), domain.FullID{ObjectID: "objectId1", SpaceID: "spaceId1"})
	indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(smartTest, nil)
	indexerFx.OnSpaceLoad("spaceId1")
	indexerFx.runFullTextIndexer(context.Background())

	count, _ = indexerFx.ftsearch.DocCount()
	assert.Equal(t, uint64(1), count)
}

func TestPrepareSearchDocs_ChatObject(t *testing.T) {
	chatId := "chatId1"
	spaceId := "spaceId1"

	// chat message docs are streamed into the sink, not returned
	collectDocs := func(docs *[]ftsearch.SearchDoc) func(doc ftsearch.SearchDoc) error {
		return func(doc ftsearch.SearchDoc) error {
			*docs = append(*docs, doc)
			return nil
		}
	}

	t.Run("all messages", func(t *testing.T) {
		// given
		indexerFx := newFixture(t)
		repo, err := indexerFx.chatRepository.Repository(spaceId, chatId)
		require.NoError(t, err)

		err = repo.AddTestMessage(context.Background(), &chatmodel.Message{
			ChatMessage: &model.ChatMessage{
				Id:      "msg1",
				Message: &model.ChatMessageMessageContent{Text: "Hello world"},
				OrderId: "o1",
			},
		})
		require.NoError(t, err)

		err = repo.AddTestMessage(context.Background(), &chatmodel.Message{
			ChatMessage: &model.ChatMessage{
				Id:      "msg2",
				Message: &model.ChatMessageMessageContent{Text: "Test message"},
				OrderId: "o2",
			},
		})
		require.NoError(t, err)

		// when
		var docs []ftsearch.SearchDoc
		returned, isChat, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{
			ObjectId:   chatId,
			SpaceId:    spaceId,
			MsgOrderId: objectstore.FtAllOrderId,
		}, collectDocs(&docs))

		// then
		assert.NoError(t, err)
		assert.True(t, isChat)
		assert.Empty(t, returned)
		require.Len(t, docs, 2)

		assert.Equal(t, chatId+"/m/msg1", docs[0].Id)
		assert.Equal(t, spaceId, docs[0].SpaceId)
		assert.Contains(t, docs[0].Text, "Hello world")

		assert.Equal(t, chatId+"/m/msg2", docs[1].Id)
		assert.Equal(t, spaceId, docs[1].SpaceId)
		assert.Contains(t, docs[1].Text, "Test message")
	})

	t.Run("a full backfill does not index a deleted discussion comment", func(t *testing.T) {
		// given
		indexerFx := newFixture(t)
		repo, err := indexerFx.chatRepository.Repository(spaceId, chatId)
		require.NoError(t, err)
		require.NoError(t, repo.AddTestMessage(context.Background(), &chatmodel.Message{
			ChatMessage: &model.ChatMessage{Id: "msgLive", Message: &model.ChatMessageMessageContent{Text: "Hello world"}, OrderId: "o1"},
		}))
		deleted := &chatmodel.Message{
			ChatMessage: &model.ChatMessage{Id: "msgDeleted", Message: &model.ChatMessageMessageContent{Text: "gone"}, OrderId: "o2"},
		}
		deleted.MakeTombstone()
		require.NoError(t, repo.AddTestMessage(context.Background(), deleted))

		// when
		var docs []ftsearch.SearchDoc
		_, _, err = indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{
			ObjectId:   chatId,
			SpaceId:    spaceId,
			MsgOrderId: objectstore.FtAllOrderId,
		}, collectDocs(&docs))

		// then
		require.NoError(t, err)
		require.Len(t, docs, 1)
		assert.Equal(t, chatId+"/m/msgLive", docs[0].Id)
	})

	t.Run("messages by orderId", func(t *testing.T) {
		// given
		indexerFx := newFixture(t)
		repo, err := indexerFx.chatRepository.Repository(spaceId, chatId)
		require.NoError(t, err)

		for i := 1; i <= 5; i++ {
			err = repo.AddTestMessage(context.Background(), &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Id:      fmt.Sprintf("msg%d", i),
					Message: &model.ChatMessageMessageContent{Text: fmt.Sprintf("Message %d", i)},
					OrderId: fmt.Sprintf("o%d", i),
				},
			})
			require.NoError(t, err)
		}

		// when
		var docs []ftsearch.SearchDoc
		_, isChat, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{
			ObjectId:   chatId,
			SpaceId:    spaceId,
			MsgOrderId: "o3",
		}, collectDocs(&docs))

		// then
		assert.NoError(t, err)
		assert.True(t, isChat)
		// Should get msg3, msg4, msg5 (3 messages)
		assert.GreaterOrEqual(t, len(docs), 3)
	})

	t.Run("all messages streamed", func(t *testing.T) {
		// given
		indexerFx := newFixture(t)
		repo, err := indexerFx.chatRepository.Repository(spaceId, chatId)
		require.NoError(t, err)

		totalMessages := 150
		for i := 1; i <= totalMessages; i++ {
			err = repo.AddTestMessage(context.Background(), &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Id:      fmt.Sprintf("msg%03d", i),
					Message: &model.ChatMessageMessageContent{Text: fmt.Sprintf("Message %d", i)},
					OrderId: fmt.Sprintf("o%03d", i),
				},
			})
			require.NoError(t, err)
		}

		// when
		var docs []ftsearch.SearchDoc
		_, isChat, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{
			ObjectId:   chatId,
			SpaceId:    spaceId,
			MsgOrderId: objectstore.FtAllOrderId,
		}, collectDocs(&docs))

		// then
		require.NoError(t, err)
		assert.True(t, isChat)
		require.Len(t, docs, totalMessages)

		// Verify all messages are present
		docIds := make(map[string]struct{}, len(docs))
		for _, doc := range docs {
			docIds[doc.Id] = struct{}{}
		}
		assert.Contains(t, docIds, chatId+"/m/msg001")
		assert.Contains(t, docIds, chatId+fmt.Sprintf("/m/msg%03d", totalMessages))
	})

	t.Run("full reindex streams docs into the index via the batcher", func(t *testing.T) {
		// given
		indexerFx := newFixture(t)
		repo, err := indexerFx.chatRepository.Repository(spaceId, chatId)
		require.NoError(t, err)

		totalMessages := 150
		for i := 1; i <= totalMessages; i++ {
			err = repo.AddTestMessage(context.Background(), &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Id:      fmt.Sprintf("msg%03d", i),
					Message: &model.ChatMessageMessageContent{Text: fmt.Sprintf("Message %d", i)},
					OrderId: fmt.Sprintf("o%03d", i),
				},
			})
			require.NoError(t, err)
		}
		err = indexerFx.store.AddChatMessageToIndexQueue(context.Background(),
			domain.FullID{SpaceID: spaceId, ObjectID: chatId}, objectstore.FtAllOrderId)
		require.NoError(t, err)
		indexerFx.OnSpaceLoad(spaceId)

		// when
		err = indexerFx.runFullTextIndexer(context.Background())

		// then
		require.NoError(t, err)
		count, err := indexerFx.ftsearch.DocCount()
		require.NoError(t, err)
		assert.Equal(t, uint64(totalMessages), count)

		indexedIds := make(map[string]struct{})
		err = indexerFx.ftsearch.Iterate(chatId, []string{"Text"}, func(doc *ftsearch.SearchDoc) bool {
			indexedIds[doc.Id] = struct{}{}
			return true
		})
		require.NoError(t, err)
		assert.Contains(t, indexedIds, chatId+"/m/msg001")
		assert.Contains(t, indexedIds, chatId+fmt.Sprintf("/m/msg%03d", totalMessages))
	})

	t.Run("chat object", func(t *testing.T) {
		// given
		indexerFx := newFixture(t)

		indexerFx.store.SpaceIndex(spaceId).UpdateObjectDetails(context.Background(), chatId, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:          domain.String(chatId),
			bundle.RelationKeyIsDeleted:   domain.Bool(false),
			bundle.RelationKeyLayout:      domain.Int64(int64(model.ObjectType_chatDerived)),
			bundle.RelationKeyName:        domain.String("General"),
			bundle.RelationKeyDescription: domain.String("This is a general chat object"),
		}))

		chatObject := smarttest.New(chatId)
		chatObject.SetSpaceId(spaceId)
		chatObject.SetType(coresb.SmartBlockTypeChatDerivedObject)

		indexerFx.pickerFx.EXPECT().GetObjectByFullID(mock.Anything, mock.Anything).Return(chatObject, nil)

		// when
		docs, isChat, err := indexerFx.prepareSearchDocs(context.Background(), domain.FullTextQueuedObject{
			ObjectId: chatId,
			SpaceId:  spaceId,
		}, nil)

		// then
		assert.NoError(t, err)
		assert.True(t, isChat)
		assert.Len(t, docs, 0)
	})

}
