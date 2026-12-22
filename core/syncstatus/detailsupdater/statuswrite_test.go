package detailsupdater

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

func (fx *fixture) hasRecord(t *testing.T, spaceId, id string) bool {
	ids, err := fx.objectStore.SpaceIndex(spaceId).HasIds([]string{id})
	require.NoError(t, err)
	return len(ids) == 1
}

// show gives the loaded object the status, as an Apply whose index write failed leaves it.
func (h *handlerBlock) show(st stored) {
	doc := h.Doc.(*state.State)
	doc.SetDetailAndBundledRelation(bundle.RelationKeySyncStatus, domain.Int64(int64(st.status)))
	doc.SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(st.syncError)))
}

// TestStatusWrite_StoreUnderALoadedObject: the record of a loaded object must say what
// the object shows. An index write that failed under its Apply was only logged, and the
// record kept Synced while every later mark found the status on the loaded object.
func TestStatusWrite_StoreUnderALoadedObject(t *testing.T) {
	t.Run("a failed index write leaves the record Synced under a loaded GrantRequired object: the next gated round repairs the record", func(t *testing.T) {
		// given: the withheld subscription reads the store, so it does not hold the object
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(testSpaceId, mock.Anything).Maybe()
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		block.show(grantRequired)
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)

		// when
		fx.UpdateSpaceDetailsGated(testSpaceId, treesyncer.GatedRound{Number: 2, Withheld: []string{"id1"}})
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, grantRequired, block.status())
		assert.Empty(t, block.handled, "nothing new to tell the object")
	})
	t.Run("the same for a peer's change and for a local edit of the object", func(t *testing.T) {
		for name, change := range map[string]func(fx *fixture){
			"a peer's change": func(fx *fixture) { fx.ChangedByPeer("id1", testSpaceId) },
			"a local edit":    func(fx *fixture) { fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId) },
		} {
			t.Run(name, func(t *testing.T) {
				// given
				fx := newFixture(t)
				block := fx.cached(t, "id1")
				fx.addObjects(t, testSpaceId, object("id1", isSynced))
				block.show(grantRequired)
				fx.makeReady(testSpaceId)
				fx.refuse(testSpaceId)

				// when
				change(fx)
				fx.drain()

				// then
				assert.Equal(t, grantRequired, fx.stored(t, "id1"))
			})
		}
	})
	t.Run("a mark that stays on the entry of a delayed round's Synced, which is dropped: the record is repaired all the same", func(t *testing.T) {
		// given: a gated round marks the object, then a round that passed its check while
		// writable queues Synced for it
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(testSpaceId, mock.Anything).Maybe()
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		block.show(grantRequired)
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.UpdateSpaceDetailsGated(testSpaceId, treesyncer.GatedRound{Number: 2, Withheld: []string{"id1"}})

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
		assert.Equal(t, grantRequired, block.status())
	})
	t.Run("a failed index write under the first GrantRequired of a loaded object: the record has it without another mark", func(t *testing.T) {
		// given: the loaded object of the test indexes nothing
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		block.show(isSynced)
		fx.refuse(testSpaceId)

		// when: a local edit
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, block.status())
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("a failed index write under the Synced that takes GrantRequired off a loaded object: the record has it", func(t *testing.T) {
		// given
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		fx.addObjects(t, testSpaceId, object("id1", grantRequired))
		block.show(grantRequired)

		// when: the confirmation after the grant
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, block.status())
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("writable: a mark of a loaded object that shows the status writes nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		block := fx.cached(t, "id1")
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		block.show(grantRequired)
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("id1", testSpaceId)

		// when
		fx.grant(testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
}

// TestStatusWrite_ObjectPath: the worker reaches an object the way it always did. The
// record of an object the cache does not hold is written under the cache lock; anything
// else goes through DoCtx, once, and its error is the error of the write. The mocks
// expect no other call: no look that avoids a load, no second try.
func TestStatusWrite_ObjectPath(t *testing.T) {
	// held makes testSpaceId a space whose object the cache holds, or is loading; DoCtx
	// answers with the object, or with loadErr.
	held := func(t *testing.T, fx *fixture, loadErr error) *handlerBlock {
		block := newHandlerBlock("id1")
		spc := mock_clientspace.NewMockSpace(t)
		fx.spaceService.EXPECT().Get(mock.Anything, testSpaceId).Return(spc, nil).Maybe()
		fx.spaceStatusUpdater.EXPECT().Refresh(testSpaceId).Maybe()
		spc.EXPECT().DoLockedIfNotExists("id1", mock.Anything).Return(ocache.ErrExists).Once()
		spc.EXPECT().DoCtx(mock.Anything, "id1", mock.Anything).RunAndReturn(func(_ context.Context, _ string, apply func(smartblock.SmartBlock) error) error {
			if loadErr != nil {
				return loadErr
			}
			return apply(block)
		}).Once()
		return block
	}
	for _, tc := range []struct {
		name    string
		refused bool
		want    stored
	}{
		{"not enforced", false, isSyncing},
		{"refused", true, grantRequired},
	} {
		t.Run(tc.name+": the status of an object the cache holds goes through DoCtx, once", func(t *testing.T) {
			// given
			fx := newFixture(t)
			block := held(t, fx, nil)
			fx.addObjects(t, testSpaceId, object("id1", isSynced))
			if tc.refused {
				fx.refuse(testSpaceId)
			}

			// when
			fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
			fx.drain()

			// then
			assert.Equal(t, tc.want, block.status())
		})
		t.Run(tc.name+": an object whose load fails gets no record, and is not asked for again", func(t *testing.T) {
			// given: a tree a node has just delivered, whose object cannot be built
			fx := newFixture(t)
			held(t, fx, assert.AnError)
			if tc.refused {
				fx.refuse(testSpaceId)
			}

			// when
			fx.ReceivedFromNode("id1", testSpaceId)
			fx.drain()

			// then
			assert.False(t, fx.hasRecord(t, testSpaceId, "id1"))
		})
		t.Run(tc.name+": the record of an object whose load fails is left as it is", func(t *testing.T) {
			// given
			fx := newFixture(t)
			held(t, fx, assert.AnError)
			fx.addObjects(t, testSpaceId, object("id1", isSynced))
			if tc.refused {
				fx.refuse(testSpaceId)
			}

			// when
			fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
			fx.drain()

			// then
			assert.Equal(t, isSynced, fx.stored(t, "id1"))
		})
	}
	for name, layout := range map[string]model.ObjectTypeLayout{
		"a chat":       model.ObjectType_chatDerived,
		"a discussion": model.ObjectType_discussion,
	} {
		t.Run("not enforced: "+name+" that is not loaded and whose load fails: the error, no second load, and its record as it was", func(t *testing.T) {
			// given: the record says that the status goes through the object
			fx := newFixture(t)
			chat := object("chat1", isSyncing)
			chat[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(layout))
			fx.addObjects(t, testSpaceId, chat)
			spc := mock_clientspace.NewMockSpace(t)
			fx.spaceService.EXPECT().Get(mock.Anything, testSpaceId).Return(spc, nil).Maybe()
			fx.spaceStatusUpdater.EXPECT().Refresh(testSpaceId).Maybe()
			spc.EXPECT().DoLockedIfNotExists("chat1", mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
				return proc()
			}).Once()
			spc.EXPECT().DoCtx(mock.Anything, "chat1", mock.Anything).Return(assert.AnError).Once()

			// when
			fx.UpdateDetails("chat1", domain.ObjectSyncStatusSynced, testSpaceId)
			fx.drain()

			// then
			assert.Equal(t, isSyncing, fx.stored(t, "chat1"))
		})
		t.Run("not enforced: "+name+" that is not loaded is loaded for its status and told", func(t *testing.T) {
			// given
			fx := newFixture(t)
			chat := object("chat1", isSyncing)
			chat[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(layout))
			fx.addObjects(t, testSpaceId, chat)
			block := newHandlerBlock("chat1")
			block.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(layout)))
			spc := mock_clientspace.NewMockSpace(t)
			fx.spaceService.EXPECT().Get(mock.Anything, testSpaceId).Return(spc, nil).Maybe()
			fx.spaceStatusUpdater.EXPECT().Refresh(testSpaceId).Maybe()
			spc.EXPECT().DoLockedIfNotExists("chat1", mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
				return proc()
			}).Once()
			spc.EXPECT().DoCtx(mock.Anything, "chat1", mock.Anything).RunAndReturn(func(_ context.Context, _ string, apply func(smartblock.SmartBlock) error) error {
				return apply(block)
			}).Once()

			// when
			fx.UpdateDetails("chat1", domain.ObjectSyncStatusSynced, testSpaceId)
			fx.drain()

			// then
			assert.Equal(t, isSynced, block.status())
			assert.Equal(t, []domain.ObjectSyncStatus{domain.ObjectSyncStatusSynced}, block.handled)
		})
	}
}

// TestStatusWrite_NoPhantomRecord: an entry that ends up writing nothing creates no record.
func TestStatusWrite_NoPhantomRecord(t *testing.T) {
	t.Run("a mark of an ended run, taken by the worker for a reopened space that has no record of the object, creates none", func(t *testing.T) {
		// given: the stop is told while the worker is inside Get, which succeeds
		const stopping = "stoppingSpace"
		fx := newFixture(t)
		fx.spaceStatusUpdater.EXPECT().Refresh(stopping).Maybe()
		fx.makeReady(stopping)
		fx.refuse(stopping)
		fx.ChangedByPeer("id1", stopping)
		spc := mock_clientspace.NewMockSpace(t)
		spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
			return proc()
		}).Maybe()
		fx.spaceService.EXPECT().Get(mock.Anything, stopping).RunAndReturn(func(context.Context, string) (clientspace.Space, error) {
			fx.SpaceStopped(stopping)
			return spc, nil
		}).Once()

		// when
		fx.drain()

		// then
		assert.False(t, fx.hasRecord(t, stopping, "id1"))
	})
	t.Run("a Synced that is dropped while refused creates no record", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.refuse(testSpaceId)

		// when
		fx.UpdateDetails("absent1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.drain()

		// then
		assert.False(t, fx.hasRecord(t, testSpaceId, "absent1"))
	})
	t.Run("a mark that a grant overtook creates no record", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("absent1", testSpaceId)

		// when
		fx.grant(testSpaceId)
		fx.drain()

		// then
		assert.False(t, fx.hasRecord(t, testSpaceId, "absent1"))
	})
	t.Run("not enforced: a status of an object without a record creates it, as before", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)

		// when
		fx.UpdateDetails("new1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "new1"))
	})
}

// TestStatusWrite_LayoutChange: a status that says a write grant is required can always
// be taken off again, also from an object whose layout is no longer one the updater
// maintains.
func TestStatusWrite_LayoutChange(t *testing.T) {
	asTag := func(obj map[domain.RelationKey]domain.Value) {
		obj[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(model.ObjectType_tag))
	}
	t.Run("an object marked while refused becomes a tag: the first round after the grant takes the status off", func(t *testing.T) {
		// given: the round confirms it like every withheld object that equals the node's
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		tag := object("tag1", grantRequired)
		asTag(tag)
		fx.addObjects(t, testSpaceId, tag, object("page1", grantRequired))
		fx.makeReady(testSpaceId)

		// when
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, noStatus, fx.stored(t, "tag1"))
		assert.Equal(t, isSynced, fx.stored(t, "page1"))
	})
	t.Run("the same for a loaded object", func(t *testing.T) {
		// given
		fx := newFixture(t)
		block := fx.cached(t, "tag1")
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(testSpaceId, mock.Anything).Maybe()
		block.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_tag)))
		block.show(grantRequired)
		tag := object("tag1", grantRequired)
		asTag(tag)
		fx.addObjects(t, testSpaceId, tag)
		fx.makeReady(testSpaceId)

		// when
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		fx.drain()

		// then: off the object and off its record, which the object of the test does
		// not index itself
		assert.Equal(t, noStatus, block.status())
		assert.Equal(t, noStatus, fx.stored(t, "tag1"))
	})
	t.Run("a tag marked before its layout was known loses the status at the next write, also while refused", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		tag := object("tag1", grantRequired)
		asTag(tag)
		fx.addObjects(t, testSpaceId, tag)
		fx.refuse(testSpaceId)

		// when
		fx.UpdateDetails("tag1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, noStatus, fx.stored(t, "tag1"))
	})
	t.Run("a tag with another status keeps it", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		tag := object("tag1", isSynced)
		asTag(tag)
		fx.addObjects(t, testSpaceId, tag)

		// when
		fx.UpdateDetails("tag1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "tag1"))
	})
}

// TestStatusWrite_Deleted: a deleted object never gets the status of a refused space.
func TestStatusWrite_Deleted(t *testing.T) {
	deleted := func(id string, st stored) map[domain.RelationKey]domain.Value {
		obj := map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:        domain.String(id),
			bundle.RelationKeySpaceId:   domain.String(testSpaceId),
			bundle.RelationKeyIsDeleted: domain.Bool(true),
		}
		if st.has {
			obj[bundle.RelationKeySyncStatus] = domain.Int64(int64(st.status))
			obj[bundle.RelationKeySyncError] = domain.Int64(int64(st.syncError))
		}
		return obj
	}
	for name, change := range map[string]func(fx *fixture){
		"a gated round that lists it withheld": func(fx *fixture) {
			fx.UpdateSpaceDetailsGated(testSpaceId, treesyncer.GatedRound{Number: 1, Withheld: []string{"deleted1"}})
		},
		"a peer's change": func(fx *fixture) { fx.ChangedByPeer("deleted1", testSpaceId) },
		"a local change":  func(fx *fixture) { fx.UpdateDetails("deleted1", domain.ObjectSyncStatusSyncing, testSpaceId) },
	} {
		t.Run("refused: "+name+" leaves a deleted object as it is", func(t *testing.T) {
			// given: a tombstone has no layout, which reads as a page
			fx := newFixture(t)
			fx.uncached(t, testSpaceId, nil)
			fx.addObjects(t, testSpaceId, deleted("deleted1", isSynced))
			fx.makeReady(testSpaceId)
			fx.refuse(testSpaceId)

			// when
			change(fx)
			fx.drain()

			// then
			assert.Equal(t, isSynced, fx.stored(t, "deleted1"))
		})
	}
	t.Run("not enforced: a deleted object gets a status as before", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, deleted("deleted1", isSynced))

		// when
		fx.UpdateDetails("deleted1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "deleted1"))
	})
}

var _ smartblock.SmartBlock = (*handlerBlock)(nil)
