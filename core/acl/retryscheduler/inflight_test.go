package retryscheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inFlight is a scheduler whose process waits for the test before it fails: the test acts
// while an item is in the hands of the handler.
type inFlight struct {
	*RetryScheduler[string]
	started chan string
	finish  chan struct{}

	mu        sync.Mutex
	processed []string
}

func newInFlight(t *testing.T) *inFlight {
	fx := &inFlight{started: make(chan string, 8), finish: make(chan struct{}, 8)}
	fx.RetryScheduler = NewRetryScheduler[string](
		func(_ context.Context, msg string) error {
			fx.mu.Lock()
			fx.processed = append(fx.processed, msg)
			fx.mu.Unlock()
			fx.started <- msg
			<-fx.finish
			return errors.New("failed")
		},
		func(string, error) bool { return true },
		Config{DefaultTimeout: 10 * time.Millisecond, MaxTimeout: 20 * time.Millisecond},
	)
	fx.Run()
	t.Cleanup(func() {
		close(fx.finish)
		_ = fx.Close()
	})
	return fx
}

func (fx *inFlight) waitStarted(t *testing.T) string {
	select {
	case msg := <-fx.started:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("the item was not processed")
		return ""
	}
}

func (fx *inFlight) seen() []string {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]string(nil), fx.processed...)
}

// settled waits until the handler has no item.
func (fx *inFlight) settled(t *testing.T) {
	require.Eventually(t, func() bool {
		fx.RetryScheduler.mu.Lock()
		defer fx.RetryScheduler.mu.Unlock()
		return fx.running == ""
	}, 5*time.Second, time.Millisecond)
}

func TestRetryScheduler_InFlight(t *testing.T) {
	t.Run("an item that is removed while it is processed is not scheduled again when it fails", func(t *testing.T) {
		// given: the item is in the hands of the handler
		fx := newInFlight(t)
		require.NoError(t, fx.Schedule("id1", "first", 0))
		require.Equal(t, "first", fx.waitStarted(t))

		// when: it is removed, and then fails with an error that is retried
		fx.Remove("id1")
		fx.finish <- struct{}{}

		// then: the handler is done with it and nothing is scheduled
		fx.settled(t)
		assert.True(t, fx.Idle())
		assert.Equal(t, []string{"first"}, fx.seen())
	})
	t.Run("an item scheduled again under the id while the old one is processed is kept: the failed one does not replace it", func(t *testing.T) {
		// given
		fx := newInFlight(t)
		require.NoError(t, fx.Schedule("id1", "old", 0))
		require.Equal(t, "old", fx.waitStarted(t))

		// when: a new item takes the id, far in the future, and the old one fails
		require.NoError(t, fx.Schedule("id1", "new", time.Hour))
		fx.finish <- struct{}{}

		// then: the new item stands as it was scheduled
		fx.settled(t)
		require.Equal(t, 1, fx.Len())
		fx.RetryScheduler.mu.Lock()
		item := *fx.items["id1"]
		fx.RetryScheduler.mu.Unlock()
		assert.Equal(t, "new", item.Value)
		assert.Equal(t, time.Hour, item.Timeout)
		assert.Equal(t, []string{"old"}, fx.seen())
	})
	t.Run("removed and scheduled again while processed: only the new item lives", func(t *testing.T) {
		// given
		fx := newInFlight(t)
		require.NoError(t, fx.Schedule("id1", "old", 0))
		require.Equal(t, "old", fx.waitStarted(t))

		// when
		fx.Remove("id1")
		require.NoError(t, fx.Schedule("id1", "new", 0))
		fx.finish <- struct{}{}

		// then
		require.Equal(t, "new", fx.waitStarted(t))
		fx.Remove("id1")
		fx.finish <- struct{}{}
		fx.settled(t)
		assert.True(t, fx.Idle())
		assert.Equal(t, []string{"old", "new"}, fx.seen())
	})
	t.Run("a removal of an earlier run does not stop the retries of a later one", func(t *testing.T) {
		// given: an item removed while processed, then scheduled again after it ended
		fx := newInFlight(t)
		require.NoError(t, fx.Schedule("id1", "first", 0))
		fx.waitStarted(t)
		fx.Remove("id1")
		fx.finish <- struct{}{}
		fx.settled(t)

		// when: it is scheduled again and fails
		require.NoError(t, fx.Schedule("id1", "second", 0))
		require.Equal(t, "second", fx.waitStarted(t))
		fx.finish <- struct{}{}

		// then: it is retried as ever
		require.Equal(t, "second", fx.waitStarted(t))
	})
	t.Run("an item that is not touched while processed is retried as before", func(t *testing.T) {
		// given
		fx := newInFlight(t)
		require.NoError(t, fx.Schedule("id1", "first", 0))
		fx.waitStarted(t)

		// when
		fx.finish <- struct{}{}

		// then
		require.Equal(t, "first", fx.waitStarted(t))
	})
}
