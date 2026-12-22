package detailsupdater

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

// stored is the sync status an object has in the store.
type stored struct {
	has       bool
	status    domain.ObjectSyncStatus
	syncError domain.SyncError
}

var (
	noStatus      = stored{}
	isSynced      = stored{has: true, status: domain.ObjectSyncStatusSynced}
	isSyncing     = stored{has: true, status: domain.ObjectSyncStatusSyncing}
	grantRequired = stored{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorGrantRequired}
	isOversized   = stored{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorOversized}
)

// object is a page of spaceId with the stored status st.
func object(id string, st stored) objectstore.TestObject {
	obj := objectstore.TestObject{
		bundle.RelationKeyId:             domain.String(id),
		bundle.RelationKeySpaceId:        domain.String(testSpaceId),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
	}
	if st.has {
		obj[bundle.RelationKeySyncStatus] = domain.Int64(int64(st.status))
		obj[bundle.RelationKeySyncError] = domain.Int64(int64(st.syncError))
	}
	return obj
}

func (fx *fixture) addObjects(t *testing.T, spaceId string, objects ...objectstore.TestObject) {
	fx.subscriptionService.StoreFixture.AddObjects(t, spaceId, objects)
}

func (fx *fixture) storedIn(t *testing.T, spaceId, id string) stored {
	details, err := fx.objectStore.SpaceIndex(spaceId).GetDetails(id)
	require.NoError(t, err)
	if !details.Has(bundle.RelationKeySyncStatus) {
		return noStatus
	}
	return stored{
		has:       true,
		status:    domain.ObjectSyncStatus(details.GetInt64(bundle.RelationKeySyncStatus)),
		syncError: domain.SyncError(details.GetInt64(bundle.RelationKeySyncError)),
	}
}

func (fx *fixture) stored(t *testing.T, id string) stored {
	return fx.storedIn(t, testSpaceId, id)
}

func (fx *fixture) refuse(spaceId string) {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)
}

func (fx *fixture) grant(spaceId string) {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, true)
}

// uncached makes spaceId a space none of whose objects is in the cache: the worker writes
// every status to the store. before, if set, runs where the worker holds the object.
func (fx *fixture) uncached(t *testing.T, spaceId string, before func(objectId string)) {
	spc := mock_clientspace.NewMockSpace(t)
	fx.spaceService.EXPECT().Get(mock.Anything, spaceId).Return(spc, nil).Maybe()
	spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).RunAndReturn(func(objectId string, proc func() error) error {
		if before != nil {
			before(objectId)
		}
		return proc()
	}).Maybe()
	fx.spaceStatusUpdater.EXPECT().Refresh(spaceId).Maybe()
	fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(spaceId, mock.Anything).Maybe()
}

// makeReady marks the space as one a job has resolved.
func (fx *fixture) makeReady(spaceId string) {
	fx.lock.Lock()
	defer fx.lock.Unlock()
	fx.ready[spaceId] = struct{}{}
}

// pendingKeys returns the keys the worker would get now.
func (fx *fixture) pendingKeys() []string {
	fx.lock.Lock()
	defer fx.lock.Unlock()
	var keys []string
	for id := range fx.entries {
		keys = append(keys, id)
	}
	for spaceId, job := range fx.jobs {
		if job.queued {
			keys = append(keys, spaceJobKeyPrefix+spaceId)
		}
	}
	slices.Sort(keys)
	return keys
}

// drain does the worker's job on the test goroutine until nothing is queued. It takes
// the keys from the queue itself, as the worker does: work that is kept without its key
// in the queue is not done here either.
func (fx *fixture) drain() {
	for fx.batcher.Len() > 0 {
		keys, err := fx.batcher.Wait(context.Background())
		if err != nil {
			return
		}
		for _, key := range keys {
			fx.process(key)
		}
	}
}

// step does one batch of the worker on the test goroutine: the keys the queue holds now.
func (fx *fixture) step() {
	if fx.batcher.Len() == 0 {
		return
	}
	keys, err := fx.batcher.Wait(context.Background())
	if err != nil {
		return
	}
	for _, key := range keys {
		fx.process(key)
	}
}

// handlerBlock is a cached object that records the status updates it is told of.
type handlerBlock struct {
	*smarttest.SmartTest
	handled []domain.ObjectSyncStatus
}

type headsTree struct{ objecttree.ObjectTree }

func (headsTree) Heads() []string { return []string{"head1"} }

func (h *handlerBlock) HandleSyncStatusUpdate(_ []string, status domain.ObjectSyncStatus, _ domain.SyncError) {
	h.handled = append(h.handled, status)
}

func (h *handlerBlock) status() stored {
	details := h.Doc.LocalDetails()
	if !details.Has(bundle.RelationKeySyncStatus) {
		return noStatus
	}
	return stored{
		has:       true,
		status:    domain.ObjectSyncStatus(details.GetInt64(bundle.RelationKeySyncStatus)),
		syncError: domain.SyncError(details.GetInt64(bundle.RelationKeySyncError)),
	}
}

// newHandlerBlock is a page of testSpaceId as the object cache holds it.
func newHandlerBlock(id string) *handlerBlock {
	sb := smarttest.New(id)
	sb.SetSpaceId(testSpaceId)
	sb.SetTree(headsTree{})
	st := sb.Doc.(*state.State)
	st.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_basic)))
	return &handlerBlock{SmartTest: sb}
}

// cached makes testSpaceId a space whose object id is in the cache, and returns the object.
func (fx *fixture) cached(t *testing.T, id string) *handlerBlock {
	block := newHandlerBlock(id)
	spc := mock_clientspace.NewMockSpace(t)
	fx.spaceService.EXPECT().Get(mock.Anything, testSpaceId).Return(spc, nil).Maybe()
	spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).Return(ocache.ErrExists).Maybe()
	spc.EXPECT().DoCtx(mock.Anything, id, mock.Anything).RunAndReturn(func(_ context.Context, _ string, apply func(smartblock.SmartBlock) error) error {
		return apply(block)
	}).Maybe()
	fx.spaceStatusUpdater.EXPECT().Refresh(testSpaceId).Maybe()
	return block
}

func TestWithheld_LocalChange(t *testing.T) {
	t.Run("refused: a Syncing entry is written Error/GrantRequired", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(testSpaceId)

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("refused: a Syncing entry of a cached object is written Error/GrantRequired", func(t *testing.T) {
		// given
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		fx.refuse(testSpaceId)

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, block.status())
		assert.Equal(t, []domain.ObjectSyncStatus{domain.ObjectSyncStatusError}, block.handled)
	})
	t.Run("writable: Syncing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "id1"))
	})
	t.Run("refused in another space only: Syncing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse("otherSpace")
		fx.grants.SetWritable(authproto.Permission_FileWrite, testSpaceId, false)

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "id1"))
	})
	t.Run("an edit queued as Syncing when the refusal arrives ends Error/GrantRequired", func(t *testing.T) {
		// given: the worker has not run when the space turns refused
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)

		// when
		fx.refuse(testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("UpdateDetails with Error is written as given", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(testSpaceId)
		want := stored{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNull}

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusError, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, want, fx.stored(t, "id1"))
	})
}

func TestWithheld_NoSyncedWhileRefused(t *testing.T) {
	for _, tc := range []struct {
		name          string
		queuedRefused bool
	}{
		{name: "an entry queued while writable", queuedRefused: false},
		{name: "an entry queued while refused", queuedRefused: true},
	} {
		t.Run("refused: a Synced entry is dropped and HandleSyncStatusUpdate is not called: "+tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t)
			block := fx.cached(t, "id1")
			if tc.queuedRefused {
				fx.refuse(testSpaceId)
			}
			fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
			fx.refuse(testSpaceId)

			// when
			fx.drain()

			// then
			assert.Equal(t, noStatus, block.status())
			assert.Empty(t, block.handled)
		})
		t.Run("refused: a Synced entry of an object that is not cached is dropped: "+tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t)
			fx.uncached(t, testSpaceId, nil)
			fx.addObjects(t, testSpaceId, object("id1", isSyncing), object("id2", noStatus))
			if tc.queuedRefused {
				fx.refuse(testSpaceId)
			}
			fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
			fx.UpdateDetails("id2", domain.ObjectSyncStatusSynced, testSpaceId)
			fx.refuse(testSpaceId)

			// when
			fx.drain()

			// then
			assert.Equal(t, isSyncing, fx.stored(t, "id1"))
			assert.Equal(t, noStatus, fx.stored(t, "id2"))
		})
	}
	t.Run("writable: a Synced entry is written and the object is told", func(t *testing.T) {
		// given
		fx := newFixture(t)
		block := fx.cached(t, "id1")

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, block.status())
		assert.Equal(t, []domain.ObjectSyncStatus{domain.ObjectSyncStatusSynced}, block.handled)
	})
	t.Run("a GrantRequired object stays GrantRequired after a node's Synced and after a writable round's Synced applied after the flip", func(t *testing.T) {
		// given: a writable round finds the objects equal and queues Synced for them
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", grantRequired), object("id2", grantRequired), object("id3", grantRequired))
		fx.makeReady(testSpaceId)
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		require.Equal(t, []string{"id1", "id2", "id3"}, fx.pendingKeys())

		// when: the refusal comes before the worker; a node's Synced replaces the entry
		// of one object, a node's delivery that of another, the round's stays for the third
		fx.refuse(testSpaceId)
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.ReceivedFromNode("id2", testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, grantRequired, fx.stored(t, "id2"))
		assert.Equal(t, grantRequired, fx.stored(t, "id3"))
	})
}

func TestWithheld_GatedRound(t *testing.T) {
	t.Run("Withheld become GrantRequired; Existing and the other tracked ids are untouched; a Synced object being read stays Synced", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId,
			object("withheld1", isSynced),
			object("existing1", isSynced),
			object("tracked1", isSyncing),
			object("other1", isSynced),
		)
		fx.refuse(testSpaceId)
		fx.makeReady(testSpaceId)
		round := treesyncer.GatedRound{Number: 1, Existing: []string{"existing1"}, Missing: []string{"missing1"}, Withheld: []string{"withheld1"}}

		// when
		fx.UpdateSpaceDetailsGated(testSpaceId, round)
		queued := fx.pendingKeys()
		fx.drain()

		// then
		assert.Equal(t, []string{"withheld1"}, queued)
		assert.Equal(t, grantRequired, fx.stored(t, "withheld1"))
		assert.Equal(t, isSynced, fx.stored(t, "existing1"))
		assert.Equal(t, isSyncing, fx.stored(t, "tracked1"))
		assert.Equal(t, isSynced, fx.stored(t, "other1"))
	})
	t.Run("a Withheld object already GrantRequired is not queued again", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("withheld1", grantRequired), object("withheld2", isSynced))
		fx.refuse(testSpaceId)
		fx.makeReady(testSpaceId)
		round := treesyncer.GatedRound{Number: 1, Withheld: []string{"withheld1", "withheld2"}}

		// when
		fx.UpdateSpaceDetailsGated(testSpaceId, round)

		// then
		assert.Equal(t, []string{"withheld2"}, fx.pendingKeys())
	})
	t.Run("UpdateMissingIds and Refresh as UpdateSpaceDetails", func(t *testing.T) {
		// given: nothing to mark
		fx := newFixture(t)
		fx.addObjects(t, testSpaceId, object("withheld1", grantRequired))
		fx.refuse(testSpaceId)
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(testSpaceId, []string{"missing1"}).Once()
		fx.spaceStatusUpdater.EXPECT().Refresh(testSpaceId).Once()
		round := treesyncer.GatedRound{Number: 1, Existing: []string{"existing1"}, Missing: []string{"missing1"}, Withheld: []string{"withheld1"}}

		// when
		fx.UpdateSpaceDetailsGated(testSpaceId, round)

		// then
		assert.Empty(t, fx.pendingKeys())
	})
	t.Run("a round that marks an object leaves the refresh to the worker", func(t *testing.T) {
		// given: no Refresh is expected from the call itself
		fx := newFixture(t)
		fx.addObjects(t, testSpaceId, object("withheld1", isSynced))
		fx.refuse(testSpaceId)
		fx.makeReady(testSpaceId)
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(testSpaceId, []string{"missing1"}).Once()
		round := treesyncer.GatedRound{Number: 1, Missing: []string{"missing1"}, Withheld: []string{"withheld1"}}

		// when
		fx.UpdateSpaceDetailsGated(testSpaceId, round)

		// then
		assert.Equal(t, []string{"withheld1"}, fx.pendingKeys())
	})
	t.Run("refused: an edit's queued GrantRequired is lost at a stop and the object is still Synced after the restart; the first gated round lists it Withheld and it ends Error/GrantRequired", func(t *testing.T) {
		// given: the edit is queued, and the app stops before the worker writes it
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(testSpaceId)
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.lock.Lock()
		clear(fx.entries)
		fx.lock.Unlock()
		require.Equal(t, isSynced, fx.stored(t, "id1"))

		// when: the first compared round after the start
		fx.UpdateSpaceDetailsGated(testSpaceId, treesyncer.GatedRound{Number: 1, Withheld: []string{"id1"}})
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
}

func TestWithheld_RecoveryAfterTheGrant(t *testing.T) {
	t.Run("SyncAll turns a GrantRequired object that still differs Syncing and an equal one Synced, an archived one included", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		archived := object("archived1", grantRequired)
		archived[bundle.RelationKeyIsArchived] = domain.Bool(true)
		fx.addObjects(t, testSpaceId, object("differs1", grantRequired), object("equal1", grantRequired), archived, object("synced1", isSynced))

		// when: the first round after the grant
		fx.UpdateSpaceDetails([]string{"differs1"}, nil, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "differs1"))
		assert.Equal(t, isSynced, fx.stored(t, "equal1"))
		assert.Equal(t, isSynced, fx.stored(t, "archived1"))
		assert.Equal(t, isSynced, fx.stored(t, "synced1"))
	})
	t.Run("an entry queued while refused and applied after the grant is Syncing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(testSpaceId)
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)

		// when
		fx.grant(testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "id1"))
	})
	t.Run("the node's confirmation after the push writes Synced", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", grantRequired))

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
}

func TestWithheld_Sweep(t *testing.T) {
	t.Run("stored Syncing becomes GrantRequired; Synced and Oversized are untouched", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		deleted := object("deleted1", isSyncing)
		deleted[bundle.RelationKeyIsDeleted] = domain.Bool(true)
		fx.addObjects(t, testSpaceId, object("syncing1", isSyncing), object("synced1", isSynced), object("oversized1", isOversized), object("none1", noStatus), deleted)
		fx.refuse(testSpaceId)

		// when
		fx.SweepSpace(testSpaceId, nil)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "syncing1"))
		assert.Equal(t, isSynced, fx.stored(t, "synced1"))
		assert.Equal(t, isOversized, fx.stored(t, "oversized1"))
		assert.Equal(t, noStatus, fx.stored(t, "none1"))
		assert.Equal(t, isSyncing, fx.stored(t, "deleted1"))
	})
	t.Run("an archived Syncing object is swept", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		archived := object("archived1", isSyncing)
		archived[bundle.RelationKeyIsArchived] = domain.Bool(true)
		fx.addObjects(t, testSpaceId, archived)
		fx.refuse(testSpaceId)

		// when
		fx.SweepSpace(testSpaceId, nil)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "archived1"))
	})
	t.Run("the arrived objects become GrantRequired, whatever they had", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("arrived1", isSynced), object("arrived2", noStatus), object("synced1", isSynced))
		fx.refuse(testSpaceId)

		// when
		fx.SweepSpace(testSpaceId, []string{"arrived1", "arrived2"})
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "arrived1"))
		assert.Equal(t, grantRequired, fx.stored(t, "arrived2"))
		assert.Equal(t, isSynced, fx.stored(t, "synced1"))
	})
	t.Run("sweep of a writable space writes nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("syncing1", isSyncing))

		// when
		fx.SweepSpace(testSpaceId, nil)
		fx.process(spaceJobKeyPrefix + testSpaceId)

		// then
		assert.Empty(t, fx.pendingKeys())
		assert.Equal(t, isSyncing, fx.stored(t, "syncing1"))
	})
	t.Run("the start of a refused space alone sweeps nothing", func(t *testing.T) {
		// given: the sweep is asked for by its own call
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("syncing1", isSyncing))
		fx.refuse(testSpaceId)

		// when
		fx.SpaceStarted(testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "syncing1"))
	})
	t.Run("requests merge their work, each object once", func(t *testing.T) {
		// given
		job := &spaceJob{}
		want := &spaceJob{sweep: true, changed: map[string]struct{}{"id1": {}, "id2": {}, "id3": {}}}

		// when
		job.merge(false, []string{"id1", "id2"})
		job.merge(true, []string{"id2", "id3"})
		job.merge(false, nil)

		// then
		assert.Equal(t, want, job)
	})
	t.Run("two spaces request a sweep before the worker runs: both are swept", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.uncached(t, "space2", nil)
		other := object("syncing2", isSyncing)
		other[bundle.RelationKeySpaceId] = domain.String("space2")
		fx.addObjects(t, testSpaceId, object("syncing1", isSyncing))
		fx.addObjects(t, "space2", other)
		fx.refuse(testSpaceId)
		fx.refuse("space2")

		// when
		fx.SweepSpace(testSpaceId, nil)
		fx.SweepSpace("space2", nil)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "syncing1"))
		assert.Equal(t, grantRequired, fx.storedIn(t, "space2", "syncing2"))
	})
	t.Run("two requests for one space give one query", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("syncing1", isSyncing))
		fx.refuse(testSpaceId)
		queries := 0
		query := fx.querySyncing
		fx.querySyncing = func(spaceId string) ([]string, error) {
			queries++
			return query(spaceId)
		}

		// when
		fx.SweepSpace(testSpaceId, []string{"arrived1"})
		fx.SpaceStarted(testSpaceId)
		fx.SweepSpace(testSpaceId, []string{"arrived1", "arrived2"})
		queued := fx.pendingKeys()
		queueLen := fx.batcher.Len()
		fx.process(spaceJobKeyPrefix + testSpaceId)

		// then: one job, with the work of every request
		assert.Equal(t, []string{spaceJobKeyPrefix + testSpaceId}, queued)
		assert.Equal(t, 1, queueLen)
		assert.Equal(t, 1, queries)
		assert.Equal(t, []string{"arrived1", "arrived2", "syncing1"}, fx.pendingKeys())
	})
	t.Run("a job marks its space ready, and a stopped space is forgotten", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		isReady := func() bool {
			fx.lock.Lock()
			defer fx.lock.Unlock()
			_, ready := fx.ready[testSpaceId]
			return ready
		}

		// when
		fx.SpaceStarted(testSpaceId)
		before := isReady()
		fx.drain()
		after := isReady()
		fx.SweepSpace(testSpaceId, []string{"arrived1"})
		fx.SpaceStopped(testSpaceId)

		// then
		assert.False(t, before)
		assert.True(t, after)
		assert.False(t, isReady())
		assert.Empty(t, fx.pendingKeys())
		// the key that is still in the queue finds no job
		fx.process(spaceJobKeyPrefix + testSpaceId)
		assert.Empty(t, fx.pendingKeys())
	})
}

func TestWithheld_BoundedWait(t *testing.T) {
	shortWaits := func(t *testing.T) {
		setJobWaits(t, 30*time.Millisecond, 60*time.Millisecond)
	}
	const stuckSpace = "stuckSpace"
	// stuck makes stuckSpace a space whose load ends only when loaded is set
	stuck := func(t *testing.T, fx *fixture) (loaded *atomic.Bool, attempts *atomic.Int32) {
		loaded, attempts = &atomic.Bool{}, &atomic.Int32{}
		spc := mock_clientspace.NewMockSpace(t)
		spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
			return proc()
		}).Maybe()
		fx.spaceService.EXPECT().Get(mock.Anything, stuckSpace).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			attempts.Add(1)
			if loaded.Load() {
				return spc, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}).Maybe()
		fx.spaceStatusUpdater.EXPECT().Refresh(stuckSpace).Maybe()
		return loaded, attempts
	}
	stuckObject := func(id string, st stored) objectstore.TestObject {
		obj := object(id, st)
		obj[bundle.RelationKeySpaceId] = domain.String(stuckSpace)
		return obj
	}

	t.Run("a space whose load never finishes, with a sweep and flushed arrivals pending: the job times out and is queued again with its work, and a second space's statuses keep updating", func(t *testing.T) {
		// given
		shortWaits(t)
		fx := newUpdateDetailsFixture(t)
		_, attempts := stuck(t, fx)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, stuckSpace, stuckObject("syncing1", isSyncing), stuckObject("arrived1", isSynced))
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(stuckSpace)

		// when
		fx.SweepSpace(stuckSpace, []string{"arrived1"})
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)

		// then: the other space is written while the job waits and comes back
		require.Eventually(t, func() bool { return fx.stored(t, "id1") == isSyncing }, 5*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool { return attempts.Load() >= 3 }, 5*time.Second, 5*time.Millisecond)
		// between two attempts the job waits in the map, with its work
		var kept spaceJob
		require.Eventually(t, func() bool {
			fx.lock.Lock()
			defer fx.lock.Unlock()
			job := fx.jobs[stuckSpace]
			if job == nil {
				return false
			}
			kept = spaceJob{sweep: job.sweep, changed: maps.Clone(job.changed)}
			return true
		}, 5*time.Second, time.Millisecond)
		assert.Equal(t, spaceJob{sweep: true, changed: map[string]struct{}{"arrived1": {}}}, kept)
		assert.Equal(t, isSyncing, fx.storedIn(t, stuckSpace, "syncing1"))
		assert.Equal(t, isSynced, fx.storedIn(t, stuckSpace, "arrived1"))
	})
	t.Run("an own device's change that comes after the start of a space whose load never finishes waits in the job, and a second space's statuses keep updating", func(t *testing.T) {
		// given
		shortWaits(t)
		fx := newUpdateDetailsFixture(t)
		loaded, attempts := stuck(t, fx)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, stuckSpace, stuckObject("arrived1", isSynced))
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(stuckSpace)
		fx.SpaceStarted(stuckSpace)

		// when
		fx.ChangedByPeer("arrived1", stuckSpace)
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)

		// then: the other space is written, the change is kept by the job and never an
		// entry of its own
		require.Eventually(t, func() bool { return fx.stored(t, "id1") == isSyncing }, 2*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool { return attempts.Load() >= 2 }, 5*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool {
			fx.lock.Lock()
			defer fx.lock.Unlock()
			job := fx.jobs[stuckSpace]
			_, direct := fx.entries["arrived1"]
			return job != nil && maps.Equal(job.changed, map[string]struct{}{"arrived1": {}}) && !direct
		}, 5*time.Second, time.Millisecond)

		// and once the load finishes it is written
		loaded.Store(true)
		require.Eventually(t, func() bool { return fx.storedIn(t, stuckSpace, "arrived1") == grantRequired }, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("a writable round that finds a withheld object equal before the space is ready: the confirmation waits in the job, and a second space's statuses keep updating", func(t *testing.T) {
		// given: a space that starts again with an archived object the node has by now;
		// no subscription of syncing objects holds it, so on develop the round queues nothing
		shortWaits(t)
		fx := newUpdateDetailsFixture(t)
		loaded, attempts := stuck(t, fx)
		fx.uncached(t, testSpaceId, nil)
		equal := stuckObject("equal1", grantRequired)
		equal[bundle.RelationKeyIsArchived] = domain.Bool(true)
		fx.addObjects(t, stuckSpace, equal)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(stuckSpace, mock.Anything).Maybe()

		// when
		fx.UpdateSpaceDetails(nil, nil, stuckSpace)
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)

		// then: the other space is written; the confirmation is kept by the job and
		// never an entry of its own
		require.Eventually(t, func() bool { return fx.stored(t, "id1") == isSyncing }, 2*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool { return attempts.Load() >= 2 }, 5*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool {
			fx.lock.Lock()
			defer fx.lock.Unlock()
			job := fx.jobs[stuckSpace]
			_, direct := fx.entries["equal1"]
			return job != nil && maps.Equal(job.confirmed, map[string]struct{}{"equal1": {}}) && !direct
		}, 5*time.Second, time.Millisecond)
		assert.Equal(t, grantRequired, fx.storedIn(t, stuckSpace, "equal1"))

		// and once the load finishes it is written
		loaded.Store(true)
		require.Eventually(t, func() bool { return fx.storedIn(t, stuckSpace, "equal1") == isSynced }, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("once the load finishes, the sweep runs and the arrivals are written", func(t *testing.T) {
		// given
		shortWaits(t)
		fx := newUpdateDetailsFixture(t)
		loaded, attempts := stuck(t, fx)
		fx.addObjects(t, stuckSpace, stuckObject("syncing1", isSyncing), stuckObject("arrived1", isSynced))
		fx.refuse(stuckSpace)
		fx.SweepSpace(stuckSpace, []string{"arrived1"})
		require.Eventually(t, func() bool { return attempts.Load() >= 2 }, 5*time.Second, 5*time.Millisecond)

		// when
		loaded.Store(true)

		// then
		require.Eventually(t, func() bool {
			return fx.storedIn(t, stuckSpace, "syncing1") == grantRequired && fx.storedIn(t, stuckSpace, "arrived1") == grantRequired
		}, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("a request that comes while the job waits for its retry runs it at once", func(t *testing.T) {
		// given: the retry is far away
		setJobWaits(t, 30*time.Millisecond, time.Hour)
		fx := newUpdateDetailsFixture(t)
		loaded, attempts := stuck(t, fx)
		fx.addObjects(t, stuckSpace, stuckObject("arrived1", isSynced), stuckObject("arrived2", isSynced))
		fx.refuse(stuckSpace)
		fx.SweepSpace(stuckSpace, []string{"arrived1"})
		// the first attempt is over and the job waits for its retry, out of the queue
		require.Eventually(t, func() bool {
			fx.lock.Lock()
			defer fx.lock.Unlock()
			job := fx.jobs[stuckSpace]
			return attempts.Load() == 1 && job != nil && !job.queued
		}, 5*time.Second, time.Millisecond)

		// when
		loaded.Store(true)
		fx.SweepSpace(stuckSpace, []string{"arrived2"})

		// then: the work of both requests is done
		require.Eventually(t, func() bool {
			return fx.storedIn(t, stuckSpace, "arrived1") == grantRequired && fx.storedIn(t, stuckSpace, "arrived2") == grantRequired
		}, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("the job of a removed space is dropped", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.spaceService.EXPECT().Get(mock.Anything, testSpaceId).Return(nil, space.ErrSpaceDeleted).Once()
		fx.refuse(testSpaceId)

		// when
		fx.SweepSpace(testSpaceId, []string{"arrived1"})
		fx.drain()

		// then
		fx.lock.Lock()
		defer fx.lock.Unlock()
		assert.Empty(t, fx.jobs)
	})
}

func TestWithheld_FilePair(t *testing.T) {
	for _, creator := range []struct {
		name string
		id   string
	}{
		{name: "the creator", id: testParticipantId},
		{name: "another member", id: domain.NewParticipantId(testSpaceId, "account2")},
	} {
		for _, backup := range []filesyncstatus.Status{filesyncstatus.Queued, filesyncstatus.Limited, filesyncstatus.Unknown, filesyncstatus.Syncing, filesyncstatus.Synced} {
			t.Run("a file object whose status is GrantRequired by rule 1 is Error/GrantRequired: "+creator.name+", fileBackupStatus "+strconv.Itoa(int(backup)), func(t *testing.T) {
				// given
				fx := newFixture(t)
				fx.uncached(t, testSpaceId, nil)
				file := object("file1", isSynced)
				file[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(model.ObjectType_file))
				file[bundle.RelationKeyFileBackupStatus] = domain.Int64(int64(backup))
				file[bundle.RelationKeyCreator] = domain.String(creator.id)
				fx.addObjects(t, testSpaceId, file)
				fx.refuse(testSpaceId)

				// when
				fx.UpdateDetails("file1", domain.ObjectSyncStatusSyncing, testSpaceId)
				fx.drain()

				// then: the pair is whole
				assert.Equal(t, grantRequired, fx.stored(t, "file1"))
			})
		}
	}
	for _, tc := range []struct {
		backup filesyncstatus.Status
		want   stored
	}{
		{backup: filesyncstatus.Queued, want: stored{has: true, status: domain.ObjectSyncStatusQueued}},
		{backup: filesyncstatus.Unknown, want: stored{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNetworkError}},
	} {
		t.Run("writable: the creator sees the status of the upload, fileBackupStatus "+strconv.Itoa(int(tc.backup)), func(t *testing.T) {
			// given
			fx := newFixture(t)
			fx.uncached(t, testSpaceId, nil)
			file := object("file1", isSynced)
			file[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(model.ObjectType_file))
			file[bundle.RelationKeyFileBackupStatus] = domain.Int64(int64(tc.backup))
			file[bundle.RelationKeyCreator] = domain.String(testParticipantId)
			fx.addObjects(t, testSpaceId, file)

			// when
			fx.UpdateDetails("file1", domain.ObjectSyncStatusSynced, testSpaceId)
			fx.drain()

			// then
			assert.Equal(t, tc.want, fx.stored(t, "file1"))
		})
	}
	t.Run("a withheld file object stays in the withheld subscription", func(t *testing.T) {
		// given: a status of the upload that the file mapping would turn into another error
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		file := object("file1", isSynced)
		file[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(model.ObjectType_file))
		file[bundle.RelationKeyFileBackupStatus] = domain.Int64(int64(filesyncstatus.Limited))
		file[bundle.RelationKeyCreator] = domain.String(testParticipantId)
		fx.addObjects(t, testSpaceId, file)
		fx.refuse(testSpaceId)
		sub, err := fx.syncSubscriptions.GetSubscription(testSpaceId)
		require.NoError(t, err)

		// when
		fx.UpdateDetails("file1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		require.Eventually(t, func() bool { return slices.Contains(sub.WithheldIds(), "file1") }, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("writable: the file mapping is as before", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		file := object("file1", isSynced)
		file[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(model.ObjectType_file))
		file[bundle.RelationKeyFileBackupStatus] = domain.Int64(int64(filesyncstatus.Limited))
		fx.addObjects(t, testSpaceId, file)

		// when
		fx.UpdateDetails("file1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isOversized, fx.stored(t, "file1"))
	})
}

func TestWithheld_ReceivedFromNode(t *testing.T) {
	t.Run("refused: a tree first received from the node is Synced over its absent status", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", noStatus))
		fx.refuse(testSpaceId)

		// when
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("refused: a cached object first received from the node is Synced and is told", func(t *testing.T) {
		// given
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		fx.refuse(testSpaceId)

		// when
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, block.status())
		assert.Equal(t, []domain.ObjectSyncStatus{domain.ObjectSyncStatusSynced}, block.handled)
	})
	t.Run("refused: an object with a stored status keeps it", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", grantRequired), object("id2", isSyncing), object("id3", isOversized))
		fx.refuse(testSpaceId)

		// when
		for _, id := range []string{"id1", "id2", "id3"} {
			fx.ReceivedFromNode(id, testSpaceId)
		}
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, isSyncing, fx.stored(t, "id2"))
		assert.Equal(t, isOversized, fx.stored(t, "id3"))
	})
	t.Run("refused: a cached object with a stored status keeps it and is not told", func(t *testing.T) {
		// given
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		block.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncStatus, domain.Int64(int64(domain.ObjectSyncStatusSyncing)))
		block.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(domain.SyncErrorNull)))
		fx.refuse(testSpaceId)

		// when
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, block.status())
		assert.Empty(t, block.handled)
	})
	t.Run("writable: a tree received from the node is Synced, over any status", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", noStatus), object("id2", isSyncing))

		// when
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.ReceivedFromNode("id2", testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
		assert.Equal(t, isSynced, fx.stored(t, "id2"))
	})
	t.Run("it stays Synced after the grant", func(t *testing.T) {
		// given: received while refused
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", noStatus))
		fx.refuse(testSpaceId)
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.drain()

		// when: the first round after the grant finds it equal
		fx.grant(testSpaceId)
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("an edit queued while the worker holds the ObjectReceive entry: the object ends Error/GrantRequired, never Synced first", func(t *testing.T) {
		// given: the edit is queued after the worker took the entry and before it decides
		fx := newFixture(t)
		var (
			mu      sync.Mutex
			edited  bool
			written []stored
		)
		fx.uncached(t, testSpaceId, func(objectId string) {
			mu.Lock()
			defer mu.Unlock()
			if !edited {
				edited = true
				fx.UpdateDetails(objectId, domain.ObjectSyncStatusSyncing, testSpaceId)
			}
		})
		fx.addObjects(t, testSpaceId, object("id1", noStatus))
		fx.refuse(testSpaceId)
		fx.ReceivedFromNode("id1", testSpaceId)

		// when: the worker takes the delivery from its queue, so that the key of the
		// edit that comes meanwhile is one the edit itself has to queue
		fx.step()
		written = append(written, fx.stored(t, "id1"))
		fx.drain()
		written = append(written, fx.stored(t, "id1"))

		// then
		assert.Equal(t, []stored{noStatus, grantRequired}, written)
	})
}
