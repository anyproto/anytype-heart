package objectcache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app/ocache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncstatus/detailsupdater/helper"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
)

type stubObject struct{}

func (stubObject) Close() error                         { return nil }
func (stubObject) TryClose(time.Duration) (bool, error) { return false, nil }

func TestObjectCache_FilterNotExists(t *testing.T) {
	t.Run("returns only ids absent from cache without triggering loads", func(t *testing.T) {
		c := &objectCache{
			cache: ocache.New(func(context.Context, string) (ocache.Object, error) {
				return nil, fmt.Errorf("loadFunc must not be called by FilterNotExists")
			}),
		}
		t.Cleanup(func() { _ = c.cache.Close() })

		require.NoError(t, c.cache.Add("cached1", stubObject{}))
		require.NoError(t, c.cache.Add("cached2", stubObject{}))

		got := c.FilterNotExists([]string{"cached1", "missing1", "cached2", "missing2"})

		assert.Equal(t, []string{"missing1", "missing2"}, got)
	})

	t.Run("empty input returns empty", func(t *testing.T) {
		c := &objectCache{cache: ocache.New(func(context.Context, string) (ocache.Object, error) {
			return nil, fmt.Errorf("unexpected load")
		})}
		t.Cleanup(func() { _ = c.cache.Close() })

		assert.Empty(t, c.FilterNotExists(nil))
	})
}

func TestObjectCache_DoIfLoaded(t *testing.T) {
	newCache := func(t *testing.T, load func(ctx context.Context, id string) (ocache.Object, error)) *objectCache {
		c := &objectCache{cache: ocache.New(load)}
		t.Cleanup(func() { _ = c.cache.Close() })
		return c
	}
	noLoad := func(context.Context, string) (ocache.Object, error) {
		return nil, fmt.Errorf("DoIfLoaded must not load")
	}

	t.Run("a loaded object is handed over locked", func(t *testing.T) {
		// given
		c := newCache(t, noLoad)
		sb := smarttest.New("loaded1")
		require.NoError(t, c.cache.Add("loaded1", sb))
		var got smartblock.SmartBlock
		locked := false

		// when
		found, err := c.DoIfLoaded(context.Background(), "loaded1", func(held smartblock.SmartBlock) error {
			got = held
			locked = !sb.TryLock()
			return nil
		})

		// then
		require.NoError(t, err)
		assert.True(t, found)
		assert.Same(t, sb, got)
		assert.True(t, locked)
		assert.True(t, sb.TryLock(), "released afterwards")
	})
	t.Run("the error of apply is returned", func(t *testing.T) {
		// given
		c := newCache(t, noLoad)
		require.NoError(t, c.cache.Add("loaded1", smarttest.New("loaded1")))
		applyErr := errors.New("apply failed")

		// when
		found, err := c.DoIfLoaded(context.Background(), "loaded1", func(smartblock.SmartBlock) error { return applyErr })

		// then
		assert.True(t, found)
		assert.ErrorIs(t, err, applyErr)
	})
	t.Run("an object that is not in the cache is not loaded", func(t *testing.T) {
		// given
		c := newCache(t, noLoad)

		// when
		found, err := c.DoIfLoaded(context.Background(), "missing1", func(smartblock.SmartBlock) error {
			return errors.New("apply must not run")
		})

		// then
		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, []string{"missing1"}, c.FilterNotExists([]string{"missing1"}))
	})
	// loading starts a load of the id that ends when the test says so, and a DoIfLoaded
	// that waits for it; it returns once the waiter has asked the cache for the entry.
	type result struct {
		found bool
		err   error
	}
	loading := func(t *testing.T, loaded ocache.Object, loadErr error, apply func(smartblock.SmartBlock) error) (end func(), done chan result) {
		release := make(chan struct{})
		c := newCache(t, func(context.Context, string) (ocache.Object, error) {
			<-release
			return loaded, loadErr
		})
		var once sync.Once
		end = func() { once.Do(func() { close(release) }) }
		// before the cache closes, which waits for the load
		t.Cleanup(end)
		go func() { _, _ = c.cache.Get(context.Background(), "loading1") }()
		require.Eventually(t, func() bool { return len(c.FilterNotExists([]string{"loading1"})) == 0 }, time.Second, time.Millisecond)
		asked := watchCache(c)
		done = make(chan result, 1)
		go func() {
			found, err := c.DoIfLoaded(context.Background(), "loading1", apply)
			done <- result{found, err}
		}()
		// the load ends only after the waiter has asked for the entry: what the waiter
		// returns then tells whether it waited
		<-asked.picked
		return end, done
	}
	wait := func(t *testing.T, done chan result) result {
		select {
		case got := <-done:
			return got
		case <-time.After(5 * time.Second):
			require.Fail(t, "DoIfLoaded did not return")
			return result{}
		}
	}
	t.Run("an object that is being loaded is waited for and handed over once, locked", func(t *testing.T) {
		// given
		sb := smarttest.New("loading1")
		var calls, locked int
		end, done := loading(t, sb, nil, func(held smartblock.SmartBlock) error {
			calls++
			if held == smartblock.SmartBlock(sb) && !sb.TryLock() {
				locked++
			}
			return nil
		})

		// when
		end()
		got := wait(t, done)

		// then
		require.NoError(t, got.err)
		assert.True(t, got.found)
		assert.Equal(t, 1, calls)
		assert.Equal(t, 1, locked)
	})
	t.Run("an object whose load fails while it is waited for: the error of the load", func(t *testing.T) {
		// given
		loadErr := errors.New("load failed")
		end, done := loading(t, nil, loadErr, func(smartblock.SmartBlock) error {
			return errors.New("apply must not run")
		})

		// when
		end()
		got := wait(t, done)

		// then: the error of the load. Nil only if the failed entry was gone already
		// when the cache looked for it; that an entry that is being loaded is waited
		// for is what the test before this one shows.
		assert.False(t, got.found)
		if got.err != nil {
			assert.ErrorIs(t, got.err, loadErr)
		}
	})
	t.Run("the wait for a load ends with the context", func(t *testing.T) {
		// given
		release := make(chan struct{})
		c := newCache(t, func(context.Context, string) (ocache.Object, error) {
			<-release
			return smarttest.New("loading1"), nil
		})
		// before the cache closes, which waits for the load
		t.Cleanup(func() { close(release) })
		go func() { _, _ = c.cache.Get(context.Background(), "loading1") }()
		require.Eventually(t, func() bool { return len(c.FilterNotExists([]string{"loading1"})) == 0 }, time.Second, time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// when
		found, err := c.DoIfLoaded(ctx, "loading1", func(smartblock.SmartBlock) error { return nil })

		// then
		assert.False(t, found)
		assert.ErrorIs(t, err, context.Canceled)
	})
	t.Run("an object that is being closed is waited for: it is gone afterwards, and never reported gone while the cache still holds it", func(t *testing.T) {
		// given: the close of the object does not end until the test says so
		c := newCache(t, noLoad)
		asked := watchCache(c)
		closing := &slowClose{SmartTest: smarttest.New("closing1"), entered: make(chan struct{}), release: make(chan struct{})}
		require.NoError(t, c.cache.Add("closing1", closing))
		removed := make(chan struct{})
		go func() {
			_, _ = c.cache.Remove(context.Background(), "closing1")
			close(removed)
		}()
		<-closing.entered
		// the cache still holds the entry: nothing may be written behind its back
		require.ErrorIs(t, c.DoLockedIfNotExists("closing1", func() error { return nil }), ocache.ErrExists)

		// when
		done := make(chan result, 1)
		go func() {
			found, err := c.DoIfLoaded(context.Background(), "closing1", func(smartblock.SmartBlock) error {
				return errors.New("apply must not run on an object that is being closed")
			})
			done <- result{found, err}
		}()
		// the close ends only after the waiter has begun to wait for it; a waiter that
		// does not wait for a close never gets here
		select {
		case <-asked.waitedClosing:
		case got := <-done:
			require.Failf(t, "DoIfLoaded did not wait for the close", "%+v", got)
		case <-time.After(5 * time.Second):
			require.Fail(t, "DoIfLoaded neither waited for the close nor returned")
		}
		close(closing.release)
		got := wait(t, done)
		<-removed

		// then: not found, and now the record can be written under the cache lock
		require.NoError(t, got.err)
		assert.False(t, got.found)
		require.NoError(t, c.DoLockedIfNotExists("closing1", func() error { return nil }))
	})
	t.Run("the wait for a close ends with the context", func(t *testing.T) {
		// given
		c := newCache(t, noLoad)
		closing := &slowClose{SmartTest: smarttest.New("closing1"), entered: make(chan struct{}), release: make(chan struct{})}
		require.NoError(t, c.cache.Add("closing1", closing))
		go func() { _, _ = c.cache.Remove(context.Background(), "closing1") }()
		<-closing.entered
		t.Cleanup(func() { close(closing.release) })
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		// when
		found, err := c.DoIfLoaded(ctx, "closing1", func(smartblock.SmartBlock) error { return nil })

		// then
		assert.False(t, found)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("an instance the cache retires while its lock is waited for is not written: the one that took its place is", func(t *testing.T) {
		// given: somebody holds the lock of the loaded instance
		first, second := newSignalLock("id1"), smarttest.New("id1")
		c := newCache(t, noLoad)
		require.NoError(t, c.cache.Add("id1", first))
		first.SmartTest.Lock()
		var got []smartblock.SmartBlock
		done := make(chan result, 1)
		go func() {
			found, err := c.DoIfLoaded(context.Background(), "id1", func(held smartblock.SmartBlock) error {
				got = append(got, held)
				return nil
			})
			done <- result{found, err}
		}()
		// the waiter has picked the first instance and waits for its lock
		<-first.waiting

		// when: the cache closes that instance and loads the object again
		_, err := c.cache.Remove(context.Background(), "id1")
		require.NoError(t, err)
		require.NoError(t, c.cache.Add("id1", second))
		first.SmartTest.Unlock()
		res := wait(t, done)

		// then
		require.NoError(t, res.err)
		assert.True(t, res.found)
		require.Len(t, got, 1)
		assert.Same(t, second, got[0])
	})
	t.Run("an instance the cache retires while its lock is waited for, with nothing in its place: not found", func(t *testing.T) {
		// given
		first := newSignalLock("id1")
		c := newCache(t, noLoad)
		require.NoError(t, c.cache.Add("id1", first))
		first.SmartTest.Lock()
		done := make(chan result, 1)
		go func() {
			found, err := c.DoIfLoaded(context.Background(), "id1", func(smartblock.SmartBlock) error {
				return errors.New("apply must not run on a retired instance")
			})
			done <- result{found, err}
		}()
		<-first.waiting

		// when
		_, err := c.cache.Remove(context.Background(), "id1")
		require.NoError(t, err)
		first.SmartTest.Unlock()
		res := wait(t, done)

		// then
		require.NoError(t, res.err)
		assert.False(t, res.found)
	})
}

// slowClose is an object whose close lasts until release is closed.
type slowClose struct {
	*smarttest.SmartTest
	entered chan struct{}
	release chan struct{}
}

func (s *slowClose) Close() error {
	close(s.entered)
	<-s.release
	return nil
}

// signalLock is an object that tells when somebody starts to wait for its lock.
type signalLock struct {
	*smarttest.SmartTest
	waiting chan struct{}
	once    sync.Once
}

func newSignalLock(id string) *signalLock {
	return &signalLock{SmartTest: smarttest.New(id), waiting: make(chan struct{})}
}

func (s *signalLock) Lock() {
	s.once.Do(func() { close(s.waiting) })
	s.SmartTest.Lock()
}

// memIndex is the index of a space, in memory.
type memIndex struct {
	mu      sync.Mutex
	records map[string]*domain.Details
}

func (m *memIndex) ModifyObjectDetails(id string, proc func(*domain.Details) (*domain.Details, bool, error), upsert bool) error {
	return m.ModifyObjectDetailsCtx(context.Background(), id, proc, upsert)
}

func (m *memIndex) ModifyObjectDetailsCtx(_ context.Context, id string, proc func(*domain.Details) (*domain.Details, bool, error), upsert bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[id]
	if !ok && !upsert {
		return nil
	}
	if !ok {
		record = domain.NewDetails()
	}
	changed, modified, err := proc(record.Copy())
	if err != nil {
		return err
	}
	if modified {
		m.records[id] = changed
	}
	return nil
}

func (m *memIndex) GetDetails(id string) (*domain.Details, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if record, ok := m.records[id]; ok {
		return record.Copy(), nil
	}
	return domain.NewDetails(), nil
}

func (m *memIndex) status(id string) helper.StoredStatus {
	details, _ := m.GetDetails(id)
	return helper.StoredStatusOf(details)
}

// cacheSpace is the object cache as the space the status writer needs; its DoCtx loads
// through the cache, as the space's does.
type cacheSpace struct {
	*objectCache
	// waiting, if set, is closed when the writer starts to look for the object
	waiting chan struct{}
	once    *sync.Once
}

func (c cacheSpace) asked() {
	if c.waiting != nil {
		c.once.Do(func() { close(c.waiting) })
	}
}

func (c cacheSpace) DoIfLoaded(ctx context.Context, id string, apply func(smartblock.SmartBlock) error) (bool, error) {
	c.asked()
	return c.objectCache.DoIfLoaded(ctx, id, apply)
}

func (c cacheSpace) DoCtx(ctx context.Context, id string, apply func(smartblock.SmartBlock) error) error {
	c.asked()
	v, err := c.cache.Get(ctx, id)
	if err != nil {
		return err
	}
	sb := v.(smartblock.SmartBlock)
	sb.Lock()
	defer sb.Unlock()
	return apply(sb)
}

// TestStatusWriter_OverTheCache runs the writer of a sync status over the real cache.
func TestStatusWriter_OverTheCache(t *testing.T) {
	status := func(st domain.ObjectSyncStatus, syncError domain.SyncError) helper.StoredStatus {
		return helper.StoredStatus{Status: st, SyncError: syncError, Has: true}
	}
	record := func(st domain.ObjectSyncStatus, syncError domain.SyncError) *domain.Details {
		details := domain.NewDetails()
		details.SetString(bundle.RelationKeyId, "id1")
		details.SetInt64(bundle.RelationKeySyncStatus, int64(st))
		details.SetInt64(bundle.RelationKeySyncError, int64(syncError))
		return details
	}
	syncedIndex := func() *memIndex {
		return &memIndex{records: map[string]*domain.Details{"id1": record(domain.ObjectSyncStatusSynced, domain.SyncErrorNull)}}
	}
	// start runs a write of the decision and returns once the writer has asked the
	// cache for the object.
	start := func(t *testing.T, c *objectCache, index *memIndex, decision helper.StatusDecision, recordOnly bool) chan error {
		space := cacheSpace{objectCache: c, waiting: make(chan struct{}), once: &sync.Once{}}
		writer := helper.StatusWriter{
			Space:      space,
			Index:      func() helper.StatusIndex { return index },
			Decide:     func(helper.StatusView) helper.StatusDecision { return decision },
			RecordOnly: recordOnly,
		}
		done := make(chan error, 1)
		go func() { done <- writer.Write(context.Background(), "id1") }()
		// Only the ask is waited for here. A writer that is through already has asked
		// too, and its result stays in done for finish; one that ends without asking
		// closes nothing, and the wait ends at its bound.
		select {
		case <-space.waiting:
		case <-time.After(5 * time.Second):
			require.Fail(t, "the write did not ask the cache for the object")
		}
		return done
	}
	finish := func(t *testing.T, done chan error) {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the write did not return")
		}
	}
	syncing := helper.StatusDecision{Action: helper.StatusWrite, Status: domain.ObjectSyncStatusSyncing}
	grant := helper.StatusDecision{Action: helper.StatusWrite, Status: domain.ObjectSyncStatusError, SyncError: domain.SyncErrorGrantRequired}

	// closing is a cache that is closing its object id1, which takes until the returned
	// function is called: the cache lock still counts the entry, and no loaded object
	// can be had. loads holds the objects the cache loads, each a new one.
	closing := func(t *testing.T) (c *objectCache, end func(), loads *[]*smarttest.SmartTest) {
		loads = &[]*smarttest.SmartTest{}
		c = &objectCache{cache: ocache.New(func(_ context.Context, id string) (ocache.Object, error) {
			sb := smarttest.New(id)
			*loads = append(*loads, sb)
			return sb, nil
		})}
		t.Cleanup(func() { _ = c.cache.Close() })
		slow := &slowClose{SmartTest: smarttest.New("id1"), entered: make(chan struct{}), release: make(chan struct{})}
		require.NoError(t, c.cache.Add("id1", slow))
		go func() { _, _ = c.cache.Remove(context.Background(), "id1") }()
		<-slow.entered
		return c, func() { close(slow.release) }, loads
	}
	for name, decision := range map[string]helper.StatusDecision{"an ordinary status": syncing, "a GrantRequired status": grant} {
		t.Run("the worker's way: "+name+" of an object that is being closed is written through the object that is loaded in its place, as ever", func(t *testing.T) {
			// given
			c, end, loads := closing(t)
			index := syncedIndex()

			// when: the close ends once the writer waits for the object
			done := start(t, c, index, decision, false)
			end()
			finish(t, done)

			// then
			require.Len(t, *loads, 1)
			assert.Equal(t, status(decision.Status, decision.SyncError), helper.StoredStatusOf((*loads)[0].Doc.LocalDetails()))
		})
	}
	t.Run("the backfill's way: a status of an object that is being closed is not lost, and nothing is loaded: its record is written once the close is over", func(t *testing.T) {
		// given: three quick attempts used to fail during the close
		c, end, loads := closing(t)
		index := syncedIndex()

		// when
		done := start(t, c, index, grant, true)
		end()
		finish(t, done)

		// then
		assert.Empty(t, *loads)
		assert.Equal(t, status(domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired), index.status("id1"))
	})
	t.Run("the worker's way: a status that waits for a load another caller began is not lost when that caller gives up: the object is loaded for the worker", func(t *testing.T) {
		// given: the first load lasts as long as its caller's context, which then ends
		first := make(chan struct{})
		var loads []*smarttest.SmartTest
		var mu sync.Mutex
		c := &objectCache{cache: ocache.New(func(ctx context.Context, id string) (ocache.Object, error) {
			mu.Lock()
			isFirst := len(loads) == 0
			sb := smarttest.New(id)
			loads = append(loads, sb)
			mu.Unlock()
			if isFirst {
				close(first)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return sb, nil
		})}
		t.Cleanup(func() { _ = c.cache.Close() })
		loaderCtx, giveUp := context.WithCancel(context.Background())
		defer giveUp()
		go func() { _, _ = c.cache.Get(loaderCtx, "id1") }()
		<-first
		index := syncedIndex()

		// when: the worker waits for that load, and its caller gives up
		done := start(t, c, index, syncing, false)
		giveUp()
		finish(t, done)

		// then: through the object of the second load
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, loads, 2)
		assert.Equal(t, status(domain.ObjectSyncStatusSyncing, domain.SyncErrorNull), helper.StoredStatusOf(loads[1].Doc.LocalDetails()))
	})
	t.Run("a status of a loaded object goes through the object, in both ways", func(t *testing.T) {
		for _, recordOnly := range []bool{false, true} {
			// given
			c := &objectCache{cache: ocache.New(func(context.Context, string) (ocache.Object, error) {
				return nil, fmt.Errorf("a loaded object is not loaded again")
			})}
			t.Cleanup(func() { _ = c.cache.Close() })
			index := &memIndex{records: map[string]*domain.Details{}}
			sb := smarttest.New("id1")
			require.NoError(t, c.cache.Add("id1", sb))

			// when
			finish(t, start(t, c, index, syncing, recordOnly))

			// then
			assert.Equal(t, status(domain.ObjectSyncStatusSyncing, domain.SyncErrorNull), helper.StoredStatusOf(sb.Doc.LocalDetails()))
			assert.Empty(t, index.records)
		}
	})
}

// watchedCache tells when the cache is asked for an entry, and when a close is waited for.
type watchedCache struct {
	ocache.OCache
	picked, waitedClosing chan struct{}
	pickOnce, waitOnce    sync.Once
}

// watchCache puts a watchedCache in front of the cache of c.
func watchCache(c *objectCache) *watchedCache {
	watched := &watchedCache{OCache: c.cache, picked: make(chan struct{}), waitedClosing: make(chan struct{})}
	c.cache = watched
	return watched
}

func (w *watchedCache) Pick(ctx context.Context, id string) (ocache.Object, error) {
	w.pickOnce.Do(func() { close(w.picked) })
	return w.OCache.Pick(ctx, id)
}

func (w *watchedCache) Peek(id string, touch bool) (ocache.Object, ocache.PeekState) {
	return w.OCache.(ocache.Peeker).Peek(id, touch)
}

func (w *watchedCache) WaitClosing(ctx context.Context, id string) error {
	w.waitOnce.Do(func() { close(w.waitedClosing) })
	return w.OCache.(ocache.Peeker).WaitClosing(ctx, id)
}
