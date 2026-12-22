package acl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/util/cidutil"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/inviteservice"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
)

const grantSpaceId = "spaceId"

// refuse makes the nodes take no sync writes of the account to the space of the tests.
func (fx *fixture) refuse() {
	fx.grantsFx.SetWritable(authproto.Permission_SyncWrite, grantSpaceId, false)
}

// invite is the cid and the key of an invite file, and the invite key in its payload.
func testInvite(t *testing.T) (inviteCid cid.Cid, fileKey crypto.SymKey, aclKey []byte) {
	cidString, err := cidutil.NewCidFromBytes([]byte(grantSpaceId))
	require.NoError(t, err)
	inviteCid, err = cid.Decode(cidString)
	require.NoError(t, err)
	fileKey, err = crypto.NewRandomAES()
	require.NoError(t, err)
	inviteKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	aclKey, err = inviteKey.Marshall()
	require.NoError(t, err)
	return inviteCid, fileKey, aclKey
}

func TestService_GrantRequired(t *testing.T) {
	_, identity, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	// each request writes to the space: refused, it answers before the space, the ACL
	// clients or the coordinator are asked. The mocks of the fixture expect no call.
	for _, tc := range []struct {
		name string
		// given sets what the method reads before it would write
		given func(t *testing.T, fx *fixture)
		call  func(fx *fixture) error
	}{
		{name: "MakeShareable", call: func(fx *fixture) error { return fx.MakeShareable(ctx, grantSpaceId) }},
		{name: "AddAccounts", call: func(fx *fixture) error { return fx.AddAccounts(ctx, grantSpaceId, nil) }},
		{name: "Remove", call: func(fx *fixture) error { return fx.Remove(ctx, grantSpaceId, []crypto.PubKey{identity}) }},
		{name: "CancelJoin", call: func(fx *fixture) error { return fx.CancelJoin(ctx, grantSpaceId) }},
		{name: "Decline", call: func(fx *fixture) error { return fx.Decline(ctx, grantSpaceId, identity) }},
		{name: "RevokeInvite", call: func(fx *fixture) error { return fx.RevokeInvite(ctx, grantSpaceId) }},
		{name: "ChangePermissions", call: func(fx *fixture) error {
			return fx.ChangePermissions(ctx, grantSpaceId, []AccountPermissions{{Account: identity, Permissions: model.ParticipantPermissions_Reader}})
		}},
		{name: "ApproveLeave", call: func(fx *fixture) error { return fx.ApproveLeave(ctx, grantSpaceId, []crypto.PubKey{identity}) }},
		{name: "StopSharing", call: func(fx *fixture) error { return fx.StopSharing(ctx, grantSpaceId) }},
		{name: "Accept", call: func(fx *fixture) error {
			return fx.Accept(ctx, grantSpaceId, identity, model.ParticipantPermissions_Writer)
		}},
		{
			name:  "ChangeInvite",
			given: func(t *testing.T, fx *fixture) { fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal") },
			call: func(fx *fixture) error {
				return fx.ChangeInvite(ctx, grantSpaceId, model.ParticipantPermissions_Writer)
			},
		},
		{
			name:  "OwnershipChange",
			given: func(t *testing.T, fx *fixture) { fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal") },
			call: func(fx *fixture) error {
				return fx.OwnershipChange(ctx, grantSpaceId, identity, model.ParticipantPermissions_Writer)
			},
		},
		{
			name: "GenerateInvite, the space has no invite",
			given: func(t *testing.T, fx *fixture) {
				fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
				fx.mockInviteService.EXPECT().GetCurrent(ctx, grantSpaceId).Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists)
			},
			call: func(fx *fixture) error {
				_, err := fx.GenerateInvite(ctx, grantSpaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)
				return err
			},
		},
		{
			name: "GenerateInvite, the space has an invite of another type",
			given: func(t *testing.T, fx *fixture) {
				fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
				fx.mockInviteService.EXPECT().GetCurrent(ctx, grantSpaceId).Return(domain.InviteInfo{InviteFileCid: "cid1", InviteType: domain.InviteTypeAnyone}, nil)
			},
			call: func(fx *fixture) error {
				_, err := fx.GenerateInvite(ctx, grantSpaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)
				return err
			},
		},
		{
			name: "GetGuestUserInvite, the space has no guest invite",
			given: func(t *testing.T, fx *fixture) {
				fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
				fx.mockInviteService.EXPECT().GetExistingGuestUserInvite(ctx, grantSpaceId).Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists)
			},
			call: func(fx *fixture) error {
				_, err := fx.GetGuestUserInvite(ctx, grantSpaceId)
				return err
			},
		},
		{
			name: "Join with an invite that needs approval",
			given: func(t *testing.T, fx *fixture) {
				fx.mockInviteService.EXPECT().GetPayload(ctx, mock.Anything, mock.Anything).Return(&model.InvitePayload{InviteType: model.InviteType_Member}, nil)
			},
			call: func(fx *fixture) error {
				inviteCid, fileKey, _ := testInvite(fx.t)
				return fx.Join(ctx, grantSpaceId, "", inviteCid, fileKey)
			},
		},
		{
			name: "Join with an invite that needs none",
			given: func(t *testing.T, fx *fixture) {
				fx.mockInviteService.EXPECT().GetPayload(ctx, mock.Anything, mock.Anything).Return(&model.InvitePayload{InviteType: model.InviteType_WithoutApprove}, nil)
			},
			call: func(fx *fixture) error {
				inviteCid, fileKey, _ := testInvite(fx.t)
				return fx.Join(ctx, grantSpaceId, "", inviteCid, fileKey)
			},
		},
	} {
		t.Run("refused: "+tc.name+" answers ErrGrantRequired and writes nothing", func(t *testing.T) {
			// given
			fx := newFixture(t)
			defer fx.finish(t)
			fx.t = t
			fx.refuse()
			if tc.given != nil {
				tc.given(t, fx)
			}

			// when
			err := tc.call(fx)

			// then
			require.ErrorIs(t, err, ErrGrantRequired)
		})
	}
}

func TestService_GrantRequiredKeepsLookupErrors(t *testing.T) {
	lookupErr := fmt.Errorf("get existing invite info: %w", space.ErrSpaceNotExists)
	t.Run("refused: GenerateInvite for a space whose invite cannot be looked up answers the lookup error", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.refuse()
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, grantSpaceId).Return(domain.InviteInfo{}, lookupErr)

		// when
		_, err := fx.GenerateInvite(ctx, grantSpaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)

		// then
		require.ErrorIs(t, err, space.ErrSpaceNotExists)
		assert.NotErrorIs(t, err, ErrGrantRequired)
	})
	t.Run("refused: GetGuestUserInvite for such a space answers the lookup error", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.refuse()
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetExistingGuestUserInvite(ctx, grantSpaceId).Return(domain.InviteInfo{}, lookupErr)

		// when
		_, err := fx.GetGuestUserInvite(ctx, grantSpaceId)

		// then
		require.ErrorIs(t, err, space.ErrSpaceNotExists)
		assert.NotErrorIs(t, err, ErrGrantRequired)
	})
}

func TestService_GrantNotRequired(t *testing.T) {
	t.Run("refused: a guest invite still joins", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.refuse()
		guestKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		rawGuestKey, err := guestKey.Marshall()
		require.NoError(t, err)
		inviteCid, fileKey, _ := testInvite(t)
		fx.mockInviteService.EXPECT().GetPayload(ctx, inviteCid, fileKey).Return(&model.InvitePayload{
			InviteType: model.InviteType_Guest, GuestKey: rawGuestKey, SpaceId: grantSpaceId,
		}, nil)
		fx.mockSpaceService.EXPECT().AddStreamable(ctx, grantSpaceId, mock.Anything).Return(nil)

		// when
		err = fx.Join(ctx, grantSpaceId, "", inviteCid, fileKey)

		// then
		require.NoError(t, err)
	})
	t.Run("refused: an existing guest invite is still returned", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.refuse()
		want := domain.InviteInfo{InviteFileCid: "guestCid"}
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetExistingGuestUserInvite(ctx, grantSpaceId).Return(want, nil)

		// when
		got, err := fx.GetGuestUserInvite(ctx, grantSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("refused: GenerateInvite returns the existing invite of the same type", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.refuse()
		want := domain.InviteInfo{InviteFileCid: "cid1", InviteType: domain.InviteTypeDefault, HeldByOwner: true}
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, grantSpaceId).Return(want, nil)

		// when
		got, err := fx.GenerateInvite(ctx, grantSpaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("refused: the invite of the space can still be read", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.refuse()
		want := domain.InviteInfo{InviteFileCid: "cid1"}
		fx.mockInviteService.EXPECT().GetCurrent(ctx, grantSpaceId).Return(want, nil)

		// when
		got, err := fx.GetCurrentInvite(ctx, grantSpaceId)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("only the file writes are refused: the request is made", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.grantsFx.SetWritable(authproto.Permission_FileWrite, grantSpaceId, false)
		fx.mockJoiningClient.EXPECT().CancelJoin(ctx, grantSpaceId).Return(nil)
		fx.mockSpaceService.EXPECT().Delete(ctx, grantSpaceId).Return(nil)

		// when
		err := fx.CancelJoin(ctx, grantSpaceId)

		// then
		require.NoError(t, err)
	})
}

func TestService_GrantDenied(t *testing.T) {
	t.Run("a denial from the node maps to ErrGrantRequired", func(t *testing.T) {
		// given: the client takes the space for writable, the node's answer says otherwise
		fx := newFixture(t)
		defer fx.finish(t)
		fx.mockJoiningClient.EXPECT().CancelJoin(ctx, grantSpaceId).Return(fmt.Errorf("add record: %w", auth.ErrGrantRequired))

		// when
		err := fx.CancelJoin(ctx, grantSpaceId)

		// then
		require.ErrorIs(t, err, ErrGrantRequired)
		assert.NotErrorIs(t, err, ErrAclRequestFailed)
	})
	t.Run("another error of the node maps as before", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		fx.mockJoiningClient.EXPECT().CancelJoin(ctx, grantSpaceId).Return(errors.New("the node is busy"))

		// when
		err := fx.CancelJoin(ctx, grantSpaceId)

		// then
		require.ErrorIs(t, err, ErrAclRequestFailed)
		assert.NotErrorIs(t, err, ErrGrantRequired)
	})
	t.Run("a denial inside an invite error maps to ErrGrantRequired", func(t *testing.T) {
		// given: an error that is passed through as it is otherwise
		inviteErr := fmt.Errorf("store: %w, %w", auth.ErrGrantRequired, inviteservice.ErrInviteGenerate)

		// when
		err := convertedOrInternalError("x", inviteErr)

		// then
		require.ErrorIs(t, err, ErrGrantRequired)
	})
	t.Run("an invite error without a denial is passed through", func(t *testing.T) {
		inviteErr := fmt.Errorf("store: %w", inviteservice.ErrInviteGenerate)
		assert.Equal(t, inviteErr, convertedOrInternalError("x", inviteErr))
	})
	t.Run("grantDenied is nil for no error and for another error", func(t *testing.T) {
		assert.NoError(t, grantDenied(nil))
		assert.NoError(t, grantDenied(errors.New("other")))
	})
	t.Run("a denial that is converted already is not wrapped again", func(t *testing.T) {
		// given
		converted := grantDenied(fmt.Errorf("add record: %w", auth.ErrGrantRequired))
		require.ErrorIs(t, converted, ErrGrantRequired)

		// when, then
		assert.Equal(t, converted, grantDenied(converted))
		assert.Equal(t, converted, convertedOrInternalError("x", converted))
	})
	t.Run("GenerateInvite: the coordinator denies the upload of the invite", func(t *testing.T) {
		// given: the invite service returns its error with the denial inside
		fx := newFixture(t)
		defer fx.finish(t)
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, grantSpaceId).Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists)
		fx.mockSpaceService.EXPECT().Get(ctx, grantSpaceId).Return(fx.mockClientSpace, nil)
		fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
		fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
		fx.mockCommonSpace.EXPECT().Acl().Return(newAcl(t))
		fx.mockSpaceClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
			Return(list.InviteResult{InviteRec: &consensusproto.RawRecord{Payload: []byte("test")}, InviteKey: keys.SignKey}, nil)
		fx.mockInviteService.EXPECT().Generate(ctx, mock.Anything, mock.Anything).
			Return(domain.InviteInfo{}, fmt.Errorf("store: %w, %w", auth.ErrGrantRequired, inviteservice.ErrInviteGenerate))

		// when
		_, err = fx.GenerateInvite(ctx, grantSpaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)

		// then
		require.ErrorIs(t, err, ErrGrantRequired)
	})
	t.Run("GenerateInvite: another error of the invite service is returned as it is", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		keys, err := accountdata.NewRandom()
		require.NoError(t, err)
		inviteErr := fmt.Errorf("store: %w", inviteservice.ErrInviteGenerate)
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockInviteService.EXPECT().GetCurrent(ctx, grantSpaceId).Return(domain.InviteInfo{}, inviteservice.ErrInviteNotExists)
		fx.mockSpaceService.EXPECT().Get(ctx, grantSpaceId).Return(fx.mockClientSpace, nil)
		fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
		fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
		fx.mockCommonSpace.EXPECT().Acl().Return(newAcl(t))
		fx.mockSpaceClient.EXPECT().ReplaceInvite(gomock.Any(), gomock.Any()).
			Return(list.InviteResult{InviteRec: &consensusproto.RawRecord{Payload: []byte("test")}, InviteKey: keys.SignKey}, nil)
		fx.mockInviteService.EXPECT().Generate(ctx, mock.Anything, mock.Anything).Return(domain.InviteInfo{}, inviteErr)

		// when
		_, err = fx.GenerateInvite(ctx, grantSpaceId, model.InviteType_Member, model.ParticipantPermissions_Reader, false)

		// then
		assert.Equal(t, inviteErr, err)
	})
	t.Run("OwnershipChange: the node denies", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		_, newOwner, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockSpaceService.EXPECT().Get(ctx, grantSpaceId).Return(fx.mockClientSpace, nil)
		fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
		fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
		fx.mockSpaceClient.EXPECT().OwnershipChange(ctx, newOwner, list.AclPermissionsWriter).Return(auth.ErrGrantRequired)

		// when
		err = fx.OwnershipChange(ctx, grantSpaceId, newOwner, model.ParticipantPermissions_Writer)

		// then
		require.ErrorIs(t, err, ErrGrantRequired)
	})
	t.Run("OwnershipChange: another error is returned as it is", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		_, newOwner, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		clientErr := errors.New("not the owner")
		fx.mockAccountService.EXPECT().PersonalSpaceID().Return("personal")
		fx.mockSpaceService.EXPECT().Get(ctx, grantSpaceId).Return(fx.mockClientSpace, nil)
		fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
		fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
		fx.mockSpaceClient.EXPECT().OwnershipChange(ctx, newOwner, list.AclPermissionsWriter).Return(clientErr)

		// when
		err = fx.OwnershipChange(ctx, grantSpaceId, newOwner, model.ParticipantPermissions_Writer)

		// then
		assert.Equal(t, clientErr, err)
	})
}

func TestService_LeaveDenied(t *testing.T) {
	// givenMember makes the ACL the service reads one the account is a member of
	givenMember := func(t *testing.T, fx *fixture) {
		aclList, err := list.NewInMemoryDerivedAcl(grantSpaceId, fx.getter.keys)
		require.NoError(t, err)
		records, err := aclList.RecordsAfter(ctx, "")
		require.NoError(t, err)
		fx.mockJoiningClient.EXPECT().AclGetRecords(ctx, grantSpaceId, "").Return(records, nil)
		fx.mockSpaceService.EXPECT().TechSpace().Return(&clientspace.TechSpace{TechSpace: fx.mockTechSpace})
	}
	t.Run("Leave returns the denial of the self-remove, though the view is updated", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		givenMember(t, fx)
		fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, grantSpaceId, gomock.Any()).Return(auth.ErrGrantRequired)
		fx.mockTechSpace.EXPECT().DoSpaceView(ctx, grantSpaceId, mock.Anything).Return(nil)

		// when
		err := fx.Leave(ctx, grantSpaceId)

		// then
		require.ErrorIs(t, err, ErrGrantRequired)
	})
	t.Run("Leave returns the denial also when the view cannot be updated", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		givenMember(t, fx)
		fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, grantSpaceId, gomock.Any()).Return(auth.ErrGrantRequired)
		fx.mockTechSpace.EXPECT().DoSpaceView(ctx, grantSpaceId, mock.Anything).Return(errors.New("no view"))

		// when
		err := fx.Leave(ctx, grantSpaceId)

		// then
		require.ErrorIs(t, err, ErrGrantRequired)
	})
	t.Run("Leave still returns nil when the request went through", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		givenMember(t, fx)
		fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, grantSpaceId, gomock.Any()).Return(nil)
		fx.mockTechSpace.EXPECT().DoSpaceView(ctx, grantSpaceId, mock.Anything).Return(nil)

		// when
		err := fx.Leave(ctx, grantSpaceId)

		// then
		require.NoError(t, err)
	})
	t.Run("Leave with another error of the request returns the result of the view update, as before", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)
		givenMember(t, fx)
		viewErr := errors.New("no view")
		fx.mockJoiningClient.EXPECT().RequestSelfRemove(ctx, grantSpaceId, gomock.Any()).Return(errors.New("the node is busy"))
		fx.mockTechSpace.EXPECT().DoSpaceView(ctx, grantSpaceId, mock.Anything).Return(viewErr)

		// when
		err := fx.Leave(ctx, grantSpaceId)

		// then
		assert.Equal(t, viewErr, err)
	})
}

func TestService_UpdaterAsksTheGrants(t *testing.T) {
	// given
	fx := newFixture(t)
	defer fx.finish(t)

	// then: writable while nothing is refused
	require.True(t, fx.updater.writable(grantSpaceId))

	// when: only the file writes are refused
	fx.grantsFx.SetWritable(authproto.Permission_FileWrite, grantSpaceId, false)

	// then
	require.True(t, fx.updater.writable(grantSpaceId))

	// when
	fx.refuse()

	// then
	assert.False(t, fx.updater.writable(grantSpaceId))
	assert.True(t, fx.updater.writable("another space"))
}

// watchedCtx tells when its Done is asked for: by then the caller waits on it.
type watchedCtx struct {
	context.Context
	waiting chan struct{}
}

func (c *watchedCtx) Done() <-chan struct{} {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestAclLock(t *testing.T) {
	t.Run("one holder at a time", func(t *testing.T) {
		// given
		lock := newAclLock()
		lock.Lock()
		taken := make(chan struct{})
		go func() {
			lock.Lock()
			close(taken)
		}()

		// then: the second waits for the first
		select {
		case <-taken:
			t.Fatal("two holders at once")
		case <-time.After(50 * time.Millisecond):
		}

		// when
		lock.Unlock()

		// then
		select {
		case <-taken:
		case <-time.After(5 * time.Second):
			t.Fatal("the lock was not handed on")
		}
		lock.Unlock()
	})
	t.Run("a waiter under a context gives up when the context ends, and the lock is not taken for it", func(t *testing.T) {
		// given
		lock := newAclLock()
		lock.Lock()
		inner, cancel := context.WithCancel(ctx)
		waitCtx := &watchedCtx{Context: inner, waiting: make(chan struct{}, 4)}
		result := make(chan error, 1)
		go func() { result <- lock.LockCtx(waitCtx) }()
		// the waiter is past its first look and waits for the lock or the context
		<-waitCtx.waiting

		// when
		cancel()

		// then
		select {
		case err := <-result:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("the waiter did not give up")
		}
		lock.Unlock()
		require.NoError(t, lock.LockCtx(ctx), "the lock is free")
		lock.Unlock()
	})
	t.Run("a context that has ended does not take a free lock", func(t *testing.T) {
		lock := newAclLock()
		ended, cancel := context.WithCancel(ctx)
		cancel()
		// many times: a select between a free lock and an ended context takes either
		for range 200 {
			require.ErrorIs(t, lock.LockCtx(ended), context.Canceled)
		}
		require.NoError(t, lock.LockCtx(ctx))
	})
}

func TestService_RotateReadKeyLeavesTheLockWhenItsSpaceCloses(t *testing.T) {
	// given: a request of another space holds the lock of the acl requests, stalled at the node
	fx := newFixture(t)
	defer fx.finish(t)
	fx.aclClientLock.Lock()
	defer fx.aclClientLock.Unlock()
	fx.mockSpaceService.EXPECT().Get(mock.Anything, grantSpaceId).Return(fx.mockClientSpace, nil)
	fx.mockClientSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
	fx.mockCommonSpace.EXPECT().Acl().Return(newAcl(t))
	// the acl client expects no call: the rotation never gets as far as a record
	fx.mockCommonSpace.EXPECT().AclClient().Return(fx.mockSpaceClient)
	inner, closeSpace := context.WithCancel(ctx)
	spaceCtx := &watchedCtx{Context: inner, waiting: make(chan struct{}, 4)}
	result := make(chan error, 1)
	go func() { result <- fx.RotateReadKey(spaceCtx, grantSpaceId, "head1") }()
	// the rotation waits for the lock, or for the end of its context
	select {
	case <-spaceCtx.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the rotation does not wait for the lock")
	}

	// when: the space of the rotation closes
	closeSpace()

	// then: the rotation ends without the lock
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the rotation waits for the lock though its space has closed")
	}
}

func TestService_DenialStaysVisible(t *testing.T) {
	// given: a denial as it reaches the acl service, with two causes
	nodeErr := fmt.Errorf("add record: %w, %w", auth.ErrGrantRequired, errors.New("space1"))

	// when
	err := convertedOrAclRequestError(nodeErr)

	// then: the service's own error, and the node's is still found by those who ask
	// syncgrants: the invite service restores an invite by it, the invite cleanup waits by it
	require.ErrorIs(t, err, ErrGrantRequired)
	assert.True(t, syncgrants.IsDenied(err))
	assert.NotErrorIs(t, err, ErrAclRequestFailed)
}
