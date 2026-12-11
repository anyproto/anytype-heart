package keyvaluestore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fixture struct {
	Store[string]
}

func newFixture(t *testing.T) *fixture {
	db, err := anystore.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	kv, err := New(db, "test", func(v string) ([]byte, error) {
		return []byte(v), nil
	}, func(v []byte) (string, error) {
		return string(v), nil
	})
	require.NoError(t, err)

	return &fixture{kv}
}

func TestStore(t *testing.T) {
	kv := newFixture(t)

	key := "foo"

	t.Run("Set", func(t *testing.T) {
		ok, err := kv.Has(context.Background(), key)
		require.NoError(t, err)
		assert.False(t, ok)

		err = kv.Set(context.Background(), key, "bar")
		require.NoError(t, err)

		ok, err = kv.Has(context.Background(), key)
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("Get", func(t *testing.T) {
		t.Run("existing item", func(t *testing.T) {
			got, err := kv.Get(context.Background(), key)
			require.NoError(t, err)
			assert.Equal(t, "bar", got)
		})
		t.Run("non-existing item", func(t *testing.T) {
			_, err := kv.Get(context.Background(), "non-existing")
			require.Equal(t, anystore.ErrDocNotFound, err)
		})
	})

	t.Run("Delete", func(t *testing.T) {
		t.Run("non-existing item", func(t *testing.T) {
			err := kv.Delete(context.Background(), "non-existing")
			require.NoError(t, err)
		})

		t.Run("existing item", func(t *testing.T) {
			err := kv.Delete(context.Background(), key)
			require.NoError(t, err)

			ok, err := kv.Has(context.Background(), key)
			require.NoError(t, err)
			assert.False(t, ok)
		})
	})
}

func TestListAllValues(t *testing.T) {
	kv := newFixture(t)

	err := kv.Set(context.Background(), "a1", "1")
	require.NoError(t, err)

	err = kv.Set(context.Background(), "a2", "2")
	require.NoError(t, err)

	got, err := kv.ListAllValues(context.Background())
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"1", "2"}, got)
}

// brokenCollection is a collection whose scan breaks off after one document.
type brokenCollection struct {
	anystore.Collection
	err error
}

func (c brokenCollection) Find(filter any) anystore.Query {
	return brokenQuery{Query: c.Collection.Find(filter), err: c.err}
}

type brokenQuery struct {
	anystore.Query
	err error
}

func (q brokenQuery) Iter(ctx context.Context) (anystore.Iterator, error) {
	iter, err := q.Query.Iter(ctx)
	if err != nil {
		return nil, err
	}
	return &brokenIterator{Iterator: iter, err: q.err}, nil
}

type brokenIterator struct {
	anystore.Iterator
	err  error
	read int
}

func (i *brokenIterator) Next() bool {
	if i.read == 1 {
		return false
	}
	i.read++
	return i.Iterator.Next()
}

func (i *brokenIterator) Err() error {
	if i.read == 1 {
		return i.err
	}
	return i.Iterator.Err()
}

func TestIterator(t *testing.T) {
	t.Run("a scan that breaks off after a document is an error, not a complete scan", func(t *testing.T) {
		// given
		db, err := anystore.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"), nil)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, db.Close())
		})
		coll, err := db.Collection(context.Background(), "test")
		require.NoError(t, err)
		wantErr := errors.New("page read failed")
		kv := NewFromCollection(brokenCollection{Collection: coll, err: wantErr}, StringMarshal, StringUnmarshal)
		require.NoError(t, kv.Set(context.Background(), "a1", "1"))
		require.NoError(t, kv.Set(context.Background(), "a2", "2"))

		// when
		var got []string
		it := kv.Iterator(context.Background())
		for _, v := range it.All() {
			got = append(got, v)
		}
		_, listErr := kv.ListAllValues(context.Background())

		// then
		assert.Len(t, got, 1)
		require.ErrorIs(t, it.Err(), wantErr)
		require.ErrorIs(t, listErr, wantErr)
	})
}
