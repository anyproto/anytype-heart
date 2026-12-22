package detailsupdater

import (
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage/mock_statestorage"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/syncstatus/objectsyncstatus"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

const (
	traceNode    = "nodePeer"
	traceSibling = "ownDevice"
)

// observedHeads is a head storage that tells its observers of the writes a test makes.
type observedHeads struct {
	headstorage.HeadStorage
	observers []headstorage.Observer
}

func (h *observedHeads) AddObserver(observer headstorage.Observer) {
	h.observers = append(h.observers, observer)
}

// traceFixture is the details updater with the real status service of testSpaceId over
// it: the callbacks of any-sync on one side, the stored statuses on the other. The worker
// runs when the test drains it, so a test decides what happens within the queue latency.
type traceFixture struct {
	*fixture
	status objectsyncstatus.StatusService
	heads  *observedHeads
}

func newTraceFixture(t *testing.T) *traceFixture {
	fx := newFixture(t)
	fx.uncached(t, testSpaceId, nil)
	ctrl := gomock.NewController(t)
	storage := mock_spacestorage.NewMockSpaceStorage(ctrl)
	stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
	heads := &observedHeads{}
	storage.EXPECT().StateStorage().AnyTimes().Return(stateStorage)
	storage.EXPECT().HeadStorage().AnyTimes().Return(heads)
	stateStorage.EXPECT().SettingsId().AnyTimes().Return("settingsId")
	nodeConf := mock_nodeconf.NewMockService(ctrl)
	nodeConf.EXPECT().NodeIds(testSpaceId).Return([]string{traceNode}).AnyTimes()

	a := new(app.App)
	a.Register(testutil.PrepareMock(t.Context(), a, storage)).
		Register(testutil.PrepareMock(t.Context(), a, nodeConf)).
		Register(&spacestate.SpaceState{SpaceId: testSpaceId}).
		Register(&config.Config{}).
		Register(fx.syncStatusUpdater).
		Register(fx.grants.Service)
	status := objectsyncstatus.NewSyncStatusService()
	require.NoError(t, status.Init(a))
	fx.grants.Start(t)
	return &traceFixture{fixture: fx, status: status, heads: heads}
}

// start starts the sync of the space, as the tree syncer does.
func (fx *traceFixture) start() {
	fx.status.(interface{ SyncStarted() }).SyncStarted()
}

// edit is a local change of the tree: its heads are written, then reported.
func (fx *traceFixture) edit(treeId, head string) {
	fx.writeHeads(treeId, head)
	fx.status.HeadsChange(treeId, []string{head})
}

// siblingChange is a change of the tree that an own device brings.
func (fx *traceFixture) siblingChange(treeId, head string) {
	fx.writeHeads(treeId, head)
	fx.status.HeadsApply(traceSibling, treeId, []string{head}, true)
}

func (fx *traceFixture) writeHeads(treeId, head string) {
	for _, observer := range fx.heads.observers {
		observer.OnUpdate(headstorage.HeadsEntry{Id: treeId, Heads: []string{head}})
	}
}

// TestTrace_NodeSyncedOverAQueuedChange replays D1 of the model check of the sticky
// rule: with a newest-wins queue the Synced of a node's head update replaced the queued
// status of a change the node lacks, and was then dropped.
func TestTrace_NodeSyncedOverAQueuedChange(t *testing.T) {
	t.Run("refused throughout: a Synced object is edited, and a node's HeadsApply with allAdded arrives before the worker runs: the object ends Error/GrantRequired", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(testSpaceId)
		fx.start()
		fx.drain()

		// when: the edit, then within the queue latency the node's head update of
		// another member's change, whose heads are among ours after the merge
		fx.edit("id1", "ownHead")
		fx.status.HeadsApply(traceNode, "id1", []string{"memberHead"}, true)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("refused throughout: an own device's change waits to be written, and a node's HeadsApply with allAdded arrives before the worker runs: the object ends Error/GrantRequired", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(testSpaceId)
		fx.start()
		fx.drain()

		// when
		fx.siblingChange("id1", "siblingHead")
		fx.status.HeadsApply(traceNode, "id1", []string{"memberHead"}, true)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("an own device's change arrives while writable, the refusal comes, and a node's HeadsApply arrives before the worker runs: the object ends Error/GrantRequired", func(t *testing.T) {
		// given: the arrival waits, with no status of its own
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.start()
		fx.siblingChange("id1", "siblingHead")
		fx.drain()
		require.Equal(t, isSynced, fx.stored(t, "id1"))

		// when: the flip hands the arrival to the space's job
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.status.HeadsApply(traceNode, "id1", []string{"memberHead"}, true)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("writable: the node's HeadsApply confirms the edit as before", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.start()

		// when
		fx.edit("id1", "ownHead")
		fx.status.HeadsApply(traceNode, "id1", []string{"ownHead"}, true)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
}

// TestTrace_ReceivedFromNodeWhileRefused replays D3: an object first received from the
// node while refused must not end without a status.
func TestTrace_ReceivedFromNodeWhileRefused(t *testing.T) {
	t.Run("refused: a member's new object that a read brings is Synced, and stays so after the grant", func(t *testing.T) {
		// given: a gated round lists the object missing
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("new1", noStatus))
		fx.refuse(testSpaceId)
		fx.start()
		fx.UpdateSpaceDetailsGated(testSpaceId, treesyncer.GatedRound{Number: 1, Missing: []string{"new1"}})

		// when: the read brings it
		fx.writeHeads("new1", "memberHead")
		fx.status.ObjectReceive(traceNode, "new1", []string{"memberHead"})
		fx.drain()
		whileRefused := fx.stored(t, "new1")
		fx.grant(testSpaceId)
		fx.grants.Fire(t)
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, whileRefused)
		assert.Equal(t, isSynced, fx.stored(t, "new1"))
	})
	t.Run("refused: the object is edited before the worker writes the delivery: it ends Error/GrantRequired", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("new1", noStatus))
		fx.refuse(testSpaceId)
		fx.start()
		fx.writeHeads("new1", "memberHead")
		fx.status.ObjectReceive(traceNode, "new1", []string{"memberHead"})

		// when
		fx.edit("new1", "ownHead")
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "new1"))
	})
}

// TestTrace_ArrivedWhileWritable replays D2a: a change an own device brought while the
// space was writable sits under no syncing status, and the refusal must still mark it.
func TestTrace_ArrivedWhileWritable(t *testing.T) {
	t.Run("an own device's change arrives while writable and is not pushed when the refusal comes: the object ends Error/GrantRequired", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", noStatus), object("id2", isSynced))
		fx.start()
		fx.siblingChange("id1", "siblingHead")
		fx.drain()

		// when
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()

		// then: the arrival is marked, an untouched object is not
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, isSynced, fx.stored(t, "id2"))
	})
	t.Run("a round with the node confirms the arrival before the refusal: nothing is marked", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", noStatus))
		fx.start()
		fx.siblingChange("id1", "siblingHead")
		fx.status.RemoveAllExcept(traceNode, nil)
		fx.drain()
		require.Equal(t, isSynced, fx.stored(t, "id1"))

		// when
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("the grant returns before the worker marks the arrival, no round with the node follows, and the refusal comes again: the object ends Error/GrantRequired", func(t *testing.T) {
		// given: the first refusal hands the arrival over, and the grant comes within
		// the queue latency: the mark is dropped
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.start()
		fx.drain()
		fx.siblingChange("id1", "siblingHead")
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.grant(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()
		require.Equal(t, isSynced, fx.stored(t, "id1"))

		// when: the node is not reached before the second refusal
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("an own device's change that came while refused is dropped by a grant before the worker, and marked at the next refusal", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(testSpaceId)
		fx.start()
		fx.drain()
		fx.siblingChange("id1", "siblingHead")
		fx.grant(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()
		require.Equal(t, isSynced, fx.stored(t, "id1"))

		// when
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("a writable round with the node between the two refusals confirms the arrival: the second refusal marks nothing", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.start()
		fx.drain()
		fx.siblingChange("id1", "siblingHead")
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.grant(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()

		// when: the kick round finds the object equal
		fx.status.RemoveAllExcept(traceNode, nil)
		fx.drain()
		fx.refuse(testSpaceId)
		fx.grants.Fire(t)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("an own device's change arrives before the start of a refused space: the start marks it", func(t *testing.T) {
		// given
		fx := newTraceFixture(t)
		fx.addObjects(t, testSpaceId, object("id1", noStatus), object("syncing1", isSyncing))
		fx.refuse(testSpaceId)
		fx.siblingChange("id1", "siblingHead")
		fx.drain()
		require.Equal(t, noStatus, fx.stored(t, "id1"))

		// when
		fx.start()
		fx.drain()

		// then: with what was still syncing
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, grantRequired, fx.stored(t, "syncing1"))
	})
}
