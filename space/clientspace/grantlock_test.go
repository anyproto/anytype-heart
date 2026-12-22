package clientspace

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/anyproto/any-sync/accountservice/mock_accountservice"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/block/object/objectcache/mock_objectcache"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/space/internal/objectprovider"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

const (
	lockSpaceId    = "space1"
	lockPersonalId = "personal"
	lockSyncWrite  = authproto.Permission_SyncWrite
	lockFileWrite  = authproto.Permission_FileWrite
	lockOtherSpace = "space2"
)

// lockAcl is the ACL of a space as one account sees it; lockReads counts the takes of
// its read lock.
type lockAcl struct {
	syncacl.SyncAcl
	acl list.AclList

	mu        sync.Mutex
	lockReads int
	// onRLock, when set, runs before the read lock is taken
	onRLock func()
}

func (a *lockAcl) RLock() {
	a.mu.Lock()
	a.lockReads++
	onRLock := a.onRLock
	a.mu.Unlock()
	if onRLock != nil {
		onRLock()
	}
	a.acl.RLock()
}

func (a *lockAcl) RUnlock() { a.acl.RUnlock() }

func (a *lockAcl) AclState() *list.AclState { return a.acl.AclState() }

func (a *lockAcl) reads() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lockReads
}

type lockFixture struct {
	*space
	grants   *syncgrantstest.Fixture
	acl      *lockAcl
	executor *list.AclTestExecutor
}

// newLockFixture builds a space whose ACL is the result of the commands, seen by the
// account named account.
func newLockFixture(t *testing.T, account string, cmds ...string) *lockFixture {
	executor := list.NewAclExecutor(lockSpaceId)
	for _, cmd := range cmds {
		require.NoError(t, executor.Execute(cmd))
	}
	state := executor.ActualAccounts()[account]
	require.NotNil(t, state, "no account %s", account)
	acl := &lockAcl{acl: state.Acl}

	ctrl := gomock.NewController(t)
	common := mock_commonspace.NewMockSpace(ctrl)
	common.EXPECT().Id().Return(lockSpaceId).AnyTimes()
	common.EXPECT().Acl().Return(acl).AnyTimes()

	// the space is put together as BuildSpace does it, from the dependencies of a space
	grants := syncgrantstest.New(t)
	accountService := mock_accountservice.NewMockService(ctrl)
	accountService.EXPECT().Account().Return(state.Keys).AnyTimes()
	sp := newSpace(SpaceDeps{
		CommonSpace:     common,
		AccountService:  accountService,
		PersonalSpaceId: lockPersonalId,
		Grants:          grants,
	})
	sp.spaceType = spacedomain.SpaceTypeRegular
	return &lockFixture{
		space:    sp,
		grants:   grants,
		acl:      acl,
		executor: executor,
	}
}

// refuse makes the coordinator's clear refusal of the account's sync writes to the space.
func (fx *lockFixture) refuse() {
	fx.grants.SetWritable(lockSyncWrite, lockSpaceId, false)
	fx.grants.SetRefused(lockSyncWrite, lockSpaceId, true)
}

func (fx *lockFixture) allow() {
	fx.grants.SetWritable(lockSyncWrite, lockSpaceId, true)
	fx.grants.SetRefused(lockSyncWrite, lockSpaceId, false)
}

// memberOf returns the commands that make b a member with the role in a's space.
func memberOf(role string) []string {
	return []string{"a.init::a", "a.invite::inv", "b.join::inv", "a.approve::b," + role}
}

func TestSpace_GrantLocked(t *testing.T) {
	for _, tc := range []struct {
		name          string
		account       string
		cmds          []string
		wantLocked    bool
		wantAclReader bool
	}{
		{name: "a writer of another account's space, refused: locked", account: "b", cmds: memberOf("rw"), wantLocked: true},
		{name: "an admin of another account's space, refused: locked", account: "b", cmds: memberOf("adm"), wantLocked: true},
		{name: "the owner, refused: not locked", account: "a", cmds: memberOf("rw")},
		{name: "the owner of a space nobody joined, refused: not locked", account: "a", cmds: []string{"a.init::a"}},
		{name: "a reader: not locked, read-only by ACL", account: "b", cmds: memberOf("r"), wantAclReader: true},
		{name: "both members of a one-to-one space, refused: not locked (first)", account: "a", cmds: []string{"a;b.init-onetoone::a;b"}},
		{name: "both members of a one-to-one space, refused: not locked (second)", account: "b", cmds: []string{"a;b.init-onetoone::a;b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newLockFixture(t, tc.account, tc.cmds...)
			assert.False(t, fx.GrantLocked(), "not enforced")
			require.NoError(t, fx.WriteGate(), "not enforced")
			assert.Equal(t, tc.wantAclReader, fx.IsReadOnly(), "not enforced")

			// when
			fx.refuse()

			// then
			assert.Equal(t, tc.wantLocked, fx.GrantLocked())
			assert.Equal(t, tc.wantAclReader, fx.IsReadOnlyByAcl())
			assert.Equal(t, tc.wantAclReader || tc.wantLocked, fx.IsReadOnly())
			if tc.wantLocked {
				require.ErrorIs(t, fx.WriteGate(), syncgrants.ErrWriteGrantRequired)
				require.ErrorIs(t, fx.WriteGate(), list.ErrInsufficientPermissions)
			} else {
				require.NoError(t, fx.WriteGate())
			}
		})
	}

	t.Run("a guest: not locked, read-only by ACL", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "guest", "a.init::a", "a.add::guest,g,guestm")
		require.True(t, fx.acl.AclState().Permissions(fx.aclIdentity).IsGuest())

		// when
		fx.refuse()

		// then
		assert.False(t, fx.GrantLocked())
		assert.True(t, fx.IsReadOnlyByAcl())
		assert.True(t, fx.IsReadOnly())
	})

	t.Run("the personal space and the tech space: not locked", func(t *testing.T) {
		// given: the ACL role would lock, so only the kind of the space keeps it open
		personal := newLockFixture(t, "b", memberOf("rw")...)
		personal.personalSpaceId = lockSpaceId
		tech := newLockFixture(t, "b", memberOf("rw")...)
		tech.spaceType = spacedomain.SpaceTypeTech

		// when
		personal.refuse()
		tech.refuse()

		// then
		assert.False(t, personal.GrantLocked())
		assert.False(t, personal.IsReadOnly())
		assert.False(t, tech.GrantLocked())
		assert.False(t, tech.IsReadOnly())
	})

	t.Run("a space built without grants is never locked", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)
		fx.refuse()
		fx.space.grants = nil

		// then
		assert.False(t, fx.GrantLocked())
		require.NoError(t, fx.WriteGate())
	})

	t.Run("a virtual space is read-only by ACL and never locked", func(t *testing.T) {
		// given
		vs := NewVirtualSpace("marketplace", VirtualSpaceDeps{})

		// then
		assert.True(t, vs.IsReadOnly())
		assert.True(t, vs.IsReadOnlyByAcl())
		assert.False(t, vs.GrantLocked())
		require.NoError(t, vs.WriteGate())
	})

	t.Run("a lapsed receipt (CanWrite false, Refused false): not locked", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)

		// when
		fx.grants.SetWritable(lockSyncWrite, lockSpaceId, false)
		fx.grants.SetWritable(lockSyncWrite, "", false)

		// then
		assert.False(t, fx.GrantLocked())
		assert.False(t, fx.IsReadOnly())
		require.NoError(t, fx.WriteGate())
	})

	t.Run("a refusal of file writes, of the account or of another space: not locked", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)

		// when
		fx.grants.SetRefused(lockFileWrite, lockSpaceId, true)
		fx.grants.SetRefused(lockSyncWrite, "", true)
		fx.grants.SetRefused(lockSyncWrite, lockOtherSpace, true)

		// then
		assert.False(t, fx.GrantLocked())
	})

	t.Run("not enforced: not locked and Refused is the only extra read", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)

		// when
		locked := fx.GrantLocked()
		gate := fx.WriteGate()

		// then
		assert.False(t, locked)
		require.NoError(t, gate)
		assert.Zero(t, fx.acl.reads(), "the ACL is not read while nothing is refused")
	})

	t.Run("no verdict is kept: an ACL record is seen at once, also one the space is not told of", func(t *testing.T) {
		// given: a member who may not write
		fx := newLockFixture(t, "b", memberOf("r")...)
		fx.refuse()
		require.False(t, fx.GrantLocked())

		// when: the record that lets the member write arrives, and tells nobody (a batch of
		// records that is stored in part tells nobody either)
		require.NoError(t, fx.executor.Execute("a.changes::b,rw"))

		// then
		assert.True(t, fx.GrantLocked())
		require.ErrorIs(t, fx.WriteGate(), syncgrants.ErrWriteGrantRequired)
	})

	t.Run("the ownership moves to this account: unlocked at once", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)
		fx.refuse()
		require.True(t, fx.GrantLocked())

		// when
		require.NoError(t, fx.executor.Execute("a.ownership_change::b,rw"))

		// then
		assert.False(t, fx.GrantLocked())
		assert.False(t, fx.IsReadOnly())
		require.NoError(t, fx.WriteGate())
	})

	t.Run("the ownership moves away: the former owner is locked at once", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "a", memberOf("rw")...)
		fx.refuse()
		require.False(t, fx.GrantLocked())

		// when
		require.NoError(t, fx.executor.Execute("a.ownership_change::b,rw"))

		// then
		assert.True(t, fx.GrantLocked())
	})

	t.Run("demoted to reader while locked: read-only by ACL, GrantLocked false", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)
		fx.refuse()
		require.True(t, fx.GrantLocked())

		// when
		require.NoError(t, fx.executor.Execute("a.changes::b,r"))

		// then
		assert.False(t, fx.GrantLocked())
		assert.True(t, fx.IsReadOnlyByAcl())
		assert.True(t, fx.IsReadOnly())
		require.NoError(t, fx.WriteGate(), "a reader is refused by the ACL, not by the gate")
	})

	t.Run("the grant arrives: unlocked with no ACL change", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)
		fx.refuse()
		require.True(t, fx.GrantLocked())
		reads := fx.acl.reads()

		// when
		fx.allow()

		// then
		assert.False(t, fx.GrantLocked())
		require.NoError(t, fx.WriteGate())
		assert.Equal(t, reads, fx.acl.reads(), "the ACL is not asked while nothing is refused")
		assert.False(t, fx.IsReadOnly())

		// when the refusal returns
		fx.refuse()

		// then
		assert.True(t, fx.GrantLocked())
	})

	t.Run("WriteGate is ErrWriteGrantRequired exactly while locked", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)
		require.NoError(t, fx.WriteGate())

		// when
		fx.refuse()

		// then
		assert.Equal(t, syncgrants.ErrWriteGrantRequired, fx.WriteGate())

		// when
		fx.allow()

		// then
		require.NoError(t, fx.WriteGate())
	})

	t.Run("GrantLocked against OnAclUpdated", func(t *testing.T) {
		// given
		fx := newLockFixture(t, "b", memberOf("rw")...)
		fx.refuse()
		var wg sync.WaitGroup

		// when
		for range 4 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				for range 200 {
					assert.True(t, fx.GrantLocked())
					assert.True(t, fx.IsReadOnly())
				}
			}()
			go func() {
				defer wg.Done()
				for range 200 {
					fx.OnAclUpdated()
				}
			}()
		}
		wg.Wait()

		// then
		assert.True(t, fx.GrantLocked())
	})
}

// The gate is asked where a user operation begins. Nothing below that asks again: the
// tree of a deletion that has begun is deleted, also when the refusal arrived meanwhile.
func TestSpace_DeleteTreeIsNotGated(t *testing.T) {
	// given
	ctx := context.Background()
	fx := newLockFixture(t, "b", memberOf("rw")...)
	fx.refuse()
	require.ErrorIs(t, fx.WriteGate(), syncgrants.ErrWriteGrantRequired)
	fx.common.(*mock_commonspace.MockSpace).EXPECT().DeleteTree(ctx, "tree1").Return(nil)

	// when
	err := fx.DeleteTree(ctx, "tree1")

	// then
	require.NoError(t, err)
}

// The install of the missing system objects when a space loads is a writer of the system
// that asks where it starts: it is left out for a locked member alone, and what it reads
// before (which objects are missing, their load) is read all the same.
func TestTryLoadBundledAndInstallIfMissing_GrantLock(t *testing.T) {
	lapse := func(fx *lockFixture) { fx.grants.SetWritable(lockSyncWrite, lockSpaceId, false) }
	for _, tc := range []struct {
		name      string
		account   string
		prepare   func(fx *lockFixture)
		installed bool
	}{
		{name: "a member, not enforced: installed", account: "b", prepare: func(*lockFixture) {}, installed: true},
		{name: "a member, a lapsed receipt: installed", account: "b", prepare: lapse, installed: true},
		{name: "a member, refused: nothing is installed", account: "b", prepare: (*lockFixture).refuse},
		{name: "the owner, refused: installed", account: "a", prepare: (*lockFixture).refuse, installed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: one system object is neither stored nor loadable
			fx := newLockFixture(t, tc.account, memberOf("rw")...)
			tc.prepare(fx)
			fx.common.(*mock_commonspace.MockSpace).EXPECT().StoredIds().Return(nil).Times(2)
			cache := mock_objectcache.NewMockCache(t)
			cache.EXPECT().GetObject(mock.Anything, "derived").Return(nil, errors.New("missing tree")).Once()
			source := getBundledObjectsToInstall()[0]
			installer := &recordingInstaller{missing: domain.BundledObjectIds{{SourceId: source, DerivedObjectId: "derived"}}}
			fx.installer = installer
			fx.loadMissingBundledObjectsCtx = context.Background()
			fx.ObjectProvider = objectprovider.NewObjectProvider(lockSpaceId, "", cache)

			// when
			fx.tryLoadBundledAndInstallIfMissing(true)

			// then: the reads are the expectations of the mocks above
			if tc.installed {
				assert.Equal(t, []string{source}, installer.ids)
				assert.Len(t, installer.policies, 1)
			} else {
				assert.Empty(t, installer.policies)
			}
		})
	}
}

// The refusal and the role of one verdict are of one moment: a grant that arrives between
// the read of the refusal and the read of the role (with a change of the role, which was
// exempt, to one that is not) leaves no lock that neither state ever had.
func TestSpace_GrantLocked_RefusalReadWithTheRole(t *testing.T) {
	t.Run("the grant arrives before the role is read: not locked", func(t *testing.T) {
		// given: a member whose refusal ends while the verdict waits for the ACL
		fx := newLockFixture(t, "b", memberOf("rw")...)
		fx.refuse()
		fx.acl.onRLock = fx.allow

		// when / then
		assert.False(t, fx.GrantLocked())
		require.NoError(t, fx.WriteGate())
	})

	t.Run("the refusal arrives after the first read found none: not locked by that read", func(t *testing.T) {
		// given: nothing is refused when the verdict begins, so the ACL is not asked
		fx := newLockFixture(t, "b", memberOf("rw")...)
		fx.acl.onRLock = fx.refuse

		// when / then
		assert.False(t, fx.GrantLocked())
		assert.Zero(t, fx.acl.reads())
	})
}
