package metrics

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cheggaaa/mb/v3"
	"github.com/google/uuid"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

var (
	sendingTimeLimit     = time.Minute
	sendingQueueLimitMin = 10
	sendingQueueLimitMax = 100
)

const (
	// successDelay is the pause after a delivered batch.
	successDelay = 2 * time.Second
	// retryBaseDelay is the wait after a failed attempt; it doubles with every
	// further consecutive failure, up to maxRetryDelay.
	retryBaseDelay = 5 * time.Second
	maxRetryDelay  = time.Hour
	// maxEventAge is how long an event is retried: once it has waited in the
	// queue this long, it is dropped. With the backoff above, an outage costs
	// at most about 33 attempts per event.
	maxEventAge = 24 * time.Hour
)

type client struct {
	lock      sync.RWMutex
	telemetry anymetry.Service
	run       *run  // nil when not running
	clock     clock // nil: the real clock
	// idleHook, set by tests only, runs each time the worker is about to
	// wait on its queue, with the number of events queued at that moment
	idleHook func(queued int)
}

// clock is the time source of the batch worker's waits and of the queue
// times of events; tests replace it with a virtual one.
type clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

func (c *client) now() time.Time {
	if c.clock == nil {
		return time.Now()
	}
	return c.clock.Now()
}

func (c *client) after(d time.Duration) <-chan time.Time {
	if c.clock == nil {
		return time.After(d)
	}
	return c.clock.After(d)
}

// run is one Run..Close cycle of a client: its queue, and the context that
// stops its worker. The worker only ever uses its own run, never the client's
// current one, so a worker still winding down after Close (a failed start,
// say) can't reach the queue of the next Run.
type run struct {
	ctx     context.Context
	cancel  context.CancelFunc
	batcher *mb.MB[anymetry.EnvelopedEvent]
	done    chan struct{} // closed when the worker has exited
}

// start begins a run with its own queue and worker.
func (c *client) start() *run {
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{
		ctx:     ctx,
		cancel:  cancel,
		batcher: mb.New[anymetry.EnvelopedEvent](eventsLimit),
		done:    make(chan struct{}),
	}
	c.lock.Lock()
	c.run = r
	c.lock.Unlock()
	go c.sendBatches(r)
	return r
}

// sendBatches is the worker of run r: it sends r's queue in batches until r
// is closed. A batch goes out once it is full or has waited sendingTimeLimit;
// after a transient failure, the retry waits for the backoff instead
// (retryDelay).
func (c *client) sendBatches(r *run) {
	defer close(r.done)
	waitCtx := mb.CtxWithTimeLimit(r.ctx, sendingTimeLimit)
	failures := 0
	for {
		cond := r.batcher.NewCond().WithMax(sendingQueueLimitMax)
		var (
			msgs []anymetry.EnvelopedEvent
			err  error
		)
		if c.idleHook != nil {
			c.idleHook(r.batcher.Len())
		}
		if failures == 0 {
			msgs, err = cond.WithMin(sendingQueueLimitMin).Wait(waitCtx)
		} else {
			// retrying: the backoff has decided when, take what is queued
			msgs, err = cond.WithMin(1).Wait(r.ctx)
		}
		if err != nil {
			// the queue is closed or the run is cancelled
			return
		}

		delay := successDelay
		if err := c.sendNextBatch(r.batcher, msgs); err != nil && !errors.Is(err, anymetry.ErrPermanent) {
			failures++
			delay = retryDelay(failures, err)
		} else {
			// delivered, or rejected for good and dropped: either way the
			// endpoint answered, so the next batch owes nothing to a backoff
			failures = 0
		}
		select {
		case <-r.ctx.Done():
			return
		case <-c.after(delay):
		}
	}
}

// retryDelay is the wait before the next attempt after the given number of
// consecutive failures: exponential from retryBaseDelay, capped at
// maxRetryDelay, or longer if the endpoint asked for it with Retry-After (up
// to maxEventAge, past which the events are dropped anyway).
func retryDelay(failures int, err error) time.Duration {
	delay := maxRetryDelay
	if failures <= 20 {
		if backoff := retryBaseDelay << (failures - 1); backoff < maxRetryDelay {
			delay = backoff
		}
	}
	var statusErr *anymetry.StatusError
	if errors.As(err, &statusErr) && statusErr.RetryAfter > delay {
		delay = min(statusErr.RetryAfter, maxEventAge)
	}
	return delay
}

// Close ends the current run: its worker stops and its queue is closed.
// Whatever that worker still does while winding down stays within its run.
func (c *client) Close() {
	c.lock.Lock()
	r := c.run
	c.run = nil
	c.lock.Unlock()
	if r == nil {
		return
	}
	r.cancel()
	_ = r.batcher.Close()
}

// currentRun returns the run in progress, nil when the client isn't running.
func (c *client) currentRun() *run {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.run
}

// getBatcher returns the queue of the run in progress, nil when the client
// isn't running.
func (c *client) getBatcher() *mb.MB[anymetry.EnvelopedEvent] {
	if r := c.currentRun(); r != nil {
		return r.batcher
	}
	return nil
}

// sendNextBatch sends one batch. A transient failure puts the batch back into
// batcher, so the next round retries it with the envelopes it was queued with.
// A permanent rejection (anymetry.ErrPermanent) drops the batch: sending the
// same events again cannot succeed.
func (c *client) sendNextBatch(batcher *mb.MB[anymetry.EnvelopedEvent], msgs []anymetry.EnvelopedEvent) error {
	msgs = c.dropExpired(msgs)
	if len(msgs) == 0 {
		return nil
	}

	err := c.telemetry.SendEvents(msgs)
	if err == nil {
		clientMetricsLog.
			With("messages sent", len(msgs)).
			Debug("events sent to telemetry")
		return nil
	}
	if errors.Is(err, anymetry.ErrPermanent) {
		clientMetricsLog.Warnw("telemetry batch dropped", "events", len(msgs), "error", err)
		return fmt.Errorf("send telemetry batch: %w", err)
	}
	if batcher != nil {
		requeue(batcher, msgs)
	}
	return fmt.Errorf("send telemetry batch: %w", err)
}

// dropExpired drops the events that have waited in the queue for maxEventAge
// or longer, by the wall clock, so a sustained outage costs a bounded number
// of attempts.
func (c *client) dropExpired(msgs []anymetry.EnvelopedEvent) []anymetry.EnvelopedEvent {
	now := c.now().Round(0)
	kept := make([]anymetry.EnvelopedEvent, 0, len(msgs))
	for _, msg := range msgs {
		if !msg.QueuedAt.IsZero() && now.Sub(msg.QueuedAt) >= maxEventAge {
			continue
		}
		kept = append(kept, msg)
	}
	if dropped := len(msgs) - len(kept); dropped > 0 {
		clientMetricsLog.Warnw("telemetry events dropped: not delivered within the retry horizon", "events", dropped)
	}
	return kept
}

// requeue puts a batch that failed transiently back into batcher for the next
// round. The events go back one by one: the queue may have filled up during
// the POST, and adding the batch at once would fail for all of it. What fits
// is retried; the rest is dropped and counted.
func requeue(batcher *mb.MB[anymetry.EnvelopedEvent], msgs []anymetry.EnvelopedEvent) {
	var (
		dropped int
		lastErr error
	)
	for _, msg := range msgs {
		if err := batcher.TryAdd(msg); err != nil {
			dropped++
			lastErr = err
		}
	}
	if dropped > 0 {
		clientMetricsLog.Warnw("telemetry events dropped on requeue", "events", dropped, "error", lastErr)
	}
}

// send queues an event with the envelope captured when it entered the pipeline.
// Every event enters the batch here, so this is where its insert_id is
// generated; a requeued batch keeps it.
func (c *client) send(e anymetry.Event, envelope anymetry.Envelope) {
	if e == nil {
		return
	}
	e.SetTimestamp()
	clientBatcher := c.getBatcher()
	if clientBatcher == nil {
		return
	}
	_ = clientBatcher.TryAdd(anymetry.EnvelopedEvent{ //nolint:errcheck
		Event:    e,
		Envelope: envelope,
		InsertId: uuid.NewString(),
		// wall clock only (Round(0) drops the monotonic reading): the
		// monotonic clock stops while a Mac sleeps, and the queue age must
		// grow over a sleep for an old event to expire
		QueuedAt: c.now().Round(0),
	})
}
