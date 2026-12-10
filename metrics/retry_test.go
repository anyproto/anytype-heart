package metrics

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// virtualClock is a clock the test moves by hand. Every wait the worker asks
// for is reported on waits and fires once the test advances past it.
type virtualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []virtualTimer
	waits  chan time.Duration
}

type virtualTimer struct {
	at time.Time
	ch chan time.Time
}

func newVirtualClock() *virtualClock {
	return &virtualClock{
		now:   time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		waits: make(chan time.Duration, 16),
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
// of virtual time, and returns the waits in order. It stops early when the
// worker waits for events rather than for time.
func (c *virtualClock) drive(horizon time.Duration) []time.Duration {
	start := c.Now()
	var waits []time.Duration
	for c.Now().Sub(start) < horizon {
		select {
		case d := <-c.waits:
			waits = append(waits, d)
			c.advance(d)
		case <-time.After(time.Second):
			return waits
		}
	}
	return waits
}

// newRetryFixture starts the real worker on a virtual clock and records the
// virtual time of every POST, relative to the start.
func newRetryFixture(t *testing.T, statuses ...int) (*fixture, *virtualClock, func() []time.Duration) {
	fx := newFixture(t, statuses...)
	clock := newVirtualClock()
	fx.client.clock = clock
	start := clock.Now()
	var (
		mu    sync.Mutex
		posts []time.Duration
	)
	fx.server.onRequest = func(int) {
		mu.Lock()
		defer mu.Unlock()
		posts = append(posts, clock.Now().Sub(start))
	}
	fx.switchTo(envelopeA)
	fx.Run()
	run := fx.client.currentRun()
	t.Cleanup(func() {
		fx.Close()
		<-run.done
	})
	return fx, clock, func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), posts...)
	}
}

// sendFullBatch queues a full batch, so the worker posts it without waiting
// for more events.
func (fx *fixture) sendFullBatch() {
	for i := 0; i < sendingQueueLimitMin; i++ {
		fx.Send(&namedEvent{name: "event"})
	}
}

func TestClient_RetrySchedule(t *testing.T) {
	t.Run("a constant 429 costs a bounded number of attempts, and none after 24 h", func(t *testing.T) {
		// given
		fx, clock, posts := newRetryFixture(t)
		fx.server.fallback = http.StatusTooManyRequests
		type schedule struct {
			firstDay    int
			afterOneDay int
		}
		// backoff from 5 s doubling to the 1 h cap: 10 attempts in the first
		// 85 min, then one an hour until the events expire at 24 h
		want := schedule{firstDay: 33, afterOneDay: 0}

		// when
		fx.sendFullBatch()
		clock.drive(30 * time.Hour)

		// then
		var got schedule
		for _, at := range posts() {
			if at <= 24*time.Hour {
				got.firstDay++
			} else {
				got.afterOneDay++
			}
		}
		assert.Equal(t, want, got)
	})

	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status)+": Retry-After is honoured", func(t *testing.T) {
			// given: one refusal asking for 10 minutes, then success
			fx, clock, posts := newRetryFixture(t, status)
			fx.server.retryAfter = "600"
			want := []time.Duration{0, 10 * time.Minute}

			// when
			fx.sendFullBatch()
			clock.drive(time.Hour)

			// then: the retry waited what the endpoint asked for
			assert.Equal(t, want, posts())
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
