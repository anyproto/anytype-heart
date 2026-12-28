package sourceimpl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-store/v2/anyenc"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/storestate"
)

// failingMetaDB fails the writes to the meta collection with metaErr while it is set.
// StoreStateTx.Commit writes there before it commits the database transaction.
type failingMetaDB struct {
	anystore.DB
	metaErr error
}

func (d *failingMetaDB) Collection(ctx context.Context, name string, opts ...anystore.CollectionOptions) (anystore.Collection, error) {
	coll, err := d.DB.Collection(ctx, name, opts...)
	if err != nil || name != storestate.CollMeta {
		return coll, err
	}
	return &failingMetaColl{Collection: coll, db: d}, nil
}

type failingMetaColl struct {
	anystore.Collection
	db *failingMetaDB
}

func (c *failingMetaColl) UpsertOne(ctx context.Context, doc *anyenc.Value) error {
	if c.db.metaErr != nil {
		return c.db.metaErr
	}
	return c.Collection.UpsertOne(ctx, doc)
}

type storeUpdateFx struct {
	*storeFx
	store     *store
	failingDB *failingMetaDB
	updates   int
}

func newStoreUpdateFx(t *testing.T) *storeUpdateFx {
	storeFx := newRealTreeStoreFx(t)
	failingDB := &failingMetaDB{DB: storeFx.db}
	state, err := storestate.New(ctx, "source_test", failingDB, storestate.DefaultHandler{Name: "default"})
	require.NoError(t, err)
	storeFx.state = state
	storeFx.realTree.SetDeferredUpdater(true)

	fx := &storeUpdateFx{storeFx: storeFx, failingDB: failingDB}
	fx.store = &store{
		treeSource:   &treeSource{ObjectTree: storeFx.realTree},
		store:        state,
		onUpdateHook: func() { fx.updates++ },
		diffManagers: map[string]*diffManager{},
	}
	return fx
}

// receiveChange adds a change to the tree and passes it to the store, as the sync tree does.
func (fx *storeUpdateFx) receiveChange(id string, prevId string) error {
	fx.realTree.Lock()
	defer fx.realTree.Unlock()
	_, err := fx.realTree.AddRawChangesWithUpdater(ctx, objecttree.RawChangesPayload{
		NewHeads: []string{id},
		RawChanges: []*treechangeproto.RawTreeChangeWithId{
			fx.changeCreator.CreateRaw(id, fx.aclList.Head().Id, "0", false, prevId),
		},
	}, func(tree objecttree.ObjectTree, _ objecttree.Mode) error {
		return fx.store.Update(tree)
	})
	return err
}

// write writes to the store's database. The timeout is there for a writer lock that is never released.
func (fx *storeUpdateFx) write() error {
	writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	coll, err := fx.db.Collection(writeCtx, "other")
	if err != nil {
		return fmt.Errorf("open collection: %w", err)
	}
	if err = coll.UpsertOne(writeCtx, anyenc.MustParseJson(`{"id":"doc"}`)); err != nil {
		return fmt.Errorf("upsert document: %w", err)
	}
	return nil
}

func TestStore_UpdateFailedCommit(t *testing.T) {
	metaErr := errors.New("write meta")

	t.Run("later writes to the database are not blocked", func(t *testing.T) {
		// given
		fx := newStoreUpdateFx(t)
		fx.failingDB.metaErr = metaErr

		// when
		err := fx.receiveChange("1", "0")

		// then
		require.ErrorIs(t, err, metaErr)
		assert.Zero(t, fx.updates)
		require.NoError(t, fx.write())

		fx.failingDB.metaErr = nil
		require.NoError(t, fx.receiveChange("2", "1"))
		assert.Equal(t, 1, fx.updates)
	})

	t.Run("a diff manager hook can write to the database", func(t *testing.T) {
		// given
		const managerName = "messages"
		fx := newStoreUpdateFx(t)
		var (
			gotRemoved []string
			hookErr    error
		)
		fx.store.RegisterDiffManager(managerName, func(removed []string) {
			if len(removed) > 0 {
				gotRemoved = removed
				hookErr = fx.write()
			}
		})
		manager := fx.store.diffManagers[managerName]
		fx.realTree.Lock()
		var err error
		manager.diffManager, err = fx.store.buildReusedDiffManager(nil, manager.onRemove)
		fx.realTree.Unlock()
		require.NoError(t, err)
		// another device has seen the change before it arrives here
		manager.diffManager.Remove([]string{"1"})
		fx.failingDB.metaErr = metaErr

		// when
		err = fx.receiveChange("1", "0")

		// then
		require.ErrorIs(t, err, metaErr)
		assert.Equal(t, []string{"1", "0"}, gotRemoved)
		require.NoError(t, hookErr)
	})
}
