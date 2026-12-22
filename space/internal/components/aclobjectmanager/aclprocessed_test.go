package aclobjectmanager

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

// aclProcessedRecorder is the listener of the processed ACL, as an app component.
type aclProcessedRecorder struct {
	mu   sync.Mutex
	told []string
	// lockable is what was told of the role, in order
	lockable []bool
}

func (r *aclProcessedRecorder) Init(*app.App) error { return nil }
func (r *aclProcessedRecorder) Name() string        { return "aclProcessedRecorder" }

func (r *aclProcessedRecorder) OnAclProcessed(spaceId string, lockableRole bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.told = append(r.told, spaceId)
	r.lockable = append(r.lockable, lockableRole)
}

func (r *aclProcessedRecorder) roles() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.lockable...)
}

func (r *aclProcessedRecorder) spaces() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.told...)
}

// memberAcl returns the ACL of a space of account a as its member b sees it, and the executor.
func memberAcl(t *testing.T, role string) (*syncAclStub, *list.AclTestExecutor) {
	a := list.NewAclExecutor("spaceId")
	for _, cmd := range []string{"a.init::a", "a.invite::invId", "b.join::invId", "a.approve::b," + role} {
		require.NoError(t, a.Execute(cmd))
	}
	return &syncAclStub{AclList: a.ActualAccounts()["b"].Acl}, a
}

// expectProcessing lets the processing of the ACL take either of its paths: the full
// one, or the short one when persistedHead is the head of the ACL.
func (fx *fixture) expectProcessing(acl *syncAclStub, persistedHead string) {
	fx.mockLoader.EXPECT().WaitLoad(mock.Anything).Return(fx.mockSpace, nil)
	fx.mockSpace.EXPECT().CommonSpace().Return(fx.mockCommonSpace)
	fx.mockSpace.EXPECT().Id().Return("spaceId").Maybe()
	fx.mockSpace.EXPECT().IsOneToOne().Return(false).Maybe()
	fx.mockSpace.EXPECT().OnAclUpdated().Maybe()
	// the identity of the account in this ACL: the one the ACL was built for
	fx.mockSpace.EXPECT().GetAclIdentity().RunAndReturn(func() crypto.PubKey {
		return acl.AclState().AccountKey().GetPublic()
	}).Maybe()
	fx.mockCommonSpace.EXPECT().Acl().AnyTimes().Return(acl)
	fx.mockCommonSpace.EXPECT().Id().AnyTimes().Return("spaceId")
	fx.mockStatus.EXPECT().GetLatestAclHeadId().Return("").Maybe()
	fx.mockStatus.EXPECT().SetOwner(mock.Anything, mock.Anything).Return(nil).Maybe()
	fx.mockStatus.EXPECT().SetAclInfo(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	fx.mockStatus.EXPECT().SetAclShared(mock.Anything).Return(nil).Maybe()
	fx.mockStatus.EXPECT().SetMyParticipantStatus(mock.Anything).Return(nil).Maybe()
	fx.mockStatus.EXPECT().GetLocalStatus().Return(spaceinfo.LocalStatusOk).Maybe()
	fx.mockParticipantWatcher.EXPECT().GetProcessedAclHeadId(mock.Anything, fx.mockSpace).Return(persistedHead).Maybe()
	fx.mockParticipantWatcher.EXPECT().WatchPersistedParticipants(mock.Anything, fx.mockSpace).Return(nil).Maybe()
	fx.mockParticipantWatcher.EXPECT().SetProcessedAclHeadId(mock.Anything, fx.mockSpace, mock.Anything).Return(nil).Maybe()
	fx.mockParticipantWatcher.EXPECT().UpdateParticipantFromAclState(mock.Anything, fx.mockSpace, mock.Anything).Return(nil).Maybe()
	fx.mockParticipantWatcher.EXPECT().WatchParticipant(mock.Anything, fx.mockSpace, mock.Anything, mock.Anything).Return(nil).Maybe()
	fx.mockAclNotification.EXPECT().AddRecords(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()
}

// load runs the manager until the ACL of the loaded space is processed.
func (fx *fixture) load(t *testing.T) {
	fx.run(t)
	<-fx.aclObjectManager.wait
}

// The processing of the ACL writes no grant flag: it tells the listener that the ACL of
// the space was processed, every time and whatever came of it, and the writer of the grant
// flags reads the role again. The load of a space ends with a processing, so the listener
// also learns that a space has loaded.
func TestAclObjectManager_TellsThatTheAclWasProcessed(t *testing.T) {
	listening := func(t *testing.T) (*fixture, *aclProcessedRecorder) {
		fx := newFixture(t)
		recorder := &aclProcessedRecorder{}
		fx.a.Register(recorder)
		return fx, recorder
	}

	t.Run("a space loads: told once, after its participants were written", func(t *testing.T) {
		// given
		acl, _ := memberAcl(t, "rw")
		fx, recorder := listening(t)
		defer fx.finish(t)
		var toldAtHeadWrite []string
		headWritten := false
		fx.mockParticipantWatcher.EXPECT().SetProcessedAclHeadId(mock.Anything, fx.mockSpace, mock.Anything).
			RunAndReturn(func(context.Context, clientspace.Space, string) error {
				toldAtHeadWrite, headWritten = recorder.spaces(), true
				return nil
			}).Maybe()
		fx.expectProcessing(acl, "")

		// when
		fx.load(t)

		// then
		assert.Equal(t, []string{"spaceId"}, recorder.spaces())
		assert.True(t, headWritten)
		assert.Empty(t, toldAtHeadWrite)
	})

	t.Run("the head has not moved since an earlier run: told", func(t *testing.T) {
		// given: the ACL was processed up to its head in an earlier run
		acl, _ := memberAcl(t, "rw")
		fx, recorder := listening(t)
		defer fx.finish(t)
		fx.expectProcessing(acl, acl.Head().Id)

		// when
		fx.load(t)

		// then: with the role, though the participants were not processed again
		assert.Equal(t, []string{"spaceId"}, recorder.spaces())
		assert.Equal(t, []bool{true}, recorder.roles())
	})

	t.Run("the role is the one of the identity the space has in its ACL, which need not be the key of the account", func(t *testing.T) {
		// given: the ACL as its owner sees it, in a space whose identity in the ACL is
		// the key of a member who may write (as a space joined with a key of its own has)
		executor := list.NewAclExecutor("spaceId")
		for _, cmd := range []string{"a.init::a", "a.invite::invId", "b.join::invId", "a.approve::b,rw"} {
			require.NoError(t, executor.Execute(cmd))
		}
		accounts := executor.ActualAccounts()
		acl := &syncAclStub{AclList: accounts["a"].Acl}
		require.True(t, acl.AclState().Permissions(acl.AclState().AccountKey().GetPublic()).IsOwner())
		fx, recorder := listening(t)
		defer fx.finish(t)
		fx.mockSpace.EXPECT().GetAclIdentity().Return(accounts["b"].Keys.SignKey.GetPublic()).Maybe()
		fx.expectProcessing(acl, "")

		// when
		fx.load(t)

		// then: the owner's key would say that the role cannot be locked
		assert.Equal(t, []bool{true}, recorder.roles())
	})

	t.Run("the role of the account changes: told again", func(t *testing.T) {
		// given
		acl, executor := memberAcl(t, "rw")
		fx, recorder := listening(t)
		defer fx.finish(t)
		fx.expectProcessing(acl, "")
		fx.load(t)

		// when: the record arrives the way any-sync delivers it, under the write lock of the ACL
		require.NoError(t, executor.Execute("a.changes::b,r"))
		acl.Lock()
		fx.UpdateAcl(acl)
		acl.Unlock()

		// then: with the role as the ACL has it now
		assert.Equal(t, []string{"spaceId", "spaceId"}, recorder.spaces())
		assert.Equal(t, []bool{true, false}, recorder.roles())
	})

	for name, tc := range map[string]struct {
		account string
		cmds    []string
		want    bool
	}{
		"a writer":             {account: "b", cmds: []string{"a.init::a", "a.invite::invId", "b.join::invId", "a.approve::b,rw"}, want: true},
		"an admin":             {account: "b", cmds: []string{"a.init::a", "a.invite::invId", "b.join::invId", "a.approve::b,adm"}, want: true},
		"the owner":            {account: "a", cmds: []string{"a.init::a", "a.invite::invId", "b.join::invId", "a.approve::b,rw"}},
		"a reader":             {account: "b", cmds: []string{"a.init::a", "a.invite::invId", "b.join::invId", "a.approve::b,r"}},
		"a one-to-one member":  {account: "a", cmds: []string{"a;b.init-onetoone::a;b"}},
		"the other one-to-one": {account: "b", cmds: []string{"a;b.init-onetoone::a;b"}},
	} {
		t.Run("the listener is told whether the role of the account can be locked: "+name, func(t *testing.T) {
			// given: the ACL of the space as the account sees it
			executor := list.NewAclExecutor("spaceId")
			for _, cmd := range tc.cmds {
				require.NoError(t, executor.Execute(cmd))
			}
			acl := &syncAclStub{AclList: executor.ActualAccounts()[tc.account].Acl}
			fx, recorder := listening(t)
			defer fx.finish(t)
			fx.expectProcessing(acl, "")

			// when
			fx.load(t)

			// then
			assert.Equal(t, []bool{tc.want}, recorder.roles())
		})
	}

	t.Run("the same head is processed again: told again", func(t *testing.T) {
		// given
		acl, _ := memberAcl(t, "rw")
		fx, recorder := listening(t)
		defer fx.finish(t)
		fx.expectProcessing(acl, "")
		fx.load(t)

		// when
		require.NoError(t, fx.reprocessAcl(acl))

		// then
		assert.Equal(t, []string{"spaceId", "spaceId"}, recorder.spaces())
	})

	t.Run("the participants cannot be written: told all the same", func(t *testing.T) {
		// given
		acl, _ := memberAcl(t, "rw")
		fx, recorder := listening(t)
		defer fx.finish(t)
		fx.mockParticipantWatcher.EXPECT().UpdateParticipantFromAclState(mock.Anything, fx.mockSpace, mock.Anything).
			Return(errors.New("index is closed")).Maybe()
		fx.expectProcessing(acl, "")

		// when
		fx.load(t)

		// then
		assert.Equal(t, []string{"spaceId"}, recorder.spaces())
		fx.aclObjectManager.mx.Lock()
		defer fx.aclObjectManager.mx.Unlock()
		assert.Empty(t, fx.aclObjectManager.lastIndexed, "the processing was to fail")
	})

	t.Run("an app with no listener: the ACL is processed", func(t *testing.T) {
		// given
		acl, _ := memberAcl(t, "rw")
		fx := newFixture(t)
		defer fx.finish(t)
		fx.expectProcessing(acl, "")

		// when
		fx.load(t)

		// then
		fx.aclObjectManager.mx.Lock()
		defer fx.aclObjectManager.mx.Unlock()
		assert.Equal(t, acl.Head().Id, fx.aclObjectManager.lastIndexed)
	})
}
