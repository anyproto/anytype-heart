package space

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient/mock_coordinatorclient"
	anynet "github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/ipfs/go-cid"
	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	goiroh "github.com/tmc/go-iroh/iroh"
	"github.com/tmc/go-iroh/netaddr"
	"go.uber.org/mock/gomock"

	"github.com/cheggaaa/mb/v3"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/inbox/inboxservice/mock_inboxservice"
	"github.com/anyproto/anytype-heart/core/kanban/mock_kanban"
	"github.com/anyproto/anytype-heart/core/notifications/mock_notifications"
	"github.com/anyproto/anytype-heart/core/recovery"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/wallet/mock_wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/components/aclobjectmanager"
	"github.com/anyproto/anytype-heart/space/internal/components/dependencies/mock_dependencies"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller/mock_spacecontroller"
	"github.com/anyproto/anytype-heart/space/mock_space"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/mock_spacecore"
	"github.com/anyproto/anytype-heart/space/spacedomain"
	"github.com/anyproto/anytype-heart/space/spacefactory/mock_spacefactory"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
	"github.com/anyproto/anytype-heart/space/techspace"
	"github.com/anyproto/anytype-heart/space/techspace/mock_techspace"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

var ctx = context.Background()

const (
	testPersonalSpaceID = "personal.12345"
)

type mockAclJoiner struct {
}

func (m *mockAclJoiner) Join(ctx context.Context, spaceId, networkId string, inviteCid cid.Cid, inviteFileKey crypto.SymKey) error {
	return nil
}
func (m *mockAclJoiner) Init(a *app.App) error {
	return nil
}
func (m *mockAclJoiner) Name() string {
	return "aclJoiner"
}

func TestService_Init(t *testing.T) {
	t.Run("tech space getter", func(t *testing.T) {
		serv := New().(*service)
		serv.techSpaceId = "tech.space"
		factory := mock_spacefactory.NewMockSpaceFactory(t)
		serv.factory = factory
		serv.techSpaceReady = make(chan struct{})

		// not initialized - expect context deadline
		ctx, ctxCancel := context.WithTimeout(context.Background(), time.Millisecond)
		defer ctxCancel()
		_, err := serv.Get(ctx, serv.techSpaceId)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		// initialized - expect space
		ctx2, ctxCancel2 := context.WithTimeout(context.Background(), time.Second)
		defer ctxCancel2()

		factory.EXPECT().LoadAndSetTechSpace(ctx2).Return(&clientspace.TechSpace{}, nil)
		require.NoError(t, serv.loadTechSpace(ctx2))

		s, err := serv.Get(ctx2, serv.techSpaceId)
		require.NoError(t, err)
		assert.NotNil(t, s)
	})
	t.Run("new account", func(t *testing.T) {
		newFixture(t, nil)
	})
	t.Run("old account", func(t *testing.T) {
		newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})
	})
	t.Run("old account, a peer that is no node lacks the tech space, then it is found", func(t *testing.T) {
		newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, spacesyncproto.ErrSpaceMissing).Times(1)
			fx.spaceCore.EXPECT().NodeAnsweredSpaceMissing("techSpaceId").Return(false)
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})
	})
	t.Run("very old account without tech space", func(t *testing.T) {
		newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, spacesyncproto.ErrSpaceMissing).Times(1)
			fx.spaceCore.EXPECT().NodeAnsweredSpaceMissing("techSpaceId").Return(true)
			fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, "techSpaceId").Return(false, nil)
			fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, fx.spaceId).Return(true, nil)
			fx.spaceCore.EXPECT().Get(mock.Anything, fx.spaceId).Return(nil, nil)
			fx.factory.EXPECT().CreateAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			prCtrl := mock_spacecontroller.NewMockSpaceController(t)
			fx.factory.EXPECT().NewPersonalSpace(mock.Anything, mock.Anything).Return(prCtrl, nil)
			prCtrl.EXPECT().Close(mock.Anything).Return(nil)
			fx.techSpace.EXPECT().StartSync()
		})
	})
}

func TestService_UpdateRemoteStatus(t *testing.T) {
	spaceID := "id"
	t.Run("successfully updates remote status", func(t *testing.T) {
		// given
		statusInfo := makeRemoteInfo(spaceID, false, spaceinfo.RemoteStatusDeleted)

		mockTechSpace := mock_techspace.NewMockTechSpace(t)
		mockSpaceView := mock_techspace.NewMockSpaceView(t)
		mockSpaceView.EXPECT().SetSpaceLocalInfo(statusInfo.LocalInfo).Return(nil)
		mockTechSpace.EXPECT().DoSpaceView(ctx, statusInfo.LocalInfo.SpaceId, mock.Anything).RunAndReturn(
			func(ctx context.Context, spaceID string, apply func(spaceView techspace.SpaceView) error) error {
				return apply(mockSpaceView)
			})

		s := service{
			techSpace: &clientspace.TechSpace{TechSpace: mockTechSpace},
		}

		// when
		err := s.UpdateRemoteStatus(ctx, statusInfo)

		// then
		assert.NoError(t, err)
	})
	t.Run("returns error when DoSpaceView fails", func(t *testing.T) {
		// given
		statusInfo := makeRemoteInfo(spaceID, false, spaceinfo.RemoteStatusDeleted)
		expectedErr := fmt.Errorf("space view error")

		mockTechSpace := mock_techspace.NewMockTechSpace(t)
		mockTechSpace.EXPECT().DoSpaceView(ctx, statusInfo.LocalInfo.SpaceId, mock.Anything).Return(expectedErr)

		s := service{
			techSpace: &clientspace.TechSpace{TechSpace: mockTechSpace},
		}

		// when
		err := s.UpdateRemoteStatus(ctx, statusInfo)

		// then
		assert.Equal(t, expectedErr, err)
	})
}

func TestService_UpdateSharedLimits(t *testing.T) {
	t.Run("update shared limits", func(t *testing.T) {
		// given
		mockTechSpace := mock_techspace.NewMockTechSpace(t)
		s := service{
			personalSpaceId: "spaceId",
			techSpace:       &clientspace.TechSpace{TechSpace: mockTechSpace},
		}
		mockAccountObject := mock_techspace.NewMockAccountObject(t)
		mockTechSpace.EXPECT().DoAccountObject(ctx, mock.Anything).RunAndReturn(
			func(ctx context.Context, f func(view techspace.AccountObject) error) error {
				return f(mockAccountObject)
			})
		mockAccountObject.EXPECT().SetSharedSpacesLimit(10).Return(nil)

		// when
		err := s.UpdateSharedLimits(ctx, 10)

		// then
		require.NoError(t, err)
	})
}

func newFixture(t *testing.T, expectOldAccount func(t *testing.T, fx *fixture)) *fixture {
	fx := prepareFixture(t, expectOldAccount == nil, ctx)
	fx.expectRun(t, expectOldAccount)

	require.NoError(t, fx.a.Start(ctx))
	t.Cleanup(func() { fx.closeApp(t) })
	return fx
}

// closeApp closes the app once. A test that asserts what closing does calls
// it itself: the mocks it made assert their expectations in cleanups that
// run before newFixture's.
func (fx *fixture) closeApp(t *testing.T) {
	t.Helper()
	if fx.appClosed {
		return
	}
	fx.appClosed = true
	require.NoError(t, fx.a.Close(ctx))
}

// prepareFixture registers the service and its dependencies; the caller
// sets the start's expectations and starts (and closes) the app, with
// startCtx: the mocks expect their Run to get exactly that context.
func prepareFixture(t *testing.T, newAccount bool, startCtx context.Context) *fixture {
	ctrl := gomock.NewController(t)
	fx := &fixture{
		spaceId:            "bafyreifhyhdwrhwc23yi52w42osr4erqhiu2domqd3vwnngdee23kulpre.3aop5yrnf383q",
		recovery:           &fakeRecoveryObserver{},
		service:            New().(*service),
		a:                  new(app.App),
		ctrl:               ctrl,
		spaceCore:          mock_spacecore.NewMockSpaceCoreService(t),
		coordClient:        mock_coordinatorclient.NewMockCoordinatorClient(ctrl),
		factory:            mock_spacefactory.NewMockSpaceFactory(t),
		notificationSender: mock_space.NewMockNotificationSender(t),
		objectStore:        objectstore.NewStoreFixture(t),
		updater:            mock_space.NewMockcoordinatorStatusUpdater(t),
		config:             config.New(config.WithNewAccount(newAccount)),
	}
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	fx.config.PeferYamuxTransport = true
	wallet := mock_wallet.NewMockWallet(t)
	path, err := os.MkdirTemp("", "repo")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(path) })
	wallet.EXPECT().Account().Return(keys)
	fx.testAccountId = keys.SignKey.GetPublic().Account()
	wallet.EXPECT().RepoPath().Return(path)
	fx.repoPath = path

	eventQueue := mb.New[*pb.EventMessage](0)
	kanbanService := mock_kanban.NewMockService(t)
	eventSender := mock_event.NewMockSender(t)
	eventSender.EXPECT().Broadcast(mock.Anything).Run(func(e *pb.Event) {
		for _, msg := range e.Messages {
			eventQueue.Add(context.Background(), msg)
		}
	}).Maybe()
	collService := &dummyCollectionService{}
	subscriptionService := subscription.New()
	identityService := testutil.PrepareMock(startCtx, fx.a, mock_dependencies.NewMockIdentityService(t))
	inboxSenderMock := mock_inboxservice.NewMockSender(t)
	inboxSenderMock.EXPECT().Run(mock.Anything).Return(nil).Maybe()
	inboxSenderMock.EXPECT().Close(mock.Anything).Return(nil).Maybe()
	inboxSenderService := testutil.PrepareMock(startCtx, fx.a, inboxSenderMock)
	fx.a.
		Register(testutil.PrepareMock(startCtx, fx.a, wallet)).
		Register(fx.config).
		Register(&mockAclJoiner{}).
		Register(testutil.PrepareMock(startCtx, fx.a, kanbanService)).
		Register(testutil.PrepareMock(startCtx, fx.a, eventSender)).
		Register(fx.objectStore).
		Register(collService).
		Register(subscriptionService).
		Register(testutil.PrepareMock(startCtx, fx.a, fx.notificationSender)).
		Register(testutil.PrepareMock(startCtx, fx.a, fx.updater)).
		Register(testutil.PrepareMock(startCtx, fx.a, fx.spaceCore)).
		Register(testutil.PrepareMock(startCtx, fx.a, fx.coordClient)).
		Register(testutil.PrepareMock(startCtx, fx.a, fx.factory)).
		Register(testutil.PrepareMock(startCtx, fx.a, mock_notifications.NewMockNotifications(t))).
		Register(identityService).
		Register(inboxSenderService).
		Register(&testSpaceLoaderListener{}).
		Register(fx.recovery).
		Register(fx.service)
	return fx
}

type fixture struct {
	*service
	appClosed          bool
	recovery           *fakeRecoveryObserver
	spaceId            string
	a                  *app.App
	config             *config.Config
	factory            *mock_spacefactory.MockSpaceFactory
	spaceCore          *mock_spacecore.MockSpaceCoreService
	updater            *mock_space.MockcoordinatorStatusUpdater
	notificationSender *mock_space.MockNotificationSender
	accountService     *accounttest.AccountTestService
	coordClient        *mock_coordinatorclient.MockCoordinatorClient
	ctrl               *gomock.Controller
	techSpace          *mock_techspace.MockTechSpace
	clientSpace        *mock_clientspace.MockSpace
	objectStore        *objectstore.StoreFixture
	// repoPath is the account's repository on this device
	repoPath string
	// testAccountId is the account's id, known before the app starts
	testAccountId string
}

type lwMock struct {
	sp clientspace.Space
}

func (l lwMock) WaitLoad(ctx context.Context) (sp clientspace.Space, err error) {
	return l.sp, nil
}

func (fx *fixture) expectRun(t *testing.T, expectOldAccount func(t *testing.T, fx *fixture)) {
	fx.spaceCore.EXPECT().DeriveID(mock.Anything, spacedomain.SpaceTypeRegular).Return(fx.spaceId, nil).Times(1)
	fx.spaceCore.EXPECT().DeriveID(mock.Anything, spacedomain.SpaceTypeTech).Return("techSpaceId", nil).Times(1)
	fx.updater.EXPECT().UpdateCoordinatorStatus()

	clientSpace := mock_clientspace.NewMockSpace(t)
	mpCtrl := mock_spacecontroller.NewMockSpaceController(t)
	fx.factory.EXPECT().CreateMarketplaceSpace(mock.Anything).Return(mpCtrl, nil)
	mpCtrl.EXPECT().Start(mock.Anything).Return(nil)
	mpCtrl.EXPECT().Close(mock.Anything).Return(nil)
	ts := mock_techspace.NewMockTechSpace(t)
	fx.techSpace = ts
	fx.clientSpace = clientSpace
	if expectOldAccount == nil {
		fx.factory.EXPECT().CreateAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: ts}, nil)
		prCtrl := mock_spacecontroller.NewMockSpaceController(t)
		prCtrl.EXPECT().SpaceId().Return(fx.spaceId)
		commonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		commonSpace.EXPECT().Id().Return(fx.spaceId).AnyTimes()
		// Once: the account's first space; a test that creates more sets its own
		fx.spaceCore.EXPECT().Create(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(&spacecore.AnySpace{Space: commonSpace}, nil).Once()
		fx.factory.EXPECT().CreateShareableSpace(mock.Anything, mock.Anything, mock.Anything).Return(prCtrl, nil).Once()
		lw := lwMock{clientSpace}
		clientSpace.EXPECT().Id().Return(fx.spaceId)
		prCtrl.EXPECT().Current().Return(lw)
		prCtrl.EXPECT().Close(mock.Anything).Return(nil)
		ts.EXPECT().StartSync()
	} else {
		expectOldAccount(t, fx)
	}
	return
}

func (fx *fixture) finish(t *testing.T) {
	require.NoError(t, fx.a.Close(ctx))
	fx.ctrl.Finish()
}

func makePersistentInfo(spaceId string, status spaceinfo.AccountStatus) spaceinfo.SpacePersistentInfo {
	info := spaceinfo.NewSpacePersistentInfo(spaceId)
	info.SetAccountStatus(status)
	return info
}

func makeRemoteInfo(spaceId string, isOwned bool, status spaceinfo.RemoteStatus) spaceinfo.SpaceRemoteStatusInfo {
	info := spaceinfo.SpaceRemoteStatusInfo{
		IsOwned:   isOwned,
		LocalInfo: makeLocalInfo(spaceId, status),
	}
	return info
}

func makeLocalInfo(spaceId string, remoteStatus spaceinfo.RemoteStatus) spaceinfo.SpaceLocalInfo {
	info := spaceinfo.NewSpaceLocalInfo(spaceId)
	info.SetRemoteStatus(remoteStatus)
	return info
}

type testSpaceLoaderListener struct {
	aclobjectmanager.SpaceLoaderListener
	app.Component
}

func (s *testSpaceLoaderListener) OnSpaceLoad(_ string)   {}
func (s *testSpaceLoaderListener) OnSpaceUnload(_ string) {}

func (s *testSpaceLoaderListener) Init(a *app.App) (err error) { return nil }
func (s *testSpaceLoaderListener) Name() (name string)         { return "spaceLoaderListener" }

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

func givenSpaceViewObject(id string, targetSpaceId string, creator string, accountStatus spaceinfo.AccountStatus, remoteStatus spaceinfo.RemoteStatus, localStatus spaceinfo.LocalStatus, guestKey string) objectstore.TestObject {
	return objectstore.TestObject{
		bundle.RelationKeyId:                 domain.String(id),
		bundle.RelationKeyTargetSpaceId:      domain.String(targetSpaceId),
		bundle.RelationKeyCreator:            domain.String(creator),
		bundle.RelationKeyResolvedLayout:     domain.Int64(int64(model.ObjectType_spaceView)),
		bundle.RelationKeySpaceAccountStatus: domain.Int64(int64(accountStatus)),
		bundle.RelationKeySpaceLocalStatus:   domain.Int64(int64(localStatus)),
		bundle.RelationKeySpaceRemoteStatus:  domain.Int64(int64(remoteStatus)),
		bundle.RelationKeyGuestKey:           domain.String(guestKey),
	}
}

func TestService_onSpaceStatusUpdated(t *testing.T) {
	t.Run("personal space - creates personal space controller and calls update", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		done := make(chan struct{})
		personalCtrl := mock_spacecontroller.NewMockSpaceController(t)
		personalCtrl.EXPECT().SpaceId().Return(fx.spaceId).Maybe()
		personalCtrl.EXPECT().Close(mock.Anything).Return(nil).Maybe()
		fx.factory.EXPECT().NewPersonalSpace(mock.Anything, fx.service.accountMetadataPayload).Return(personalCtrl, nil)
		personalCtrl.EXPECT().Update().Run(func() {
			close(done)
		}).Return(nil).Once()

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView1", fx.spaceId, "creator1", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusOk, spaceinfo.LocalStatusOk, ""),
		})

		<-done
	})

	t.Run("shareable space - creates shareable space controller and calls update", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		shareableSpaceId := "shareable.space.id"
		done := make(chan struct{})
		shareableCtrl := mock_spacecontroller.NewMockSpaceController(t)
		shareableCtrl.EXPECT().SpaceId().Return(shareableSpaceId).Maybe()
		shareableCtrl.EXPECT().Close(mock.Anything).Return(nil).Maybe()
		fx.factory.EXPECT().NewShareableSpace(mock.Anything, shareableSpaceId, mock.Anything).Return(shareableCtrl, nil)
		shareableCtrl.EXPECT().Update().Run(func() {
			close(done)
		}).Return(nil).Once()

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView2", shareableSpaceId, "creator2", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusOk, spaceinfo.LocalStatusOk, ""),
		})

		<-done
	})

	t.Run("streamable space - creates streamable space controller and calls update", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		streamableSpaceId := "streamable.space.id"
		done := make(chan struct{})
		streamableCtrl := mock_spacecontroller.NewMockSpaceController(t)
		streamableCtrl.EXPECT().SpaceId().Return(streamableSpaceId).Maybe()
		streamableCtrl.EXPECT().Close(mock.Anything).Return(nil).Maybe()
		fx.factory.EXPECT().NewStreamableSpace(mock.Anything, streamableSpaceId, mock.Anything, fx.service.accountMetadataPayload).Return(streamableCtrl, nil)
		streamableCtrl.EXPECT().Update().Run(func() {
			close(done)
		}).Return(nil).Once()

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView3", streamableSpaceId, "creator3", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusOk, spaceinfo.LocalStatusOk, "encoded_key_here"),
		})

		<-done
	})

	t.Run("space deleted remotely - sets account status to deleted and sends notification", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		deletedSpaceId := "deleted.space.id"
		done := make(chan struct{})
		mockSpaceView := mock_techspace.NewMockSpaceView(t)
		fx.techSpace.EXPECT().DoSpaceView(mock.Anything, deletedSpaceId, mock.Anything).RunAndReturn(
			func(ctx context.Context, spaceID string, apply func(spaceView techspace.SpaceView) error) error {
				return apply(mockSpaceView)
			})
		mockSpaceView.EXPECT().SetSpacePersistentInfo(mock.MatchedBy(func(info spaceinfo.SpacePersistentInfo) bool {
			return info.SpaceID == deletedSpaceId && info.GetAccountStatus() == spaceinfo.AccountStatusDeleted
		})).Run(func(info spaceinfo.SpacePersistentInfo) {
			close(done)
		}).Return(nil)

		fx.notificationSender.EXPECT().CreateAndSend(mock.Anything).Return(nil)

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView4", deletedSpaceId, "creator4", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusDeleted, spaceinfo.LocalStatusOk, ""),
		})

		<-done
	})

	t.Run("space already deleted - does not process deletion again", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		alreadyDeletedSpaceId := "already.deleted.space"
		done := make(chan struct{})
		shareableCtrl := mock_spacecontroller.NewMockSpaceController(t)
		shareableCtrl.EXPECT().SpaceId().Return(alreadyDeletedSpaceId).Maybe()
		shareableCtrl.EXPECT().Close(mock.Anything).Return(nil).Maybe()
		fx.factory.EXPECT().NewShareableSpace(mock.Anything, alreadyDeletedSpaceId, mock.Anything).Return(shareableCtrl, nil)
		shareableCtrl.EXPECT().Update().Run(func() {
			close(done)
		}).Return(nil).Once()

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView5", alreadyDeletedSpaceId, "creator5", spaceinfo.AccountStatusDeleted, spaceinfo.RemoteStatusDeleted, spaceinfo.LocalStatusOk, ""),
		})

		<-done
	})

	t.Run("handles startStatus error gracefully", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		errorSpaceId := "error.space.id"
		fx.factory.EXPECT().NewShareableSpace(mock.Anything, errorSpaceId, mock.Anything).Return(nil, fmt.Errorf("factory error"))

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView6", errorSpaceId, "creator6", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusOk, spaceinfo.LocalStatusOk, ""),
		})

		time.Sleep(200 * time.Millisecond)
	})

	t.Run("handles controller update error gracefully", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		updateErrorSpaceId := "update.error.space.id"
		updateErrorCtrl := mock_spacecontroller.NewMockSpaceController(t)
		updateErrorCtrl.EXPECT().SpaceId().Return(updateErrorSpaceId).Maybe()
		updateErrorCtrl.EXPECT().Close(mock.Anything).Return(nil).Maybe()
		fx.factory.EXPECT().NewShareableSpace(mock.Anything, updateErrorSpaceId, mock.Anything).Return(updateErrorCtrl, nil)
		updateErrorCtrl.EXPECT().Update().Return(fmt.Errorf("update error"))

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView7", updateErrorSpaceId, "creator7", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusOk, spaceinfo.LocalStatusOk, ""),
		})

		time.Sleep(200 * time.Millisecond)
	})

	t.Run("service closing - returns early", func(t *testing.T) {
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		fx.service.isClosing.Store(true)

		fx.objectStore.AddObjects(t, fx.service.techSpaceId, []objectstore.TestObject{
			givenSpaceViewObject("spaceView8", "closing.space.id", "creator8", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusOk, spaceinfo.LocalStatusOk, ""),
		})

		time.Sleep(200 * time.Millisecond)
	})
}

func TestService_OnWorkspaceChanged(t *testing.T) {
	newTestService := func(t *testing.T) (*service, *mock_techspace.MockTechSpace) {
		mockTS := mock_techspace.NewMockTechSpace(t)
		svc := &service{
			techSpace: &clientspace.TechSpace{TechSpace: mockTS},
			ctx:       context.Background(),
		}
		return svc, mockTS
	}

	t.Run("account init - parallel spaces propagate independently", func(t *testing.T) {
		// given
		svc, mockTS := newTestService(t)

		const spaceCount = 10
		var received sync.Map

		mockTS.EXPECT().
			SpaceViewSetData(mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, spaceId string, details *domain.Details) error {
				received.Store(spaceId, details)
				return nil
			})

		// when: simulate parallel workspace Init for multiple spaces
		var wg sync.WaitGroup
		for i := range spaceCount {
			wg.Add(1)
			go func() {
				defer wg.Done()
				spaceId := fmt.Sprintf("space-%d", i)
				details := domain.NewDetails().
					SetString(bundle.RelationKeyName, fmt.Sprintf("Space %d", i)).
					SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeRegular))
				svc.OnWorkspaceChanged(spaceId, details)
			}()
		}
		wg.Wait()

		// then: every space must have received its own details
		for i := range spaceCount {
			spaceId := fmt.Sprintf("space-%d", i)
			val, ok := received.Load(spaceId)
			require.True(t, ok, "space %s did not receive data", spaceId)
			d := val.(*domain.Details)
			assert.Equal(t, fmt.Sprintf("Space %d", i), d.GetString(bundle.RelationKeyName))
		}
	})

	t.Run("workspace creation - homepage preserved after init", func(t *testing.T) {
		// given
		svc, mockTS := newTestService(t)
		spaceId := "new-space"
		homepage := "bafyreihlyjxj2bds4fdseerpdzn6yztdeqoxzyr7yjdk4q6ql5ocnhcvqa"

		var lastDetails *domain.Details
		mockTS.EXPECT().
			SpaceViewSetData(mock.Anything, spaceId, mock.Anything).
			RunAndReturn(func(_ context.Context, _ string, details *domain.Details) error {
				lastDetails = details
				return nil
			})

		// when: workspace Init — empty homepage
		svc.OnWorkspaceChanged(spaceId, domain.NewDetails().
			SetString(bundle.RelationKeyName, "My Space").
			SetString(bundle.RelationKeyHomepage, "").
			SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeRegular)))

		// when: sync status triggers another workspace apply
		svc.OnWorkspaceChanged(spaceId, domain.NewDetails().
			SetString(bundle.RelationKeyName, "My Space").
			SetString(bundle.RelationKeyHomepage, "").
			SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeRegular)))

		// when: WorkspaceSetHomepage sets the correct value
		svc.OnWorkspaceChanged(spaceId, domain.NewDetails().
			SetString(bundle.RelationKeyName, "My Space").
			SetString(bundle.RelationKeyHomepage, homepage).
			SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeRegular)))

		// then: last propagated details must contain the homepage
		require.NotNil(t, lastDetails)
		assert.Equal(t, homepage, lastDetails.GetString(bundle.RelationKeyHomepage))
	})

	t.Run("one-to-one space - frequent participant changes", func(t *testing.T) {
		// given
		svc, mockTS := newTestService(t)
		spaceId := "one-to-one-space"

		var lastDetails *domain.Details
		mockTS.EXPECT().
			SpaceViewSetData(mock.Anything, spaceId, mock.Anything).
			RunAndReturn(func(_ context.Context, _ string, details *domain.Details) error {
				lastDetails = details
				return nil
			})

		// when: workspace Init for one-to-one space
		svc.OnWorkspaceChanged(spaceId, domain.NewDetails().
			SetString(bundle.RelationKeyName, "").
			SetString(bundle.RelationKeyIconImage, "").
			SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeOneToOne)))

		// when: participant profile arrives (simulates updateOneToOneInfo)
		svc.OnWorkspaceChanged(spaceId, domain.NewDetails().
			SetString(bundle.RelationKeyName, "Alice").
			SetString(bundle.RelationKeyIconImage, "icon-v1").
			SetInt64(bundle.RelationKeyIconOption, 3).
			SetString(bundle.RelationKeyHomepage, "").
			SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeOneToOne)))

		// when: participant updates their profile
		svc.OnWorkspaceChanged(spaceId, domain.NewDetails().
			SetString(bundle.RelationKeyName, "Alice W.").
			SetString(bundle.RelationKeyIconImage, "icon-v2").
			SetInt64(bundle.RelationKeyIconOption, 5).
			SetString(bundle.RelationKeyHomepage, "").
			SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeOneToOne)))

		// when: another participant update with different icon
		svc.OnWorkspaceChanged(spaceId, domain.NewDetails().
			SetString(bundle.RelationKeyName, "Alice W.").
			SetString(bundle.RelationKeyIconImage, "icon-v3").
			SetInt64(bundle.RelationKeyIconOption, 5).
			SetString(bundle.RelationKeyHomepage, "").
			SetInt64(bundle.RelationKeySpaceType, int64(model.SpaceType_SpaceTypeOneToOne)))

		// then: last propagated details must contain the latest participant data
		require.NotNil(t, lastDetails)
		assert.Equal(t, "Alice W.", lastDetails.GetString(bundle.RelationKeyName))
		assert.Equal(t, "icon-v3", lastDetails.GetString(bundle.RelationKeyIconImage))
		assert.Equal(t, int64(5), lastDetails.GetInt64(bundle.RelationKeyIconOption))
	})
}

func TestOrderSpacesOpenedFirst(t *testing.T) {
	t.Run("opened spaces move to the front, order stable", func(t *testing.T) {
		got := orderSpacesOpenedFirst(
			[]string{"a", "b", "c", "d"},
			map[string]struct{}{"c": {}, "d": {}},
		)
		assert.Equal(t, []string{"c", "d", "a", "b"}, got)
	})
	t.Run("no opened spaces: unchanged", func(t *testing.T) {
		ids := []string{"a", "b"}
		assert.Equal(t, ids, orderSpacesOpenedFirst(ids, nil))
	})
}

// fakeRecoveryObserver stands in for the recovery status tracker under its
// component name.
type fakeRecoveryObserver struct {
	mu               sync.Mutex
	techSpaceId      string
	ready            int
	views            []fakeSpaceView
	initial          []string
	initialDelivered bool
	inactive         []fakeSpaceView
}

type fakeSpaceView struct {
	spaceId, spaceViewId string
	deleted              bool
}

func (f *fakeRecoveryObserver) Init(*app.App) error { return nil }

func (f *fakeRecoveryObserver) Name() string { return recoveryCName }

func (f *fakeRecoveryObserver) OnTechSpaceId(id string) { f.techSpaceId = id }

func (f *fakeRecoveryObserver) OnAccountReady() { f.ready++ }

func (f *fakeRecoveryObserver) OnSpaceViewsInitial(spaceViewIds []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initial = spaceViewIds
	f.initialDelivered = true
}

func (f *fakeRecoveryObserver) OnSpaceViewInactive(spaceId, spaceViewId string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inactive = append(f.inactive, fakeSpaceView{spaceId: spaceId, spaceViewId: spaceViewId})
}

func (f *fakeRecoveryObserver) seenInactive() []fakeSpaceView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.inactive)
}

func (f *fakeRecoveryObserver) OnSpaceView(spaceId, spaceViewId string, deleted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.views = append(f.views, fakeSpaceView{spaceId: spaceId, spaceViewId: spaceViewId, deleted: deleted})
}

func (f *fakeRecoveryObserver) seenViews() []fakeSpaceView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSpaceView(nil), f.views...)
}

func TestService_notifySpaceView(t *testing.T) {
	newService := func(fake *fakeRecoveryObserver) *service {
		s := New().(*service)
		s.recovery = fake
		s.applySpaceStatusHook = func(spaceViewStatus) {} // test seam: no controller build
		return s
	}
	tests := []struct {
		name   string
		status spaceViewStatus
		want   fakeSpaceView
	}{
		{"active view", spaceViewStatus{spaceId: "s1", spaceViewId: "v1", accountStatus: spaceinfo.AccountStatusActive, mx: &sync.Mutex{}}, fakeSpaceView{"s1", "v1", false}},
		{"deleted account status", spaceViewStatus{spaceId: "s2", spaceViewId: "v2", accountStatus: spaceinfo.AccountStatusDeleted, mx: &sync.Mutex{}}, fakeSpaceView{"s2", "v2", true}},
		{"removing account status", spaceViewStatus{spaceId: "s3", spaceViewId: "v3", accountStatus: spaceinfo.AccountStatusRemoving, mx: &sync.Mutex{}}, fakeSpaceView{"s3", "v3", true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fake := &fakeRecoveryObserver{}
			s := newService(fake)

			// when
			s.onSpaceStatusUpdated(tc.status)

			// then
			require.Eventually(t, func() bool { return len(fake.seenViews()) == 1 }, time.Second, 5*time.Millisecond)
			assert.Equal(t, []fakeSpaceView{tc.want}, fake.seenViews())
		})
	}

	t.Run("no tracker registered is a no-op", func(t *testing.T) {
		s := New().(*service)
		assert.NotPanics(t, func() { s.notifySpaceView(spaceViewStatus{spaceId: "s1"}) })
	})
}

func TestService_RecoveryObserver(t *testing.T) {
	t.Run("constant mirrors recovery.CName", func(t *testing.T) {
		assert.Equal(t, recovery.CName, recoveryCName)
	})

	t.Run("new account: tech space id before run, account ready once on create", func(t *testing.T) {
		// given / when
		fx := newFixture(t, nil)

		// then
		assert.Equal(t, fx.techSpaceId, fx.recovery.techSpaceId)
		assert.Equal(t, 1, fx.recovery.ready)
		assert.True(t, fx.recovery.initialDelivered, "the watcher's first pass is reported even when empty")
	})

	t.Run("the watcher's first pass lists the views already in the store", func(t *testing.T) {
		// given / when
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
			fx.service.applySpaceStatusHook = func(spaceViewStatus) {} // no controller build
			fx.objectStore.AddObjects(t, "techSpaceId", []objectstore.TestObject{
				givenSpaceViewObject("spaceView9", "some.space", "creator", spaceinfo.AccountStatusActive, spaceinfo.RemoteStatusOk, spaceinfo.LocalStatusOk, ""),
			})
		})

		// then
		assert.True(t, fx.recovery.initialDelivered)
		assert.Equal(t, []string{"spaceView9"}, fx.recovery.initial)
		require.Eventually(t, func() bool { return len(fx.recovery.seenViews()) == 1 }, time.Second, 5*time.Millisecond)
		assert.Equal(t, fakeSpaceView{"some.space", "spaceView9", false}, fx.recovery.seenViews()[0])
	})

	t.Run("existing account: account ready once on load", func(t *testing.T) {
		// given / when
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		// then
		assert.Equal(t, fx.techSpaceId, fx.recovery.techSpaceId)
		assert.Equal(t, 1, fx.recovery.ready)
	})

	t.Run("existing account: a load that found no tech space is repeated and succeeds", func(t *testing.T) {
		// given / when
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, spacesyncproto.ErrSpaceMissing).Times(1)
			fx.spaceCore.EXPECT().NodeAnsweredSpaceMissing("techSpaceId").Return(false)
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		// then
		assert.Equal(t, 1, fx.recovery.ready, "the failed load fires nothing; the retry fires once")
	})

	t.Run("existing account: create-for-old-accounts fallback fires once", func(t *testing.T) {
		// given / when
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, spacesyncproto.ErrSpaceMissing).Times(1)
			fx.spaceCore.EXPECT().NodeAnsweredSpaceMissing("techSpaceId").Return(true)
			fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, "techSpaceId").Return(false, nil)
			fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, fx.spaceId).Return(true, nil)
			fx.spaceCore.EXPECT().Get(mock.Anything, fx.spaceId).Return(nil, nil)
			fx.factory.EXPECT().CreateAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			prCtrl := mock_spacecontroller.NewMockSpaceController(t)
			fx.factory.EXPECT().NewPersonalSpace(mock.Anything, mock.Anything).Return(prCtrl, nil)
			prCtrl.EXPECT().Close(mock.Anything).Return(nil)
			fx.techSpace.EXPECT().StartSync()
		})

		// then
		assert.Equal(t, 1, fx.recovery.ready)
	})
}

// TestNotifySpaceViewJoining pins that a pending join is routed to the seam
// that never waits for a load result. AccountStatusJoining dispatches to
// mode.ModeJoining, which builds a joiner and not a spaceloader, so a space
// left on the ordinary path holds Finished open for the whole run — on every
// app open, for as long as the invite sits unaccepted.
func TestNotifySpaceViewJoining(t *testing.T) {
	newFx := func(t *testing.T) (*service, *fakeRecoveryObserver) {
		fake := &fakeRecoveryObserver{}
		return &service{recovery: fake}, fake
	}

	t.Run("a joining space goes to the inactive seam, not the tracked one", func(t *testing.T) {
		// given
		s, fake := newFx(t)

		// when
		s.notifySpaceView(spaceViewStatus{
			spaceId:       "s1",
			spaceViewId:   "v1",
			accountStatus: spaceinfo.AccountStatusJoining,
		})

		// then
		assert.Equal(t, []fakeSpaceView{{spaceId: "s1", spaceViewId: "v1"}}, fake.seenInactive())
		assert.Empty(t, fake.seenViews(), "a joining space must not be tracked as awaiting a load")
	})

	t.Run("an active space still goes to the tracked seam", func(t *testing.T) {
		// given
		s, fake := newFx(t)

		// when
		s.notifySpaceView(spaceViewStatus{
			spaceId:       "s2",
			spaceViewId:   "v2",
			accountStatus: spaceinfo.AccountStatusActive,
		})

		// then
		assert.Equal(t, []fakeSpaceView{{spaceId: "s2", spaceViewId: "v2"}}, fake.seenViews())
		assert.Empty(t, fake.seenInactive())
	})

	t.Run("deletion wins over joining", func(t *testing.T) {
		// given: a joining space that the remote has since deleted
		s, fake := newFx(t)

		// when
		s.notifySpaceView(spaceViewStatus{
			spaceId:       "s3",
			spaceViewId:   "v3",
			accountStatus: spaceinfo.AccountStatusJoining,
			remoteStatus:  spaceinfo.RemoteStatusDeleted,
		})

		// then: it is reported deleted, so the tracker can retire it properly
		assert.Equal(t, []fakeSpaceView{{spaceId: "s3", spaceViewId: "v3", deleted: true}}, fake.seenViews())
		assert.Empty(t, fake.seenInactive())
	})
}

func TestSpaceCoreCNameDrift(t *testing.T) {
	assert.Equal(t, CName, spacecore.SpaceServiceCName)
}

// The account Object is created by AccountCreate and by nothing else, with
// one exception: the device whose AccountCreate was interrupted.
func TestAccountObjectIsNeverCreatedForAnExistingAccount(t *testing.T) {
	const creationMarker = "account.creating"

	t.Run("an existing account loads its tech space and creates nothing", func(t *testing.T) {
		// given / when: no CreateAndSetTechSpace is expected
		fx := newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		// then
		assert.False(t, fx.config.AccountCreationInProgress(fx.testAccountId))
	})
	for name, tc := range map[string]struct {
		nodeSaysMissing bool
		techOnDisk      *bool
		personalOnDisk  *bool
	}{
		"a device or a LAN peer answered that the tech space is missing": {nodeSaysMissing: false},
		"a node said so, but the tech space is on this device":           {nodeSaysMissing: true, techOnDisk: ptr(true)},
		"a node said so, but the personal space is not on this device":   {nodeSaysMissing: true, techOnDisk: ptr(false), personalOnDisk: ptr(false)},
	} {
		t.Run("no legacy creation when "+name, func(t *testing.T) {
			// given / when: no CreateAndSetTechSpace and no Get of the
			// personal space is expected, so either fails the test
			newFixture(t, func(t *testing.T, fx *fixture) {
				fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, spacesyncproto.ErrSpaceMissing).Times(1)
				fx.spaceCore.EXPECT().NodeAnsweredSpaceMissing("techSpaceId").Return(tc.nodeSaysMissing)
				if tc.techOnDisk != nil {
					fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, "techSpaceId").Return(*tc.techOnDisk, nil)
				}
				if tc.personalOnDisk != nil {
					fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, fx.spaceId).Return(*tc.personalOnDisk, nil)
				}
				// then: the load is repeated instead
				fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
				fx.techSpace.EXPECT().StartSync()
			})
		})
	}
	t.Run("a load that fails for another reason fails the start and creates nothing", func(t *testing.T) {
		// given
		broken := errors.New("tech space storage is broken")
		fx := prepareFixture(t, false, ctx)
		fx.expectRun(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, broken)
		})

		// when
		err := fx.a.Start(ctx)

		// then
		require.ErrorIs(t, err, broken)
	})
	for name, transient := range map[string]error{
		"the stream closed":        fmt.Errorf("space pull: %w", io.EOF),
		"the connection was reset": fmt.Errorf("space pull: %w", syscall.ECONNRESET),
		"the pull timed out":       fmt.Errorf("space pull: %w", context.DeadlineExceeded),
		"no peer could be reached": fmt.Errorf("space pull: %w", anynet.ErrUnableToConnect),
	} {
		t.Run("a tech space pull is repeated when "+name, func(t *testing.T) {
			// given / when: the first pull breaks off, the second succeeds.
			// Nothing decides about a creation in between, and nothing is
			// created: neither is expected
			newFixture(t, func(t *testing.T, fx *fixture) {
				fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, transient).Times(1)
				fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
				fx.techSpace.EXPECT().StartSync()
			})
		})
	}
	t.Run("the legacy creation needs a node's answer and the personal space on disk", func(t *testing.T) {
		// given / when
		newFixture(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(nil, spacesyncproto.ErrSpaceMissing).Times(1)
			fx.spaceCore.EXPECT().NodeAnsweredSpaceMissing("techSpaceId").Return(true)
			fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, "techSpaceId").Return(false, nil)
			fx.spaceCore.EXPECT().StorageExistsLocally(mock.Anything, fx.spaceId).Return(true, nil)
			fx.spaceCore.EXPECT().Get(mock.Anything, fx.spaceId).Return(nil, nil)
			fx.factory.EXPECT().CreateAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			prCtrl := mock_spacecontroller.NewMockSpaceController(t)
			fx.factory.EXPECT().NewPersonalSpace(mock.Anything, mock.Anything).Return(prCtrl, nil)
			prCtrl.EXPECT().Close(mock.Anything).Return(nil)
			fx.techSpace.EXPECT().StartSync()
		})
	})
	t.Run("the device whose AccountCreate was interrupted finishes the creation", func(t *testing.T) {
		// given: the marker of the interrupted AccountCreate is in this
		// device's repository
		fx := prepareFixture(t, false, ctx)
		require.NoError(t, config.WriteAccountCreationMarker(fx.repoPath, fx.testAccountId))
		fx.expectRun(t, func(t *testing.T, fx *fixture) {
			// then: the tech space is created, not loaded
			fx.factory.EXPECT().CreateAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
			fx.techSpace.EXPECT().StartSync()
		})

		// when
		require.NoError(t, fx.a.Start(ctx))
		t.Cleanup(func() { fx.closeApp(t) })

		// then
		assert.False(t, fx.config.AccountCreationInProgress(fx.testAccountId), "the marker goes once the account Object exists")
		assert.NoFileExists(t, filepath.Join(fx.repoPath, creationMarker))
	})
	t.Run("a creation that fails again keeps the marker", func(t *testing.T) {
		// given
		fx := prepareFixture(t, false, ctx)
		require.NoError(t, config.WriteAccountCreationMarker(fx.repoPath, fx.testAccountId))
		failed := errors.New("disk full")
		fx.expectRun(t, func(t *testing.T, fx *fixture) {
			fx.factory.EXPECT().CreateAndSetTechSpace(mock.Anything).Return(nil, failed)
		})

		// when
		err := fx.a.Start(ctx)

		// then
		require.ErrorIs(t, err, failed)
		assert.FileExists(t, filepath.Join(fx.repoPath, creationMarker))
	})
	t.Run("AccountCreate leaves no marker behind", func(t *testing.T) {
		// given / when
		fx := newFixture(t, nil)

		// then
		assert.False(t, fx.config.AccountCreationInProgress(fx.testAccountId))
		assert.NoFileExists(t, filepath.Join(fx.repoPath, creationMarker))
	})
}

func ptr[T any](v T) *T { return &v }

func init() {
	// the pause between loads of the tech space, for the tests that repeat one
	techSpaceRetryMin, techSpaceRetryMax = time.Millisecond, 2*time.Millisecond
}

func TestCorruptCreationMarkerAuthorizesNothing(t *testing.T) {
	// given: junk at the marker's path in the repository of an existing account
	fx := prepareFixture(t, false, ctx)
	require.NoError(t, os.WriteFile(filepath.Join(fx.repoPath, "account.creating"), []byte("junk"), 0600))
	fx.expectRun(t, func(t *testing.T, fx *fixture) {
		// then: the tech space is loaded, the account Object waited for
		fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: fx.techSpace}, nil)
		fx.techSpace.EXPECT().StartSync()
	})

	// when
	require.NoError(t, fx.a.Start(ctx))
	t.Cleanup(func() { fx.closeApp(t) })
}

func TestStartingTechSpace(t *testing.T) {
	const accountObjectId = "accountObjectId"
	newService := func(t *testing.T) (*service, *clientspace.TechSpace) {
		inner := mock_techspace.NewMockTechSpace(t)
		inner.EXPECT().AccountObjectId().Return(accountObjectId, nil).Maybe()
		return &service{techSpaceId: "techSpaceId"}, &clientspace.TechSpace{TechSpace: inner}
	}

	t.Run("tree sync reaches the account object of a start that waits for it", func(t *testing.T) {
		// given
		s, starting := newService(t)
		s.SetStartingTechSpace(starting)

		// when
		got, ok := s.StartingTechSpace("techSpaceId", accountObjectId)

		// then
		require.True(t, ok)
		assert.Same(t, starting, got)
	})
	t.Run("no other object and no other space is reached early", func(t *testing.T) {
		// given
		s, starting := newService(t)
		s.SetStartingTechSpace(starting)

		// when
		_, otherObject := s.StartingTechSpace("techSpaceId", "spaceViewId")
		_, otherSpace := s.StartingTechSpace("spaceId", accountObjectId)

		// then
		assert.False(t, otherObject)
		assert.False(t, otherSpace)
	})
	t.Run("nothing is reached early once the start failed", func(t *testing.T) {
		// given
		s, starting := newService(t)
		s.SetStartingTechSpace(starting)
		s.SetStartingTechSpace(nil)

		// when
		_, ok := s.StartingTechSpace("techSpaceId", accountObjectId)

		// then
		assert.False(t, ok)
	})
}

func TestGetTechSpaceEndsWithTheService(t *testing.T) {
	// given: a start that was cancelled never opens techSpaceReady, and a
	// sync worker asks for the tech space without a deadline
	s := &service{techSpaceReady: make(chan struct{})}
	s.ctx, s.ctxCancel = context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.getTechSpace(context.Background())
		done <- err
	}()

	// when: the failed start closes the service
	s.ctxCancel()

	// then
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrSpaceIsClosing)
	case <-time.After(5 * time.Second):
		t.Fatal("the worker still waits for the tech space")
	}
}

// irohStreamReset returns what a go-iroh stream reports once the other side
// reset it, as a sibling that refuses a sub-connection does: go-iroh's own
// error type, not quic-go's.
func irohStreamReset(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	const alpn = "anytype-heart-test/stream-reset"
	loopback := netip.MustParseAddrPort("127.0.0.1:0")
	server, err := goiroh.Bind(ctx, goiroh.WithALPNs(alpn), goiroh.WithBindAddr(loopback))
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	client, err := goiroh.Bind(ctx, goiroh.WithBindAddr(loopback))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	type accepted struct {
		conn *goiroh.Conn
		err  error
	}
	acceptedCh := make(chan accepted, 1)
	go func() {
		conn, err := server.Accept(ctx)
		acceptedCh <- accepted{conn: conn, err: err}
	}()
	conn, err := client.Connect(ctx, netaddr.NewEndpointAddr(server.ID()).WithIP(server.LocalAddr()), alpn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseWithError(0, "") })
	stream, err := conn.OpenStreamSync(ctx)
	require.NoError(t, err)
	// the other side sees the stream once something was written on it
	_, err = stream.Write([]byte("handshake"))
	require.NoError(t, err)
	remote := <-acceptedCh
	require.NoError(t, remote.err)
	t.Cleanup(func() { _ = remote.conn.CloseWithError(0, "") })
	remoteStream, err := remote.conn.AcceptStream(ctx)
	require.NoError(t, err)

	// the other side resets the stream
	remoteStream.CancelWrite(1)
	_, err = stream.Read(make([]byte, 1))
	require.Error(t, err)
	return err
}

func TestIsTransientPullErrorOnAResetIrohStream(t *testing.T) {
	// given
	reset := irohStreamReset(t)

	// when / then: the pull is tried again, also when the reset is wrapped
	assert.True(t, isTransientPullError(reset), "%T: %v", reset, reset)
	assert.True(t, isTransientPullError(fmt.Errorf("pull: %w", reset)))
	assert.True(t, isTransientPullError(errors.Join(errors.New("handshake"), reset)))
}

func TestIsTransientPullError(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"a closed stream":          {fmt.Errorf("pull: %w", io.EOF), true},
		"a reset QUIC stream":      {fmt.Errorf("pull: %w", &quic.StreamError{StreamID: 4, ErrorCode: 1, Remote: true}), true},
		"a reset connection":       {fmt.Errorf("pull: %w", syscall.ECONNRESET), true},
		"a timeout":                {fmt.Errorf("pull: %w", context.DeadlineExceeded), true},
		"no connection":            {fmt.Errorf("pull: %w", anynet.ErrUnableToConnect), true},
		"the peer lacks the space": {spacesyncproto.ErrSpaceMissing, false},
		"a local failure":          {errors.New("open storage: disk is full"), false},
		"the start was cancelled":  {context.Canceled, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, isTransientPullError(tc.err))
		})
	}
}
