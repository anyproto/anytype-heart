package metrics

import (
	"sync"
	"time"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

const (
	pendingLimit   = 256
	pendingTimeout = 5 * time.Minute
)

// identity is the account part of an envelope.
type identity struct {
	userId   string
	deviceId string
}

func (i identity) empty() bool {
	return i.userId == "" && i.deviceId == ""
}

func (i identity) complete() bool {
	return i.userId != "" && i.deviceId != ""
}

func envelopeIdentity(envelope anymetry.Envelope) identity {
	return identity{userId: envelope.UserId, deviceId: envelope.DeviceId}
}

// pendingEvents holds events captured while the account identity was unknown
// (user_id and device_id both empty, as before the first account starts). Such
// an event adopts the next identity set after it was captured, never an older
// one and never a later one:
//
//   - When the identity becomes complete (both IDs set), that is an adoption:
//     every waiting event is stamped with it and released to the batch.
//   - An event captured before an adoption but arriving after it (a sampled
//     aggregate recorded later) is stamped with that adoption at once. The
//     generation captured with the event (the number of adoptions before it)
//     says which adoption is the next one for it.
//   - About timeout after the first event started waiting, the waiting events
//     are released stamped with whichever ID is set, or dropped when neither
//     is: the receiving proxy drops events without identity anyway.
//
// A released event also gets the current app version if it captured none: the
// binary doesn't change within a process. Everything else it captured, its
// insert_id, timestamp, platform and start version included, stays as it was.
//
// At most limit events wait; on overflow the oldest is dropped. Events captured
// with an identity, even a partial one, never wait here.
type pendingEvents struct {
	lock       sync.Mutex
	now        func() time.Time
	limit      int
	timeout    time.Duration
	identity   identity
	appVersion string     // the current app version, for released events that captured none
	adoptions  []identity // the identity each adoption stamped; its length is the generation
	waiting    []anymetry.EnvelopedEvent
	deadline   time.Time
	dropped    int // waiting events dropped on overflow since the last release
}

func newPendingEvents() *pendingEvents {
	return &pendingEvents{
		now:     time.Now,
		limit:   pendingLimit,
		timeout: pendingTimeout,
	}
}

// setAppVersion records the current app version.
func (p *pendingEvents) setAppVersion(version string) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.appVersion = version
}

// generation returns the number of adoptions so far. It is captured with
// every event, under the same lock as the identity it describes.
func (p *pendingEvents) generation() uint64 {
	p.lock.Lock()
	defer p.lock.Unlock()
	return uint64(len(p.adoptions))
}

// setIdentity records the current identity. When it becomes complete, the
// waiting events adopt it and are returned for the batch.
func (p *pendingEvents) setIdentity(id identity) []anymetry.EnvelopedEvent {
	p.lock.Lock()
	defer p.lock.Unlock()
	wasComplete := p.identity.complete()
	p.identity = id
	if wasComplete || !id.complete() {
		return nil
	}
	p.adoptions = append(p.adoptions, id)
	return p.releaseLocked(id)
}

// hold takes an event captured without identity at generation gen. It returns
// the events to send now: the event itself when its adoption has already
// happened, and any waiting events whose timeout has passed.
func (p *pendingEvents) hold(ev anymetry.EnvelopedEvent, gen uint64) []anymetry.EnvelopedEvent {
	p.lock.Lock()
	defer p.lock.Unlock()
	if gen < uint64(len(p.adoptions)) {
		return []anymetry.EnvelopedEvent{p.stampLocked(ev, p.adoptions[gen])}
	}
	released := p.expireLocked()
	if len(p.waiting) == 0 {
		p.deadline = p.now().Add(p.timeout)
	}
	if len(p.waiting) >= p.limit {
		copy(p.waiting, p.waiting[1:])
		p.waiting = p.waiting[:len(p.waiting)-1]
		p.dropped++
	}
	p.waiting = append(p.waiting, ev)
	return released
}

// expire returns the waiting events once their timeout has passed.
func (p *pendingEvents) expire() []anymetry.EnvelopedEvent {
	p.lock.Lock()
	defer p.lock.Unlock()
	return p.expireLocked()
}

func (p *pendingEvents) expireLocked() []anymetry.EnvelopedEvent {
	if len(p.waiting) == 0 || p.now().Before(p.deadline) {
		return nil
	}
	if p.identity.empty() {
		clientMetricsLog.Debugw("telemetry events without identity dropped on timeout",
			"events", len(p.waiting), "overflowDropped", p.dropped)
		p.waiting = nil
		p.deadline = time.Time{}
		p.dropped = 0
		return nil
	}
	return p.releaseLocked(p.identity)
}

func (p *pendingEvents) releaseLocked(id identity) []anymetry.EnvelopedEvent {
	if p.dropped > 0 {
		clientMetricsLog.Debugw("telemetry events without identity dropped on overflow", "events", p.dropped)
		p.dropped = 0
	}
	released := p.waiting
	for i := range released {
		released[i] = p.stampLocked(released[i], id)
	}
	p.waiting = nil
	p.deadline = time.Time{}
	return released
}

// stampLocked gives a released event the identity it adopts, and the current
// app version if it captured none. A captured app version is never replaced.
func (p *pendingEvents) stampLocked(ev anymetry.EnvelopedEvent, id identity) anymetry.EnvelopedEvent {
	ev.Envelope.UserId = id.userId
	ev.Envelope.DeviceId = id.deviceId
	if ev.Envelope.AppVersion == "" {
		ev.Envelope.AppVersion = p.appVersion
	}
	return ev
}
