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

type client struct {
	batcherLock sync.RWMutex
	telemetry   anymetry.Service
	ctx         context.Context
	cancel      context.CancelFunc
	batcher     *mb.MB[anymetry.EnvelopedEvent]
}

func (c *client) startSendingBatchMessages() {
	ctx := c.ctx
	attempt := 0
	for {
		clientBatcher := c.getBatcher()
		if clientBatcher == nil {
			return
		}
		ctx = mb.CtxWithTimeLimit(ctx, sendingTimeLimit)
		msgs, err := clientBatcher.NewCond().
			WithMin(sendingQueueLimitMin).
			WithMax(sendingQueueLimitMax).
			Wait(ctx)

		if errors.Is(err, mb.ErrClosed) {
			return
		}

		err = c.sendNextBatch(clientBatcher, msgs)
		timeout := time.Second * 2
		if err == nil {
			attempt = 0
		} else {
			timeout = time.Second * 5 * time.Duration(attempt+1)
			if timeout > maxTimeout {
				timeout = maxTimeout
			}
			attempt++
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(timeout):
		}
	}
}

func (c *client) Close() {
	if c.getBatcher() == nil {
		return
	}

	c.cancel()

	c.setBatcher(nil)
}

func (c *client) getBatcher() *mb.MB[anymetry.EnvelopedEvent] {
	defer c.batcherLock.RUnlock()
	c.batcherLock.RLock()
	return c.batcher
}

func (c *client) setBatcher(batcher *mb.MB[anymetry.EnvelopedEvent]) {
	defer c.batcherLock.Unlock()
	c.batcherLock.Lock()
	c.batcher = batcher
}

// sendNextBatch sends one batch. A transient failure puts the batch back into
// batcher, so the next round retries it with the envelopes it was queued with.
// A permanent rejection (anymetry.ErrPermanent) drops the batch: sending the
// same events again cannot succeed.
func (c *client) sendNextBatch(batcher *mb.MB[anymetry.EnvelopedEvent], msgs []anymetry.EnvelopedEvent) error {
	clientBatcher := c.getBatcher()
	if clientBatcher == nil || len(msgs) == 0 {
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
	})
}
