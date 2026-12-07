package objectstore

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestQueryCrossSpaceFirst(t *testing.T) {
	checksumQuery := func(checksum string) database.Query {
		return database.Query{
			Filters: []database.FilterRequest{
				{
					RelationKey: bundle.RelationKeyFileSourceChecksum,
					Condition:   model.BlockContentDataviewFilter_Equal,
					Value:       domain.String(checksum),
				},
			},
		}
	}
	fileObject := func(id, checksum string) TestObject {
		return TestObject{
			bundle.RelationKeyId:                 domain.String(id),
			bundle.RelationKeyFileSourceChecksum: domain.String(checksum),
		}
	}

	t.Run("finds a match in another space", func(t *testing.T) {
		// given
		fx := NewStoreFixture(t)
		fx.AddObjects(t, "space1", []TestObject{fileObject("file-1", "checksum-1")})
		fx.AddObjects(t, "space2", []TestObject{fileObject("file-2", "checksum-2")})

		// when
		rec, err := fx.QueryCrossSpaceFirst(context.Background(), checksumQuery("checksum-2"))

		// then
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "file-2", rec.Details.GetString(bundle.RelationKeyId))
	})

	t.Run("returns nil when no space matches", func(t *testing.T) {
		// given
		fx := NewStoreFixture(t)
		fx.AddObjects(t, "space1", []TestObject{fileObject("file-1", "checksum-1")})

		// when
		rec, err := fx.QueryCrossSpaceFirst(context.Background(), checksumQuery("checksum-missing"))

		// then
		require.NoError(t, err)
		assert.Nil(t, rec)
	})

	t.Run("searches the tech space too", func(t *testing.T) {
		// given
		fx := NewStoreFixture(t)
		fx.AddObjects(t, TestTechSpaceId, []TestObject{fileObject("file-tech", "checksum-tech")})

		// when
		rec, err := fx.QueryCrossSpaceFirst(context.Background(), checksumQuery("checksum-tech"))

		// then
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "file-tech", rec.Details.GetString(bundle.RelationKeyId))
	})

	t.Run("finds the single match among many spaces", func(t *testing.T) {
		// given: more spaces than the concurrency cap, one match in the middle
		fx := NewStoreFixture(t)
		for i := 1; i <= 3*crossSpaceQueryConcurrency; i++ {
			spaceId := fmt.Sprintf("space%d", i)
			fx.AddObjects(t, spaceId, []TestObject{fileObject("file-"+spaceId, "checksum-"+spaceId)})
		}

		for i := 0; i < 5; i++ {
			// when
			rec, err := fx.QueryCrossSpaceFirst(context.Background(), checksumQuery("checksum-space7"))

			// then
			require.NoError(t, err)
			require.NotNil(t, rec, "call %d", i)
			assert.Equal(t, "file-space7", rec.Details.GetString(bundle.RelationKeyId))
		}
	})

	t.Run("a stale opened mark on a store that is not initialized does not crash", func(t *testing.T) {
		// given: a fresh store registered for a space whose opened mark is left
		// over, as after the space index is deleted and registered again
		fx := NewStoreFixture(t)
		require.NoError(t, fx.WaitStoresLoaded(context.Background()))
		fx.lock.Lock()
		_, ok := fx.getOrInitSpaceIndex("space1")
		fx.lock.Unlock()
		require.True(t, ok)
		fx.spaceOpenedLock.Lock()
		fx.openedSpaceIds["space1"] = struct{}{}
		fx.spaceOpenedLock.Unlock()

		// when
		rec, err := fx.QueryCrossSpaceFirst(context.Background(), checksumQuery("checksum-1"))

		// then
		require.NoError(t, err)
		assert.Nil(t, rec)
	})

	t.Run("skips a store that has not finished opening", func(t *testing.T) {
		// given: a registered store that is not marked opened yet, as while
		// its first open (and a possible migration) is still running
		fx := NewStoreFixture(t)
		fx.AddObjects(t, "space1", []TestObject{fileObject("file-1", "checksum-1")})
		// the warm-up runs in the background and would mark the space again
		require.NoError(t, fx.WaitStoresLoaded(context.Background()))
		fx.spaceOpenedLock.Lock()
		delete(fx.openedSpaceIds, "space1")
		fx.spaceOpenedLock.Unlock()

		// when
		rec, err := fx.QueryCrossSpaceFirst(context.Background(), checksumQuery("checksum-1"))

		// then
		require.NoError(t, err)
		assert.Nil(t, rec)
	})

	t.Run("does not wait for the warm-up", func(t *testing.T) {
		// given: a store whose warm-up never completed (loadedCh open)
		s := &dsObjectStore{loadedCh: make(chan struct{})}
		s.crossSpaceDrained = sync.NewCond(&s.lock)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// when
		rec, err := s.QueryCrossSpaceFirst(ctx, checksumQuery("checksum-1"))

		// then: no waiting until the deadline, just no match
		require.NoError(t, err)
		assert.Nil(t, rec)
	})

	t.Run("returns the caller's cancellation", func(t *testing.T) {
		// given
		fx := NewStoreFixture(t)
		fx.AddObjects(t, "space1", []TestObject{fileObject("file-1", "checksum-1")})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// when
		rec, err := fx.QueryCrossSpaceFirst(ctx, checksumQuery("checksum-1"))

		// then
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, rec)
	})
}
