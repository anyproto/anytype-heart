package metrics

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// virtualClock is a clock the test moves by hand. The worker reports every
// wait it asks for on waits, and that it is about to wait on an empty queue on
// idle; both channels are unbuffered, so a busy worker (a POST in flight) just
// keeps the driver waiting, instead of looking idle.
type virtualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []virtualTimer
	waits  chan time.Duration
	idle   chan struct{}
}

type virtualTimer struct {
	at time.Time
	ch chan time.Time
}

func newVirtualClock() *virtualClock {
	return &virtualClock{
		now:   time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		waits: make(chan time.Duration),
		idle:  make(chan struct{}),
	}
}

func (c *virtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *virtualClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	c.timers = append(c.timers, virtualTimer{at: c.now.Add(d), ch: ch})
	c.mu.Unlock()
	c.waits <- d
	return ch
}

func (c *virtualClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.timers[:0]
	for _, timer := range c.timers {
		if timer.at.After(c.now) {
			kept = append(kept, timer)
			continue
		}
		timer.ch <- c.now
	}
	c.timers = kept
}

// drive lets every wait the worker asks for pass at once, for up to horizon
// of virtual time, and returns the waits in order. It returns when the worker
// is about to wait on an empty queue after its first wait; an idle signal
// before that is the worker starting up.
func (c *virtualClock) drive(t *testing.T, horizon time.Duration) []time.Duration {
	t.Helper()
	start := c.Now()
	var waits []time.Duration
	for c.Now().Sub(start) < horizon {
		select {
		case d := <-c.waits:
			waits = append(waits, d)
			c.advance(d)
		case <-c.idle:
			if len(waits) > 0 {
				return waits
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the worker neither waited nor went idle; waits so far: %v", waits)
		}
	}
	return waits
}

// retryFixture runs the real worker on a virtual clock and records the
// virtual time of every POST, relative to the start.
type retryFixture struct {
	*fixture
	clock *virtualClock
	start time.Time
	mu    sync.Mutex
	at    []time.Duration
	// hold, when set before the first event is sent, runs for request n
	// before it is answered
	hold func(n int)
}

func newRetryFixture(t *testing.T, statuses ...int) *retryFixture {
	clock := newVirtualClock()
	rf := &retryFixture{fixture: newFixture(t, statuses...), clock: clock, start: clock.Now()}
	rf.client.clock = clock
	rf.client.idleHook = func(queued int) {
		if queued == 0 {
			clock.idle <- struct{}{}
		}
	}
	rf.server.onRequest = func(n int) {
		rf.mu.Lock()
		rf.at = append(rf.at, clock.Now().Sub(rf.start))
		rf.mu.Unlock()
		if rf.hold != nil {
			rf.hold(n)
		}
	}
	rf.switchTo(envelopeA)
	rf.Run()
	run := rf.client.currentRun()
	t.Cleanup(func() {
		rf.Close()
		// a worker blocked on reporting to the clock still has to exit
		for {
			select {
			case <-run.done:
				return
			case <-clock.waits:
			case <-clock.idle:
			}
		}
	})
	return rf
}

// posts returns the virtual time of every POST so far.
func (rf *retryFixture) posts() []time.Duration {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	return append([]time.Duration(nil), rf.at...)
}

// sendFullBatch queues a full batch, so the worker posts it without waiting
// for more events.
func (fx *fixture) sendFullBatch() {
	for i := 0; i < sendingQueueLimitMin; i++ {
		fx.Send(&namedEvent{name: "event"})
	}
}

func TestClient_RetrySchedule(t *testing.T) {
	type schedule struct {
		firstDay    int
		afterOneDay int
	}
	scheduleOf := func(posts []time.Duration) schedule {
		var got schedule
		for _, at := range posts {
			if at <= 24*time.Hour {
				got.firstDay++
			} else {
				got.afterOneDay++
			}
		}
		return got
	}
	// backoff from 5 s doubling to the 1 h cap: 10 attempts in the first
	// 85 min, then one an hour until the events expire at 24 h
	constant429 := schedule{firstDay: 33, afterOneDay: 0}

	t.Run("a constant 429 costs a bounded number of attempts, and none after 24 h", func(t *testing.T) {
		// given
		fx := newRetryFixture(t)
		fx.server.fallback = http.StatusTooManyRequests

		// when
		fx.sendFullBatch()
		fx.clock.drive(t, 30*time.Hour)

		// then
		assert.Equal(t, constant429, scheduleOf(fx.posts()))
	})

	t.Run("a slow POST does not end the schedule early", func(t *testing.T) {
		// given: the first answer takes a while, as on a slow runner
		fx := newRetryFixture(t)
		fx.server.fallback = http.StatusTooManyRequests
		fx.hold = func(n int) {
			if n == 0 {
				time.Sleep(1500 * time.Millisecond)
			}
		}

		// when
		fx.sendFullBatch()
		fx.clock.drive(t, 30*time.Hour)

		// then
		assert.Equal(t, constant429, scheduleOf(fx.posts()))
	})

	t.Run("a batch rejected for good does not delay the next one", func(t *testing.T) {
		// given: an outage of ten 503s, then a 413 for the batch, while
		// fresh events arrive
		statuses := make([]int, 0, 11)
		for i := 0; i < 10; i++ {
			statuses = append(statuses, http.StatusServiceUnavailable)
		}
		statuses = append(statuses, http.StatusRequestEntityTooLarge)
		fx := newRetryFixture(t, statuses...)
		fx.hold = func(n int) {
			if n == 10 {
				fx.sendFullBatch()
			}
		}
		// the endpoint answered: the next batch goes after the pause that
		// follows any answered batch, not after the outage's backoff
		want := successDelay

		// when
		fx.sendFullBatch()
		fx.clock.drive(t, 4*time.Hour)

		// then
		posts := fx.posts()
		require.Len(t, posts, 12)
		assert.Equal(t, want, posts[11]-posts[10])
	})

	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status)+": Retry-After is honoured", func(t *testing.T) {
			// given: one refusal asking for 10 minutes, then success
			fx := newRetryFixture(t, status)
			fx.server.retryAfter = "600"
			want := []time.Duration{0, 10 * time.Minute}

			// when
			fx.sendFullBatch()
			fx.clock.drive(t, time.Hour)

			// then: the retry waited what the endpoint asked for
			assert.Equal(t, want, fx.posts())
		})
	}
}

func TestClient_DropsEventsPastTheRetryHorizon(t *testing.T) {
	// given: an event queued 25 h ago, still waiting, and a fresh one
	fx := newFixture(t)
	clock := newVirtualClock()
	fx.client.clock = clock
	fx.switchTo(envelopeA)
	fx.Send(&namedEvent{name: "queued 25 h ago"})
	clock.advance(25 * time.Hour)
	fx.Send(&namedEvent{name: "fresh"})
	want := [][]sentEvent{{{EventType: "fresh", Properties: "{}", Envelope: envelopeA}}}

	// when
	err := fx.flush()

	// then
	require.NoError(t, err)
	assert.Equal(t, want, fx.server.received())
	assert.Equal(t, 0, fx.client.getBatcher().Len())
}

func TestClient_QueueAgeIsWallClock(t *testing.T) {
	t.Run("the queue time carries no monotonic reading", func(t *testing.T) {
		// given: the real clock, whose monotonic reading stops while a Mac
		// sleeps; an age computed from it would not grow over the sleep
		fx := newFixture(t)
		fx.switchTo(envelopeA)

		// when
		fx.Send(&namedEvent{name: "event"})

		// then
		queued := fx.client.getBatcher().GetAll()
		require.Len(t, queued, 1)
		at := queued[0].QueuedAt
		assert.True(t, at == at.Round(0), "QueuedAt %v must be wall clock only", at)
	})

	t.Run("an event exactly 24 h old is dropped", func(t *testing.T) {
		// given
		fx := newFixture(t)
		clock := newVirtualClock()
		fx.client.clock = clock
		fx.switchTo(envelopeA)
		fx.Send(&namedEvent{name: "queued 24 h ago"})
		clock.advance(24 * time.Hour)

		// when
		err := fx.flush()

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.server.received())
	})
}
