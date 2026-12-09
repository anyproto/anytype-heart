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

// sampledEvent is a sampled event on its way to aggregation, with the envelope
// captured when SendSampled was called.
type sampledEvent struct {
	event    SamplableEvent
	envelope anymetry.Envelope
}

// aggregationKey identifies one aggregate of sampled events.
//
// The envelope is part of the key, so events queued under different envelopes
// (another account after a switch, another version after an upgrade) are never
// merged into one aggregate. An aggregate's envelope is therefore the one
// frozen when its first event arrived, and every event merged into it carries
// the same envelope. Keying was chosen over flushing on an envelope change: it
// needs no extra flush path, and events from two envelopes that interleave
// (for example around a switch) don't force a flush on every change.
type aggregationKey struct {
	envelope anymetry.Envelope
	key      string
}

type client struct {
	lock             sync.RWMutex
	batcherLock      sync.RWMutex
	telemetry        anymetry.Service
	aggregatableMap  map[aggregationKey]SamplableEvent
	aggregatableChan chan sampledEvent
	ctx              context.Context
	cancel           context.CancelFunc
	batcher          *mb.MB[anymetry.EnvelopedEvent]
}

func (c *client) startAggregating() {
	ctx := c.ctx
	go func() {
		ticker := time.NewTicker(sendInterval)
		for {
			select {
			case <-ticker.C:
				c.recordAggregatedData()
			case ev := <-c.aggregatableChan:
				c.aggregate(ev)
			case <-ctx.Done():
				c.recordAggregatedData()
				// we close here so that we are sure that we don't lose the aggregated data
				clientBatcher := c.getBatcher()
				if clientBatcher != nil {
					err := clientBatcher.Close()
					if err != nil {
						clientMetricsLog.Errorf("failed to close batcher")
					}
				}
				return
			}
		}
	}()
}

// aggregate merges a sampled event into the aggregate for its key and envelope.
func (c *client) aggregate(ev sampledEvent) {
	c.lock.Lock()
	defer c.lock.Unlock()

	key := aggregationKey{envelope: ev.envelope, key: ev.event.Key()}
	other, ok := c.aggregatableMap[key]
	var newEv SamplableEvent
	if !ok {
		newEv = ev.event
	} else {
		newEv = ev.event.Aggregate(other)
	}
	c.aggregatableMap[key] = newEv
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
		_ = batcher.TryAdd(msgs...) //nolint:errcheck
	}
	return fmt.Errorf("send telemetry batch: %w", err)
}

func (c *client) recordAggregatedData() {
	c.lock.Lock()
	toSend := c.aggregatableMap
	c.aggregatableMap = make(map[aggregationKey]SamplableEvent)
	c.lock.Unlock()
	for key, ev := range toSend {
		c.send(ev, key.envelope)
	}
}

func (c *client) sendSampled(ev SamplableEvent, envelope anymetry.Envelope) {
	select {
	case c.aggregatableChan <- sampledEvent{event: ev, envelope: envelope}:
	default:
	}
}

// send queues an event with the envelope captured when it entered the pipeline.
// Every event, direct or a recorded aggregate, enters the batch here, so this
// is where its insert_id is generated; a requeued batch keeps it.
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
