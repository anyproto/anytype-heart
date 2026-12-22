package objectstore

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
)

func TestOnSpaceIndexOpened(t *testing.T) {
	t.Run("callback fires on first SpaceIndex call per space", func(t *testing.T) {
		s := NewStoreFixture(t)

		var (
			mu       sync.Mutex
			received []string
		)
		s.OnSpaceIndexOpened(func(spaceId string) {
			mu.Lock()
			defer mu.Unlock()
			received = append(received, spaceId)
		})

		// First open: callback fires
		_ = s.SpaceIndex("spaceA")
		// Second open of same space: no duplicate callback
		_ = s.SpaceIndex("spaceA")
		// Open of a different space: callback fires once
		_ = s.SpaceIndex("spaceB")

		mu.Lock()
		got := append([]string(nil), received...)
		mu.Unlock()
		sort.Strings(got)
		assert.Equal(t, []string{"spaceA", "spaceB"}, got)
	})

	t.Run("registration replays already-opened spaces", func(t *testing.T) {
		s := NewStoreFixture(t)

		// Open spaces before the listener registers.
		_ = s.SpaceIndex("preOpened1")
		_ = s.SpaceIndex("preOpened2")

		var (
			mu       sync.Mutex
			received []string
		)
		s.OnSpaceIndexOpened(func(spaceId string) {
			mu.Lock()
			defer mu.Unlock()
			received = append(received, spaceId)
		})

		mu.Lock()
		got := append([]string(nil), received...)
		mu.Unlock()
		sort.Strings(got)
		assert.Equal(t, []string{"preOpened1", "preOpened2"}, got)
	})

	t.Run("OpenedSpaceIds reports opened spaces", func(t *testing.T) {
		s := NewStoreFixture(t)
		_ = s.SpaceIndex("x")
		_ = s.SpaceIndex("y")
		_ = s.SpaceIndex("x") // idempotent

		ids := s.OpenedSpaceIds()
		sort.Strings(ids)
		// fixture also opens tech-space lazily on first AddObjects call;
		// here we never touched it, so only x and y should be present.
		require.Equal(t, []string{"x", "y"}, ids)
	})

	t.Run("callback fires exactly once under concurrent first-open callers", func(t *testing.T) {
		// Concurrent SpaceIndex callers must not deadlock and must not
		// double-fire the callback. They are deliberately NOT required to
		// block until the callback finishes — data consistency for a
		// racing writer is guaranteed by the subscription layer's
		// persist-then-requery design, not by blocking here. See
		// crossspacesub.TestLazySubscribe_NoDataLossUnderConcurrentOpen.
		s := NewStoreFixture(t)

		var fireCount atomic.Int64
		releaseCallback := make(chan struct{})
		s.OnSpaceIndexOpened(func(spaceId string) {
			fireCount.Add(1)
			<-releaseCallback // hold the firing goroutine for a while
		})

		const callers = 16
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = s.SpaceIndex("raceSpace")
			}()
		}

		// Concurrent callers that did not win the first-open must return
		// promptly even though the callback is still held — no blocking.
		assert.Eventually(t, func() bool {
			// All-but-the-firing goroutine should have returned; the
			// firing one is parked in the callback on releaseCallback.
			return fireCount.Load() == 1
		}, 2*time.Second, 5*time.Millisecond)

		close(releaseCallback)
		wg.Wait()
		assert.Equal(t, int64(1), fireCount.Load(),
			"callback must fire exactly once regardless of concurrent callers")
	})

	t.Run("recursive SpaceIndex from inside callback does not deadlock", func(t *testing.T) {
		// The cross-space sub's callback chain re-enters SpaceIndex for
		// the same space (PromotePending → Search → getSpaceSubscriptions
		// → SpaceIndex). The recursive call must return immediately
		// without waiting on the still-firing callback.
		s := NewStoreFixture(t)

		var (
			recursiveCalled atomic.Bool
			recursiveStore  atomic.Value
		)
		s.OnSpaceIndexOpened(func(spaceId string) {
			// Recurse from the same goroutine.
			store := s.SpaceIndex(spaceId)
			recursiveStore.Store(store)
			recursiveCalled.Store(true)
		})

		done := make(chan struct{})
		go func() {
			_ = s.SpaceIndex("recursiveSpace")
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("deadlock: SpaceIndex did not return")
		}
		assert.True(t, recursiveCalled.Load())
		assert.NotNil(t, recursiveStore.Load())
	})

	t.Run("multiple subscribers all receive notifications", func(t *testing.T) {
		s := NewStoreFixture(t)

		var (
			mu sync.Mutex
			a  []string
			b  []string
		)
		s.OnSpaceIndexOpened(func(spaceId string) {
			mu.Lock()
			a = append(a, spaceId)
			mu.Unlock()
		})
		s.OnSpaceIndexOpened(func(spaceId string) {
			mu.Lock()
			b = append(b, spaceId)
			mu.Unlock()
		})

		_ = s.SpaceIndex("solo")

		mu.Lock()
		gotA := append([]string(nil), a...)
		gotB := append([]string(nil), b...)
		mu.Unlock()
		assert.Equal(t, []string{"solo"}, gotA)
		assert.Equal(t, []string{"solo"}, gotB)
	})
}

// heldInitIndex is an index whose Init waits until the test lets it end, with the error
// the test gives.
type heldInitIndex struct {
	spaceindex.Store
	begun  chan struct{}
	result chan error
}

func (i *heldInitIndex) Init() error {
	i.begun <- struct{}{}
	return <-i.result
}

func (i *heldInitIndex) Close() error { return nil }

// OpenedSpaceIndex is the lookup of a caller that must not bring an index into being.
func TestOpenedSpaceIndex(t *testing.T) {
	newStore := func(t *testing.T) *StoreFixture {
		s := NewStoreFixture(t)
		// the warm-up of the fixture opens no index behind the test
		require.NoError(t, s.WaitStoresLoaded(context.Background()))
		return s
	}

	t.Run("a space whose index was never opened: none, and none is made", func(t *testing.T) {
		// given
		s := newStore(t)

		// when
		index, opened := s.OpenedSpaceIndex("spaceA")

		// then
		assert.False(t, opened)
		assert.Nil(t, index)
		assert.NotContains(t, s.OpenedSpaceIds(), "spaceA")
	})

	t.Run("an open index is returned, the one every other caller has", func(t *testing.T) {
		// given
		s := newStore(t)
		want := s.SpaceIndex("spaceA")

		// when
		index, opened := s.OpenedSpaceIndex("spaceA")

		// then
		require.True(t, opened)
		assert.Same(t, want, index)
	})

	t.Run("an index whose first open is under way is not returned, nor one whose open failed; it is when an open has ended well", func(t *testing.T) {
		// given: an index that is registered, as SpaceIndex registers it before it
		// initializes it, and whose Init is held
		s := newStore(t)
		held := &heldInitIndex{begun: make(chan struct{}), result: make(chan error)}
		s.lock.Lock()
		s.spaceIndexes["spaceA"] = held
		s.lock.Unlock()
		open := func() chan spaceindex.Store {
			got := make(chan spaceindex.Store, 1)
			go func() { got <- s.SpaceIndex("spaceA") }()
			select {
			case <-held.begun:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out: the index was not opened")
			}
			return got
		}
		opening := open()

		// when / then: while the open is under way
		_, opened := s.OpenedSpaceIndex("spaceA")
		assert.False(t, opened, "an index was handed out before its Init had ended")

		// when / then: the open fails
		held.result <- errors.New("collection cannot be opened")
		<-opening
		_, opened = s.OpenedSpaceIndex("spaceA")
		assert.False(t, opened, "an index was handed out after its Init had failed")

		// when / then: the next open ends well
		opening = open()
		_, opened = s.OpenedSpaceIndex("spaceA")
		assert.False(t, opened)
		held.result <- nil
		<-opening
		index, opened := s.OpenedSpaceIndex("spaceA")
		require.True(t, opened)
		assert.Same(t, spaceindex.Store(held), index)
	})

	t.Run("a collection of the index cannot be opened: the index is not handed out, however often it is asked for, until an open has got all of them", func(t *testing.T) {
		// given: a store that hands out the database of the index and none of its
		// collections
		s := newStore(t)
		restore := s.FailCollectionOpens()

		// when: the index is asked for twice, as a second caller does after the first
		// one has failed
		first := s.SpaceIndex("spaceA")
		second := s.SpaceIndex("spaceA")

		// then: both fail, and the index, which has a database and no collection, is
		// not ready
		_, firstErr := first.GetDetails("object1")
		_, secondErr := second.GetDetails("object1")
		require.Error(t, firstErr)
		require.Error(t, secondErr, "the second open took an index without collections for an open one")
		_, opened := s.OpenedSpaceIndex("spaceA")
		assert.False(t, opened)

		// when: the store is well again
		restore()
		third := s.SpaceIndex("spaceA")

		// then: the index is open, and can be read
		index, opened := s.OpenedSpaceIndex("spaceA")
		require.True(t, opened)
		assert.Same(t, third, index)
		_, err := index.GetDetails("object1")
		require.NoError(t, err)
	})

	t.Run("an index that was retired while it was opened is not noted ready when its open ends, after another took its place", func(t *testing.T) {
		// given: the open of an index is under way
		s := newStore(t)
		retired := &heldInitIndex{begun: make(chan struct{}), result: make(chan error)}
		s.lock.Lock()
		s.spaceIndexes["spaceA"] = retired
		s.lock.Unlock()
		opening := make(chan spaceindex.Store, 1)
		go func() { opening <- s.SpaceIndex("spaceA") }()
		select {
		case <-retired.begun:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out: the index was not opened")
		}

		// when: the space is deleted and joined again meanwhile, so another index is
		// registered for it, not opened yet; then the open of the retired one ends well
		require.NoError(t, s.DeleteSpaceIndex("spaceA"))
		replacement := &heldInitIndex{begun: make(chan struct{}), result: make(chan error)}
		s.lock.Lock()
		s.spaceIndexes["spaceA"] = replacement
		s.lock.Unlock()
		retired.result <- nil
		<-opening

		// then: neither the retired index nor the one that is not open is handed out
		_, opened := s.OpenedSpaceIndex("spaceA")
		assert.False(t, opened)
	})

	t.Run("a deleted index is not returned and not made again, and the index of a space that is opened anew is not ready before its open", func(t *testing.T) {
		// given
		s := newStore(t)
		_ = s.SpaceIndex("spaceA")
		require.NoError(t, s.DeleteSpaceIndex("spaceA"))

		// when
		_, opened := s.OpenedSpaceIndex("spaceA")

		// then
		assert.False(t, opened)
		assert.NotContains(t, s.OpenedSpaceIds(), "spaceA")

		// when: the space is joined again, and its new index is registered and not open yet
		held := &heldInitIndex{begun: make(chan struct{}), result: make(chan error)}
		s.lock.Lock()
		s.spaceIndexes["spaceA"] = held
		s.lock.Unlock()

		// then
		_, opened = s.OpenedSpaceIndex("spaceA")
		assert.False(t, opened)
	})

	t.Run("an index that is being deleted is not returned", func(t *testing.T) {
		// given: the space is marked deleted, as DeleteSpaceIndex does first, while its
		// index is still in the registry
		s := newStore(t)
		index := s.SpaceIndex("spaceA")
		s.lock.Lock()
		s.deletedSpaceIds["spaceA"] = struct{}{}
		s.spaceIndexes["spaceA"] = index
		s.lock.Unlock()

		// when
		_, opened := s.OpenedSpaceIndex("spaceA")

		// then
		assert.False(t, opened)
	})
}
