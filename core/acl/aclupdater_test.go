package acl

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/cheggaaa/mb/v3"
	"github.com/globalsign/mgo/bson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/kanban/mock_kanban"
	subscriptionservice "github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/mock_space"
	"github.com/anyproto/anytype-heart/tests/testutil"

	"github.com/anyproto/anytype-heart/core/acl/mock_acl"
)

type dummyCollectionService struct{}

func (d *dummyCollectionService) Init(a *app.App) (err error) {
	return nil
}

func (d *dummyCollectionService) Name() (name string) {
	return "dummyCollectionService"
}

func (d *dummyCollectionService) SubscribeForCollection(collectionID string, subscriptionID string) ([]string, <-chan []string, error) {
	return nil, nil, nil
}

func (d *dummyCollectionService) UnsubscribeFromCollection(collectionID string, subscriptionID string) error {
	return nil
}

type aclUpdaterFixture struct {
	*aclUpdater
	// setRefused tells whether the nodes take the writes of the account to the space
	setRefused func(spaceId string, isRefused bool)
	// looks is the number of times a job of the space was about to run
	looks func(spaceId string) int

	objectStore     *objectstore.StoreFixture
	remover         *mock_acl.MockparticipantRemover
	eventQueue      *mb.MB[*pb.EventMessage]
	spaceService    *mock_space.MockService
	crossSpaceSub   crossspacesub.Service
	pubKeys         []crypto.PubKey
	testOwnIdentity string
	techSpaceId     string
	spaceIds        []string
}

func newAclUpdaterFixture(t *testing.T) *aclUpdaterFixture {
	ctx := context.Background()
	a := &app.App{}

	var pubKeys []crypto.PubKey
	for i := 0; i < 10; i++ {
		_, pubKey, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		pubKeys = append(pubKeys, pubKey)
	}

	testOwnIdentity := pubKeys[0].Account()

	techSpaceId := "tech." + bson.NewObjectId().Hex()

	var spaceIds []string
	for i := 0; i < 5; i++ {
		spaceIds = append(spaceIds, fmt.Sprintf("space%d.%d", i, i))
	}

	eventQueue := mb.New[*pb.EventMessage](0)
	kanbanService := mock_kanban.NewMockService(t)
	eventSender := mock_event.NewMockSender(t)
	eventSender.EXPECT().Broadcast(mock.Anything).Run(func(e *pb.Event) {
		for _, msg := range e.Messages {
			eventQueue.Add(context.Background(), msg)
		}
	}).Maybe()
	objectStore := objectstore.NewStoreFixture(t)
	collService := &dummyCollectionService{}
	subscriptionService := subscriptionservice.New()
	spaceService := mock_space.NewMockService(t)
	spaceService.EXPECT().TechSpaceId().Return(techSpaceId).Maybe()

	a.Register(testutil.PrepareMock(ctx, a, kanbanService))
	a.Register(testutil.PrepareMock(ctx, a, eventSender))
	a.Register(objectStore)
	a.Register(collService)
	a.Register(subscriptionService)
	a.Register(testutil.PrepareMock(ctx, a, spaceService))

	crossSpaceSub := crossspacesub.New()
	a.Register(crossSpaceSub)

	err := a.Start(ctx)
	require.NoError(t, err)

	remover := mock_acl.NewMockparticipantRemover(t)
	refusedMu := &sync.Mutex{}
	refused := map[string]bool{}

	looks := map[string]int{}
	updater, _ := newAclUpdater(aclUpdaterDeps{
		id:                   "test-updater",
		ownIdentity:          testOwnIdentity,
		techSpaceId:          techSpaceId,
		crossSpaceSubService: crossSpaceSub,
		subscriptionService:  subscriptionService,
		remover:              remover,
		canWrite: func(spaceId string) bool {
			refusedMu.Lock()
			defer refusedMu.Unlock()
			looks[spaceId]++
			return !refused[spaceId]
		},
		defaultTimeout: 100 * time.Millisecond,
		maxTimeout:     1 * time.Second,
		requestTimeout: 1 * time.Second,
	})

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		err = updater.Close()
		assert.NoError(t, err)
		err = a.Close(closeCtx)
		require.NoError(t, err)
	})

	return &aclUpdaterFixture{
		setRefused: func(spaceId string, isRefused bool) {
			refusedMu.Lock()
			defer refusedMu.Unlock()
			refused[spaceId] = isRefused
		},
		looks: func(spaceId string) int {
			refusedMu.Lock()
			defer refusedMu.Unlock()
			return looks[spaceId]
		},
		aclUpdater:      updater,
		objectStore:     objectStore,
		remover:         remover,
		eventQueue:      eventQueue,
		spaceService:    spaceService,
		crossSpaceSub:   crossSpaceSub,
		pubKeys:         pubKeys,
		testOwnIdentity: testOwnIdentity,
		techSpaceId:     techSpaceId,
		spaceIds:        spaceIds,
	}
}

func givenSpaceViewObject(id string, targetSpaceId string, creator string) objectstore.TestObject {
	return objectstore.TestObject{
		bundle.RelationKeyId:                 domain.String(id),
		bundle.RelationKeyTargetSpaceId:      domain.String(targetSpaceId),
		bundle.RelationKeyResolvedLayout:     domain.Int64(int64(model.ObjectType_spaceView)),
		bundle.RelationKeySpaceAccountStatus: domain.Int64(int64(model.SpaceStatus_SpaceActive)),
		bundle.RelationKeySpaceLocalStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
		bundle.RelationKeyCreator:            domain.String(creator),
	}
}

func givenParticipantObject(spaceId string, identity string, status model.ParticipantStatus) objectstore.TestObject {
	participantId := domain.NewParticipantId(spaceId, identity)
	return objectstore.TestObject{
		bundle.RelationKeyId:                domain.String(participantId),
		bundle.RelationKeySpaceId:           domain.String(spaceId),
		bundle.RelationKeyIdentity:          domain.String(identity),
		bundle.RelationKeyResolvedLayout:    domain.Int64(int64(model.ObjectType_participant)),
		bundle.RelationKeyParticipantStatus: domain.Int64(int64(status)),
	}
}

func TestAclUpdater_Run(t *testing.T) {
	t.Run("processes removing participants from own spaces", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		removingIdentity := fx.pubKeys[1].Account()
		spaceId := fx.spaceIds[0]

		done := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.MatchedBy(func(identities []crypto.PubKey) bool {
			if len(identities) != 1 {
				return false
			}
			return identities[0].Account() == removingIdentity
		})).Run(func(ctx context.Context, spaceId string, identities []crypto.PubKey) {
			close(done)
		}).Return(nil).Once()

		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", spaceId, fx.testOwnIdentity),
		})

		err := fx.Run(ctx)
		require.NoError(t, err)

		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, removingIdentity, model.ParticipantStatus_Removing),
		})

		<-done
	})

	t.Run("ignores participants from spaces not owned by us", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", fx.spaceIds[0], fx.pubKeys[2].Account()),
		})

		err := fx.Run(ctx)
		require.NoError(t, err)

		fx.objectStore.AddObjects(t, fx.spaceIds[0], []objectstore.TestObject{
			givenParticipantObject(fx.spaceIds[0], fx.pubKeys[3].Account(), model.ParticipantStatus_Removing),
		})

		time.Sleep(200 * time.Millisecond)
	})

	t.Run("handles multiple removing participants", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		identity1 := fx.pubKeys[1].Account()
		identity2 := fx.pubKeys[2].Account()
		spaceId := fx.spaceIds[0]

		done1 := make(chan struct{})
		done2 := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.MatchedBy(func(identities []crypto.PubKey) bool {
			return len(identities) == 1 && identities[0].Account() == identity1
		})).Run(func(ctx context.Context, spaceId string, identities []crypto.PubKey) {
			close(done1)
		}).Return(nil).Once()

		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.MatchedBy(func(identities []crypto.PubKey) bool {
			return len(identities) == 1 && identities[0].Account() == identity2
		})).Run(func(ctx context.Context, spaceId string, identities []crypto.PubKey) {
			close(done2)
		}).Return(nil).Once()

		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", spaceId, fx.testOwnIdentity),
		})

		err := fx.Run(ctx)
		require.NoError(t, err)

		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, identity1, model.ParticipantStatus_Removing),
			givenParticipantObject(spaceId, identity2, model.ParticipantStatus_Removing),
		})

		<-done1
		<-done2
	})

	t.Run("retries on error with backoff", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		identity := fx.pubKeys[1].Account()
		spaceId := fx.spaceIds[0]

		retryDone := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Return(assert.AnError).Once()
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Run(func(ctx context.Context, spaceId string, identities []crypto.PubKey) {
				close(retryDone)
			}).Return(nil).Once()

		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", spaceId, fx.testOwnIdentity),
		})

		err := fx.Run(ctx)
		require.NoError(t, err)

		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, identity, model.ParticipantStatus_Removing),
		})

		<-retryDone
	})

	t.Run("stops retrying on ErrRequestNotExists", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		identity := fx.pubKeys[1].Account()
		spaceId := fx.spaceIds[0]

		errorDone := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Run(func(ctx context.Context, spaceId string, identities []crypto.PubKey) {
				close(errorDone)
			}).Return(ErrRequestNotExists).Once()
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", spaceId, fx.testOwnIdentity),
		})
		err := fx.Run(ctx)
		require.NoError(t, err)

		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, identity, model.ParticipantStatus_Removing),
		})
		<-errorDone
	})

	t.Run("handles participant status change from removing to active", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		identity := fx.pubKeys[1].Account()
		spaceId := fx.spaceIds[0]

		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", spaceId, fx.testOwnIdentity),
		})
		err := fx.Run(ctx)
		require.NoError(t, err)

		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, identity, model.ParticipantStatus_Active),
		})
		time.Sleep(100 * time.Millisecond)

		statusDone := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Run(func(ctx context.Context, spaceId string, identities []crypto.PubKey) {
				close(statusDone)
			}).Return(nil).Once()
		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, identity, model.ParticipantStatus_Removing),
		})
		<-statusDone
	})

	t.Run("handles space addition after updater start", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err := fx.Run(ctx)
		require.NoError(t, err)

		spaceId := fx.spaceIds[0]
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", spaceId, fx.testOwnIdentity),
		})

		identity := fx.pubKeys[1].Account()
		spaceDone := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Run(func(ctx context.Context, spaceId string, identities []crypto.PubKey) {
				close(spaceDone)
			}).Return(nil).Once()

		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, identity, model.ParticipantStatus_Removing),
		})

		<-spaceDone
	})
}

func waitDone(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal(msg)
	}
}

func TestAclUpdater_SelfRemove(t *testing.T) {
	t.Run("triggers self removal when space is deleted for non-creator", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId := fx.spaceIds[0]
		creatorIdentity := fx.pubKeys[2].Account()
		spaceViewId := "spaceView1"

		done := make(chan struct{})
		fx.remover.EXPECT().Leave(mock.Anything, spaceId).
			Run(func(ctx context.Context, spaceId string) {
				close(done)
			}).Return(nil).Once()

		err := fx.Run(ctx)
		require.NoError(t, err)

		// Add space view with status SpaceDeleted for a space we're not the creator of
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		waitDone(t, done, "timed out waiting for Leave")
	})

	t.Run("does not trigger for spaces we created", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId := fx.spaceIds[0]
		spaceViewId := "spaceView1"
		ownParticipantId := domain.NewParticipantId(fx.techSpaceId, fx.testOwnIdentity)

		err := fx.Run(ctx)
		require.NoError(t, err)

		// Add space view with status SpaceDeleted for a space we created
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(ownParticipantId),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		// Wait to ensure no call is made
		time.Sleep(200 * time.Millisecond)
	})

	t.Run("does not trigger if already removing", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId := fx.spaceIds[0]
		creatorIdentity := fx.pubKeys[2].Account()
		spaceViewId := "spaceView1"

		err := fx.Run(ctx)
		require.NoError(t, err)

		// Add space view with MyParticipantStatus as Removing
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Removing)),
			},
		})

		// Wait to ensure no call is made
		time.Sleep(200 * time.Millisecond)
	})

	t.Run("does not trigger if space is not deleted", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId := fx.spaceIds[0]
		creatorIdentity := fx.pubKeys[2].Account()
		spaceViewId := "spaceView1"

		err := fx.Run(ctx)
		require.NoError(t, err)

		// Add space view with SpaceAccountStatus as Active (not deleted)
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceActive)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		// Wait to ensure no call is made
		time.Sleep(200 * time.Millisecond)
	})

	t.Run("handles status change to deleted", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId := fx.spaceIds[0]
		creatorIdentity := fx.pubKeys[2].Account()
		spaceViewId := "spaceView1"

		err := fx.Run(ctx)
		require.NoError(t, err)

		// First add space view with active status
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceActive)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		time.Sleep(100 * time.Millisecond)

		done := make(chan struct{})
		fx.remover.EXPECT().Leave(mock.Anything, spaceId).
			Run(func(ctx context.Context, spaceId string) {
				close(done)
			}).Return(nil).Once()

		// Update to deleted status
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		waitDone(t, done, "timed out waiting for Leave")
	})

	t.Run("handles multiple deleted spaces", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId1 := fx.spaceIds[0]
		spaceId2 := fx.spaceIds[1]
		creatorIdentity := fx.pubKeys[2].Account()

		done1 := make(chan struct{})
		done2 := make(chan struct{})
		fx.remover.EXPECT().Leave(mock.Anything, spaceId1).
			Run(func(ctx context.Context, spaceId string) {
				close(done1)
			}).Return(nil).Once()
		fx.remover.EXPECT().Leave(mock.Anything, spaceId2).
			Run(func(ctx context.Context, spaceId string) {
				close(done2)
			}).Return(nil).Once()

		err := fx.Run(ctx)
		require.NoError(t, err)

		// Add two deleted space views
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String("spaceView1"),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId1),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
			{
				bundle.RelationKeyId:                  domain.String("spaceView2"),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId2),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		waitDone(t, done1, "timed out waiting for Leave on space1")
		waitDone(t, done2, "timed out waiting for Leave on space2")
	})

	t.Run("stops triggering when participant status changes to removed", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId := fx.spaceIds[0]
		creatorIdentity := fx.pubKeys[2].Account()
		spaceViewId := "spaceView1"

		done := make(chan struct{})
		fx.remover.EXPECT().Leave(mock.Anything, spaceId).
			Run(func(ctx context.Context, spaceId string) {
				close(done)
			}).Return(nil).Once()

		err := fx.Run(ctx)
		require.NoError(t, err)

		// Add deleted space view
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		waitDone(t, done, "timed out waiting for Leave")

		// Update participant status to Removed - should no longer match subscription filters
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Removed)),
			},
		})

		// Wait to ensure no additional calls are made
		time.Sleep(200 * time.Millisecond)
	})

	t.Run("retries on leave failure and succeeds", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		spaceId := fx.spaceIds[0]
		creatorIdentity := fx.pubKeys[2].Account()
		spaceViewId := "spaceView1"

		retryDone := make(chan struct{})
		fx.remover.EXPECT().Leave(mock.Anything, spaceId).
			Return(assert.AnError).Once()
		fx.remover.EXPECT().Leave(mock.Anything, spaceId).
			Run(func(ctx context.Context, spaceId string) {
				close(retryDone)
			}).Return(nil).Once()

		err := fx.Run(ctx)
		require.NoError(t, err)

		// Add space view with status SpaceDeleted for a space we're not the creator of
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                  domain.String(spaceViewId),
				bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
				bundle.RelationKeyCreator:             domain.String(creatorIdentity),
				bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
				bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
				bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
			},
		})

		waitDone(t, retryDone, "timed out waiting for Leave retry")
	})
}

func TestAclUpdater_Close(t *testing.T) {
	t.Run("closes cleanly", func(t *testing.T) {
		fx := newAclUpdaterFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		err := fx.Run(ctx)
		require.NoError(t, err)

		err = fx.Close()
		assert.NoError(t, err)
	})
}

func TestAclUpdater_WaitsForGrant(t *testing.T) {
	const wait = 10 * time.Second
	// givenRemoving makes a participant of an own space ask to leave
	givenRemoving := func(t *testing.T, fx *aclUpdaterFixture, spaceId string) {
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", spaceId, fx.testOwnIdentity),
		})
		require.NoError(t, fx.Run(context.Background()))
		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, fx.pubKeys[1].Account(), model.ParticipantStatus_Removing),
		})
	}
	// deletedView is the view of a space of another account that is deleted here, or
	// active again
	deletedView := func(fx *aclUpdaterFixture, spaceId string, status model.SpaceStatus) objectstore.TestObject {
		return objectstore.TestObject{
			bundle.RelationKeyId:                  domain.String("spaceView1"),
			bundle.RelationKeyTargetSpaceId:       domain.String(spaceId),
			bundle.RelationKeyCreator:             domain.String(fx.pubKeys[2].Account()),
			bundle.RelationKeyResolvedLayout:      domain.Int64(int64(model.ObjectType_spaceView)),
			bundle.RelationKeySpaceRemoteStatus:   domain.Int64(int64(model.SpaceStatus_Ok)),
			bundle.RelationKeySpaceAccountStatus:  domain.Int64(int64(status)),
			bundle.RelationKeyMyParticipantStatus: domain.Int64(int64(model.ParticipantStatus_Active)),
		}
	}
	// givenDeleted makes this account leave the space
	givenDeleted := func(t *testing.T, fx *aclUpdaterFixture, spaceId string) {
		require.NoError(t, fx.Run(context.Background()))
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{deletedView(fx, spaceId, model.SpaceStatus_SpaceDeleted)})
	}
	// triedTimes waits until the job of the space was about to run n times
	triedTimes := func(t *testing.T, fx *aclUpdaterFixture, spaceId string, n int) {
		require.Eventually(t, func() bool { return fx.looks(spaceId) >= n }, wait, time.Millisecond)
	}
	// idle waits until no job is queued and none is in the hands of the handler
	idle := func(t *testing.T, fx *aclUpdaterFixture) {
		require.Eventually(t, fx.scheduler.Idle, wait, time.Millisecond)
	}

	for _, job := range []struct {
		name  string
		given func(t *testing.T, fx *aclUpdaterFixture, spaceId string)
		// expect makes the remover take one call of the job, and answer it
		expect func(fx *aclUpdaterFixture, spaceId string, run func(), err error)
	}{
		{
			name:  "an approve-leave",
			given: givenRemoving,
			expect: func(fx *aclUpdaterFixture, spaceId string, run func(), err error) {
				fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
					Run(func(context.Context, string, []crypto.PubKey) { run() }).Return(err).Once()
			},
		},
		{
			name:  "a self-leave",
			given: givenDeleted,
			expect: func(fx *aclUpdaterFixture, spaceId string, run func(), err error) {
				fx.remover.EXPECT().Leave(mock.Anything, spaceId).
					Run(func(context.Context, string) { run() }).Return(err).Once()
			},
		},
	} {
		t.Run("refused: "+job.name+" is not made however often its turn comes, and is made once after the grant", func(t *testing.T) {
			// given: the remover expects no call yet
			fx := newAclUpdaterFixture(t)
			spaceId := fx.spaceIds[0]
			fx.setRefused(spaceId, true)
			job.given(t, fx, spaceId)

			// when: its turn comes three times
			triedTimes(t, fx, spaceId, 3)

			// when: the grant
			done := make(chan struct{})
			job.expect(fx, spaceId, func() { close(done) }, nil)
			fx.setRefused(spaceId, false)

			// then: made once, by itself, and the job is over
			waitDone(t, done, "the request was not made after the grant")
			idle(t, fx)
		})
		t.Run("the node denies "+job.name+" and the refusal is confirmed: no further call until the grant, then exactly one", func(t *testing.T) {
			// given: the first call is denied, and by the time it returns the client knows
			fx := newAclUpdaterFixture(t)
			spaceId := fx.spaceIds[0]
			denied := make(chan struct{})
			job.expect(fx, spaceId, func() {
				fx.setRefused(spaceId, true)
				close(denied)
			}, fmt.Errorf("acl service error: %w", ErrGrantRequired))
			job.given(t, fx, spaceId)
			waitDone(t, denied, "the request was not made")
			tried := fx.looks(spaceId)

			// when: its turn comes three more times; the remover expects no call
			triedTimes(t, fx, spaceId, tried+3)

			// when: the grant
			done := make(chan struct{})
			job.expect(fx, spaceId, func() { close(done) }, nil)
			fx.setRefused(spaceId, false)

			// then
			waitDone(t, done, "the request was not made again after the grant")
			idle(t, fx)
		})
	}
	t.Run("another space is refused: the job of a writable space runs at once", func(t *testing.T) {
		// given
		fx := newAclUpdaterFixture(t)
		spaceId := fx.spaceIds[0]
		fx.setRefused(fx.spaceIds[1], true)
		done := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Run(func(context.Context, string, []crypto.PubKey) { close(done) }).Return(nil).Once()

		// when
		givenRemoving(t, fx, spaceId)

		// then
		waitDone(t, done, "the approval of a writable space was not made")
	})
	t.Run("a denial of the node while the space counts as writable is tried again", func(t *testing.T) {
		// given: the first try is denied, the second goes through
		fx := newAclUpdaterFixture(t)
		spaceId := fx.spaceIds[0]
		done := make(chan struct{})
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Return(fmt.Errorf("acl service error: %w", ErrGrantRequired)).Once()
		fx.remover.EXPECT().ApproveLeave(mock.Anything, spaceId, mock.Anything).
			Run(func(context.Context, string, []crypto.PubKey) { close(done) }).Return(nil).Once()

		// when
		givenRemoving(t, fx, spaceId)

		// then
		waitDone(t, done, "the denied approval was not tried again")
	})
	t.Run("a job that is removed while it waits for a grant does not run after the grant", func(t *testing.T) {
		// given: a waiting approval; the remover expects no call
		fx := newAclUpdaterFixture(t)
		spaceId := fx.spaceIds[0]
		fx.setRefused(spaceId, true)
		givenRemoving(t, fx, spaceId)
		triedTimes(t, fx, spaceId, 1)

		// when: the participant is no longer leaving
		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			givenParticipantObject(spaceId, fx.pubKeys[1].Account(), model.ParticipantStatus_Active),
		})
		idle(t, fx)
		tried := fx.looks(spaceId)

		// when: the grant, and the longest wait between two tries passes
		fx.setRefused(spaceId, false)
		time.Sleep(1200 * time.Millisecond)

		// then: its turn never came again
		assert.Equal(t, tried, fx.looks(spaceId))
		assert.True(t, fx.scheduler.Idle())
	})
	t.Run("the account rejoins while its self-leave is at the node, and the node denies it: the leave is not made again", func(t *testing.T) {
		// given: the leave is in the hands of the remover
		fx := newAclUpdaterFixture(t)
		spaceId := fx.spaceIds[0]
		atNode, answer := make(chan struct{}), make(chan struct{})
		fx.remover.EXPECT().Leave(mock.Anything, spaceId).
			Run(func(context.Context, string) {
				close(atNode)
				<-answer
			}).Return(fmt.Errorf("acl service error: %w", ErrGrantRequired)).Once()
		givenDeleted(t, fx, spaceId)
		waitDone(t, atNode, "the leave was not made")
		tried := fx.looks(spaceId)

		// when: the space is active again here, which cancels the leave, and then the
		// node's denial comes back
		fx.objectStore.AddObjects(t, fx.techSpaceId, []objectstore.TestObject{deletedView(fx, spaceId, model.SpaceStatus_SpaceActive)})
		require.Eventually(t, fx.scheduler.RunningRemoved, wait, time.Millisecond)
		close(answer)

		// then: the cancelled leave is over; the remover expects no second call
		idle(t, fx)
		time.Sleep(500 * time.Millisecond)
		assert.Equal(t, tried, fx.looks(spaceId))
		assert.True(t, fx.scheduler.Idle())
	})
}
