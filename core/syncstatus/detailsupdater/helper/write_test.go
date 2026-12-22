package helper

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const writeSpaceId = "space1"

// status is the sync status of a record or of a loaded object.
type status struct {
	has       bool
	status    domain.ObjectSyncStatus
	syncError domain.SyncError
}

var (
	noStatus      = status{}
	synced        = status{has: true, status: domain.ObjectSyncStatusSynced}
	syncing       = status{has: true, status: domain.ObjectSyncStatusSyncing}
	grantRequired = status{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorGrantRequired}
)

func statusOf(details *domain.Details) status {
	stored := StoredStatusOf(details)
	return status{has: stored.Has, status: stored.Status, syncError: stored.SyncError}
}

// cacheSpace is the object cache of a space as the writer sees it.
type cacheSpace struct {
	loaded map[string]smartblock.SmartBlock
	// loadable are the objects DoCtx loads
	loadable map[string]smartblock.SmartBlock
	loads    []string
	// beforeIfLoaded runs between the look under the cache lock and the look for the
	// loaded object
	beforeIfLoaded func(objectId string)
	// ifLoadedErr is the error of the wait for an object that is being loaded
	ifLoadedErr error
	lookups     int
	// doCtx counts the calls of DoCtx; doCtxErr is what they answer, if set
	doCtx    int
	doCtxErr error
}

func (c *cacheSpace) DoLockedIfNotExists(objectId string, proc func() error) error {
	if _, ok := c.loaded[objectId]; ok {
		return ocache.ErrExists
	}
	return proc()
}

func (c *cacheSpace) DoIfLoaded(_ context.Context, objectId string, apply func(sb smartblock.SmartBlock) error) (bool, error) {
	c.lookups++
	if c.beforeIfLoaded != nil {
		c.beforeIfLoaded(objectId)
	}
	if c.ifLoadedErr != nil {
		return false, c.ifLoadedErr
	}
	sb, ok := c.loaded[objectId]
	if !ok {
		return false, nil
	}
	return true, apply(sb)
}

// DoCtx gives the object the cache holds, and loads one it does not hold.
func (c *cacheSpace) DoCtx(_ context.Context, objectId string, apply func(sb smartblock.SmartBlock) error) error {
	c.doCtx++
	if c.doCtxErr != nil {
		return c.doCtxErr
	}
	if sb, ok := c.loaded[objectId]; ok {
		return apply(sb)
	}
	c.loads = append(c.loads, objectId)
	sb, ok := c.loadable[objectId]
	if !ok {
		return errors.New("the object cannot be loaded")
	}
	return apply(sb)
}

type writeFixture struct {
	space *cacheSpace
	index spaceindex.Store
	store *objectstore.StoreFixture
}

func newWriteFixture(t *testing.T) *writeFixture {
	store := objectstore.NewStoreFixture(t)
	return &writeFixture{
		space: &cacheSpace{loaded: map[string]smartblock.SmartBlock{}, loadable: map[string]smartblock.SmartBlock{}},
		index: store.SpaceIndex(writeSpaceId),
		store: store,
	}
}

// record stores an object with the layout and the status.
func (fx *writeFixture) record(t *testing.T, id string, layout model.ObjectTypeLayout, st status, extra ...func(objectstore.TestObject)) {
	obj := objectstore.TestObject{
		bundle.RelationKeyId:             domain.String(id),
		bundle.RelationKeySpaceId:        domain.String(writeSpaceId),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(layout)),
	}
	if st.has {
		obj[bundle.RelationKeySyncStatus] = domain.Int64(int64(st.status))
		obj[bundle.RelationKeySyncError] = domain.Int64(int64(st.syncError))
	}
	for _, change := range extra {
		change(obj)
	}
	fx.store.AddObjects(t, writeSpaceId, []objectstore.TestObject{obj})
}

func (fx *writeFixture) stored(t *testing.T, id string) status {
	details, err := fx.index.GetDetails(id)
	require.NoError(t, err)
	return statusOf(details)
}

func (fx *writeFixture) exists(t *testing.T, id string) bool {
	ids, err := fx.index.HasIds([]string{id})
	require.NoError(t, err)
	return len(ids) == 1
}

// handlerBlock is a loaded object that records the status updates it is told of.
type handlerBlock struct {
	*smarttest.SmartTest
	told []status
	// shownWhenTold is the status the object had when it was told
	shownWhenTold []status
	shownAtApply  []status
	newStates     int
	// onNewState runs when a new state of the object is taken
	onNewState func()
	// dropApply makes Apply return without applying and without an error, as an Apply
	// whose hook failed does
	dropApply bool
}

func (h *handlerBlock) HandleSyncStatusUpdate(_ []string, st domain.ObjectSyncStatus, syncError domain.SyncError) {
	h.told = append(h.told, status{has: true, status: st, syncError: syncError})
	h.shownWhenTold = append(h.shownWhenTold, statusOf(h.Doc.LocalDetails()))
}

func (h *handlerBlock) NewState() *state.State {
	h.newStates++
	if h.onNewState != nil {
		h.onNewState()
	}
	return h.SmartTest.NewState()
}

// Apply records what the object showed when the state was applied: a change made to
// the object's details before that is no change the Apply can see.
func (h *handlerBlock) Apply(st *state.State, flags ...smartblock.ApplyFlag) error {
	h.shownAtApply = append(h.shownAtApply, statusOf(h.Doc.LocalDetails()))
	if h.dropApply {
		return nil
	}
	return h.SmartTest.Apply(st, flags...)
}

type headsTree struct{ objecttree.ObjectTree }

func (headsTree) Heads() []string { return []string{"head1"} }

// load puts a page with the layout and the status into the cache.
func (fx *writeFixture) load(id string, layout model.ObjectTypeLayout, st status) *handlerBlock {
	sb := smarttest.New(id)
	doc := sb.Doc.(*state.State)
	doc.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(layout)))
	if st.has {
		doc.SetDetailAndBundledRelation(bundle.RelationKeySyncStatus, domain.Int64(int64(st.status)))
		doc.SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(st.syncError)))
	}
	sb.SetTree(headsTree{})
	block := &handlerBlock{SmartTest: sb}
	fx.space.loaded[id] = block
	return block
}

func (fx *writeFixture) statusIndex() StatusIndex { return fx.index }

func indexOf(index StatusIndex) func() StatusIndex {
	return func() StatusIndex { return index }
}

func (fx *writeFixture) writer(decide func(view StatusView) StatusDecision) StatusWriter {
	return StatusWriter{Space: fx.space, Index: fx.statusIndex, Decide: decide}
}

func always(action StatusAction, st status) func(StatusView) StatusDecision {
	return func(StatusView) StatusDecision {
		return StatusDecision{Action: action, Status: st.status, SyncError: st.syncError}
	}
}

func TestStatusWriter_Record(t *testing.T) {
	for _, tc := range []struct {
		name   string
		layout model.ObjectTypeLayout
		before status
		action StatusAction
		want   status
		extra  func(objectstore.TestObject)
		after  status
	}{
		{name: "a write is stored", layout: model.ObjectType_basic, before: synced, action: StatusWrite, want: grantRequired, after: grantRequired},
		{name: "a write over an absent status is stored", layout: model.ObjectType_basic, before: noStatus, action: StatusWrite, want: synced, after: synced},
		{name: "a skip leaves the record", layout: model.ObjectType_basic, before: syncing, action: StatusSkip, want: grantRequired, after: syncing},
		{name: "a verify leaves the record: it is what was read", layout: model.ObjectType_basic, before: syncing, action: StatusVerify, want: grantRequired, after: syncing},
		{name: "a layout whose status is not maintained is not written", layout: model.ObjectType_tag, before: noStatus, action: StatusWrite, want: grantRequired, after: noStatus},
		{name: "such a layout keeps another status", layout: model.ObjectType_tag, before: synced, action: StatusWrite, want: syncing, after: synced},
		{name: "such a layout loses a GrantRequired status, whatever is asked: write", layout: model.ObjectType_tag, before: grantRequired, action: StatusWrite, want: synced, after: noStatus},
		{name: "such a layout loses a GrantRequired status, whatever is asked: skip", layout: model.ObjectType_tag, before: grantRequired, action: StatusSkip, after: noStatus},
		{name: "a deleted object never gets GrantRequired", layout: model.ObjectType_basic, before: synced, action: StatusWrite, want: grantRequired, after: synced,
			extra: func(obj objectstore.TestObject) { obj[bundle.RelationKeyIsDeleted] = domain.Bool(true) }},
		{name: "a deleted object gets another status as before", layout: model.ObjectType_basic, before: syncing, action: StatusWrite, want: synced, after: synced,
			extra: func(obj objectstore.TestObject) { obj[bundle.RelationKeyIsDeleted] = domain.Bool(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			var extra []func(objectstore.TestObject)
			if tc.extra != nil {
				extra = append(extra, tc.extra)
			}
			fx.record(t, "id1", tc.layout, tc.before, extra...)

			// when
			err := fx.writer(always(tc.action, tc.want)).Write(context.Background(), "id1")

			// then: and no object was looked for
			require.NoError(t, err)
			assert.Equal(t, tc.after, fx.stored(t, "id1"))
			assert.Zero(t, fx.space.lookups)
			assert.Empty(t, fx.space.loads)
		})
	}
	t.Run("an absent record is created by a write", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)

		// when
		err := fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "new1")

		// then
		require.NoError(t, err)
		assert.Equal(t, syncing, fx.stored(t, "new1"))
	})
	for _, action := range []StatusAction{StatusSkip, StatusVerify} {
		t.Run("an absent record is not created when nothing is written", func(t *testing.T) {
			// given
			fx := newWriteFixture(t)

			// when
			err := fx.writer(always(action, grantRequired)).Write(context.Background(), "absent1")

			// then
			require.NoError(t, err)
			assert.False(t, fx.exists(t, "absent1"))
		})
	}
	t.Run("the decision is made with the record that is held", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, syncing)
		var got StatusView

		// when
		err := fx.writer(func(view StatusView) StatusDecision {
			got = view
			return StatusDecision{}
		}).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, StoredStatus{Status: domain.ObjectSyncStatusSyncing, Has: true}, got.Stored)
		assert.Equal(t, "id1", got.Details.GetString(bundle.RelationKeyId))
		assert.Same(t, got.Details, got.LocalDetails)
	})
	for _, layout := range []model.ObjectTypeLayout{model.ObjectType_chatDerived, model.ObjectType_discussion} {
		t.Run("a chat or a discussion takes its status through the object, which is loaded for it as before", func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			fx.record(t, "chat1", layout, synced)
			chat := fx.load("chat1", layout, synced)
			delete(fx.space.loaded, "chat1")
			fx.space.loadable["chat1"] = chat

			// when
			err := fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "chat1")

			// then
			require.NoError(t, err)
			assert.Equal(t, []string{"chat1"}, fx.space.loads)
			assert.Equal(t, syncing, statusOf(chat.Doc.LocalDetails()))
			assert.Equal(t, synced, fx.stored(t, "chat1"))
		})
	}
	t.Run("an error of the index is returned", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		indexErr := errors.New("the index is closed")

		// when
		err := StatusWriter{Space: fx.space, Index: indexOf(failingIndex{Store: fx.index, err: indexErr}), Decide: always(StatusWrite, syncing)}.
			Write(context.Background(), "id1")

		// then
		assert.ErrorIs(t, err, indexErr)
	})
}

// failingIndex is an index whose writes fail.
type failingIndex struct {
	spaceindex.Store
	err error
}

func (f failingIndex) ModifyObjectDetails(string, func(*domain.Details) (*domain.Details, bool, error), bool) error {
	return f.err
}

func TestStatusWriter_Loaded(t *testing.T) {
	t.Run("a write goes through the object, which is told first", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		decide := func(StatusView) StatusDecision {
			return StatusDecision{Action: StatusWrite, Status: domain.ObjectSyncStatusError, SyncError: domain.SyncErrorNetworkError, Tell: true}
		}
		networkError := status{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNetworkError}

		// when
		err := fx.writer(decide).Write(context.Background(), "id1")

		// then: told before the status changed; nothing was loaded
		require.NoError(t, err)
		assert.Equal(t, networkError, statusOf(sb.Doc.LocalDetails()))
		assert.True(t, sb.Doc.LocalDetails().Has(bundle.RelationKeySyncDate))
		assert.Equal(t, []status{networkError}, sb.told)
		assert.Equal(t, []status{synced}, sb.shownWhenTold)
		assert.Empty(t, fx.space.loads)
	})
	t.Run("an object is not told unless asked, nor when nothing is written", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_basic, synced)

		// when
		require.NoError(t, fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "id1"))
		require.NoError(t, fx.writer(func(StatusView) StatusDecision {
			return StatusDecision{Action: StatusVerify, Status: domain.ObjectSyncStatusSyncing, Tell: true}
		}).Write(context.Background(), "id1"))
		require.NoError(t, fx.writer(func(StatusView) StatusDecision {
			return StatusDecision{Action: StatusSkip, Tell: true}
		}).Write(context.Background(), "id1"))

		// then
		assert.Empty(t, sb.told)
	})
	t.Run("the decision is made with the object that is held", func(t *testing.T) {
		// given: the record says something else than the loaded object
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, syncing)
		var got StatusView

		// when
		err := fx.writer(func(view StatusView) StatusDecision {
			got = view
			return StatusDecision{}
		}).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, StoredStatus{Status: domain.ObjectSyncStatusSyncing, Has: true}, got.Stored)
		assert.Same(t, sb.Doc.LocalDetails(), got.LocalDetails)
		assert.Equal(t, syncing, statusOf(sb.Doc.LocalDetails()))
	})
	t.Run("a skip leaves the object and its record", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, grantRequired)

		// when
		err := fx.writer(always(StatusSkip, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, grantRequired, statusOf(sb.Doc.LocalDetails()))
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("a failed index write: the object shows the status and its record does not; a verify repairs the record", func(t *testing.T) {
		// given: the Apply that set the status could not index it
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, grantRequired)

		// when
		err := fx.writer(always(StatusVerify, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, grantRequired, statusOf(sb.Doc.LocalDetails()))
	})
	t.Run("a write of the status the object shows repairs the record too", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		fx.load("id1", model.ObjectType_basic, grantRequired)

		// when
		err := fx.writer(always(StatusWrite, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("a record that agrees is not written again", func(t *testing.T) {
		// given: an index that takes no write
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, grantRequired)
		fx.load("id1", model.ObjectType_basic, grantRequired)
		writer := StatusWriter{Space: fx.space, Index: indexOf(failingIndex{Store: fx.index, err: errors.New("no write expected")}), Decide: always(StatusVerify, grantRequired)}

		// when
		err := writer.Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
	})
	t.Run("a verify of an object without a stored record creates none", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.load("id1", model.ObjectType_basic, grantRequired)

		// when
		err := fx.writer(always(StatusVerify, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.False(t, fx.exists(t, "id1"))
	})
	t.Run("a status the object did not show is left to its Apply: the record is not read", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.load("id1", model.ObjectType_basic, synced)
		writer := StatusWriter{Space: fx.space, Index: indexOf(unreadableIndex{fx.index}), Decide: always(StatusWrite, syncing)}

		// when
		err := writer.Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
	})
	for _, tc := range []struct {
		name   string
		before status
		action StatusAction
		after  status
	}{
		{"is not written", synced, StatusWrite, synced},
		{"is not written when it has no status", noStatus, StatusWrite, noStatus},
		{"loses a GrantRequired status on a write", grantRequired, StatusWrite, noStatus},
		{"loses a GrantRequired status on a verify", grantRequired, StatusVerify, noStatus},
	} {
		t.Run("a loaded object of a layout whose status is not maintained "+tc.name, func(t *testing.T) {
			// given: the layout changed after the status was written
			fx := newWriteFixture(t)
			sb := fx.load("id1", model.ObjectType_tag, tc.before)

			// when
			err := fx.writer(always(tc.action, syncing)).Write(context.Background(), "id1")

			// then
			require.NoError(t, err)
			assert.Equal(t, tc.after, statusOf(sb.Doc.LocalDetails()))
			assert.Equal(t, tc.after.has, sb.Doc.LocalDetails().Has(bundle.RelationKeySyncDate) || sb.Doc.LocalDetails().Has(bundle.RelationKeySyncStatus))
		})
	}
	t.Run("a loaded object of a type without sync relations loses the ones it has on a write, as before", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		with := fx.load("with1", model.ObjectType_basic, synced)
		with.SetType(coresb.SmartBlockTypeWidget)
		without := fx.load("without1", model.ObjectType_basic, noStatus)
		without.SetType(coresb.SmartBlockTypeWidget)

		// when
		require.NoError(t, fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "with1"))
		require.NoError(t, fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "without1"))

		// then
		assert.Equal(t, noStatus, statusOf(with.Doc.LocalDetails()))
		assert.Equal(t, noStatus, statusOf(without.Doc.LocalDetails()))
	})
	t.Run("a loaded object of a type without sync relations keeps them when nothing is written", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		sb.SetType(coresb.SmartBlockTypeWidget)

		// when
		err := fx.writer(always(StatusVerify, synced)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, statusOf(sb.Doc.LocalDetails()))
	})
	t.Run("a loaded deleted object never gets GrantRequired", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		sb.Doc.(*state.State).SetLocalDetail(bundle.RelationKeyIsDeleted, domain.Bool(true))

		// when
		err := fx.writer(always(StatusWrite, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, statusOf(sb.Doc.LocalDetails()))
	})
}

func (fx *writeFixture) storedDate(t *testing.T, id string) int64 {
	details, err := fx.index.GetDetails(id)
	require.NoError(t, err)
	return details.GetInt64(bundle.RelationKeySyncDate)
}

// TestStatusWriter_RecordUnderALoadedObject: the index write under an Apply can fail,
// which is only logged; the loaded objects of these tests index nothing at all. A status
// that says a write grant is required, set or taken off, must reach the record anyway.
func TestStatusWriter_RecordUnderALoadedObject(t *testing.T) {
	t.Run("the first write of GrantRequired reaches the record, with the date of the object", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, synced)

		// when
		err := fx.writer(always(StatusWrite, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.NotZero(t, fx.storedDate(t, "id1"))
		assert.Equal(t, sb.Doc.LocalDetails().GetInt64(bundle.RelationKeySyncDate), fx.storedDate(t, "id1"))
	})
	t.Run("the write that takes GrantRequired off reaches the record", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, grantRequired)
		fx.load("id1", model.ObjectType_basic, grantRequired)

		// when
		err := fx.writer(always(StatusWrite, synced)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("a verify gives the record the date the object has", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, grantRequired)
		sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncDate, domain.Int64(777))

		// when
		err := fx.writer(always(StatusVerify, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, int64(777), fx.storedDate(t, "id1"))
	})
	t.Run("an ordinary status is left to the Apply of the object, as before: no record is read or written", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		fx.load("id1", model.ObjectType_basic, synced)
		writer := StatusWriter{Space: fx.space, Index: indexOf(unreadableIndex{fx.index}), Decide: always(StatusWrite, syncing)}

		// when
		err := writer.Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("the status taken off a loaded object of a layout that is not maintained is taken off its record, and the Apply sees it go", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_tag, grantRequired, func(obj objectstore.TestObject) {
			obj[bundle.RelationKeySyncDate] = domain.Int64(777)
		})
		require.Len(t, fx.storedKeys(t, "id1"), 3)
		sb := fx.load("id1", model.ObjectType_tag, grantRequired)
		sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncDate, domain.Int64(777))

		// when
		err := fx.writer(always(StatusWrite, synced)).Write(context.Background(), "id1")

		// then: the object still showed the status when the state was applied, so the
		// removal is a change of that Apply
		require.NoError(t, err)
		assert.Equal(t, []status{grantRequired}, sb.shownAtApply)
		assert.Empty(t, rawKeys(sb.Doc.LocalDetails()))
		assert.Empty(t, fx.storedKeys(t, "id1"))
	})
	t.Run("a deleted object that is still in the cache and still shows GrantRequired: a verify does not write its record", func(t *testing.T) {
		// given: the deletion has written the tombstone and flagged the object; its
		// details still say what they said
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced, func(obj objectstore.TestObject) {
			obj[bundle.RelationKeyIsDeleted] = domain.Bool(true)
		})
		sb := fx.load("id1", model.ObjectType_basic, grantRequired)
		sb.SetIsDeleted()

		// when
		err := fx.writer(always(StatusVerify, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("a record that says deleted is not given GrantRequired by a verify, whatever the loaded object says", func(t *testing.T) {
		// given: the object is not flagged yet
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced, func(obj objectstore.TestObject) {
			obj[bundle.RelationKeyIsDeleted] = domain.Bool(true)
		})
		fx.load("id1", model.ObjectType_basic, grantRequired)

		// when
		err := fx.writer(always(StatusVerify, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("a deleted object that is still in the cache is not written GrantRequired", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		sb.SetIsDeleted()

		// when
		err := fx.writer(always(StatusWrite, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, statusOf(sb.Doc.LocalDetails()))
	})
}

// rawKeys tells which of the three sync relations the details carry.
func rawKeys(details *domain.Details) []domain.RelationKey {
	var keys []domain.RelationKey
	for _, key := range []domain.RelationKey{bundle.RelationKeySyncStatus, bundle.RelationKeySyncError, bundle.RelationKeySyncDate} {
		if details.Has(key) {
			keys = append(keys, key)
		}
	}
	return keys
}

func (fx *writeFixture) storedKeys(t *testing.T, id string) []domain.RelationKey {
	details, err := fx.index.GetDetails(id)
	require.NoError(t, err)
	return rawKeys(details)
}

// TestStatusWriter_OrdinaryAsOnDevelop: a status that has nothing to do with a write
// grant, in what the object has and in what it gets, is written exactly as before the
// writer: the fallbacks and the checks of the writer are for the grant status only.
func TestStatusWriter_OrdinaryAsOnDevelop(t *testing.T) {
	t.Run("an object of a type without sync relations loses its ordinary ones the old way: off the details the new state shares with the object, so the Apply sees no change", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		sb.SetType(coresb.SmartBlockTypeWidget)
		writer := StatusWriter{Space: fx.space, Index: indexOf(unreadableIndex{fx.index}), Decide: always(StatusWrite, syncing)}

		// when
		err := writer.Write(context.Background(), "id1")

		// then: gone before the Apply, and the record is neither read nor written
		require.NoError(t, err)
		assert.Equal(t, []status{noStatus}, sb.shownAtApply)
		assert.Empty(t, rawKeys(sb.Doc.LocalDetails()))
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("such an object that carries GrantRequired loses it as a change of the Apply, and its record loses it too", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, grantRequired)
		sb := fx.load("id1", model.ObjectType_basic, grantRequired)
		sb.SetType(coresb.SmartBlockTypeWidget)

		// when
		err := fx.writer(always(StatusWrite, synced)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, []status{grantRequired}, sb.shownAtApply)
		assert.Empty(t, rawKeys(sb.Doc.LocalDetails()))
		assert.Empty(t, fx.storedKeys(t, "id1"))
	})
}

// setLayoutAsAFlushDoes gives the object the layout the way an Apply does: with new
// details, so that details read before it still say what they said.
func setLayoutAsAFlushDoes(sb *handlerBlock, layout model.ObjectTypeLayout) {
	doc := sb.Doc.(*state.State)
	details := doc.LocalDetails().Copy()
	details.SetInt64(bundle.RelationKeyResolvedLayout, int64(layout))
	doc.SetLocalDetails(details)
}

// TestStatusWriter_ObjectPath: unless it is told to load nothing, the writer reaches an
// object the way the worker of the details updater always did: the record under the
// cache lock, else DoCtx, once, whose error is the error of the write.
func TestStatusWriter_ObjectPath(t *testing.T) {
	for _, want := range []status{syncing, grantRequired} {
		t.Run("an object the cache holds is taken with DoCtx, once, and never looked for in another way", func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			sb := fx.load("id1", model.ObjectType_basic, synced)

			// when
			err := fx.writer(always(StatusWrite, want)).Write(context.Background(), "id1")

			// then
			require.NoError(t, err)
			assert.Equal(t, want, statusOf(sb.Doc.LocalDetails()))
			assert.Equal(t, 1, fx.space.doCtx)
			assert.Zero(t, fx.space.lookups)
		})
		t.Run("an object whose load fails: the error of the load, no second try, and no record", func(t *testing.T) {
			// given: the cache holds the entry of a load that fails
			fx := newWriteFixture(t)
			loadErr := errors.New("load failed")
			fx.load("new1", model.ObjectType_basic, noStatus)
			fx.space.doCtxErr = loadErr

			// when
			err := fx.writer(always(StatusWrite, want)).Write(context.Background(), "new1")

			// then
			assert.ErrorIs(t, err, loadErr)
			assert.Equal(t, 1, fx.space.doCtx)
			assert.Zero(t, fx.space.lookups)
			assert.False(t, fx.exists(t, "new1"))
		})
		t.Run("the same with a record: it is left as it is", func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			loadErr := errors.New("load failed")
			fx.record(t, "id1", model.ObjectType_basic, synced)
			fx.load("id1", model.ObjectType_basic, synced)
			fx.space.doCtxErr = loadErr

			// when
			err := fx.writer(always(StatusWrite, want)).Write(context.Background(), "id1")

			// then
			assert.ErrorIs(t, err, loadErr)
			assert.Equal(t, synced, fx.stored(t, "id1"))
		})
	}
	for _, layout := range []model.ObjectTypeLayout{model.ObjectType_chatDerived, model.ObjectType_discussion} {
		t.Run("a chat or a discussion that is not loaded and whose load fails: the error, and no second load", func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			loadErr := errors.New("load failed")
			fx.record(t, "chat1", layout, syncing)
			fx.space.doCtxErr = loadErr

			// when
			err := fx.writer(always(StatusWrite, synced)).Write(context.Background(), "chat1")

			// then
			assert.ErrorIs(t, err, loadErr)
			assert.Equal(t, 1, fx.space.doCtx)
			assert.Zero(t, fx.space.lookups)
			assert.Equal(t, syncing, fx.stored(t, "chat1"))
		})
	}
	t.Run("the layout is read after the new state is taken: an object that becomes one whose status is not maintained is not written", func(t *testing.T) {
		// given: taking a new state takes in what the object has buffered, and with it
		// a layout
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		sb.onNewState = func() { setLayoutAsAFlushDoes(sb, model.ObjectType_dashboard) }

		// when
		err := fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, statusOf(sb.Doc.LocalDetails()))
		assert.Empty(t, sb.shownAtApply)
	})
	t.Run("the other way round: an object that becomes one whose status is maintained is written", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_dashboard, synced)
		sb.onNewState = func() { setLayoutAsAFlushDoes(sb, model.ObjectType_basic) }

		// when
		err := fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, syncing, statusOf(sb.Doc.LocalDetails()))
	})
	t.Run("the status of a file is asked for after the new state is taken, with the status that was decided, and is what is written; the object is told the status that was decided", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_file, synced)
		sb.onNewState = func() {
			sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeyFileBackupStatus, domain.Int64(7))
		}
		writer := fx.writer(func(StatusView) StatusDecision {
			return StatusDecision{Action: StatusWrite, Status: domain.ObjectSyncStatusSynced, Tell: true}
		})
		var asked []status
		var backup int64
		writer.FileStatus = func(st domain.ObjectSyncStatus, syncError domain.SyncError, view StatusView) (domain.ObjectSyncStatus, domain.SyncError) {
			asked = append(asked, status{has: true, status: st, syncError: syncError})
			backup = view.Details.GetInt64(bundle.RelationKeyFileBackupStatus)
			return domain.ObjectSyncStatusQueued, domain.SyncErrorNull
		}

		// when
		err := writer.Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, []status{synced}, asked)
		assert.Equal(t, int64(7), backup)
		assert.Equal(t, []status{synced}, sb.told)
		assert.Equal(t, status{has: true, status: domain.ObjectSyncStatusQueued}, statusOf(sb.Doc.LocalDetails()))
	})
	t.Run("the status of a file is what is written to a record too, and it is not asked for a layout that is not maintained", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "file1", model.ObjectType_file, synced)
		fx.record(t, "tag1", model.ObjectType_tag, synced)
		writer := fx.writer(always(StatusWrite, synced))
		asked := 0
		writer.FileStatus = func(domain.ObjectSyncStatus, domain.SyncError, StatusView) (domain.ObjectSyncStatus, domain.SyncError) {
			asked++
			return domain.ObjectSyncStatusQueued, domain.SyncErrorNull
		}

		// when
		require.NoError(t, writer.Write(context.Background(), "file1"))
		require.NoError(t, writer.Write(context.Background(), "tag1"))

		// then
		assert.Equal(t, 1, asked)
		assert.Equal(t, status{has: true, status: domain.ObjectSyncStatusQueued}, fx.stored(t, "file1"))
		assert.Equal(t, synced, fx.stored(t, "tag1"))
	})
}

// TestStatusWriter_ApplyThatAppliesNothing: an Apply can return without an error and
// without having applied (a hook that failed before it). What the object shows then is
// no status to copy to its record.
func TestStatusWriter_ApplyThatAppliesNothing(t *testing.T) {
	for _, tc := range []struct {
		name           string
		layout         model.ObjectTypeLayout
		shown, record  status
		want           status
		wantRecordKept status
	}{
		{"GrantRequired that the object did not take is not confirmed by a record that agrees with the old status", model.ObjectType_basic, synced, synced, grantRequired, synced},
		{"GrantRequired that the object did not take does not cost a record that has it", model.ObjectType_basic, synced, grantRequired, grantRequired, grantRequired},
		{"a Synced that the object did not take leaves the record", model.ObjectType_basic, grantRequired, grantRequired, synced, grantRequired},
		{"a clear that the object did not take leaves the record", model.ObjectType_tag, grantRequired, grantRequired, synced, grantRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			fx.record(t, "id1", tc.layout, tc.record)
			sb := fx.load("id1", tc.layout, tc.shown)
			sb.dropApply = true

			// when
			err := fx.writer(always(StatusWrite, tc.want)).Write(context.Background(), "id1")

			// then: an error, so that the caller knows the status is not written
			require.ErrorIs(t, err, errNotApplied)
			assert.Equal(t, tc.wantRecordKept, fx.stored(t, "id1"))
		})
	}
	t.Run("an ordinary status that the object did not take is no error, as before", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		sb.dropApply = true

		// when
		err := fx.writer(always(StatusWrite, syncing)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
	})
}

// TestStatusWriter_RawGrantError: a record or an object can carry the error that says a
// write grant is required without a status next to it; taking it off is checked like
// every write of that status.
func TestStatusWriter_RawGrantError(t *testing.T) {
	rawError := func(obj objectstore.TestObject) {
		obj[bundle.RelationKeySyncError] = domain.Int64(int64(domain.SyncErrorGrantRequired))
	}
	networkError := status{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNetworkError}
	t.Run("the status that replaces the bare error on a loaded object reaches its record", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, noStatus, rawError)
		sb := fx.load("id1", model.ObjectType_basic, noStatus)
		sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(domain.SyncErrorGrantRequired)))

		// when
		err := fx.writer(always(StatusWrite, networkError)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, networkError, statusOf(sb.Doc.LocalDetails()))
		assert.Equal(t, networkError, fx.stored(t, "id1"))
	})
	t.Run("a record that keeps the bare error under an object that has lost the status loses it too", func(t *testing.T) {
		// given: neither has a status, so only the error tells them apart
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_tag, noStatus, rawError)
		fx.load("id1", model.ObjectType_tag, grantRequired)

		// when
		err := fx.writer(always(StatusWrite, synced)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.storedKeys(t, "id1"))
	})
	t.Run("the bare error is taken off a record of a layout whose status is not maintained", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "tag1", model.ObjectType_tag, noStatus, rawError)

		// when
		err := fx.writer(always(StatusSkip, synced)).Write(context.Background(), "tag1")

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.storedKeys(t, "tag1"))
	})
	t.Run("the bare error is taken off a loaded object whose status is not maintained, and off its record", func(t *testing.T) {
		for name, prepare := range map[string]func(sb *handlerBlock){
			"by its layout": func(sb *handlerBlock) {
				sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_tag)))
			},
			"by its type": func(sb *handlerBlock) { sb.SetType(coresb.SmartBlockTypeWidget) },
		} {
			t.Run(name, func(t *testing.T) {
				// given
				fx := newWriteFixture(t)
				fx.record(t, "id1", model.ObjectType_basic, noStatus, rawError)
				sb := fx.load("id1", model.ObjectType_basic, noStatus)
				sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(domain.SyncErrorGrantRequired)))
				prepare(sb)

				// when
				err := fx.writer(always(StatusWrite, networkError)).Write(context.Background(), "id1")

				// then
				require.NoError(t, err)
				assert.Empty(t, rawKeys(sb.Doc.LocalDetails()))
				assert.Empty(t, fx.storedKeys(t, "id1"))
			})
		}
	})
	t.Run("a record that keeps the bare error under an object that has a status is repaired", func(t *testing.T) {
		// given: the object was reset, its index write failed
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, noStatus, rawError)
		fx.load("id1", model.ObjectType_basic, grantRequired)

		// when
		err := fx.writer(always(StatusWrite, networkError)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, networkError, fx.stored(t, "id1"))
	})
}

// TestStatusWriter_OrderAsBefore: what a status update does to a loaded object besides
// writing the status is what it did before the writer.
func TestStatusWriter_OrderAsBefore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		layout model.ObjectTypeLayout
		action StatusAction
		want   int
	}{
		{"a write takes a new state of the object", model.ObjectType_basic, StatusWrite, 1},
		{"a write takes a new state also when the layout is not maintained and nothing is written", model.ObjectType_tag, StatusWrite, 1},
		{"a skip takes none", model.ObjectType_basic, StatusSkip, 0},
		{"a verify takes none", model.ObjectType_basic, StatusVerify, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: a new state is where the object takes in what it has buffered
			fx := newWriteFixture(t)
			sb := fx.load("id1", tc.layout, synced)

			// when
			err := fx.writer(always(tc.action, syncing)).Write(context.Background(), "id1")

			// then
			require.NoError(t, err)
			assert.Equal(t, tc.want, sb.newStates)
		})
	}
}

// TestStatusWriter_Until: a caller that gives the writer its life gets nothing written
// once that has ended.
func TestStatusWriter_Until(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	until := func(fx *writeFixture, decide func(StatusView) StatusDecision) StatusWriter {
		writer := fx.writer(decide)
		writer.Until = ended
		return writer
	}
	t.Run("nothing is written to a record, the cleanup of a layout that is not maintained included", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "tag1", model.ObjectType_tag, grantRequired)
		fx.record(t, "page1", model.ObjectType_basic, synced)

		// when
		tagErr := until(fx, always(StatusWrite, synced)).Write(context.Background(), "tag1")
		pageErr := until(fx, always(StatusWrite, syncing)).Write(context.Background(), "page1")

		// then
		assert.ErrorIs(t, tagErr, context.Canceled)
		assert.ErrorIs(t, pageErr, context.Canceled)
		assert.Equal(t, grantRequired, fx.stored(t, "tag1"))
		assert.Equal(t, synced, fx.stored(t, "page1"))
	})
	t.Run("nothing is written through a loaded object that is handed over afterwards", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		tag := fx.load("tag1", model.ObjectType_tag, grantRequired)
		page := fx.load("page1", model.ObjectType_basic, synced)

		// when
		tagErr := until(fx, always(StatusWrite, synced)).Write(context.Background(), "tag1")
		pageErr := until(fx, always(StatusWrite, syncing)).Write(context.Background(), "page1")

		// then
		assert.ErrorIs(t, tagErr, context.Canceled)
		assert.ErrorIs(t, pageErr, context.Canceled)
		assert.Equal(t, grantRequired, statusOf(tag.Doc.LocalDetails()))
		assert.Equal(t, synced, statusOf(page.Doc.LocalDetails()))
		assert.Zero(t, page.newStates)
	})
	t.Run("a life that ends while the new state of the object is taken: nothing is applied", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			layout model.ObjectTypeLayout
			sbType coresb.SmartBlockType
			shown  status
		}{
			{"a write", model.ObjectType_basic, coresb.SmartBlockTypePage, grantRequired},
			{"a clear", model.ObjectType_tag, coresb.SmartBlockTypePage, grantRequired},
			{"the cleanup of a type without sync relations", model.ObjectType_basic, coresb.SmartBlockTypeWidget, grantRequired},
			{"the ordinary cleanup of such a type", model.ObjectType_basic, coresb.SmartBlockTypeWidget, syncing},
		} {
			name, layout := tc.name, tc.layout
			t.Run(name, func(t *testing.T) {
				// given: taking a new state can wait for the indexer, which is closing
				fx := newWriteFixture(t)
				life, end := context.WithCancel(context.Background())
				defer end()
				sb := fx.load("id1", layout, tc.shown)
				sb.SetType(tc.sbType)
				sb.onNewState = end
				writer := fx.writer(always(StatusWrite, synced))
				writer.Until = life

				// when
				err := writer.Write(context.Background(), "id1")

				// then
				assert.ErrorIs(t, err, context.Canceled)
				assert.Empty(t, sb.shownAtApply)
			})
		}
	})
	t.Run("a life that ends while the status is applied: the record is not read or written afterwards", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		life, end := context.WithCancel(context.Background())
		defer end()
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		sb.SmartTest.AddHook(func(smartblock.ApplyInfo) error {
			end()
			return nil
		}, smartblock.HookAfterApply)
		writer := StatusWriter{Space: fx.space, Index: indexOf(unreadableIndex{fx.index}), Decide: always(StatusWrite, grantRequired), Until: life}

		// when
		err := writer.Write(context.Background(), "id1")

		// then
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("the records are written under it", func(t *testing.T) {
		// given: a life that goes on, and an index that tells which context it got
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		fx.record(t, "id2", model.ObjectType_basic, synced)
		fx.load("id2", model.ObjectType_basic, grantRequired)
		type lifeKey struct{}
		life := context.WithValue(context.Background(), lifeKey{}, "life")
		index := &ctxIndex{Store: fx.index}
		writer := StatusWriter{Space: fx.space, Index: indexOf(index), Decide: always(StatusWrite, grantRequired), Until: life}

		// when: a record, and the record under a loaded object
		require.NoError(t, writer.Write(context.Background(), "id1"))
		require.NoError(t, writer.Write(context.Background(), "id2"))

		// then
		require.Len(t, index.ctxs, 2)
		for _, ctx := range index.ctxs {
			assert.Equal(t, "life", ctx.Value(lifeKey{}))
		}
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, grantRequired, fx.stored(t, "id2"))
	})
	t.Run("without it a write goes on as before, whatever happens to the context of the wait", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id2", model.ObjectType_basic, synced)
		index := &ctxIndex{Store: fx.index}
		writer := StatusWriter{Space: fx.space, Index: indexOf(index), Decide: always(StatusWrite, syncing)}

		// when
		require.NoError(t, writer.Write(ended, "id1"))
		require.NoError(t, writer.Write(ended, "id2"))

		// then
		assert.Empty(t, index.ctxs)
		assert.Equal(t, syncing, fx.stored(t, "id1"))
		assert.Equal(t, syncing, statusOf(sb.Doc.LocalDetails()))
	})
}

// ctxIndex records the contexts its records were written under.
type ctxIndex struct {
	spaceindex.Store
	ctxs []context.Context
}

func (c *ctxIndex) ModifyObjectDetailsCtx(ctx context.Context, id string, proc func(*domain.Details) (*domain.Details, bool, error), upsert bool) error {
	c.ctxs = append(c.ctxs, ctx)
	return c.Store.ModifyObjectDetailsCtx(ctx, id, proc, upsert)
}

// unreadableIndex is an index whose records cannot be read.
type unreadableIndex struct{ spaceindex.Store }

func (unreadableIndex) GetDetails(string) (*domain.Details, error) {
	return nil, errors.New("no read expected")
}

// TestStatusWriter_WithoutLoad: the writer of the indexer's backfill loads nothing. An
// object that leaves the cache between the two looks, or whose load fails, gets its
// record written.
func TestStatusWriter_WithoutLoad(t *testing.T) {
	recordOnly := func(fx *writeFixture, decide func(StatusView) StatusDecision) StatusWriter {
		writer := fx.writer(decide)
		writer.RecordOnly = true
		return writer
	}
	t.Run("a loaded object is written through, and is looked for without a load", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		sb := fx.load("id1", model.ObjectType_basic, synced)

		// when
		err := recordOnly(fx, always(StatusWrite, syncing)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, syncing, statusOf(sb.Doc.LocalDetails()))
		assert.Equal(t, 1, fx.space.lookups)
		assert.Zero(t, fx.space.doCtx)
	})
	for _, want := range []status{syncing, grantRequired} {
		t.Run("an object that leaves the cache between the two looks is not loaded: its record is written", func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			fx.record(t, "id1", model.ObjectType_basic, synced)
			fx.load("id1", model.ObjectType_basic, synced)
			fx.space.beforeIfLoaded = func(objectId string) { delete(fx.space.loaded, objectId) }

			// when
			err := recordOnly(fx, always(StatusWrite, want)).Write(context.Background(), "id1")

			// then
			require.NoError(t, err)
			assert.Equal(t, want, fx.stored(t, "id1"))
			assert.Zero(t, fx.space.doCtx)
			assert.Equal(t, 1, fx.space.lookups)
		})
	}
	t.Run("an object whose load fails while it is waited for: its record is written", func(t *testing.T) {
		// given: the entry of a failed load leaves the cache
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, grantRequired)
		fx.load("id1", model.ObjectType_basic, grantRequired)
		fx.space.ifLoadedErr = errors.New("load failed")
		fx.space.beforeIfLoaded = func(objectId string) { delete(fx.space.loaded, objectId) }

		// when
		err := recordOnly(fx, always(StatusWrite, synced)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, synced, fx.stored(t, "id1"))
		assert.Zero(t, fx.space.doCtx)
	})
	for _, layout := range []model.ObjectTypeLayout{model.ObjectType_chatDerived, model.ObjectType_discussion} {
		t.Run("a chat or a discussion that is not loaded gets its status in its record", func(t *testing.T) {
			// given
			fx := newWriteFixture(t)
			fx.record(t, "chat1", layout, synced)

			// when
			err := recordOnly(fx, always(StatusWrite, grantRequired)).Write(context.Background(), "chat1")

			// then
			require.NoError(t, err)
			assert.Equal(t, grantRequired, fx.stored(t, "chat1"))
			assert.Zero(t, fx.space.doCtx)
		})
	}
	t.Run("the wait for an object ends with the context", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		fx.load("id1", model.ObjectType_basic, synced)
		ctx, cancel := context.WithCancel(context.Background())
		fx.space.ifLoadedErr = context.Canceled
		fx.space.beforeIfLoaded = func(string) { cancel() }

		// when
		err := recordOnly(fx, always(StatusWrite, grantRequired)).Write(ctx, "id1")

		// then: one look, nothing written
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, fx.space.lookups)
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("an object that keeps entering and leaving the cache ends the write with an error", func(t *testing.T) {
		// given: in the cache at every look under its lock, gone at every look for it
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		fx.space.beforeIfLoaded = func(string) {
			fx.space.ifLoadedErr = errors.New("load failed")
			fx.space.loaded["id1"] = sb
		}

		// when
		err := recordOnly(fx, always(StatusWrite, grantRequired)).Write(context.Background(), "id1")

		// then
		require.Error(t, err)
		assert.Equal(t, statusWriteAttempts, fx.space.lookups)
		assert.Zero(t, fx.space.doCtx)
		assert.Equal(t, synced, fx.stored(t, "id1"))
	})
	t.Run("an object that is gone at the last look gets its record written: that is no such error", func(t *testing.T) {
		// given: back in the cache after every look but the last
		fx := newWriteFixture(t)
		fx.record(t, "id1", model.ObjectType_basic, synced)
		sb := fx.load("id1", model.ObjectType_basic, synced)
		fx.space.ifLoadedErr = errors.New("load failed")
		fx.space.beforeIfLoaded = func(string) {
			if fx.space.lookups == statusWriteAttempts {
				delete(fx.space.loaded, "id1")
				return
			}
			fx.space.loaded["id1"] = sb
		}

		// when
		err := recordOnly(fx, always(StatusWrite, grantRequired)).Write(context.Background(), "id1")

		// then
		require.NoError(t, err)
		assert.Equal(t, statusWriteAttempts, fx.space.lookups)
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("an error of the loaded object's write is returned", func(t *testing.T) {
		// given
		fx := newWriteFixture(t)
		fx.load("id1", model.ObjectType_basic, grantRequired)
		readErr := errors.New("the index is closed")
		writer := StatusWriter{Space: fx.space, Index: indexOf(failingRead{Store: fx.index, err: readErr}), Decide: always(StatusVerify, grantRequired), RecordOnly: true}

		// when
		err := writer.Write(context.Background(), "id1")

		// then
		assert.ErrorIs(t, err, readErr)
		assert.Equal(t, 1, fx.space.lookups)
	})
}

type failingRead struct {
	spaceindex.Store
	err error
}

func (f failingRead) GetDetails(string) (*domain.Details, error) { return nil, f.err }
