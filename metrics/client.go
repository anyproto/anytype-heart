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

// capture is what an event freezes when it enters the pipeline: its envelope,
// and the number of identity adoptions before it (see pendingEvents), which
// says which identity it adopts if it was captured without one.
type capture struct {
	envelope    anymetry.Envelope
	identityGen uint64
}

// sampledEvent is a sampled event on its way to aggregation, with what was
// captured when SendSampled was called.
type sampledEvent struct {
	event   SamplableEvent
	capture capture
}

// aggregationKey identifies one aggregate of sampled events.
//
// The capture is part of the key, so events queued under different envelopes
// (another account after a switch, another version after an upgrade) are never
// merged into one aggregate. An aggregate's envelope is therefore the one
// frozen when its first event arrived, and every event merged into it carries
// the same envelope. Keying was chosen over flushing on an envelope change: it
// needs no extra flush path, and events from two envelopes that interleave
// (for example around a switch) don't force a flush on every change. An
// aggregate captured without identity follows the pendingEvents rule when it
// is recorded.
type aggregationKey struct {
	capture capture
	key     string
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
	pending          *pendingEvents
}

func (c *client) startAggregating() {
	ctx := c.ctx
	go func() {
		ticker := time.NewTicker(sendInterval)
		for {
			select {
			case <-ticker.C:
				c.recordAggregatedData()
				c.releaseExpired()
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

	key := aggregationKey{capture: ev.capture, key: ev.event.Key()}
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
		c.send(ev, key.capture)
	}
}

func (c *client) sendSampled(ev SamplableEvent, captured capture) {
	select {
	case c.aggregatableChan <- sampledEvent{event: ev, capture: captured}:
	default:
	}
}

// send queues an event with what was captured when it entered the pipeline.
// Every event, direct or a recorded aggregate, comes through here, so this is
// where its insert_id is generated; a requeued batch keeps it. An event
// captured without identity waits in c.pending for the next identity set,
// even before the batcher runs, instead of entering the batch.
func (c *client) send(e anymetry.Event, captured capture) {
	if e == nil {
		return
	}
	e.SetTimestamp()
	ev := anymetry.EnvelopedEvent{
		Event:    e,
		Envelope: captured.envelope,
		InsertId: uuid.NewString(),
	}
	if envelopeIdentity(captured.envelope).empty() {
		c.enqueue(c.pending.hold(ev, captured.identityGen)...)
		return
	}
	c.enqueue(ev)
}

// setIdentity tells the pending events about the current identity and
// queues the ones that adopt it.
func (c *client) setIdentity(id identity) {
	c.enqueue(c.pending.setIdentity(id)...)
}

// releaseExpired queues the pending events whose timeout has passed.
func (c *client) releaseExpired() {
	c.enqueue(c.pending.expire()...)
}

func (c *client) enqueue(events ...anymetry.EnvelopedEvent) {
	if len(events) == 0 {
		return
	}
	clientBatcher := c.getBatcher()
	if clientBatcher == nil {
		return
	}
	_ = clientBatcher.TryAdd(events...) //nolint:errcheck
}
