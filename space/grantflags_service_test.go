package space

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/accountservice/mock_accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/keyvaluestorage/mock_keyvaluestorage"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/kvinterfaces/mock_kvinterfaces"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller/mock_spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/mode"
	"github.com/anyproto/anytype-heart/space/spacecore/keyvalueobserver"
)

// keptGrants puts the grants into the app of the service and keeps them running when
// that app closes: the test then sees what the service left subscribed.
type keptGrants struct{ syncgrants.Service }

func (keptGrants) Init(*app.App) error         { return nil }
func (keptGrants) Run(context.Context) error   { return nil }
func (keptGrants) Close(context.Context) error { return nil }

const flagSpaceId = "shared.space.id"

// flagServiceFixture is the space service with the grants, the real object store, and one
// shared space whose controller the test loads when it chooses.
type flagServiceFixture struct {
	*fixture
	grants *syncgrantstest.Fixture
	// locked is what the loaded space answers; loaded says whether the controller has
	// loaded its space
	locked, loaded atomic.Bool
	// written has the flags written to the record of the account's own participant, once
	// observeWrites was called
	written chan bool
	// holdWrite, when set, keeps a write of the flag until it is closed
	holdWrite atomic.Pointer[chan struct{}]
	// seeding is set while the fixture itself writes the record
	seeding atomic.Bool
	// set when the tech space closes
	techSpaceClosed, writerEndedBeforeTechSpaceClosed atomic.Bool
	// spaceCtrl is the controller of the shared space
	spaceCtrl *mock_spacecontroller.MockSpaceController
}

// newFlagServiceFixture starts the service. before runs when the object store is there
// and the service has not started: what it stores is what an earlier run left.
func newFlagServiceFixture(t *testing.T, before ...func(fx *flagServiceFixture)) *flagServiceFixture {
	fx := &flagServiceFixture{
		fixture: prepareFixture(t, false, ctx),
		grants:  syncgrantstest.New(t),
		written: make(chan bool, 16),
	}
	fx.grants.Start(t)
	fx.a.Register(keptGrants{fx.grants.Service})
	fx.expectRun(t, func(t *testing.T, _ *fixture) {
		fx.factory.EXPECT().LoadAndSetTechSpace(mock.Anything).Return(fx.observedTechSpace(t), nil)
		fx.techSpace.EXPECT().StartSync()
	})
	for _, prepare := range before {
		prepare(fx)
	}
	require.NoError(t, fx.a.Start(ctx))
	t.Cleanup(func() { fx.closeApp(t) })

	// the controller of the shared space, as a view of it would have started it
	spc := mock_clientspace.NewMockSpace(t)
	spc.EXPECT().GrantLocked().RunAndReturn(fx.locked.Load).Maybe()
	ctrl := mock_spacecontroller.NewMockSpaceController(t)
	ctrl.EXPECT().SpaceId().Return(flagSpaceId).Maybe()
	ctrl.EXPECT().Close(mock.Anything).Return(nil).Maybe()
	ctrl.EXPECT().Mode().Return(mode.ModeLoading).Maybe()
	ctrl.EXPECT().Current().RunAndReturn(func() any {
		if fx.loaded.Load() {
			return loadedNow{spc}
		}
		return loadingWaiter{}
	}).Maybe()
	fx.spaceCtrl = ctrl
	fx.publish(true)

	// the pass the writer makes at its start is over before a test changes anything
	fx.rest(t)
	return fx
}

// observedTechSpace returns a tech space whose close is seen: the fixture's default one
// has no space under it and returns from Close before it closes anything. It notes
// whether the writer of the flags had ended when the tech space began to close.
func (fx *flagServiceFixture) observedTechSpace(t *testing.T) *clientspace.TechSpace {
	keyValue := mock_kvinterfaces.NewMockKeyValueService(fx.ctrl)
	keyValue.EXPECT().DefaultStore().Return(mock_keyvaluestorage.NewMockStorage(fx.ctrl))
	common := mock_commonspace.NewMockSpace(fx.ctrl)
	common.EXPECT().KeyValue().Return(keyValue)
	common.EXPECT().Id().Return("techSpaceId").AnyTimes()
	common.EXPECT().Close().Return(nil)
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	account := mock_accountservice.NewMockService(fx.ctrl)
	account.EXPECT().Account().Return(keys).AnyTimes()
	fx.techSpace.EXPECT().Close(mock.Anything).RunAndReturn(func(context.Context) error {
		select {
		case <-fx.grantFlags.done:
			fx.writerEndedBeforeTechSpaceClosed.Store(true)
		default:
		}
		fx.techSpaceClosed.Store(true)
		return nil
	})
	techSpace, err := clientspace.NewTechSpace(clientspace.TechSpaceDeps{
		CommonSpace:      common,
		AccountService:   account,
		TechSpace:        fx.techSpace,
		KeyValueObserver: keyvalueobserver.New(),
	})
	require.NoError(t, err)
	return techSpace
}

// publish puts the controller of the shared space among the controllers of the service,
// or takes it out: a space whose controller is not there is one the service does not show.
func (fx *flagServiceFixture) publish(published bool) {
	fx.service.mu.Lock()
	defer fx.service.mu.Unlock()
	if published {
		fx.service.spaceControllers[flagSpaceId] = fx.spaceCtrl
	} else {
		delete(fx.service.spaceControllers, flagSpaceId)
	}
}

// ownId is the id of the record of the account's own participant of the shared space.
func (fx *flagServiceFixture) ownId() string {
	return domain.NewParticipantId(flagSpaceId, fx.testAccountId)
}

// putRecord stores the record of the account's own participant of the shared space, as
// the processing of the ACL writes it.
func (fx *flagServiceFixture) putRecord(t *testing.T, role model.ParticipantPermissions, flagged bool) {
	record := objectstore.TestObject{
		bundle.RelationKeyId:                     domain.String(fx.ownId()),
		bundle.RelationKeySpaceId:                domain.String(flagSpaceId),
		bundle.RelationKeyResolvedLayout:         domain.Int64(int64(model.ObjectType_participant)),
		bundle.RelationKeyParticipantPermissions: domain.Int64(int64(role)),
	}
	if flagged {
		record[bundle.RelationKeyParticipantWriteGrantRequired] = domain.Bool(true)
	}
	fx.seeding.Store(true)
	defer fx.seeding.Store(false)
	fx.objectStore.AddObjects(t, flagSpaceId, []objectstore.TestObject{record})
}

// observeWrites sends every write of the record that is not the fixture's to written. It
// opens the index of the space.
func (fx *flagServiceFixture) observeWrites() {
	fx.objectStore.SpaceIndex(flagSpaceId).SubscribeForAll(func(rec database.Record) {
		if fx.seeding.Load() || rec.Details.GetString(bundle.RelationKeyId) != fx.ownId() {
			return
		}
		fx.written <- rec.Details.GetBool(bundle.RelationKeyParticipantWriteGrantRequired)
		if hold := fx.holdWrite.Load(); hold != nil {
			// never for longer than barrierWait: a test that fails does not hang the writer
			select {
			case <-*hold:
			case <-time.After(barrierWait):
			}
		}
	})
}

// mark reads the mark of the account from the store.
func (fx *flagServiceFixture) mark(t *testing.T) []string {
	spaceIds, err := fx.objectStore.ParticipantGrantFlagSpaces()
	require.NoError(t, err)
	return spaceIds
}

// recordFlag reads the flag from the record of the account's own participant.
func (fx *flagServiceFixture) recordFlag(t *testing.T) bool {
	details, err := fx.objectStore.SpaceIndex(flagSpaceId).GetDetails(fx.ownId())
	require.NoError(t, err)
	return details.GetBool(bundle.RelationKeyParticipantWriteGrantRequired)
}

// rest waits until the flag writer has nothing to do and nothing under way: a pass that
// is over began after every call that woke it.
func (fx *flagServiceFixture) rest(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		return fx.grantFlags.passes.Load() > 0 && fx.grantFlags.served.Load() == fx.grantFlags.asked.Load()
	}, 10*time.Second, time.Millisecond, "the writer of the flags does not come to rest")
}

// refuse makes the coordinator's clear refusal of the account's sync writes to the shared
// space, which locks, and lets the grants tell of it.
func (fx *flagServiceFixture) refuse(t *testing.T) {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, flagSpaceId, false)
	fx.grants.SetRefused(authproto.Permission_SyncWrite, flagSpaceId, true)
	fx.locked.Store(true)
	fx.grants.Fire(t)
	fx.rest(t)
}

// grant ends the refusal, and lets the grants tell of it.
func (fx *flagServiceFixture) grant(t *testing.T) {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, flagSpaceId, true)
	fx.grants.SetRefused(authproto.Permission_SyncWrite, flagSpaceId, false)
	fx.locked.Store(false)
	fx.grants.Fire(t)
	fx.rest(t)
}

// load ends the load of the shared space: its ACL is processed, which writes the record
// of the account's own participant and tells the service of the role.
func (fx *flagServiceFixture) load(t *testing.T, role model.ParticipantPermissions) {
	fx.loaded.Store(true)
	fx.processAcl(t, role)
}

// processAcl is what the processing of the ACL of the shared space does for the account's
// own participant: the record is written with the role, and the service is told whether
// that role can be locked. Whether the service shows the space as loaded is not its matter.
func (fx *flagServiceFixture) processAcl(t *testing.T, role model.ParticipantPermissions) {
	fx.putRecord(t, role, fx.recordFlag(t))
	lockable := role == model.ParticipantPermissions_Writer || role == model.ParticipantPermissions_Admin
	fx.OnAclProcessed(flagSpaceId, lockable)
	fx.rest(t)
}

func TestService_WriteGrantFlags(t *testing.T) {
	t.Run("the refusal arrives and leaves: the record of the loaded space is flagged and cleared, and the mark with it", func(t *testing.T) {
		// given
		fx := newFlagServiceFixture(t)
		fx.load(t, model.ParticipantPermissions_Writer)

		// when
		fx.refuse(t)

		// then
		assert.True(t, fx.recordFlag(t))
		assert.Equal(t, []string{flagSpaceId}, fx.mark(t))

		// when
		fx.grant(t)

		// then
		assert.False(t, fx.recordFlag(t))
		assert.Empty(t, fx.mark(t))
	})

	t.Run("the refusal came before the space was loaded: nothing is written until its ACL is processed", func(t *testing.T) {
		// given
		fx := newFlagServiceFixture(t)

		// when
		fx.refuse(t)

		// then: the index of the space was not opened for it
		assert.NotContains(t, fx.objectStore.OpenedSpaceIds(), flagSpaceId)
		assert.Empty(t, fx.mark(t))

		// when
		fx.load(t, model.ParticipantPermissions_Writer)

		// then
		assert.True(t, fx.recordFlag(t))
		assert.Equal(t, []string{flagSpaceId}, fx.mark(t))
	})

	t.Run("the grant arrived while the app was closed: the flag of the earlier run is taken off when the space loads, and the mark with it", func(t *testing.T) {
		// given: what the earlier run left
		fx := newFlagServiceFixture(t, func(fx *flagServiceFixture) {
			fx.putRecord(t, model.ParticipantPermissions_Writer, true)
			require.NoError(t, fx.objectStore.SetParticipantGrantFlagSpaces([]string{flagSpaceId}))
		})
		fx.observeWrites()

		// when: nothing is refused, and the space is not loaded yet
		fx.grants.Fire(t)
		fx.rest(t)

		// then: its record is not written, and it stays in the mark
		assert.Empty(t, fx.written)
		assert.True(t, fx.recordFlag(t))
		assert.Equal(t, []string{flagSpaceId}, fx.mark(t))

		// when
		fx.load(t, model.ParticipantPermissions_Writer)

		// then
		assert.False(t, fx.recordFlag(t))
		assert.Empty(t, fx.mark(t))
	})

	t.Run("the ACL of a space is processed before its controller is published: the flag of the earlier run is taken off all the same", func(t *testing.T) {
		// given: what the earlier run left, a grant that arrived while the app was
		// closed, and a space the service does not show yet
		fx := newFlagServiceFixture(t, func(fx *flagServiceFixture) {
			fx.putRecord(t, model.ParticipantPermissions_Writer, true)
			require.NoError(t, fx.objectStore.SetParticipantGrantFlagSpaces([]string{flagSpaceId}))
		})
		fx.publish(false)

		// when: the load of the space ends and its ACL is processed, which is the only
		// time the writer is told of this space
		fx.processAcl(t, model.ParticipantPermissions_Writer)

		// then: the writer needs no controller for it
		assert.False(t, fx.recordFlag(t))
		assert.Empty(t, fx.mark(t))
	})

	t.Run("refused: the ACL of a space is processed before its controller has turned to its loader: the flag is set all the same", func(t *testing.T) {
		// given: a refused account, and a controller that is there and does not show its
		// space as loaded
		fx := newFlagServiceFixture(t)
		fx.refuse(t)

		// when
		fx.processAcl(t, model.ParticipantPermissions_Writer)

		// then
		assert.True(t, fx.recordFlag(t))
		assert.Equal(t, []string{flagSpaceId}, fx.mark(t))
	})

	t.Run("the space was offloaded after its ACL was processed: its deleted index is not made again, and it stays in the mark", func(t *testing.T) {
		// given: a flagged space, whose role the writer knows, and whose index is deleted
		fx := newFlagServiceFixture(t)
		fx.load(t, model.ParticipantPermissions_Writer)
		fx.refuse(t)
		require.Equal(t, []string{flagSpaceId}, fx.mark(t))
		require.NoError(t, fx.objectStore.DeleteSpaceIndex(flagSpaceId))

		// when: the grant arrives, and the writer comes to take the flag off
		fx.grant(t)

		// then
		assert.NotContains(t, fx.objectStore.OpenedSpaceIds(), flagSpaceId)
		_, opened := fx.objectStore.OpenedSpaceIndex(flagSpaceId)
		assert.False(t, opened)
		assert.Equal(t, []string{flagSpaceId}, fx.mark(t))
	})

	t.Run("nothing is kept of the tech space and the personal space, and their ACLs wake nobody", func(t *testing.T) {
		// given: a refused account
		fx := newFlagServiceFixture(t)
		fx.refuse(t)
		passes := fx.grantFlags.passes.Load()

		// when: their ACLs are processed, as at every start, with a role that would lock
		fx.OnAclProcessed(fx.service.techSpaceId, true)
		fx.OnAclProcessed(fx.service.personalSpaceId, true)
		fx.rest(t)

		// then
		assert.Equal(t, passes, fx.grantFlags.passes.Load())
		assert.Empty(t, fx.grantFlags.roles())
	})

	t.Run("the first refusal of a space whose index was deleted: nothing is marked, and the API does not call the space read-only", func(t *testing.T) {
		// given: a member's space whose ACL was processed, offloaded since
		fx := newFlagServiceFixture(t)
		fx.load(t, model.ParticipantPermissions_Writer)
		require.NoError(t, fx.objectStore.DeleteSpaceIndex(flagSpaceId))
		fx.loaded.Store(false)

		// when
		fx.refuse(t)

		// then
		assert.Empty(t, fx.mark(t))
		assert.False(t, fx.WriteGrantRequired(flagSpaceId))
		assert.NotContains(t, fx.objectStore.OpenedSpaceIds(), flagSpaceId)
	})

	t.Run("the index of a flagged space is reopened and its collections cannot be opened: the pass of the grant fails nowhere, and the space stays in the mark", func(t *testing.T) {
		// given: a flagged space, offloaded; its index is then opened again by somebody
		// else while the store hands out no collection, twice
		fx := newFlagServiceFixture(t)
		fx.load(t, model.ParticipantPermissions_Writer)
		fx.refuse(t)
		require.Equal(t, []string{flagSpaceId}, fx.mark(t))
		require.NoError(t, fx.objectStore.DeleteSpaceIndex(flagSpaceId))
		restore := fx.objectStore.FailCollectionOpens()
		_, firstErr := fx.objectStore.SpaceIndex(flagSpaceId).GetDetails(fx.ownId())
		_, secondErr := fx.objectStore.SpaceIndex(flagSpaceId).GetDetails(fx.ownId())
		require.Error(t, firstErr)
		require.Error(t, secondErr)

		// when: the grant arrives, and the writer comes for the record
		fx.grant(t)

		// then: it found no open index (an index without collections is none)
		assert.Equal(t, []string{flagSpaceId}, fx.mark(t))

		// when: the store is well again, the space loads and its ACL is processed
		restore()
		fx.load(t, model.ParticipantPermissions_Writer)

		// then
		assert.False(t, fx.recordFlag(t))
		assert.Empty(t, fx.mark(t))
	})

	t.Run("refused, the ACL says the account owns the space: the space is not marked and its record is not flagged", func(t *testing.T) {
		// given
		fx := newFlagServiceFixture(t)
		fx.refuse(t)

		// when
		fx.load(t, model.ParticipantPermissions_Owner)

		// then
		assert.False(t, fx.recordFlag(t))
		assert.Empty(t, fx.mark(t))
	})

	t.Run("the record says the account is a reader: no flag is set on it", func(t *testing.T) {
		// given: a role the writer was told can be locked, and a record the ACL has
		// written since with another
		fx := newFlagServiceFixture(t)
		fx.loaded.Store(true)
		fx.putRecord(t, model.ParticipantPermissions_Reader, false)
		fx.OnAclProcessed(flagSpaceId, true)
		fx.rest(t)

		// when
		fx.refuse(t)

		// then
		assert.False(t, fx.recordFlag(t))
	})

	t.Run("an account that was never refused: no index is opened and no mark is made, whatever loads", func(t *testing.T) {
		// given
		fx := newFlagServiceFixture(t)
		fx.loaded.Store(true)
		fx.locked.Store(true)

		// when: the grants make passes and ACLs are processed
		for range 3 {
			fx.grants.Fire(t)
			fx.OnAclProcessed(flagSpaceId, true)
			fx.rest(t)
		}

		// then
		assert.NotContains(t, fx.objectStore.OpenedSpaceIds(), flagSpaceId)
		assert.Empty(t, fx.mark(t))
	})

	for state, prepare := range map[string]func(fx *flagServiceFixture){
		"not enforced": func(*flagServiceFixture) {},
		"a lapsed receipt": func(fx *flagServiceFixture) {
			fx.grants.SetWritable(authproto.Permission_SyncWrite, flagSpaceId, false)
		},
	} {
		t.Run("no mark and nothing refused: no record is written, and a flag on a record is not looked for: "+state, func(t *testing.T) {
			// given: a record with a flag nobody has marked
			fx := newFlagServiceFixture(t)
			fx.loaded.Store(true)
			fx.locked.Store(true)
			fx.putRecord(t, model.ParticipantPermissions_Writer, true)
			fx.observeWrites()
			prepare(fx)

			// when
			fx.grants.Fire(t)
			fx.OnAclProcessed(flagSpaceId, true)
			fx.rest(t)

			// then
			assert.Empty(t, fx.written)
			assert.True(t, fx.recordFlag(t))
		})
	}

	t.Run("Close cancels the subscription and joins the writer", func(t *testing.T) {
		// given
		fx := newFlagServiceFixture(t)
		fx.load(t, model.ParticipantPermissions_Writer)
		fx.observeWrites()

		// when
		fx.closeApp(t)

		// then: the writer has ended, and a pass of the grants, which still run, wakes nobody
		select {
		case <-fx.grantFlags.done:
		default:
			t.Fatal("the writer still runs")
		}
		for len(fx.grantFlags.wake) > 0 {
			<-fx.grantFlags.wake
		}
		fx.grants.SetRefused(authproto.Permission_SyncWrite, flagSpaceId, true)
		fx.locked.Store(true)
		fx.grants.Fire(t)
		assert.Empty(t, fx.grantFlags.wake)
		assert.Empty(t, fx.written)
	})

	t.Run("Close waits for a write of the flag that is under way", func(t *testing.T) {
		// given: a write that the index has not finished
		fx := newFlagServiceFixture(t)
		fx.load(t, model.ParticipantPermissions_Writer)
		fx.observeWrites()
		hold := make(chan struct{})
		var letGo sync.Once
		release := func() { letGo.Do(func() { close(hold) }) }
		t.Cleanup(release)
		fx.holdWrite.Store(&hold)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, flagSpaceId, false)
		fx.grants.SetRefused(authproto.Permission_SyncWrite, flagSpaceId, true)
		fx.locked.Store(true)
		fx.grants.Fire(t)
		select {
		case flagged := <-fx.written:
			require.True(t, flagged)
		case <-time.After(10 * time.Second):
			t.Fatal("no flag was written")
		}

		// when
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			fx.closeApp(t)
		}()

		// then: the tech space, which is closed after the writer, is not closed under the write
		select {
		case <-closed:
			t.Fatal("Close did not wait for the write")
		case <-time.After(200 * time.Millisecond):
		}
		assert.False(t, fx.techSpaceClosed.Load(), "the service went on closing under a write of a flag")
		release()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Fatal("Close did not return")
		}
		assert.True(t, fx.techSpaceClosed.Load())
		assert.True(t, fx.writerEndedBeforeTechSpaceClosed.Load(), "the tech space was closed before the writer ended")
	})
}

// WriteGrantRequired is what the local API asks before a write into a space.
func TestService_WriteGrantRequired(t *testing.T) {
	t.Run("a loaded space answers for itself, and only while the coordinator refuses", func(t *testing.T) {
		// given: a loaded space that would answer that it is locked
		fx := newFlagServiceFixture(t)
		fx.loaded.Store(true)
		fx.locked.Store(true)

		// when / then: nothing is refused, the space is not asked
		assert.False(t, fx.WriteGrantRequired(flagSpaceId))

		// when / then: a receipt that ended without a renewal is no refusal
		fx.grants.SetWritable(authproto.Permission_SyncWrite, flagSpaceId, false)
		assert.False(t, fx.WriteGrantRequired(flagSpaceId))

		// when / then: refused
		fx.grants.SetRefused(authproto.Permission_SyncWrite, flagSpaceId, true)
		assert.True(t, fx.WriteGrantRequired(flagSpaceId))

		// when / then: refused, and the space does not lock (the owner's, a one-to-one)
		fx.locked.Store(false)
		assert.False(t, fx.WriteGrantRequired(flagSpaceId))
	})

	t.Run("a space that is not loaded is read-only while the refusal lasts when the mark has it", func(t *testing.T) {
		// given: the mark of an earlier run, and a space whose load has not ended
		fx := newFlagServiceFixture(t, func(fx *flagServiceFixture) {
			require.NoError(t, fx.objectStore.SetParticipantGrantFlagSpaces([]string{flagSpaceId}))
		})
		fx.grants.SetRefused(authproto.Permission_SyncWrite, flagSpaceId, true)

		// when / then: no record is read for the answer
		assert.True(t, fx.WriteGrantRequired(flagSpaceId))
		assert.NotContains(t, fx.objectStore.OpenedSpaceIds(), flagSpaceId)

		// when / then: the refusal ends; the mark that is still there says nothing
		fx.grants.SetRefused(authproto.Permission_SyncWrite, flagSpaceId, false)
		assert.False(t, fx.WriteGrantRequired(flagSpaceId))
	})

	t.Run("a space that is not loaded and not in the mark, and a space nobody knows: not read-only, and no index is opened for them", func(t *testing.T) {
		// given
		fx := newFlagServiceFixture(t)
		const unknown = "nobody.knows.this.space"
		for _, spaceId := range []string{flagSpaceId, unknown} {
			fx.grants.SetRefused(authproto.Permission_SyncWrite, spaceId, true)
		}

		// when / then
		assert.False(t, fx.WriteGrantRequired(flagSpaceId))
		assert.False(t, fx.WriteGrantRequired(unknown))
		opened := fx.objectStore.OpenedSpaceIds()
		assert.NotContains(t, opened, flagSpaceId)
		assert.NotContains(t, opened, unknown)
	})

	t.Run("the tech space and the personal space are never read-only, and the mark is not read for them", func(t *testing.T) {
		// given: a refusal of everything, and a mark that names them
		fx := newFlagServiceFixture(t)
		exempt := []string{fx.service.techSpaceId, fx.service.personalSpaceId}
		for _, spaceId := range exempt {
			fx.grants.SetRefused(authproto.Permission_SyncWrite, spaceId, true)
		}
		fx.grantFlags.mu.Lock()
		fx.grantFlags.mark = exempt
		fx.grantFlags.mu.Unlock()

		// when / then
		for _, spaceId := range exempt {
			assert.False(t, fx.WriteGrantRequired(spaceId))
		}
	})
}
