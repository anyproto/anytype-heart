package keyusage

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/wallet"
)

type saveCall struct {
	appHash    string
	lastUsedAt int64
}

type fakeSaver struct {
	mu    sync.Mutex
	calls []saveCall
	errs  map[string]error
}

func (s *fakeSaver) UpdateAppLinkLastUsed(appHash string, lastUsedAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, saveCall{appHash: appHash, lastUsedAt: lastUsedAt})
	return s.errs[appHash]
}

func (s *fakeSaver) setErr(appHash string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs[appHash] = err
}

func (s *fakeSaver) takeCalls() []saveCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls
	s.calls = nil
	return calls
}

type fixture struct {
	*Tracker
	saver *fakeSaver
	clock int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	saver := &fakeSaver{errs: make(map[string]error)}
	fx := &fixture{Tracker: New(saver), saver: saver, clock: 1_800_000_000}
	fx.now = func() time.Time { return time.Unix(fx.clock, 0) }
	return fx
}

func TestTracker(t *testing.T) {
	t.Run("flush saves the last use", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("key1")
		fx.clock += 5
		fx.Touch("key1")
		want := []saveCall{{appHash: "key1", lastUsedAt: 1_800_000_005}}

		// when
		fx.Flush()

		// then
		assert.Equal(t, want, fx.saver.takeCalls())
		assert.Equal(t, int64(1_800_000_005), fx.LastUsed("key1"))
	})

	t.Run("a key not used since its last save is not written again", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("key1")
		fx.Flush()
		fx.saver.takeCalls()

		// when
		fx.Flush()

		// then
		assert.Empty(t, fx.saver.takeCalls())
	})

	t.Run("a use after a save is saved by the next flush", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("key1")
		fx.Flush()
		fx.saver.takeCalls()
		fx.clock += 60
		fx.Touch("key1")
		want := []saveCall{{appHash: "key1", lastUsedAt: 1_800_000_060}}

		// when
		fx.Flush()

		// then
		assert.Equal(t, want, fx.saver.takeCalls())
	})

	t.Run("a revoked key is forgotten", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("revoked")
		fx.saver.setErr("revoked", fmt.Errorf("update app link last use: %w", wallet.ErrAppLinkNotFound))

		// when
		fx.Flush()

		// then
		assert.Equal(t, int64(0), fx.LastUsed("revoked"))
		fx.saver.takeCalls()
		fx.Flush()
		assert.Empty(t, fx.saver.takeCalls())
	})

	t.Run("a v0 key keeps its time in memory and is not retried", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("v0")
		fx.saver.setErr("v0", fmt.Errorf("app link envelope version 0: %w", wallet.ErrAppLinkNotRewritable))

		// when
		fx.Flush()

		// then
		assert.Equal(t, int64(1_800_000_000), fx.LastUsed("v0"))
		fx.saver.takeCalls()
		fx.Flush()
		assert.Empty(t, fx.saver.takeCalls())
	})

	t.Run("a failed save is retried by the next flush", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("key1")
		fx.saver.setErr("key1", errors.New("disk full"))
		fx.Flush()
		fx.saver.takeCalls()
		fx.saver.setErr("key1", nil)
		want := []saveCall{{appHash: "key1", lastUsedAt: 1_800_000_000}}

		// when
		fx.Flush()

		// then
		assert.Equal(t, want, fx.saver.takeCalls())
	})

	t.Run("a use during a save stays pending for the next flush", func(t *testing.T) {
		// given: the first save of key1 blocks until released, a later use of
		// key1 lands meanwhile, and a key saved earlier must stay out of the
		// next batch
		fx := newFixture(t)
		fx.Touch("saved")
		fx.Flush()
		fx.saver.takeCalls()
		blocking := &blockingSaver{fakeSaver: fx.saver, entered: make(chan struct{}), release: make(chan struct{})}
		fx.Tracker.saver = blocking
		fx.clock += 10
		fx.Touch("key1")
		flushed := make(chan struct{})
		go func() {
			defer close(flushed)
			fx.Flush()
		}()
		<-blocking.entered
		fx.clock += 10
		touched := make(chan struct{})
		go func() {
			defer close(touched)
			fx.Touch("key1")
		}()
		select {
		case <-touched:
		case <-time.After(2 * time.Second):
			t.Fatal("Touch waited for the save: a request would stall behind disk I/O")
		}
		close(blocking.release)
		<-flushed
		fx.saver.takeCalls()
		want := []saveCall{{appHash: "key1", lastUsedAt: 1_800_000_020}}

		// when
		fx.Flush()

		// then
		assert.Equal(t, want, fx.saver.takeCalls())
	})

	t.Run("close saves what is pending and later flushes do nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("key1")
		want := []saveCall{{appHash: "key1", lastUsedAt: 1_800_000_000}}

		// when
		fx.Close()

		// then
		assert.Equal(t, want, fx.saver.takeCalls())
		fx.clock += 10
		fx.Touch("key1")
		fx.Flush()
		fx.Close()
		assert.Empty(t, fx.saver.takeCalls())
	})

	t.Run("a second stop waits for the running save too", func(t *testing.T) {
		// given: the timer goroutine is blocked inside a save
		fx := newFixture(t)
		blocking := &blockingSaver{fakeSaver: fx.saver, entered: make(chan struct{}), release: make(chan struct{})}
		fx.Tracker.saver = blocking
		fx.Touch("key1")
		fx.Start(time.Millisecond)
		<-blocking.entered
		firstStopped := make(chan struct{})
		go func() {
			defer close(firstStopped)
			fx.Stop()
		}()
		secondStopped := make(chan struct{})
		go func() {
			defer close(secondStopped)
			fx.Stop()
		}()

		// when / then: neither stop returns while the save runs
		select {
		case <-firstStopped:
			t.Fatal("stop returned while the timer goroutine was still saving")
		case <-secondStopped:
			t.Fatal("a concurrent stop returned while the timer goroutine was still saving")
		case <-time.After(50 * time.Millisecond):
		}
		close(blocking.release)
		<-firstStopped
		<-secondStopped
	})

	t.Run("an empty app hash is ignored", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when
		fx.Touch("")
		fx.Flush()

		// then
		assert.Empty(t, fx.saver.takeCalls())
	})

	t.Run("start flushes on the timer until stop", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Touch("key1")

		// when
		fx.Start(10 * time.Millisecond)

		// then
		require.Eventually(t, func() bool {
			fx.saver.mu.Lock()
			defer fx.saver.mu.Unlock()
			return len(fx.saver.calls) == 1
		}, 2*time.Second, 5*time.Millisecond)
		fx.Stop()
		fx.Stop() // a second stop is a no-op
	})
}

// blockingSaver signals entered on its first save and blocks it until
// release is closed; later saves pass straight through.
type blockingSaver struct {
	*fakeSaver
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingSaver) UpdateAppLinkLastUsed(appHash string, lastUsedAt int64) error {
	first := false
	s.once.Do(func() { first = true })
	if first {
		close(s.entered)
		<-s.release
	}
	return s.fakeSaver.UpdateAppLinkLastUsed(appHash, lastUsedAt)
}
