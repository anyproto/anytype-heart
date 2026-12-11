package p2pstats

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// busyDatabase is a common database with the collection of the window in
// it, and hold makes another writer hold it until the test ends.
func busyDatabase(t *testing.T) (db anystore.DB, hold func()) {
	t.Helper()
	ctx := context.Background()
	db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "common.db"), nil)
	require.NoError(t, err)
	_, err = newWindowStore(db)
	require.NoError(t, err)
	var release sync.Once
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db, func() {
		tx, err := db.WriteTx(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { release.Do(func() { _ = tx.Rollback() }) })
	}
}

// countingStore counts the saves, and tells when the first one begins.
type countingStore struct {
	windowStore
	saves  atomic.Int32
	saving chan struct{}
	once   sync.Once
}

func (c *countingStore) Save(ctx context.Context, w *Window) error {
	c.saves.Add(1)
	c.once.Do(func() { close(c.saving) })
	return c.windowStore.Save(ctx, w)
}

// shortCloseBudget makes the budget of Close short, so a test that waits
// for it does not wait long.
func shortCloseBudget(t *testing.T) time.Duration {
	t.Helper()
	budget := closeBudget
	closeBudget = 200 * time.Millisecond
	t.Cleanup(func() { closeBudget = budget })
	return closeBudget
}

// runningOn returns a collector with its writer goroutine, on the database.
func runningOn(t *testing.T, db anystore.DB) (*Service, *countingStore) {
	t.Helper()
	kv, err := newWindowStore(db)
	require.NoError(t, err)
	store := &countingStore{windowStore: kv, saving: make(chan struct{})}
	s := &Service{
		Collector: newCollector((&fakeClock{now: day1}).Now, (&fakeTimers{}).afterFunc, false, testRelays),
		sender:    &fakeSender{enabled: true, version: testAppVersion},
		store:     store,
		kickCh:    make(chan struct{}, 1),
	}
	s.Collector.kick = s.requestWrite
	require.NoError(t, s.Run(context.Background()))
	return s, store
}

// closeWithin closes s and reports how long it took, failing the test when
// Close does not return within limit.
func closeWithin(t *testing.T, close func() error, limit time.Duration) time.Duration {
	t.Helper()
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- close() }()
	select {
	case err := <-done:
		require.NoError(t, err)
		return time.Since(started)
	case <-time.After(limit):
		t.Fatalf("Close did not return within %s", limit)
		return 0
	}
}

func TestCloseIsBoundedWhileTheDatabaseIsBusy(t *testing.T) {
	t.Run("a last checkpoint that the database does not take", func(t *testing.T) {
		// given: a window that changed, and another writer on the database
		budget := shortCloseBudget(t)
		db, hold := busyDatabase(t)
		s, _ := runningOn(t, db)
		s.DialSettled(p2pobs.DialOKStable, time.Second)
		hold()

		// when
		took := closeWithin(t, func() error { return s.Close(context.Background()) }, 30*time.Second)

		// then
		assert.Less(t, took, 3*budget)
	})
	t.Run("a checkpoint in flight when the account stops: no fresh last save", func(t *testing.T) {
		// given: a checkpoint waits for the database
		budget := shortCloseBudget(t)
		db, hold := busyDatabase(t)
		s, store := runningOn(t, db)
		s.DialSettled(p2pobs.DialOKStable, time.Second)
		hold()
		s.requestWrite()
		<-store.saving

		// when
		took := closeWithin(t, func() error { return s.Close(context.Background()) }, 30*time.Second)

		// then
		assert.Less(t, took, 3*budget)
		assert.Equal(t, int32(1), store.saves.Load(), "a fresh save was tried after the one in flight was given up")
	})
	t.Run("the caller's deadline, inside the budget", func(t *testing.T) {
		// given
		db, hold := busyDatabase(t)
		s, _ := runningOn(t, db)
		s.DialSettled(p2pobs.DialOKStable, time.Second)
		hold()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		// when
		took := closeWithin(t, func() error { return s.Close(ctx) }, 30*time.Second)

		// then
		assert.Less(t, took, time.Second)
	})
	t.Run("the deletion of a device without consent, tried again at Close", func(t *testing.T) {
		// given: the deletion at the start failed, and the database is busy
		budget := shortCloseBudget(t)
		db, hold := busyDatabase(t)
		s := &Service{
			Collector:  newCollector((&fakeClock{now: day1}).Now, (&fakeTimers{}).afterFunc, false, testRelays),
			sender:     &fakeSender{enabled: false, version: testAppVersion},
			commonDb:   func() anystore.DB { return db },
			kickCh:     make(chan struct{}, 1),
			deleteOwed: true,
		}
		hold()

		// when
		took := closeWithin(t, func() error { return s.Close(context.Background()) }, 5*time.Second)

		// then
		assert.Less(t, took, 3*budget)
	})
}

func TestPackagedRelaysAreAskedForOnlyByACollectorThatCounts(t *testing.T) {
	newCounted := func(consent bool) (*Service, *atomic.Int32) {
		asked := &atomic.Int32{}
		s := New(func() int {
			asked.Add(1)
			return 2
		})
		s.sender = &fakeSender{enabled: consent, version: testAppVersion}
		s.store = &memStore{}
		s.manual = true
		return s, asked
	}
	t.Run("not when the component is made, and not without consent", func(t *testing.T) {
		// given
		s, asked := newCounted(false)
		require.Zero(t, asked.Load(), "asked when the component is made")

		// when
		require.NoError(t, s.Run(context.Background()))

		// then
		assert.Zero(t, asked.Load())
		require.NoError(t, s.Close(context.Background()))
	})
	t.Run("once, by a collector that counts", func(t *testing.T) {
		// given
		s, asked := newCounted(true)

		// when
		require.NoError(t, s.Run(context.Background()))

		// then: and each relay has its slot
		assert.Equal(t, int32(1), asked.Load())
		s.mu.Lock()
		assert.Equal(t, 2, s.win.Relays)
		s.mu.Unlock()
		require.NoError(t, s.Close(context.Background()))
	})
}

// stallingStore is a store whose writes wait for their deadline while it
// stalls, and go through once it recovered.
type stallingStore struct {
	*memStore
	stalled atomic.Bool
}

func (s *stallingStore) Save(ctx context.Context, w *Window) error {
	if s.stalled.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.memStore.Save(ctx, w)
}

func TestAnEarlierCheckpointThatTimedOutDoesNotStopTheLastSave(t *testing.T) {
	// given: a checkpoint ran out of its own time while the database was
	// busy; the database recovered, and more was counted
	timeout := storeTimeout
	storeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { storeTimeout = timeout })
	fx := newFixture(t)
	store := &stallingStore{memStore: fx.store}
	fx.Service.store = store
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	store.stalled.Store(true)
	fx.check(true)
	require.Zero(t, fx.store.saves, "the stalled checkpoint went through")
	store.stalled.Store(false)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.DialSettled(p2pobs.DialFailedOther, 0)

	// when: the account stops before the next checkpoint, with its whole
	// budget
	require.NoError(t, fx.Close(context.Background()))

	// then: the last save is made, with everything counted
	stored := fx.store.stored(t)
	assert.Equal(t, uint32(2), stored.Counters.Dials[p2pobs.DialOKStable])
	assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialFailedOther])
}
