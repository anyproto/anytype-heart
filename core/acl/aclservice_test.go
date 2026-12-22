package acl

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/acl/aclclient"
	"github.com/anyproto/any-sync/commonspace/acl/aclclient/mock_aclclient"
	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/aclrecordproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/listtest"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/mock_list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl/headupdater"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/commonspace/syncstatus"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient/mock_coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/util/cidutil"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/anyproto/any-sync/util/strkey"
	"github.com/cheggaaa/mb/v3"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/anytype/account/mock_account"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/invitecleanup/mock_invitecleanup"
	"github.com/anyproto/anytype-heart/core/inviteservice"
	"github.com/anyproto/anytype-heart/core/inviteservice/mock_inviteservice"
	subscriptionservice "github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub/mock_crossspacesub"
	"github.com/anyproto/anytype-heart/core/subscription/mock_subscription"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/core/wallet/mock_wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
	"github.com/anyproto/anytype-heart/space/techspace"
	"github.com/anyproto/anytype-heart/space/techspace/mock_techspace"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

var ctx = context.Background()

type mockConfig struct {
	Config nodeconf.Configuration
}

func (c *mockConfig) Name() string {
	return ""
}

func (c *mockConfig) Init(*app.App) (err error) {
	return nil
}

func (c *mockConfig) GetNodeConf() (conf nodeconf.Configuration) {
	return c.Config
}

type fixture struct {
	*aclService
	a                       *app.App
	ctrl                    *gomock.Controller
	mockJoiningClient       *mock_aclclient.MockAclJoiningClient
	mockSpaceService        *mock_space.MockService
	mockSubscriptionService *mock_subscription.MockService
	mockAccountService      *mock_account.MockService
	mockInviteService       *mock_inviteservice.MockInviteService
	mockInviteCleanup       *mock_invitecleanup.MockService
	mockCoordinatorClient   *mock_coordinatorclient.MockCoordinatorClient
	mockTechSpace           *mock_techspace.MockTechSpace
	mockSpaceView           *mock_techspace.MockSpaceView
	mockClientSpace         *mock_clientspace.MockSpace
	mockCommonSpace         *mock_commonspace.MockSpace
	mockSpaceClient         *mock_aclclient.MockAclSpaceClient
	mockCrossSpace          *mock_crossspacesub.MockService
	mockWallet              *mock_wallet.MockWallet
	mockAcl                 *mock_list.MockAclList
	mockConfig              *mockConfig
	grantsFx                *syncgrantstest.Fixture
	// t is the test of a table case, for the helpers its closures call
	t *testing.T
}

func newFixture(t *testing.T) *fixture {
	ctrl := gomock.NewController(t)
	fx := &fixture{
		aclService:              New().(*aclService),
		a:                       new(app.App),
		ctrl:                    ctrl,
		mockJoiningClient:       mock_aclclient.NewMockAclJoiningClient(ctrl),
		mockSpaceService:        mock_space.NewMockService(t),
		mockSubscriptionService: mock_subscription.NewMockService(t),
		mockAccountService:      mock_account.NewMockService(t),
		mockInviteService:       mock_inviteservice.NewMockInviteService(t),
		mockInviteCleanup:       mock_invitecleanup.NewMockService(t),
		mockCoordinatorClient:   mock_coordinatorclient.NewMockCoordinatorClient(ctrl),
		mockTechSpace:           mock_techspace.NewMockTechSpace(t),
		mockSpaceView:           mock_techspace.NewMockSpaceView(t),
		mockCrossSpace:          mock_crossspacesub.NewMockService(t),
		mockWallet:              mock_wallet.NewMockWallet(t),
		mockClientSpace:         mock_clientspace.NewMockSpace(t),
		mockCommonSpace:         mock_commonspace.NewMockSpace(ctrl),
		mockSpaceClient:         mock_aclclient.NewMockAclSpaceClient(ctrl),
		mockAcl:                 mock_list.NewMockAclList(ctrl),
		mockConfig:              &mockConfig{},
		grantsFx:                syncgrantstest.New(t),
	}
	_, netPub, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	netPubRaw, err := netPub.Raw()
	require.NoError(t, err)
	networkId, err := strkey.Encode(strkey.NetworkAddressVersionByte, netPubRaw)
	require.NoError(t, err)

	mockNodeConf := mock_nodeconf.NewMockService(ctrl)
	mockNodeConf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	mockNodeConf.EXPECT().Init(gomock.Any()).AnyTimes()
	mockNodeConf.EXPECT().Run(gomock.Any()).AnyTimes()
	mockNodeConf.EXPECT().Close(gomock.Any()).AnyTimes()
	mockNodeConf.EXPECT().Configuration().Return(nodeconf.Configuration{NetworkId: networkId}).AnyTimes()

	fx.a.Register(testutil.PrepareMock(ctx, fx.a, fx.mockAccountService)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockWallet)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockJoiningClient)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockSpaceService)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockInviteService)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockInviteCleanup)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockSubscriptionService)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockCoordinatorClient)).
		Register(testutil.PrepareMock(ctx, fx.a, fx.mockCrossSpace)).
		Register(fx.mockConfig).
		Register(mockNodeConf)
	fx.grantsFx.Register(fx.a)
	fx.a.Register(fx.aclService)
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	fx.mockSpaceService.EXPECT().TechSpaceId().Return("techSpaceId")
	fx.mockWallet.EXPECT().Account().Return(keys)
	fx.mockCrossSpace.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscriptionservice.SubscribeResponse{}, nil)
	events := mb.New[*pb.EventMessage](0)
	fx.mockSubscriptionService.EXPECT().Search(mock.Anything).Return(&subscriptionservice.SubscribeResponse{
		Records: []*domain.Details{},
		Output:  events,
	}, nil)
	fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, mock.Anything, mock.Anything).Return(nil, fmt.Errorf("no acl found")).AnyTimes()
	require.NoError(t, fx.a.Start(ctx))
	// Give async goroutines time to start
	time.Sleep(10 * time.Millisecond)
	fx.aclService.recordVerifier = recordverifier.NewValidateFull()
	return fx
}

func (fx *fixture) finish(t *testing.T) {
	// the app first: the updater and the grants loop stop before the mocks are checked
	require.NoError(t, fx.a.Close(ctx))
	fx.ctrl.Finish()
}

var _ syncacl.SyncAcl = (*mockSyncAcl)(nil)

type mockSyncAcl struct {
	list.AclList
}

func (m mockSyncAcl) HandleMessage(ctx context.Context, senderId string, protoVersion uint32, message *spacesyncproto.ObjectSyncMessage) (err error) {
	return
}

func (m mockSyncAcl) SyncWithPeer(ctx context.Context, p peer.Peer) (err error) {
	return
}

func (m mockSyncAcl) Init(a *app.App) (err error) {
	return nil
}

func (m mockSyncAcl) Name() (name string) {
	return "mockSyncAcl"
}

func (m mockSyncAcl) Run(ctx context.Context) (err error) {
	return nil
}

func (m mockSyncAcl) HandleRequest(ctx context.Context, senderId string, request *spacesyncproto.ObjectSyncMessage) (response *spacesyncproto.ObjectSyncMessage, err error) {
	return nil, nil
}

func (m mockSyncAcl) SetAclUpdater(updater headupdater.AclUpdater) {
}

func (m mockSyncAcl) HandleHeadUpdate(ctx context.Context, statusUpdater syncstatus.StatusUpdater, headUpdate drpc.Message) (syncdeps.Request, error) {
	return nil, nil
}
func (m mockSyncAcl) HandleStreamRequest(ctx context.Context, rq syncdeps.Request, updater syncdeps.QueueSizeUpdater, send func(resp proto.Message) error) (syncdeps.Request, error) {
	return nil, nil
}
func (m mockSyncAcl) HandleDeprecatedRequest(ctx context.Context, req *spacesyncproto.ObjectSyncMessage) (resp *spacesyncproto.ObjectSyncMessage, err error) {
	return nil, nil
}

func (m mockSyncAcl) HandleResponse(ctx context.Context, peerId string, objectId string, resp syncdeps.Response) error {
	return nil
}
func (m mockSyncAcl) ResponseCollector() syncdeps.ResponseCollector {
	return nil
}

func TestService_MakeShareable(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		info := spaceinfo.NewSpaceLocalInfo("spaceId")
		info.SetShareableStatus(spaceinfo.ShareableStatusShareable)
		fx.mockSpaceService.EXPECT().TechSpace().Return(&clientspace.TechSpace{TechSpace: fx.mockTechSpace})
		fx.mockTechSpace.EXPECT().SetLocalInfo(ctx, info).Return(nil)
		fx.mockCoordinatorClient.EXPECT().SpaceMakeShareable(ctx, "spaceId").Return(nil)
		err := fx.MakeShareable(ctx, "spaceId")
		require.NoError(t, err)
	})
	t.Run("fail", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		info := spaceinfo.NewSpaceLocalInfo("spaceId")
		info.SetShareableStatus(spaceinfo.ShareableStatusShareable)
		fx.mockCoordinatorClient.EXPECT().SpaceMakeShareable(ctx, "spaceId").Return(ErrLimitReached)
		err := fx.MakeShareable(ctx, "spaceId")
		require.Error(t, err)
	})
}

func TestService_StopSharing(t *testing.T) {
	t.Run("retry when failed with acl head", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		info := spaceinfo.NewSpaceLocalInfo("spaceId")
		info.SetShareableStatus(spaceinfo.ShareableStatusShareable)
		fx.mockSpaceService.EXPECT().Get(ctx, "spaceId").Return(fx.mockClientSpace, nil)
		fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
		fx.mockSpaceService.EXPECT().TechSpace().Return(&clientspace.TechSpace{TechSpace: fx.mockTechSpace})
		fx.mockSpaceView.EXPECT().GetLocalInfo().Return(info)
		fx.mockTechSpace.EXPECT().DoSpaceView(ctx, "spaceId", mock.Anything).RunAndReturn(
			func(ctx context.Context, spaceId string, f func(view techspace.SpaceView) error) error {
				return f(fx.mockSpaceView)
			})
		fx.mockCommonSpace.EXPECT().Acl().Return(mockSyncAcl{fx.mockAcl})
		fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
		fx.mockSpaceClient.EXPECT().StopSharing(ctx, gomock.Any()).Return(nil)
		fx.mockAcl.EXPECT().RLock().AnyTimes()
		fx.mockAcl.EXPECT().RUnlock().AnyTimes()
		fx.mockAcl.EXPECT().Head().Return(&list.AclRecord{Id: "headId"})
		fx.mockInviteService.EXPECT().RemoveExisting(ctx, "spaceId").Return(domain.InviteInfo{}, nil)
		sleepTime = time.Millisecond
		fx.mockCoordinatorClient.EXPECT().SpaceMakeUnshareable(ctx, "spaceId", "headId").Return(coordinatorproto.ErrAclHeadIsMissing)
		fx.mockCoordinatorClient.EXPECT().SpaceMakeUnshareable(ctx, "spaceId", "headId").Return(nil)
		info.SetShareableStatus(spaceinfo.ShareableStatusNotShareable)
		fx.mockTechSpace.EXPECT().SetLocalInfo(ctx, info).Return(nil)
		err := fx.StopSharing(ctx, "spaceId")
		require.NoError(t, err)
	})
	t.Run("not call make unshareable if not shareable", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		info := spaceinfo.NewSpaceLocalInfo("spaceId")
		info.SetShareableStatus(spaceinfo.ShareableStatusNotShareable)
		fx.mockSpaceService.EXPECT().Get(ctx, "spaceId").Return(fx.mockClientSpace, nil)
		fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
		fx.mockSpaceService.EXPECT().TechSpace().Return(&clientspace.TechSpace{TechSpace: fx.mockTechSpace})
		fx.mockSpaceView.EXPECT().GetLocalInfo().Return(info)
		fx.mockTechSpace.EXPECT().DoSpaceView(ctx, "spaceId", mock.Anything).RunAndReturn(
			func(ctx context.Context, spaceId string, f func(view techspace.SpaceView) error) error {
				return f(fx.mockSpaceView)
			})
		fx.mockCommonSpace.EXPECT().Acl().Return(mockSyncAcl{fx.mockAcl})
		fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
		fx.mockSpaceClient.EXPECT().StopSharing(ctx, gomock.Any()).Return(nil)
		fx.mockAcl.EXPECT().RLock().AnyTimes()
		fx.mockAcl.EXPECT().RUnlock().AnyTimes()
		fx.mockAcl.EXPECT().Head().Return(&list.AclRecord{Id: "headId"})
		fx.mockInviteService.EXPECT().RemoveExisting(ctx, "spaceId").Return(domain.InviteInfo{}, nil)
		err := fx.StopSharing(ctx, "spaceId")
		require.NoError(t, err)
	})
}

func TestService_ApproveLeave(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Times(2).Return(mockSpace, nil)
		mockSpace.EXPECT().CommonSpace().Times(2).Return(mockCommonSpace)
		exec := list.NewAclExecutor(spaceId)
		type cmdErr struct {
			cmd string
			err error
		}
		cmds := []cmdErr{
			{"a.init::a", nil},
			{"a.invite::invId", nil},
			{"b.join::invId", nil},
			{"c.join::invId", nil},
			{"a.approve::b,r", nil},
			{"a.approve::c,r", nil},
			{"b.request_remove::b", nil},
			{"c.request_remove::c", nil},
		}
		for _, cmd := range cmds {
			err := exec.Execute(cmd.cmd)
			require.Equal(t, cmd.err, err, cmd)
		}
		identityB := exec.ActualAccounts()["b"].Keys.SignKey.GetPublic()
		identityC := exec.ActualAccounts()["c"].Keys.SignKey.GetPublic()
		acl := mockSyncAcl{exec.ActualAccounts()["a"].Acl}
		mockCommonSpace.EXPECT().Acl().Return(acl)
		aclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockCommonSpace.EXPECT().AclClient().Return(aclClient)
		aclClient.EXPECT().RemoveAccounts(ctx, gomock.Any()).DoAndReturn(func(ctx context.Context, payload list.AccountRemovePayload) error {
			require.Equal(t, []crypto.PubKey{identityB, identityC}, payload.Identities)
			return nil
		}).Return(nil)
		err := fx.ApproveLeave(ctx, spaceId, []crypto.PubKey{identityB, identityC})
		require.NoError(t, err)
	})
	t.Run("fail", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Times(1).Return(mockSpace, nil)
		mockSpace.EXPECT().CommonSpace().Times(1).Return(mockCommonSpace)
		exec := list.NewAclExecutor(spaceId)
		type cmdErr struct {
			cmd string
			err error
		}
		cmds := []cmdErr{
			{"a.init::a", nil},
			{"a.invite::invId", nil},
			{"b.join::invId", nil},
			{"c.join::invId", nil},
			{"a.approve::b,r", nil},
			{"a.approve::c,r", nil},
			{"c.request_remove::c", nil},
		}
		for _, cmd := range cmds {
			err := exec.Execute(cmd.cmd)
			require.Equal(t, cmd.err, err, cmd)
		}
		identityB := exec.ActualAccounts()["b"].Keys.SignKey.GetPublic()
		identityC := exec.ActualAccounts()["c"].Keys.SignKey.GetPublic()
		acl := mockSyncAcl{exec.ActualAccounts()["a"].Acl}
		mockCommonSpace.EXPECT().Acl().Return(acl)
		err := fx.ApproveLeave(ctx, spaceId, []crypto.PubKey{identityB, identityC})
		require.Error(t, err)
	})
}

func TestService_ViewInvite(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		fx.mockAccountService.EXPECT().Keys().Return(keys)
		aclList, err := list.NewInMemoryDerivedAcl("spaceId", keys)
		require.NoError(t, err)
		inv, err := aclList.RecordBuilder().BuildInvite()
		require.NoError(t, err)
		err = aclList.AddRawRecord(listtest.WrapAclRecord(inv.InviteRec))
		require.NoError(t, err)
		recs, err := aclList.RecordsAfter(ctx, "")
		require.NoError(t, err)
		cidString, err := cidutil.NewCidFromBytes([]byte("spaceId"))
		require.NoError(t, err)
		realCid, err := cid.Decode(cidString)
		require.NoError(t, err)
		protoKey, err := inv.InviteKey.Marshall()
		require.NoError(t, err)
		symKey, err := crypto.NewRandomAES()
		require.NoError(t, err)
		fx.mockInviteService.EXPECT().View(ctx, realCid, symKey).Return(domain.InviteView{
			AclKey:  protoKey,
			SpaceId: "spaceId",
		}, nil)
		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, "spaceId", "").Return(recs, nil)
		invite, err := fx.ViewInvite(ctx, realCid, symKey)
		require.NoError(t, err)
		require.Equal(t, "spaceId", invite.SpaceId)
	})
	t.Run("fail", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		fx.mockAccountService.EXPECT().Keys().Return(keys)
		aclList, err := list.NewInMemoryDerivedAcl("spaceId", keys)
		require.NoError(t, err)
		inv, err := aclList.RecordBuilder().BuildInvite()
		require.NoError(t, err)
		err = aclList.AddRawRecord(listtest.WrapAclRecord(inv.InviteRec))
		require.NoError(t, err)
		invRecIds := aclList.AclState().InviteIds()
		removeInv, err := aclList.RecordBuilder().BuildBatchRequest(list.BatchRequestPayload{
			InviteRevokes: invRecIds,
		})
		require.NoError(t, err)
		err = aclList.AddRawRecord(listtest.WrapAclRecord(removeInv.Rec))
		require.NoError(t, err)
		recs, err := aclList.RecordsAfter(ctx, "")
		require.NoError(t, err)
		cidString, err := cidutil.NewCidFromBytes([]byte("spaceId"))
		require.NoError(t, err)
		realCid, err := cid.Decode(cidString)
		require.NoError(t, err)
		protoKey, err := inv.InviteKey.Marshall()
		require.NoError(t, err)
		symKey, err := crypto.NewRandomAES()
		require.NoError(t, err)
		fx.mockInviteService.EXPECT().View(ctx, realCid, symKey).Return(domain.InviteView{
			AclKey:  protoKey,
			SpaceId: "spaceId",
		}, nil)
		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, "spaceId", "").Return(recs, nil)
		_, err = fx.ViewInvite(ctx, realCid, symKey)
		require.Equal(t, inviteservice.ErrInviteNotExists, err)
	})
}

func TestService_ChangeInvite(t *testing.T) {
	t.Run("change invite", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{
			InviteType:    domain.InviteTypeAnyone,
			InviteFileCid: "testCid",
			HeldByOwner:   true,
		}, nil)
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		exec := list.NewAclExecutor(spaceId)
		type cmdErr struct {
			cmd string
			err error
		}
		cmds := []cmdErr{
			{"a.init::a", nil},
			{"a.invite_anyone::invId,r", nil},
		}
		for _, cmd := range cmds {
			err := exec.Execute(cmd.cmd)
			require.Equal(t, cmd.err, err, cmd)
		}
		acl := mockSyncAcl{exec.ActualAccounts()["a"].Acl}
		invId := acl.AclState().Invites(aclrecordproto.AclInviteType_AnyoneCanJoin)[0].Id
		mockCommonSpace.EXPECT().Acl().Return(acl)
		aclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockCommonSpace.EXPECT().AclClient().Return(aclClient)
		aclClient.EXPECT().ChangeInvitePermissions(gomock.Any(), invId, list.AclPermissionsWriter).Return(nil)
		fx.mockInviteService.EXPECT().Change(ctx, spaceId, list.AclPermissionsWriter).Return(nil)
		err := fx.ChangeInvite(ctx, spaceId, model.ParticipantPermissions_Writer)
		require.NoError(t, err)
	})
	t.Run("a shared invite anyone can join with cannot be raised above read access", func(t *testing.T) {
		// given an anyoneCanJoin invite that every member of the space holds
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{
			InviteType:    domain.InviteTypeAnyone,
			InviteFileCid: "testCid",
			Permissions:   list.AclPermissionsReader,
		}, nil)

		// when it is changed to let whoever joins through it write
		err := fx.ChangeInvite(ctx, spaceId, model.ParticipantPermissions_Writer)

		// then it is refused: generating such an invite is not allowed, and neither is turning one into it
		require.ErrorIs(t, err, inviteservice.ErrInviteNotShareable)
	})

	t.Run("different invite type", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{
			InviteType:    domain.InviteTypeDefault,
			InviteFileCid: "testCid",
		}, nil)
		err := fx.ChangeInvite(ctx, spaceId, model.ParticipantPermissions_Writer)
		require.Equal(t, inviteservice.ErrInviteNotExists, err)
	})
}

// newAcl builds a real acl owned by "a" with the given executor commands already applied, so tests can
// exercise code that inspects the acl state (e.g. whether an anyone-can-join invite is present).
func newAcl(t *testing.T, cmds ...string) mockSyncAcl {
	exec := list.NewAclExecutor("spaceId")
	require.NoError(t, exec.Execute("a.init::a"))
	for _, cmd := range cmds {
		require.NoError(t, exec.Execute(cmd))
	}
	return mockSyncAcl{exec.ActualAccounts()["a"].Acl}
}

func TestService_RevokeInvite(t *testing.T) {
	revokeMocks := func(fx *fixture, acl mockSyncAcl) {
		fx.mockSpaceService.EXPECT().Get(ctx, "spaceId").Return(fx.mockClientSpace, nil)
		fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
		fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
		fx.mockCommonSpace.EXPECT().Acl().Return(acl)
	}

	t.Run("revoked invite file is deleted", func(t *testing.T) {
		// given a request-to-join invite (no anyone-can-join invite in the acl, so no rotation)
		fx := newFixture(t)
		defer fx.finish(t)
		revoked := domain.InviteInfo{
			InviteFileCid: "cid",
			InviteFileKey: "key",
			InviteType:    domain.InviteTypeAnyone,
		}
		revokeMocks(fx, newAcl(t))
		fx.mockSpaceClient.EXPECT().RevokeAllInvites(ctx).Return(nil)
		fx.mockInviteService.EXPECT().RemoveExisting(ctx, "spaceId").Return(revoked, nil)
		fx.mockInviteCleanup.EXPECT().InviteRevoked(ctx, "spaceId", revoked).Return(nil)

		// when it is revoked
		err := fx.RevokeInvite(ctx, "spaceId")

		// then its file is handed to the cleanup service
		require.NoError(t, err)
	})

	t.Run("revoking an anyone-can-join invite rotates the read key", func(t *testing.T) {
		// given a space whose acl offers an invite anyone can join with -- it embedded the read key
		fx := newFixture(t)
		defer fx.finish(t)
		revoked := domain.InviteInfo{
			InviteFileCid: "cid",
			InviteFileKey: "key",
			InviteType:    domain.InviteTypeAnyone,
		}
		revokeMocks(fx, newAcl(t, "a.invite_anyone::invId,r"))
		// the rotating variant is used, so the key the invite handed out stops working
		fx.mockSpaceClient.EXPECT().RevokeAllInvitesAndRotate(ctx, gomock.Any()).Return(nil)
		fx.mockInviteService.EXPECT().RemoveExisting(ctx, "spaceId").Return(revoked, nil)
		fx.mockInviteCleanup.EXPECT().InviteRevoked(ctx, "spaceId", revoked).Return(nil)

		err := fx.RevokeInvite(ctx, "spaceId")

		require.NoError(t, err)
	})

	t.Run("nothing is deleted when the revoke fails", func(t *testing.T) {
		// given an acl that refuses the revocation. The invite still works, so its key must not
		// reach the coordinator: no InviteRevoked expectation is set, and the mock fails the test if
		// it is called anyway.
		fx := newFixture(t)
		defer fx.finish(t)
		revokeMocks(fx, newAcl(t))
		fx.mockSpaceClient.EXPECT().RevokeAllInvites(ctx).Return(errors.New("acl unreachable"))

		err := fx.RevokeInvite(ctx, "spaceId")

		require.Error(t, err)
	})

	t.Run("cleanup failure does not fail the revoke", func(t *testing.T) {
		// given a cleanup that cannot reach the coordinator. The invite is revoked either way, and
		// the background pass will retry the deletion.
		fx := newFixture(t)
		defer fx.finish(t)
		revoked := domain.InviteInfo{
			InviteFileCid: "cid",
			InviteFileKey: "key",
			InviteType:    domain.InviteTypeAnyone,
		}
		revokeMocks(fx, newAcl(t))
		fx.mockSpaceClient.EXPECT().RevokeAllInvites(ctx).Return(nil)
		fx.mockInviteService.EXPECT().RemoveExisting(ctx, "spaceId").Return(revoked, nil)
		fx.mockInviteCleanup.EXPECT().InviteRevoked(ctx, "spaceId", revoked).Return(errors.New("coordinator unreachable"))

		err := fx.RevokeInvite(ctx, "spaceId")

		require.NoError(t, err)
	})
}

func TestService_GenerateInvite(t *testing.T) {
	t.Run("replacing an invite reports the one it revoked", func(t *testing.T) {
		// given a space with an anyoneCanJoin invite. Asking for an invite of a different type goes
		// through ReplaceInvite, which revokes the existing one -- so its file has to be cleaned up.
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		replaced := domain.InviteInfo{
			InviteFileCid: "cid",
			InviteFileKey: "key",
			InviteType:    domain.InviteTypeAnyone,
		}
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(replaced, nil)
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		mockCommonSpace.EXPECT().AclClient().Return(mockAclClient)
		mockCommonSpace.EXPECT().Acl().Return(newAcl(t))
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
		rec := &consensusproto.RawRecord{Payload: []byte("test")}
		mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
			Return(list.InviteResult{InviteRec: rec, InviteKey: keys.SignKey}, nil)
		mockAclClient.EXPECT().AddRecord(ctx, rec).Return(nil)
		fx.mockInviteService.EXPECT().Generate(ctx, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx2 context.Context, params inviteservice.GenerateInviteParams, f func() error) (domain.InviteInfo, error) {
				return domain.InviteInfo{InviteFileCid: "newCid"}, f()
			})
		fx.mockInviteCleanup.EXPECT().InviteRevoked(ctx, spaceId, replaced).Return(nil)

		// when an invite of another type is generated
		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)

		// then the replaced invite is handed to the cleanup service
		require.NoError(t, err)
		require.Equal(t, "newCid", info.InviteFileCid)
	})

	t.Run("replacing an anyone-can-join invite rotates the read key before creating the new one", func(t *testing.T) {
		// given a space whose current invite is one anyone can join with -- it embedded the read key
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		replaced := domain.InviteInfo{
			InviteFileCid: "cid",
			InviteFileKey: "key",
			InviteType:    domain.InviteTypeAnyone,
		}
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(replaced, nil)
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		mockCommonSpace.EXPECT().AclClient().Return(mockAclClient)
		mockCommonSpace.EXPECT().Acl().Return(newAcl(t, "a.invite_anyone::invId,r"))
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
		rec := &consensusproto.RawRecord{Payload: []byte("test")}
		// the leaked key is rotated away first, then the replacement invite is created against the new key
		rotate := mockAclClient.EXPECT().RevokeAllInvitesAndRotate(ctx, gomock.Any()).Return(nil)
		// the rotation record revoked the old invite, so its details are cleared right away
		fx.mockInviteService.EXPECT().RemoveExisting(ctx, spaceId).Return(replaced, nil)
		mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).After(rotate).
			Return(list.InviteResult{InviteRec: rec, InviteKey: keys.SignKey}, nil)
		mockAclClient.EXPECT().AddRecord(ctx, rec).Return(nil)
		fx.mockInviteService.EXPECT().Generate(ctx, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx2 context.Context, params inviteservice.GenerateInviteParams, f func() error) (domain.InviteInfo, error) {
				return domain.InviteInfo{InviteFileCid: "newCid"}, f()
			})
		fx.mockInviteCleanup.EXPECT().InviteRevoked(ctx, spaceId, replaced).Return(nil)

		// when a request-to-join invite is generated to replace it
		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)

		require.NoError(t, err)
		require.Equal(t, "newCid", info.InviteFileCid)
	})

	t.Run("a failure after the rotation leaves no dead invite advertised", func(t *testing.T) {
		// given a space whose anyone-can-join invite was revoked and rotated away, but creating the
		// replacement fails mid-flight. The details were already cleared when the rotation landed, so
		// GetCurrent answers "no invite" instead of a dead link, and a retry generates cleanly.
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		replaced := domain.InviteInfo{
			InviteFileCid: "cid",
			InviteFileKey: "key",
			InviteType:    domain.InviteTypeAnyone,
		}
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(replaced, nil)
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		mockCommonSpace.EXPECT().AclClient().Return(mockAclClient)
		mockCommonSpace.EXPECT().Acl().Return(newAcl(t, "a.invite_anyone::invId,r"))
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
		rotate := mockAclClient.EXPECT().RevokeAllInvitesAndRotate(ctx, gomock.Any()).Return(nil)
		fx.mockInviteService.EXPECT().RemoveExisting(ctx, spaceId).Return(replaced, nil)
		mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).After(rotate).
			Return(list.InviteResult{}, errors.New("network gone"))
		// the old invite is revoked all the same, so its file still goes to the cleanup
		fx.mockInviteCleanup.EXPECT().InviteRevoked(ctx, spaceId, replaced).Return(nil)

		// when the replacement fails after the rotation record landed
		_, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)

		// then the caller sees the failure -- and the details were cleared, not left pointing at a
		// revoked invite
		require.Error(t, err)
	})

	t.Run("new default invite", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists)
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		mockCommonSpace.EXPECT().AclClient().Return(mockAclClient)
		mockCommonSpace.EXPECT().Acl().Return(newAcl(t))
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
		rec := &consensusproto.RawRecord{
			Payload: []byte("test"),
		}
		mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
			Return(list.InviteResult{
				InviteRec: rec,
				InviteKey: keys.SignKey,
			}, nil)
		params := inviteservice.GenerateInviteParams{
			SpaceId:     spaceId,
			InviteType:  domain.InviteTypeDefault,
			Key:         keys.SignKey,
			Permissions: list.AclPermissionsReader,
		}
		mockAclClient.EXPECT().AddRecord(ctx, rec).Return(nil)
		fx.mockInviteService.EXPECT().Generate(ctx, params, mock.Anything).
			RunAndReturn(func(ctx2 context.Context, params inviteservice.GenerateInviteParams, f func() error) (domain.InviteInfo, error) {
				return domain.InviteInfo{
					InviteFileCid: "testCid",
				}, f()
			})
		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)
		require.NoError(t, err)
		require.Equal(t, "testCid", info.InviteFileCid)
	})
	t.Run("new anyone can join invite", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists)
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		mockCommonSpace.EXPECT().AclClient().Return(mockAclClient)
		mockCommonSpace.EXPECT().Acl().Return(newAcl(t))
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
		rec := &consensusproto.RawRecord{
			Payload: []byte("test"),
		}
		mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
			Return(list.InviteResult{
				InviteRec: rec,
				InviteKey: keys.SignKey,
			}, nil)
		params := inviteservice.GenerateInviteParams{
			SpaceId:     spaceId,
			InviteType:  domain.InviteTypeAnyone,
			Key:         keys.SignKey,
			Permissions: list.AclPermissionsReader,
		}
		mockAclClient.EXPECT().AddRecord(ctx, rec).Return(nil)
		fx.mockInviteService.EXPECT().Generate(ctx, params, mock.Anything).
			RunAndReturn(func(ctx2 context.Context, params inviteservice.GenerateInviteParams, f func() error) (domain.InviteInfo, error) {
				return domain.InviteInfo{
					InviteFileCid: "testCid",
				}, f()
			})
		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_WithoutApprove, model.ParticipantPermissions_Reader, false)
		require.NoError(t, err)
		require.Equal(t, "testCid", info.InviteFileCid)
	})
	t.Run("anyone can join invite after default invite", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{
			InviteType: domain.InviteTypeDefault,
		}, nil)
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		mockCommonSpace.EXPECT().AclClient().Return(mockAclClient)
		mockCommonSpace.EXPECT().Acl().Return(newAcl(t))
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
		rec := &consensusproto.RawRecord{
			Payload: []byte("test"),
		}
		mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
			Return(list.InviteResult{
				InviteRec: rec,
				InviteKey: keys.SignKey,
			}, nil)
		params := inviteservice.GenerateInviteParams{
			SpaceId:     spaceId,
			InviteType:  domain.InviteTypeAnyone,
			Key:         keys.SignKey,
			Permissions: list.AclPermissionsReader,
		}
		mockAclClient.EXPECT().AddRecord(ctx, rec).Return(nil)
		fx.mockInviteService.EXPECT().Generate(ctx, params, mock.Anything).
			RunAndReturn(func(ctx2 context.Context, params inviteservice.GenerateInviteParams, f func() error) (domain.InviteInfo, error) {
				return domain.InviteInfo{
					InviteFileCid: "testCid",
				}, f()
			})
		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_WithoutApprove, model.ParticipantPermissions_Reader, false)
		require.NoError(t, err)
		require.Equal(t, "testCid", info.InviteFileCid)
	})
	t.Run("an invite the owner holds is published into the workspace", func(t *testing.T) {
		// given an invite of the requested type that the owner keeps in their own account
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		current := domain.InviteInfo{
			InviteFileCid: "testCid",
			InviteFileKey: "testKey",
			InviteType:    domain.InviteTypeDefault,
			HeldByOwner:   true,
		}
		shared := current
		shared.HeldByOwner = false
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(current, nil)
		fx.mockInviteService.EXPECT().ShareWithinSpace(ctx, spaceId).Return(shared, nil)

		// when the same invite is asked for with shareWithinSpace
		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, true)

		// then it is published as it stands: no acl record is replaced, no invite file is stored, and the
		// link the owner already handed out keeps working
		require.NoError(t, err)
		require.Equal(t, shared, info)
	})

	t.Run("an invite anyone can join with is shareable only as a reader's link", func(t *testing.T) {
		// given a space
		fx := newFixture(t)
		defer fx.finish(t)
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")

		// when an anyoneCanJoin invite that grants write access is asked to be shared within the space
		_, err := fx.GenerateInvite(ctx, "spaceId", model.InviteType_WithoutApprove, model.ParticipantPermissions_Writer, true)

		// then it is refused before anything is generated: nobody approves a join through such a link, so
		// it stays in the owner's account
		require.ErrorIs(t, err, inviteservice.ErrInviteNotShareable)
	})

	t.Run("an invite shared within the space cannot be taken back", func(t *testing.T) {
		// given an invite of the requested type that the members of the space already hold
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{
			InviteFileCid: "testCid",
			InviteFileKey: "testKey",
			InviteType:    domain.InviteTypeAnyone,
		}, nil)

		// when the same invite is asked to be held by the owner instead
		_, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_WithoutApprove, model.ParticipantPermissions_Reader, false)

		// then it is refused: the workspace's history has already handed the invite to every member, and
		// only revoking it takes it back
		require.ErrorIs(t, err, ErrInviteAlreadyShared)
	})

	t.Run("invite already exists", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{
			InviteType:    domain.InviteTypeAnyone,
			InviteFileCid: "testCid",
			HeldByOwner:   true,
		}, nil)
		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_WithoutApprove, model.ParticipantPermissions_Reader, false)
		require.NoError(t, err)
		require.Equal(t, "testCid", info.InviteFileCid)
	})

	t.Run("admin cannot generate invite", func(t *testing.T) {
		// given a space where "e" is an admin, not the owner
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists)
		mockSpace := mock_clientspace.NewMockSpace(t)
		mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
		mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace)
		fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)

		exec := list.NewAclExecutor(spaceId)
		cmds := []struct {
			cmd string
			err error
		}{
			{"a.init::a", nil},
			{"a.invite::invId", nil},
			{"e.join::invId", nil},
			{"a.approve::e,adm", nil},
		}
		for _, c := range cmds {
			require.Equal(t, c.err, exec.Execute(c.cmd), c.cmd)
		}
		// the acl is seen from the admin's point of view, so the owner check fails before any invite is built
		mockCommonSpace.EXPECT().Acl().Return(mockSyncAcl{exec.ActualAccounts()["e"].Acl})

		info, err := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)
		require.ErrorIs(t, err, ErrIncorrectPermissions)
		require.Empty(t, info.InviteFileCid)
	})
}

func TestService_Join(t *testing.T) {
	t.Run("join success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		cidString, err := cidutil.NewCidFromBytes([]byte("spaceId"))
		require.NoError(t, err)
		realCid, err := cid.Decode(cidString)
		require.NoError(t, err)
		key, err := crypto.NewRandomAES()
		require.NoError(t, err)
		inviteKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		protoKey, err := inviteKey.Marshall()
		require.NoError(t, err)
		fx.mockInviteService.EXPECT().GetPayload(ctx, realCid, key).Return(&model.InvitePayload{
			AclKey: protoKey,
		}, nil)
		metadataPayload := []byte("metadata")
		fx.mockSpaceService.EXPECT().AccountMetadataPayload().Return(metadataPayload)
		fx.mockJoiningClient.EXPECT().RequestJoin(ctx, "spaceId", list.RequestJoinPayload{
			InviteKey: inviteKey,
			Metadata:  metadataPayload,
		}).Return("aclHeadId", nil)
		fx.mockSpaceService.EXPECT().Join(ctx, "spaceId", "aclHeadId").Return(nil)
		fx.mockSpaceService.EXPECT().TechSpace().Return(&clientspace.TechSpace{TechSpace: fx.mockTechSpace})
		fx.mockTechSpace.EXPECT().SpaceViewSetData(ctx, "spaceId", mock.Anything).Return(nil)
		err = fx.Join(ctx, "spaceId", "", realCid, key)
		require.NoError(t, err)
	})
	t.Run("join fail, space is deleted", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		cidString, err := cidutil.NewCidFromBytes([]byte("spaceId"))
		require.NoError(t, err)
		realCid, err := cid.Decode(cidString)
		require.NoError(t, err)
		key, err := crypto.NewRandomAES()
		require.NoError(t, err)
		inviteKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		protoKey, err := inviteKey.Marshall()
		require.NoError(t, err)
		fx.mockInviteService.EXPECT().GetPayload(ctx, realCid, key).Return(&model.InvitePayload{
			AclKey: protoKey,
		}, nil)
		metadataPayload := []byte("metadata")
		fx.mockSpaceService.EXPECT().AccountMetadataPayload().Return(metadataPayload)
		fx.mockJoiningClient.EXPECT().RequestJoin(ctx, "spaceId", list.RequestJoinPayload{
			InviteKey: inviteKey,
			Metadata:  metadataPayload,
		}).Return("", coordinatorproto.ErrSpaceIsDeleted)
		err = fx.Join(ctx, "spaceId", "", realCid, key)
		require.Equal(t, space.ErrSpaceDeleted, err)
	})
	t.Run("join success, already member", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		cidString, err := cidutil.NewCidFromBytes([]byte("spaceId"))
		require.NoError(t, err)
		realCid, err := cid.Decode(cidString)
		require.NoError(t, err)
		key, err := crypto.NewRandomAES()
		require.NoError(t, err)
		inviteKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		protoKey, err := inviteKey.Marshall()
		require.NoError(t, err)
		fx.mockInviteService.EXPECT().GetPayload(ctx, realCid, key).Return(&model.InvitePayload{
			AclKey: protoKey,
		}, nil)
		metadataPayload := []byte("metadata")
		fx.mockSpaceService.EXPECT().AccountMetadataPayload().Return(metadataPayload)
		fx.mockJoiningClient.EXPECT().RequestJoin(ctx, "spaceId", list.RequestJoinPayload{
			InviteKey: inviteKey,
			Metadata:  metadataPayload,
		}).Return("", list.ErrInsufficientPermissions)
		fx.mockJoiningClient.EXPECT().CancelRemoveSelf(ctx, "spaceId").Return(nil)
		fx.mockSpaceService.EXPECT().CancelLeave(ctx, "spaceId").Return(nil)
		err = fx.Join(ctx, "spaceId", "", realCid, key)
		require.NoError(t, err)
	})
	t.Run("join success without approve", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		cidString, err := cidutil.NewCidFromBytes([]byte("spaceId"))
		require.NoError(t, err)
		realCid, err := cid.Decode(cidString)
		require.NoError(t, err)
		key, err := crypto.NewRandomAES()
		require.NoError(t, err)
		inviteKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		protoKey, err := inviteKey.Marshall()
		require.NoError(t, err)
		fx.mockInviteService.EXPECT().GetPayload(ctx, realCid, key).Return(&model.InvitePayload{
			AclKey:     protoKey,
			InviteType: model.InviteType_WithoutApprove,
		}, nil)
		metadataPayload := []byte("metadata")
		fx.mockSpaceService.EXPECT().AccountMetadataPayload().Return(metadataPayload)
		fx.mockJoiningClient.EXPECT().InviteJoin(ctx, "spaceId", list.InviteJoinPayload{
			InviteKey: inviteKey,
			Metadata:  metadataPayload,
		}).Return("aclHeadId", nil)
		fx.mockSpaceService.EXPECT().InviteJoin(ctx, "spaceId", "aclHeadId").Return(nil)
		fx.mockSpaceService.EXPECT().TechSpace().Return(&clientspace.TechSpace{TechSpace: fx.mockTechSpace})
		fx.mockTechSpace.EXPECT().SpaceViewSetData(ctx, "spaceId", mock.Anything).Return(nil)
		err = fx.Join(ctx, "spaceId", "", realCid, key)
		require.NoError(t, err)
	})
	t.Run("join fail, different network", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.mockConfig.Config = nodeconf.Configuration{NetworkId: "net1"}

		// when
		err := fx.Join(ctx, "spaceId", "net2", cid.Cid{}, nil)

		// then
		require.True(t, errors.Is(err, ErrDifferentNetwork))
	})
}

func TestService_Leave(t *testing.T) {
	t.Run("leave success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"

		// Mock ACL getter to return ACL records
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		aclList, err := list.NewInMemoryDerivedAcl(spaceId, keys)
		require.NoError(t, err)

		// Get the raw records from the ACL to return them in the mock
		records, err := aclList.RecordsAfter(ctx, "")
		require.NoError(t, err)

		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, spaceId, "").Return(records, nil)
		fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, spaceId, gomock.Any()).Return(nil)
		err = fx.Leave(ctx, spaceId)
		require.NoError(t, err)
	})
	t.Run("leave evicts acl from getter cache", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"

		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		aclList, err := list.NewInMemoryDerivedAcl(spaceId, keys)
		require.NoError(t, err)
		records, err := aclList.RecordsAfter(ctx, "")
		require.NoError(t, err)

		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, spaceId, "").Return(records, nil)
		fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, spaceId, gomock.Any()).Return(nil)

		err = fx.Leave(ctx, spaceId)
		require.NoError(t, err)

		// the network-fetched acl must not linger in the getter cache after leaving
		_, cached := fx.getter.currentAcls[spaceId]
		require.False(t, cached, "acl should be evicted from getter cache after leave")
	})
	t.Run("leave fail if acl getter error is known", func(t *testing.T) {
		errs := []error{
			space.ErrSpaceStorageMissig,
			space.ErrSpaceDeleted,
		}
		for _, err := range errs {
			t.Run("known error "+err.Error(), func(t *testing.T) {
				fx := newFixture(t)
				defer fx.finish(t)
				spaceId := "spaceId"
				// Mock ACL getter to return a known error
				fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, spaceId, "").Return(nil, err)
				actualErr := fx.Leave(ctx, spaceId)
				require.Error(t, actualErr)
				// These errors are passthrough errors, so they should be returned as-is
				require.True(t, errors.Is(actualErr, err))
			})
		}
	})
	t.Run("leave fail if acl getter error is unknown", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"
		// Mock ACL getter to return an unknown error that should be converted
		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, spaceId, "").Return(nil, fmt.Errorf("unknown error"))
		err := fx.Leave(ctx, spaceId)
		require.True(t, errors.Is(err, ErrAclRequestFailed))
	})
	t.Run("leave fail if acl request error is known", func(t *testing.T) {
		errs := []error{
			list.ErrPendingRequest,
			list.ErrIsOwner,
			list.ErrNoSuchAccount,
			coordinatorproto.ErrSpaceIsDeleted,
			coordinatorproto.ErrSpaceNotExists,
		}
		for _, testErr := range errs {
			t.Run("known error "+testErr.Error(), func(t *testing.T) {
				fx := newFixture(t)
				defer fx.finish(t)
				spaceId := "spaceId"

				// Mock ACL getter to return ACL records
				keys, err := accountdata.NewRandom()
				require.NoError(t, err)
				aclList, err := list.NewInMemoryDerivedAcl(spaceId, keys)
				require.NoError(t, err)
				records, err := aclList.RecordsAfter(ctx, "")
				require.NoError(t, err)

				fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, spaceId, "").Return(records, nil)
				fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, spaceId, gomock.Any()).Return(testErr)

				actualErr := fx.Leave(ctx, spaceId)
				require.Error(t, actualErr)
				// Check the expected error conversion based on the error type
				switch testErr {
				case list.ErrNoSuchAccount:
					require.True(t, errors.Is(actualErr, ErrNoSuchAccount))
				case coordinatorproto.ErrSpaceIsDeleted:
					require.True(t, errors.Is(actualErr, space.ErrSpaceDeleted))
				case coordinatorproto.ErrSpaceNotExists:
					require.True(t, errors.Is(actualErr, space.ErrSpaceNotExists))
				default:
					// Other errors should be wrapped in ErrAclRequestFailed
					require.True(t, errors.Is(actualErr, ErrAclRequestFailed))
				}
			})
		}
	})
	t.Run("leave fail if acl request error is unknown", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"

		// Mock ACL getter to return ACL records
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		aclList, err := list.NewInMemoryDerivedAcl(spaceId, keys)
		require.NoError(t, err)
		records, err := aclList.RecordsAfter(ctx, "")
		require.NoError(t, err)

		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, spaceId, "").Return(records, nil)
		fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, spaceId, gomock.Any()).Return(fmt.Errorf("unknown error"))

		err = fx.Leave(ctx, spaceId)
		require.True(t, errors.Is(err, ErrAclRequestFailed))
	})

	t.Run("leave if acl access fails", func(t *testing.T) {
		// this is a case of guest user or user without proper ACL access trying to leave the space
		fx := newFixture(t)
		defer fx.finish(t)
		spaceId := "spaceId"

		// Mock ACL getter to fail with "no such account" error (guest user scenario)
		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, spaceId, "").Return(nil, list.ErrNoSuchAccount)

		err := fx.Leave(ctx, spaceId)
		require.Error(t, err)
		// ErrNoSuchAccount should be wrapped as ErrNoSuchAccount (converted in convertedOrAclRequestError)
		require.True(t, errors.Is(err, ErrNoSuchAccount))
	})
}

func TestService_ConcurrentInviteGeneration(t *testing.T) {
	fx := newFixture(t)
	defer fx.finish(t)
	spaceId := "spaceId"
	goroutines := 5

	keys, err := accountdata.NewRandom()
	require.NoError(t, err)

	var concurrent atomic.Int32
	var maxConcurrent atomic.Int32

	fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal").Maybe()

	// First call has no existing invite; subsequent ones find the invite already exists
	fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).
		Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists).Once()
	fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).
		Return(domain.InviteInfo{
			InviteType:    domain.InviteTypeDefault,
			InviteFileCid: "testCid",
			HeldByOwner:   true,
		}, nil).Maybe()

	mockSpace := mock_clientspace.NewMockSpace(t)
	mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
	mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)

	mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace).Maybe()
	mockCommonSpace.EXPECT().AclClient().Return(mockAclClient).AnyTimes()
	mockCommonSpace.EXPECT().Acl().Return(newAcl(t)).AnyTimes()
	fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil).Maybe()

	rec := &consensusproto.RawRecord{Payload: []byte("test")}
	mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, payload aclclient.InvitePayload) (list.InviteResult, error) {
			cur := concurrent.Add(1)
			for {
				old := maxConcurrent.Load()
				if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			concurrent.Add(-1)
			return list.InviteResult{
				InviteRec: rec,
				InviteKey: keys.SignKey,
			}, nil
		}).AnyTimes()

	mockAclClient.EXPECT().AddRecord(ctx, rec).
		DoAndReturn(func(ctx context.Context, rec *consensusproto.RawRecord) error {
			cur := concurrent.Add(1)
			for {
				old := maxConcurrent.Load()
				if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			concurrent.Add(-1)
			return nil
		}).AnyTimes()

	fx.mockInviteService.EXPECT().Generate(ctx, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx2 context.Context, params inviteservice.GenerateInviteParams, f func() error) (domain.InviteInfo, error) {
			return domain.InviteInfo{InviteFileCid: "testCid"}, f()
		}).Maybe()

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_, genErr := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)
			require.NoError(t, genErr)
		}()
	}
	wg.Wait()

	require.Equal(t, int32(1), maxConcurrent.Load(), "expected operations to be serialized, but observed concurrent execution")
}

func TestService_ConcurrentInviteAndAddAccounts(t *testing.T) {
	fx := newFixture(t)
	defer fx.finish(t)
	spaceId := "spaceId"

	keys, err := accountdata.NewRandom()
	require.NoError(t, err)

	var concurrent atomic.Int32
	var maxConcurrent atomic.Int32

	trackConcurrency := func(duration time.Duration) {
		cur := concurrent.Add(1)
		for {
			old := maxConcurrent.Load()
			if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(duration)
		concurrent.Add(-1)
	}

	fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal").Maybe()
	fx.mockInviteService.EXPECT().GetCurrent(ctx, spaceId).
		Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists).Maybe()

	mockSpace := mock_clientspace.NewMockSpace(t)
	mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
	mockAclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)

	mockSpace.EXPECT().CommonSpace().Return(mockCommonSpace).Maybe()
	mockCommonSpace.EXPECT().AclClient().Return(mockAclClient).AnyTimes()
	mockCommonSpace.EXPECT().Acl().Return(newAcl(t)).AnyTimes()
	fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil).Maybe()

	rec := &consensusproto.RawRecord{Payload: []byte("test")}
	mockAclClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, payload aclclient.InvitePayload) (list.InviteResult, error) {
			trackConcurrency(50 * time.Millisecond)
			return list.InviteResult{
				InviteRec: rec,
				InviteKey: keys.SignKey,
			}, nil
		}).AnyTimes()

	mockAclClient.EXPECT().AddRecord(ctx, rec).
		DoAndReturn(func(ctx context.Context, rec *consensusproto.RawRecord) error {
			trackConcurrency(50 * time.Millisecond)
			return nil
		}).AnyTimes()

	mockAclClient.EXPECT().AddAccounts(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, payload list.AccountsAddPayload) error {
			trackConcurrency(50 * time.Millisecond)
			return nil
		}).AnyTimes()

	fx.mockInviteService.EXPECT().Generate(ctx, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx2 context.Context, params inviteservice.GenerateInviteParams, f func() error) (domain.InviteInfo, error) {
			return domain.InviteInfo{InviteFileCid: "testCid"}, f()
		}).Maybe()

	var wg sync.WaitGroup
	wg.Add(4)

	// 2 concurrent invite generations
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_, genErr := fx.GenerateInvite(ctx, spaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)
			require.NoError(t, genErr)
		}()
	}

	// 2 concurrent AddAccounts
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			addErr := fx.AddAccounts(ctx, spaceId, []list.AccountAdd{
				{Identity: keys.SignKey.GetPublic(), Permissions: list.AclPermissionsReader, Metadata: []byte("meta")},
			})
			require.NoError(t, addErr)
		}()
	}

	wg.Wait()

	require.Equal(t, int32(1), maxConcurrent.Load(), "expected operations to be serialized, but observed concurrent execution")
}

func TestService_ChangePermissions_Admin(t *testing.T) {
	fx := newFixture(t)
	defer fx.finish(t)
	spaceId := "spaceId"
	mockSpace := mock_clientspace.NewMockSpace(t)
	mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
	fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
	mockSpace.EXPECT().CommonSpace().Times(2).Return(mockCommonSpace)
	exec := list.NewAclExecutor(spaceId)
	type cmdErr struct {
		cmd string
		err error
	}
	cmds := []cmdErr{
		{"a.init::a", nil},
		{"a.invite::invId", nil},
		{"b.join::invId", nil},
		{"a.approve::b,r", nil},
	}
	for _, cmd := range cmds {
		err := exec.Execute(cmd.cmd)
		require.Equal(t, cmd.err, err, cmd)
	}
	identityB := exec.ActualAccounts()["b"].Keys.SignKey.GetPublic()
	acl := mockSyncAcl{exec.ActualAccounts()["a"].Acl}
	mockCommonSpace.EXPECT().Acl().Return(acl)
	aclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
	mockCommonSpace.EXPECT().AclClient().Return(aclClient)
	aclClient.EXPECT().ChangePermissions(ctx, gomock.Any()).DoAndReturn(func(ctx context.Context, payload list.PermissionChangesPayload) error {
		require.Len(t, payload.Changes, 1)
		require.True(t, payload.Changes[0].Identity.Equals(identityB))
		require.Equal(t, list.AclPermissionsAdmin, payload.Changes[0].Permissions)
		return nil
	}).Return(nil)
	err := fx.ChangePermissions(ctx, spaceId, []AccountPermissions{{
		Account:     identityB,
		Permissions: model.ParticipantPermissions_Admin,
	}})
	require.NoError(t, err)
}

func TestService_Accept_Admin(t *testing.T) {
	fx := newFixture(t)
	defer fx.finish(t)
	spaceId := "spaceId"
	mockSpace := mock_clientspace.NewMockSpace(t)
	mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
	fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
	mockSpace.EXPECT().CommonSpace().Times(2).Return(mockCommonSpace)
	exec := list.NewAclExecutor(spaceId)
	type cmdErr struct {
		cmd string
		err error
	}
	cmds := []cmdErr{
		{"a.init::a", nil},
		{"a.invite::invId", nil},
		// b joins but is not yet approved
		{"b.join::invId", nil},
	}
	for _, cmd := range cmds {
		err := exec.Execute(cmd.cmd)
		require.Equal(t, cmd.err, err, cmd)
	}
	identityB := exec.ActualAccounts()["b"].Keys.SignKey.GetPublic()
	acl := mockSyncAcl{exec.ActualAccounts()["a"].Acl}
	mockCommonSpace.EXPECT().Acl().Return(acl)
	aclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
	mockCommonSpace.EXPECT().AclClient().Return(aclClient)
	aclClient.EXPECT().AcceptRequest(ctx, gomock.Any()).DoAndReturn(func(ctx context.Context, payload list.RequestAcceptPayload) error {
		require.Equal(t, list.AclPermissionsAdmin, payload.Permissions)
		return nil
	}).Return(nil)
	err := fx.Accept(ctx, spaceId, identityB, model.ParticipantPermissions_Admin)
	require.NoError(t, err)
}

func TestService_ChangePermissions_AdminRejectedByValidator(t *testing.T) {
	fx := newFixture(t)
	defer fx.finish(t)
	spaceId := "spaceId"
	mockSpace := mock_clientspace.NewMockSpace(t)
	mockCommonSpace := mock_commonspace.NewMockSpace(fx.ctrl)
	fx.mockSpaceService.EXPECT().Get(ctx, spaceId).Return(mockSpace, nil)
	mockSpace.EXPECT().CommonSpace().Times(2).Return(mockCommonSpace)
	exec := list.NewAclExecutor(spaceId)
	type cmdErr struct {
		cmd string
		err error
	}
	cmds := []cmdErr{
		{"a.init::a", nil},
		{"a.invite::invId", nil},
		{"b.join::invId", nil},
		{"a.approve::b,r", nil},
	}
	for _, cmd := range cmds {
		err := exec.Execute(cmd.cmd)
		require.Equal(t, cmd.err, err, cmd)
	}
	identityB := exec.ActualAccounts()["b"].Keys.SignKey.GetPublic()
	acl := mockSyncAcl{exec.ActualAccounts()["a"].Acl}
	mockCommonSpace.EXPECT().Acl().Return(acl)
	aclClient := mock_aclclient.NewMockAclSpaceClient(fx.ctrl)
	mockCommonSpace.EXPECT().AclClient().Return(aclClient)
	// Simulate the underlying any-sync validator rejecting the change because the
	// caller is not the owner. The heart should wrap this as ErrAclRequestFailed.
	aclClient.EXPECT().ChangePermissions(ctx, gomock.Any()).Return(list.ErrInsufficientPermissions)

	err := fx.ChangePermissions(ctx, spaceId, []AccountPermissions{{
		Account:     identityB,
		Permissions: model.ParticipantPermissions_Admin,
	}})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrAclRequestFailed)
	require.ErrorIs(t, err, list.ErrInsufficientPermissions)
}

// TestAclGetter_ConcurrentNoRace guards the aclGetter map: Leave runs without aclClientLock, so concurrent
// Leaves write currentAcls concurrently via GetOrRefreshAcl/RemoveAcl. Without the getter mutex this is a
// fatal `concurrent map writes`; the mutex makes it safe. The getter is built directly (no app.Start) to
// isolate the map fix from an unrelated pre-existing race in aclService.Run's background loop. Run under -race.
func TestAclGetter_ConcurrentNoRace(t *testing.T) {
	ctrl := gomock.NewController(t)
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	aclList, err := list.NewInMemoryDerivedAcl("spaceId", keys)
	require.NoError(t, err)
	records, err := aclList.RecordsAfter(ctx, "")
	require.NoError(t, err)

	mockClient := mock_aclclient.NewMockAclJoiningClient(ctrl)
	mockClient.EXPECT().AclGetRecords(gomock.Any(), gomock.Any(), gomock.Any()).Return(records, nil).AnyTimes()
	mockNodeConf := mock_nodeconf.NewMockService(ctrl)
	mockNodeConf.EXPECT().Configuration().Return(nodeconf.Configuration{NetworkId: ""}).AnyTimes()

	g := newAclGetter(mockClient, keys, mockNodeConf)

	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			sp := fmt.Sprintf("space-%d", n)
			_, _ = g.GetOrRefreshAcl(ctx, sp)
			_ = g.RemoveAcl(ctx, sp)
		}(i)
	}
	wg.Wait()
}
