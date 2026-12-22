package indexer

import (
	"context"
	"errors"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
)

var errNoTx = errors.New("the store takes no write")

// noSpaceTx is an index of a space that cannot start a write transaction.
type noSpaceTx struct{ spaceindex.Store }

func (noSpaceTx) WriteTx(context.Context) (anystore.WriteTx, error) { return nil, errNoTx }

// noCommonTx is an object store that cannot start a write transaction.
type noCommonTx struct{ objectstore.ObjectStore }

func (noCommonTx) WriteTx(context.Context) (anystore.WriteTx, error) { return nil, errNoTx }

func TestSpaceIndexer_FailedBatch(t *testing.T) {
	// index asks for one object and returns what Index answers, or fails the test if
	// Index does not answer: its caller holds the lock of the object meanwhile
	index := func(t *testing.T, ind *spaceIndexer) error {
		answered := make(chan error, 1)
		go func() { answered <- ind.Index(smartblock.DocInfo{Id: "id1"}) }()
		select {
		case err := <-answered:
			return err
		case <-time.After(5 * time.Second):
			require.Fail(t, "Index waits for a batch that has failed")
			return nil
		}
	}
	t.Run("a batch whose transaction of the space index cannot start answers its callers", func(t *testing.T) {
		// given: the context of the indexer stays alive, as it does until the indexer closes
		store := objectstore.NewStoreFixture(t)
		ind := newSpaceIndexer(t.Context(), noSpaceTx{store.SpaceIndex("space1")}, store, false)
		t.Cleanup(func() { require.NoError(t, ind.close()) })

		// when
		err := index(t, ind)

		// then
		require.ErrorIs(t, err, errNoTx)
	})
	t.Run("a batch whose transaction of the common store cannot start answers its callers", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		ind := newSpaceIndexer(t.Context(), store.SpaceIndex("space1"), noCommonTx{store}, false)
		t.Cleanup(func() { require.NoError(t, ind.close()) })

		// when
		err := index(t, ind)

		// then
		require.ErrorIs(t, err, errNoTx)
	})
	t.Run("the answer of a failed batch waits for a caller that does not listen yet", func(t *testing.T) {
		// given: the batch runs before anybody reads the task's answer
		store := objectstore.NewStoreFixture(t)
		ind := newSpaceIndexer(t.Context(), noSpaceTx{store.SpaceIndex("space1")}, store, false)
		t.Cleanup(func() { require.NoError(t, ind.close()) })
		task := newIndexTask(smartblock.DocInfo{Id: "id1"}, nil)

		// when
		batchErr := ind.indexBatch([]indexTask{task})

		// then
		require.ErrorIs(t, batchErr, errNoTx)
		select {
		case err := <-task.done:
			require.ErrorIs(t, err, errNoTx)
		default:
			require.Fail(t, "the task was not answered")
		}
	})
	t.Run("an error a task already has survives the failure of its batch", func(t *testing.T) {
		// given: one task was answered on its own, the other was not
		ownErr := errors.New("the object could not be indexed")
		answered, waiting := newIndexTask(smartblock.DocInfo{Id: "id1"}, nil), newIndexTask(smartblock.DocInfo{Id: "id2"}, nil)
		answered.done <- ownErr

		// when
		failTasks([]indexTask{answered, waiting}, errNoTx)

		// then: each has one answer, and the first one is kept
		require.ErrorIs(t, <-answered.done, ownErr)
		require.ErrorIs(t, <-waiting.done, errNoTx)
		assert.Empty(t, answered.done)
		assert.Empty(t, waiting.done)
	})
	t.Run("a batch that succeeds closes the answer of its tasks, behind an error a task already has", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		ind := newSpaceIndexer(t.Context(), store.SpaceIndex("space1"), store, false)
		t.Cleanup(func() { require.NoError(t, ind.close()) })
		ownErr := errors.New("the object could not be indexed")
		answered := newIndexTask(smartblock.DocInfo{Id: "id1", Space: idSpace{id: "space1"}}, nil)
		plain := newIndexTask(smartblock.DocInfo{Id: "id2", Space: idSpace{id: "space1"}}, nil)
		answered.done <- ownErr

		// when
		batchErr := ind.indexBatch([]indexTask{answered, plain})

		// then: Index reads the error of its task, or nil from the closed channel
		require.NoError(t, batchErr)
		require.ErrorIs(t, <-answered.done, ownErr)
		_, open := <-answered.done
		assert.False(t, open)
		err, open := <-plain.done
		assert.NoError(t, err)
		assert.False(t, open)
	})
	t.Run("Index of a batch that succeeds returns no error", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		ind := newSpaceIndexer(t.Context(), store.SpaceIndex("space1"), store, false)
		t.Cleanup(func() { require.NoError(t, ind.close()) })

		// when
		err := ind.Index(smartblock.DocInfo{Id: "id1", Space: idSpace{id: "space1"}})

		// then
		require.NoError(t, err)
	})
}

// idSpace is a space of which the indexer asks only the id.
type idSpace struct {
	smartblock.Space
	id string
}

func (s idSpace) Id() string { return s.id }
