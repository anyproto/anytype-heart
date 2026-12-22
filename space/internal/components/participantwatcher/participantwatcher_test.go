package participantwatcher

import (
	"context"
	"testing"
	"time"

	"github.com/anyproto/any-sync/accountservice/mock_accountservice"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/aclrecordproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/participants"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/pkg/lib/threads"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/components/dependencies/mock_dependencies"
	"github.com/anyproto/anytype-heart/space/techspace/mock_techspace"
)

const testSpaceId = "space1"

type watcherFixture struct {
	*participantWatcher
	objectStore     *objectstore.StoreFixture
	space           *mock_clientspace.MockSpace
	techSpaceMock   *mock_techspace.MockTechSpace
	identityService *mock_dependencies.MockIdentityService
	myKeys          *accountdata.AccountKeys
}

func newWatcherFixture(t *testing.T) *watcherFixture {
	ctrl := gomock.NewController(t)
	accountService := mock_accountservice.NewMockService(ctrl)
	myKeys, err := accountdata.NewRandom()
	require.NoError(t, err)
	accountService.EXPECT().Account().Return(myKeys).AnyTimes()

	store := objectstore.NewStoreFixture(t)

	space := mock_clientspace.NewMockSpace(t)
	space.EXPECT().Id().Return(testSpaceId).Maybe()
	space.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{
		SystemTypes: map[domain.TypeKey]string{bundle.TypeKeyParticipant: "participantTypeId"},
	}).Maybe()

	techSpaceMock := mock_techspace.NewMockTechSpace(t)
	identityService := mock_dependencies.NewMockIdentityService(t)

	return &watcherFixture{
		participantWatcher: &participantWatcher{
			accountService:    accountService,
			objectStore:       store,
			techSpace:         techSpaceMock,
			identityService:   identityService,
			addedParticipants: map[string]struct{}{},
		},
		objectStore:     store,
		space:           space,
		techSpaceMock:   techSpaceMock,
		identityService: identityService,
		myKeys:          myKeys,
	}
}

func newAccState(t *testing.T, permissions aclrecordproto.AclUserPermissions, status list.AclStatus) (list.AccountState, crypto.PubKey) {
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	return list.AccountState{
		PubKey:      keys.SignKey.GetPublic(),
		Permissions: list.AclPermissions(permissions),
		Status:      status,
	}, keys.SignKey.GetPublic()
}

func (fx *watcherFixture) participantDetails(t *testing.T, id string) *domain.Details {
	details, err := fx.objectStore.SpaceIndex(testSpaceId).GetDetails(id)
	require.NoError(t, err)
	return details
}

func (fx *watcherFixture) fulltextQueueIds(t *testing.T) []string {
	queued, err := fx.objectStore.ListIdsFromFullTextQueue([]string{testSpaceId}, 100)
	require.NoError(t, err)
	ids := make([]string, 0, len(queued))
	for _, obj := range queued {
		ids = append(ids, obj.ObjectId)
	}
	return ids
}

func TestUpdateParticipantFromAclState(t *testing.T) {
	t.Run("creates store record with base and acl details", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		accState, pubKey := newAccState(t, aclrecordproto.AclUserPermissions_Writer, list.StatusActive)
		id := domain.NewParticipantId(testSpaceId, pubKey.Account())
		want := domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:                     domain.String(id),
			bundle.RelationKeyIdentity:               domain.String(pubKey.Account()),
			bundle.RelationKeySpaceId:                domain.String(testSpaceId),
			bundle.RelationKeyLastModifiedBy:         domain.String(id),
			bundle.RelationKeyParticipantPermissions: domain.Int64(model.ParticipantPermissions_Writer),
			bundle.RelationKeyParticipantStatus:      domain.Int64(model.ParticipantStatus_Active),
			bundle.RelationKeyIsHiddenDiscovery:      domain.Bool(false),
			bundle.RelationKeyType:                   domain.String("participantTypeId"),
			bundle.RelationKeyCreator:                domain.String(addr.AnytypeProfileId),
			bundle.RelationKeyLayout:                 domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyResolvedLayout:         domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyLayoutAlign:            domain.Int64(model.Block_AlignCenter),
			bundle.RelationKeyIsReadonly:             domain.Bool(true),
			bundle.RelationKeyIsArchived:             domain.Bool(false),
			bundle.RelationKeyIsHidden:               domain.Bool(false),
		})

		// when
		err := fx.UpdateParticipantFromAclState(context.Background(), fx.space, accState)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.participantDetails(t, id))
		assert.Equal(t, []string{id}, fx.fulltextQueueIds(t))
	})

	t.Run("my own participant gets identityProfileLink", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		fx.techSpaceMock.EXPECT().AccountObjectId().Return("accountObjectId", nil)
		accState := list.AccountState{
			PubKey:      fx.myKeys.SignKey.GetPublic(),
			Permissions: list.AclPermissions(aclrecordproto.AclUserPermissions_Owner),
			Status:      list.StatusActive,
		}
		id := domain.NewParticipantId(testSpaceId, fx.myKeys.SignKey.GetPublic().Account())

		// when
		err := fx.UpdateParticipantFromAclState(context.Background(), fx.space, accState)

		// then
		require.NoError(t, err)
		details := fx.participantDetails(t, id)
		assert.Equal(t, "accountObjectId", details.GetString(bundle.RelationKeyIdentityProfileLink))
		assert.Equal(t, int64(model.ParticipantPermissions_Owner), details.GetInt64(bundle.RelationKeyParticipantPermissions))
	})

	t.Run("non-active status is hidden from discovery", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		accState, pubKey := newAccState(t, aclrecordproto.AclUserPermissions_Reader, list.StatusRemoving)
		id := domain.NewParticipantId(testSpaceId, pubKey.Account())

		// when
		err := fx.UpdateParticipantFromAclState(context.Background(), fx.space, accState)

		// then
		require.NoError(t, err)
		details := fx.participantDetails(t, id)
		assert.True(t, details.GetBool(bundle.RelationKeyIsHiddenDiscovery))
		assert.Equal(t, int64(model.ParticipantStatus_Removing), details.GetInt64(bundle.RelationKeyParticipantStatus))
	})

	t.Run("identical update does not enqueue fulltext again", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		accState, _ := newAccState(t, aclrecordproto.AclUserPermissions_Writer, list.StatusActive)
		require.NoError(t, fx.UpdateParticipantFromAclState(context.Background(), fx.space, accState))
		require.NoError(t, fx.objectStore.ClearFullTextQueue(nil))

		// when
		err := fx.UpdateParticipantFromAclState(context.Background(), fx.space, accState)

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.fulltextQueueIds(t))
	})

	t.Run("watch persisted participants registers identities from store", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String(domain.NewParticipantId(testSpaceId, "identity1")),
				bundle.RelationKeyIdentity:       domain.String("identity1"),
				bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
			},
			{
				bundle.RelationKeyId:             domain.String(domain.NewParticipantId(testSpaceId, "identity2")),
				bundle.RelationKeyIdentity:       domain.String("identity2"),
				bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
			},
			{
				bundle.RelationKeyId:             domain.String("ordinaryObject"),
				bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_basic),
			},
		})
		fx.identityService.EXPECT().RegisterIdentity(testSpaceId, "identity1", nil).Return(nil).Once()
		fx.identityService.EXPECT().RegisterIdentity(testSpaceId, "identity2", nil).Return(nil).Once()

		// when
		err := fx.WatchPersistedParticipants(context.Background(), fx.space)
		// second call is a no-op: identities are already tracked
		errAgain := fx.WatchPersistedParticipants(context.Background(), fx.space)

		// then
		require.NoError(t, err)
		require.NoError(t, errAgain)
	})

	t.Run("watch persisted participants adds layout to records that lack it", func(t *testing.T) {
		// given: a record written by a version that set resolvedLayout only, and one with both
		fx := newWatcherFixture(t)
		withoutLayout := domain.NewParticipantId(testSpaceId, "identity1")
		withLayout := domain.NewParticipantId(testSpaceId, "identity2")
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:                     domain.String(withoutLayout),
				bundle.RelationKeyIdentity:               domain.String("identity1"),
				bundle.RelationKeySpaceId:                domain.String(testSpaceId),
				bundle.RelationKeyResolvedLayout:         domain.Int64(model.ObjectType_participant),
				bundle.RelationKeyParticipantPermissions: domain.Int64(model.ParticipantPermissions_Reader),
				bundle.RelationKeyIsHidden:               domain.Bool(true),
			},
			{
				bundle.RelationKeyId:             domain.String(withLayout),
				bundle.RelationKeyIdentity:       domain.String("identity2"),
				bundle.RelationKeyLayout:         domain.Int64(model.ObjectType_participant),
				bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
			},
		})
		fx.identityService.EXPECT().RegisterIdentity(testSpaceId, "identity1", nil).Return(nil).Once()
		fx.identityService.EXPECT().RegisterIdentity(testSpaceId, "identity2", nil).Return(nil).Once()
		want := domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:                     domain.String(withoutLayout),
			bundle.RelationKeyIdentity:               domain.String("identity1"),
			bundle.RelationKeySpaceId:                domain.String(testSpaceId),
			bundle.RelationKeyParticipantPermissions: domain.Int64(model.ParticipantPermissions_Reader),
			bundle.RelationKeyType:                   domain.String("participantTypeId"),
			bundle.RelationKeyCreator:                domain.String(addr.AnytypeProfileId),
			bundle.RelationKeyLayout:                 domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyResolvedLayout:         domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyLayoutAlign:            domain.Int64(model.Block_AlignCenter),
			bundle.RelationKeyIsReadonly:             domain.Bool(true),
			bundle.RelationKeyIsArchived:             domain.Bool(false),
			// the record keeps its own values
			bundle.RelationKeyIsHidden: domain.Bool(true),
		})

		// when
		err := fx.WatchPersistedParticipants(context.Background(), fx.space)

		// then: the base keys the record lacked are added, and the other record is left alone
		require.NoError(t, err)
		assert.Equal(t, want, fx.participantDetails(t, withoutLayout))
		assert.Equal(t, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:             domain.String(withLayout),
			bundle.RelationKeyIdentity:       domain.String("identity2"),
			bundle.RelationKeyLayout:         domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
		}), fx.participantDetails(t, withLayout))
		assert.Empty(t, fx.fulltextQueueIds(t))
	})

	t.Run("watch persisted participants fails when a key is missing", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String(domain.NewParticipantId(testSpaceId, "identity1")),
			bundle.RelationKeyIdentity:       domain.String("identity1"),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
		}})
		fx.identityService.EXPECT().RegisterIdentity(testSpaceId, "identity1", nil).Return(assert.AnError).Once()

		// when
		err := fx.WatchPersistedParticipants(context.Background(), fx.space)

		// then
		require.Error(t, err)
	})

	t.Run("processed acl head marker roundtrip", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		assert.Empty(t, fx.GetProcessedAclHeadId(context.Background(), fx.space))

		// when
		err := fx.SetProcessedAclHeadId(context.Background(), fx.space, "headId")

		// then
		require.NoError(t, err)
		assert.Equal(t, "headId", fx.GetProcessedAclHeadId(context.Background(), fx.space))
	})

	t.Run("permission change updates record but does not enqueue fulltext", func(t *testing.T) {
		// given
		fx := newWatcherFixture(t)
		accState, pubKey := newAccState(t, aclrecordproto.AclUserPermissions_Reader, list.StatusActive)
		id := domain.NewParticipantId(testSpaceId, pubKey.Account())
		require.NoError(t, fx.UpdateParticipantFromAclState(context.Background(), fx.space, accState))
		require.NoError(t, fx.objectStore.ClearFullTextQueue(nil))
		accState.Permissions = list.AclPermissions(aclrecordproto.AclUserPermissions_Writer)

		// when
		err := fx.UpdateParticipantFromAclState(context.Background(), fx.space, accState)

		// then
		require.NoError(t, err)
		details := fx.participantDetails(t, id)
		assert.Equal(t, int64(model.ParticipantPermissions_Writer), details.GetInt64(bundle.RelationKeyParticipantPermissions))
		assert.Empty(t, fx.fulltextQueueIds(t))
	})
}

func TestConvertPermissions_Admin(t *testing.T) {
	require.Equal(t, model.ParticipantPermissions_Admin, convertPermissions(list.AclPermissionsAdmin))
}

func TestConvertPermissions_Owner(t *testing.T) {
	require.Equal(t, model.ParticipantPermissions_Owner, convertPermissions(list.AclPermissionsOwner))
}

func TestConvertPermissions_Writer(t *testing.T) {
	require.Equal(t, model.ParticipantPermissions_Writer, convertPermissions(list.AclPermissionsWriter))
}

func TestConvertPermissions_Reader(t *testing.T) {
	require.Equal(t, model.ParticipantPermissions_Reader, convertPermissions(list.AclPermissionsReader))
}

func TestConvertPermissions_None(t *testing.T) {
	require.Equal(t, model.ParticipantPermissions_NoPermissions, convertPermissions(list.AclPermissionsNone))
}

// TestWatchParticipantUnderAclWriteLock covers GO-7525: WatchParticipant runs inside the
// aclobjectmanager UpdateAcl callback, which any-sync calls with the ACL write lock held, so it
// must not read the ACL back through the space. sync.RWMutex is not reentrant, and the writer
// that never returns strands every reader in the space.
func TestWatchParticipantUnderAclWriteLock(t *testing.T) {
	executor := list.NewAclExecutor(testSpaceId)
	require.NoError(t, executor.Execute("a.init::a"))
	acl := executor.ActualAccounts()["a"].Acl

	fx := newWatcherFixture(t)
	// mirrors clientspace.(*space).IsOneToOne, which takes the acl read lock. A double that
	// answers without touching the lock is what let this deadlock through review.
	fx.space.EXPECT().IsOneToOne().RunAndReturn(func() bool {
		acl.RLock()
		defer acl.RUnlock()
		return acl.AclState().IsOneToOne()
	}).Maybe()

	memberKeys, err := accountdata.NewRandom()
	require.NoError(t, err)
	md, symKey, err := domain.DeriveAccountMetadata(memberKeys.SignKey)
	require.NoError(t, err)
	metadata, err := md.Marshal()
	require.NoError(t, err)

	accState := list.AccountState{
		PubKey:          memberKeys.SignKey.GetPublic(),
		Permissions:     list.AclPermissions(aclrecordproto.AclUserPermissions_Writer),
		Status:          list.StatusActive,
		RequestMetadata: metadata,
	}
	fx.identityService.EXPECT().
		RegisterIdentity(testSpaceId, memberKeys.SignKey.GetPublic().Account(), symKey).
		Return(nil).Once()

	done := make(chan error, 1)
	go func() {
		// exactly how any-sync enters the UpdateAcl callback this runs under
		acl.Lock()
		defer acl.Unlock()
		done <- fx.WatchParticipant(context.Background(), fx.space, accState, false)
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("WatchParticipant deadlocked: it read the acl while the write lock was held")
	}
}

// TestUpdateParticipantFromAclStateUnderAclWriteLock covers the second half of GO-7525: participant
// records are written from inside the UpdateAcl callback, and in the PERSONAL space deriving the
// participant type id reaches any-sync's CreateObjectTreeRoot, which takes the ACL read lock -
// DeriveTreePayload picks CreateTree, not DeriveTree, when personalSpaceId == space.Id(). Under the
// write lock any-sync already holds, that deadlocks the space outright; under process()'s read lock
// it deadlocks as soon as a writer queues between the two.
func TestUpdateParticipantFromAclStateUnderAclWriteLock(t *testing.T) {
	executor := list.NewAclExecutor(testSpaceId)
	require.NoError(t, executor.Execute("a.init::a"))
	acl := executor.ActualAccounts()["a"].Acl

	fx := newWatcherFixture(t)
	space := mock_clientspace.NewMockSpace(t)
	space.EXPECT().Id().Return(testSpaceId).Maybe()
	// mirrors the personal-space derivation, which reads the acl head under RLock
	space.EXPECT().GetTypeIdByKey(mock.Anything, bundle.TypeKeyParticipant).
		RunAndReturn(func(context.Context, domain.TypeKey) (string, error) {
			acl.RLock()
			defer acl.RUnlock()
			return "participantTypeId", nil
		}).Maybe()
	space.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{
		SystemTypes: map[domain.TypeKey]string{bundle.TypeKeyParticipant: "participantTypeId"},
	}).Maybe()

	accState, identity := newAccState(t, aclrecordproto.AclUserPermissions_Writer, list.StatusActive)

	done := make(chan error, 1)
	go func() {
		// exactly how any-sync enters the UpdateAcl callback this runs under
		acl.Lock()
		defer acl.Unlock()
		done <- fx.UpdateParticipantFromAclState(context.Background(), space, accState)
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("UpdateParticipantFromAclState deadlocked: it derived an id that reads the acl while the write lock was held")
	}

	got, err := fx.objectStore.SpaceIndex(testSpaceId).GetDetails(domain.NewParticipantId(testSpaceId, identity.Account()))
	require.NoError(t, err)
	assert.Equal(t, "participantTypeId", got.GetString(bundle.RelationKeyType))
}

// The flag that tells the apps that this device makes no changes in the space until the
// account has a write grant goes with the role: the write of the ACL keeps it while the
// account may write and takes it off, in the same write, when it may not.
func TestOwnWriteGrantFlagFollowsTheRole(t *testing.T) {
	ownState := func(fx *watcherFixture, permissions aclrecordproto.AclUserPermissions) list.AccountState {
		return list.AccountState{
			PubKey:      fx.myKeys.SignKey.GetPublic(),
			Permissions: list.AclPermissions(permissions),
			Status:      list.StatusActive,
		}
	}
	for _, tc := range []struct {
		name        string
		role        aclrecordproto.AclUserPermissions
		wantFlagged bool
	}{
		{"the account becomes an admin: kept", aclrecordproto.AclUserPermissions_Admin, true},
		{"the account becomes a reader: taken off", aclrecordproto.AclUserPermissions_Reader, false},
		{"the account becomes the owner: taken off", aclrecordproto.AclUserPermissions_Owner, false},
		{"the account is removed: taken off", aclrecordproto.AclUserPermissions_None, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: the flagged record of the account's own participant, a writer
			fx := newWatcherFixture(t)
			fx.techSpaceMock.EXPECT().AccountObjectId().Return("accountObjectId", nil).Maybe()
			ownId := domain.NewParticipantId(testSpaceId, fx.myKeys.SignKey.GetPublic().Account())
			require.NoError(t, fx.UpdateParticipantFromAclState(context.Background(), fx.space, ownState(fx, aclrecordproto.AclUserPermissions_Writer)))
			require.NoError(t, participants.SetWriteGrantRequired(fx.objectStore.SpaceIndex(testSpaceId), ownId, true))
			require.True(t, fx.participantDetails(t, ownId).GetBool(bundle.RelationKeyParticipantWriteGrantRequired))

			// when: the ACL is processed again, with another role
			require.NoError(t, fx.UpdateParticipantFromAclState(context.Background(), fx.space, ownState(fx, tc.role)))

			// then
			assert.Equal(t, tc.wantFlagged, fx.participantDetails(t, ownId).Has(bundle.RelationKeyParticipantWriteGrantRequired))
		})
	}
}
