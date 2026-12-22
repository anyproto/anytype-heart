package payments

/*
AI generated

Name: Membership status watch
Scope: part of the payments component (V2 mode only)

## Responsibility
- Holds the payment node's WatchStatus stream open while the account waits
  for a change: inside the forced-poll windows the refresh controller admits
- Turns every Snapshot and Update into a status-only fetch (hintFetcher) and,
  for a grant in force, into the guarded ExpectGrants
- Never writes the cache: commitV2 stays the only writer

## Documentation
The window is the latest deadline among the controller's accepted admissions.
It ends at that deadline only: a change stops forced polling, not the stream.
Forced polling is unchanged, so a node without the stream costs nothing.
*/

import (
	"context"
	"errors"
	"io"
	"math/rand"
	"sync"
	"time"

	ppclient2 "github.com/anyproto/any-sync/paymentservice/paymentserviceclient2"
	proto "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"
	"go.uber.org/atomic"
)

var (
	// watchOpenTimeout bounds the dial, then the wait for the Snapshot. After
	// it the stream is silent until a change: the node ends every stream after
	// its lifetime (10 min ± 1 min), which bounds a stuck one.
	watchOpenTimeout = 45 * time.Second
	// watchUnsupportedRetry: no node has the stream, or it is switched off
	watchUnsupportedRetry = 5 * time.Minute
	watchLimitRetry       = 30 * time.Second
	// watchMinStreamLife: a stream works once it has been open this long with
	// its Snapshot. Only then does the node's end count as normal and the
	// backoff start over; a healthy node ends streams after 10 min ± 1 min.
	watchMinStreamLife = time.Minute
	// watchEndedMinRetry, watchEndedMaxRetry: the random delay after the node
	// ended a stream that worked
	watchEndedMinRetry = time.Second
	watchEndedMaxRetry = 5 * time.Second
	// watchMaxNodeSkips bounds the immediate retries after nodes that answer
	// that they have no stream; a network has two or three payment nodes
	watchMaxNodeSkips = 4
	// watchBackoff: delays after consecutive transient failures, each ±25%
	watchBackoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}
)

var (
	errWatchNoSnapshot = errors.New("membership watch: no snapshot from the payment node")
	errWatchProtocol   = errors.New("membership watch: the first event is not a snapshot")
)

type watchState int32

const (
	// watchClosed: no window
	watchClosed watchState = iota
	watchDialing
	watchOpen
	// watchWaiting: a window is open and the next attempt waits
	watchWaiting
)

func (s watchState) String() string {
	switch s {
	case watchDialing:
		return "dialing"
	case watchOpen:
		return "open"
	case watchWaiting:
		return "backoff"
	default:
		return "closed"
	}
}

type watchFail int

const (
	watchFailUnsupported watchFail = iota
	watchFailDisabled
	watchFailLimit
	watchFailTransient
	watchFailProtocol
	watchFailCount
)

func (f watchFail) String() string {
	switch f {
	case watchFailUnsupported:
		return "unsupported"
	case watchFailDisabled:
		return "disabled"
	case watchFailLimit:
		return "limit"
	case watchFailProtocol:
		return "protocol"
	default:
		return "transient"
	}
}

// classifyWatchErr returns the kind of a failed attempt and the fixed delay
// before the next one; 0 means the transient backoff
func classifyWatchErr(err error) (kind watchFail, delay time.Duration) {
	switch {
	case errors.Is(err, ppclient2.ErrStatusWatchUnsupported):
		// also when the network lists no payment node
		return watchFailUnsupported, watchUnsupportedRetry
	case errors.Is(err, proto.ErrStatusWatchDisabled):
		return watchFailDisabled, watchUnsupportedRetry
	case errors.Is(err, proto.ErrStatusWatchLimit):
		return watchFailLimit, watchLimitRetry
	case errors.Is(err, errWatchProtocol):
		return watchFailProtocol, 0
	default:
		return watchFailTransient, 0
	}
}

// watchEventKinds are the event kinds counted in the stats
var watchEventKinds = []proto.MembershipV2_WatchStatusEvent_Kind{
	proto.MembershipV2_WatchStatusEvent_Snapshot,
	proto.MembershipV2_WatchStatusEvent_Update,
}

type watchStats struct {
	opens        atomic.Int64
	fails        [watchFailCount]atomic.Int64
	events       [proto.MembershipV2_WatchStatusEvent_Update + 1]atomic.Int64
	degradedSeen atomic.Int64
}

type watchEndReason int

const (
	// watchEndError: the open or the stream failed (watchEnd.err)
	watchEndError watchEndReason = iota
	watchEndStop
	watchEndDeadline
	watchEndKick
	// watchEndEnded: the node ended a stream that worked
	watchEndEnded
)

func (r watchEndReason) String() string {
	switch r {
	case watchEndStop:
		return "stop"
	case watchEndDeadline:
		return "deadline"
	case watchEndKick:
		return "kick"
	case watchEndEnded:
		return "ended"
	default:
		return "error"
	}
}

// watchEnd is how one attempt ended
type watchEnd struct {
	reason watchEndReason
	err    error
	// peer and opened are set when the stream was opened
	peer   string
	opened clockReading
	// snapshot: the stream sent its Snapshot
	snapshot bool
}

// watchMsg is what the reader of one attempt tells the loop: the stream is
// open (peer), an event, or the error that ended it
type watchMsg struct {
	peer string
	ev   *proto.MembershipV2_WatchStatusEvent
	err  error
}

// statusWatch keeps the status stream open inside the waiting window. One
// goroutine (loop) owns the state machine; each attempt has a reader that
// opens the stream, receives and closes it exactly once.
type statusWatch struct {
	ctx    context.Context
	cancel context.CancelFunc
	// open must return when its context is canceled
	open func(ctx context.Context) (ppclient2.StatusStream, error)
	// requestFetch asks for a status fetch that starts after the call
	requestFetch func()
	// expectGrants is told that the node reports a grant in force, once
	// per grant revision
	expectGrants func()
	// grantRevision is the last one expectGrants was told of; owned by the
	// loop
	grantRevision uint64
	// localOnly: no window is ever opened
	localOnly func() bool
	now       func() clockReading
	newTimer  func(d time.Duration) (c <-chan time.Time, stop func())
	// rnd is in [0, 1)
	rnd    func() float64
	wakeCh chan struct{}
	done   chan struct{}

	mu        sync.Mutex
	started   bool
	hasWindow bool
	deadline  clockReading
	// gen counts the windows: an attempt belongs to the one it began in
	gen uint64
	// retryAt: no attempt before it; it outlives the window (unsupported)
	hasRetryAt bool
	retryAt    clockReading
	// kicked: reconnect now, set by Kick and consumed by the loop
	kicked bool
	// failures: consecutive transient failures since the last stream that
	// worked (watchMinStreamLife)
	failures int
	// skips: immediate retries in a row after nodes without the stream
	skips int
	// failing: the previous attempt failed (log transitions only)
	failing bool
	state   watchState
	peer    string

	stats watchStats
}

func newStatusWatch(parent context.Context, open func(ctx context.Context) (ppclient2.StatusStream, error), requestFetch, expectGrants func()) *statusWatch {
	ctx, cancel := context.WithCancel(parent)
	return &statusWatch{
		ctx:          ctx,
		cancel:       cancel,
		open:         open,
		requestFetch: requestFetch,
		expectGrants: expectGrants,
		now:          systemClock,
		newTimer:     newWatchTimer,
		rnd:          rand.Float64,
		wakeCh:       make(chan struct{}, 1),
		done:         make(chan struct{}),
	}
}

func newWatchTimer(d time.Duration) (c <-chan time.Time, stop func()) {
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}

func (w *statusWatch) Start() {
	w.mu.Lock()
	w.started = true
	w.mu.Unlock()
	go w.loop()
}

// Stop ends the watch from any state (waiting, dialing, receiving, backing
// off) and waits for the stream to be closed
func (w *statusWatch) Stop() {
	if w == nil {
		return
	}
	w.cancel()
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if started {
		<-w.done
	}
}

// Extend opens the window or moves its end to deadline if that is later. The
// window is never shortened. It never blocks.
func (w *statusWatch) Extend(deadline clockReading) {
	if w.localOnly != nil && w.localOnly() {
		return
	}
	w.mu.Lock()
	opened, left := w.extendLocked(deadline)
	w.mu.Unlock()
	if opened {
		log.Infow("membership watch: window opened", "left", left)
	}
	w.wake()
}

func (w *statusWatch) extendLocked(deadline clockReading) (opened bool, left time.Duration) {
	now := w.now()
	opened = !w.hasWindow || now.reached(w.deadline)
	if opened {
		// an attempt of the window before, which may have ended during a
		// suspend without the loop seeing it, is not of this one
		w.gen++
		w.hasWindow, w.deadline = true, deadline
		// and its failures are not this one's; a wait already set stays
		w.failures, w.skips, w.failing = 0, 0, false
	} else {
		w.deadline = w.deadline.later(deadline)
	}
	return opened, now.until(w.deadline)
}

// Kick reconnects now if a window is open: the connection may be dead after
// a network change or a suspend. The new stream's Snapshot refreshes. A
// window that ended during a suspend is closed: its timer paused with the
// monotonic clock. It never blocks.
func (w *statusWatch) Kick() {
	if w == nil {
		return
	}
	w.mu.Lock()
	has := w.hasWindow
	if has && !w.now().reached(w.deadline) {
		w.kicked = true
	}
	w.mu.Unlock()
	if has {
		w.wake()
	}
}

func (w *statusWatch) wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *statusWatch) loop() {
	defer close(w.done)
	defer w.setState(watchClosed, "")
	for w.ctx.Err() == nil {
		wait, open := w.nextAttempt()
		if open && wait == 0 {
			w.attempt()
			continue
		}
		if !w.sleep(wait, open) {
			return
		}
	}
}

// nextAttempt returns how long to wait before the next attempt; open=false
// means there is no window, so only Extend can start one
func (w *statusWatch) nextAttempt() (wait time.Duration, open bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if !w.hasWindow || now.reached(w.deadline) {
		if w.hasWindow {
			log.Info("membership watch: window ended")
		}
		w.hasWindow, w.kicked, w.failures, w.skips, w.failing = false, false, 0, 0, false
		w.state = watchClosed
		return 0, false
	}
	if w.kicked {
		w.kicked, w.hasRetryAt = false, false
	}
	if w.hasRetryAt && !now.reached(w.retryAt) {
		w.state = watchWaiting
		// the window may end first
		return min(now.until(w.retryAt), now.until(w.deadline)), true
	}
	w.hasRetryAt = false
	return 0, true
}

// sleep waits for a wake or, if timed, for wait; false when stopped
func (w *statusWatch) sleep(wait time.Duration, timed bool) bool {
	var c <-chan time.Time
	if timed {
		var stop func()
		c, stop = w.newTimer(wait)
		defer stop()
	}
	select {
	case <-w.ctx.Done():
		return false
	case <-w.wakeCh:
	case <-c:
	}
	return true
}

// attempt is one stream: dial, receive until it ends, close, schedule the
// next one. The attempt context is canceled on its own, so Kick, the
// deadline and the open timeout end the attempt without stopping the watch.
func (w *statusWatch) attempt() {
	actx, cancel := context.WithCancel(w.ctx)
	msgs := make(chan watchMsg)
	readerDone := make(chan struct{})
	gen := w.beginAttempt()
	go w.read(actx, msgs, readerDone)
	end := w.receive(msgs, gen)
	cancel()
	// the reader has closed the stream when it is done
	<-readerDone
	w.finish(end, gen)
}

// read opens the stream and forwards its events. It owns the stream: it is
// closed exactly once here, also when the cancellation races the end of Recv.
func (w *statusWatch) read(ctx context.Context, msgs chan<- watchMsg, done chan<- struct{}) {
	defer close(done)
	send := func(m watchMsg) bool {
		select {
		case msgs <- m:
			return true
		case <-ctx.Done():
			return false
		}
	}
	st, err := w.open(ctx)
	if err != nil {
		// the client released the connection
		send(watchMsg{err: err})
		return
	}
	closeStream := sync.OnceFunc(func() { _ = st.Close() })
	defer closeStream()
	// the close unblocks Recv
	stopAfter := context.AfterFunc(ctx, closeStream)
	defer stopAfter()
	if !send(watchMsg{peer: st.PeerId()}) {
		return
	}
	for {
		ev, err := st.Recv()
		if err == nil && ev == nil {
			err = errWatchProtocol
		}
		if err != nil {
			send(watchMsg{err: err})
			return
		}
		if !send(watchMsg{ev: ev}) {
			return
		}
	}
}

// receive handles one attempt's messages until it ends
func (w *statusWatch) receive(msgs <-chan watchMsg, gen uint64) (end watchEnd) {
	// since: the start of the dial, then the open of the stream
	since := w.now()
	for {
		wait, ended := w.attemptWait(since, !end.snapshot)
		switch {
		case ended:
			end.reason = watchEndDeadline
			return end
		case wait == 0:
			end.err = errWatchNoSnapshot
			return end
		}
		c, stop := w.newTimer(wait)
		select {
		case <-w.ctx.Done():
			stop()
			end.reason = watchEndStop
			return end
		case <-w.wakeCh:
			// Extend moved the deadline, or Kick
			stop()
			if w.isKicked() || w.replaced(gen) {
				end.reason = watchEndKick
				return end
			}
		case <-c:
			stop()
		case m := <-msgs:
			stop()
			// the attempt's window is judged once, with the lock held: an
			// admission can't come between the two questions
			switch replaced, over := w.attemptWindow(gen); {
			case replaced:
				// a message of the window before: nothing is done for it,
				// and the new window gets a stream of its own
				end.reason = watchEndKick
				return end
			case over:
				// it waited out a suspend that passed the deadline
				end.reason = watchEndDeadline
				return end
			}
			switch {
			case m.err != nil:
				end.err = m.err
				return end
			case m.ev == nil:
				since = w.now()
				end.peer, end.opened = m.peer, since
				w.opened(m.peer)
				continue
			}
			if !end.snapshot && m.ev.Kind != proto.MembershipV2_WatchStatusEvent_Snapshot {
				end.err = errWatchProtocol
				return end
			}
			end.snapshot = true
			w.event(m.ev, end.peer)
		}
	}
}

// attemptWait returns the time until the window ends or, before the Snapshot,
// until watchOpenTimeout after since, whichever is first; ended means the
// window is over
func (w *statusWatch) attemptWait(since clockReading, opening bool) (wait time.Duration, ended bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if now.reached(w.deadline) {
		return 0, true
	}
	wait = now.until(w.deadline)
	if opening {
		wait = min(wait, max(watchOpenTimeout-now.elapsedSince(since), 0))
	}
	return wait, false
}

// beginAttempt marks the dial and returns the window the attempt is of
func (w *statusWatch) beginAttempt() (gen uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state, w.peer = watchDialing, ""
	return w.gen
}

// replaced reports whether a newer window than gen has opened
func (w *statusWatch) replaced(gen uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.gen != gen
}

// attemptWindow tells of the window an attempt began in: replaced by a newer
// one, or over
func (w *statusWatch) attemptWindow(gen uint64) (replaced, over bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	return w.gen != gen, now.reached(w.deadline)
}

func (w *statusWatch) isKicked() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.kicked
}

func (w *statusWatch) setState(state watchState, peer string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state, w.peer = state, peer
}

func (w *statusWatch) opened(peer string) {
	w.setState(watchOpen, peer)
	w.stats.opens.Inc()
	log.Infow("membership watch: open", "peer", peer)
}

// event handles one event; a kind this version doesn't know is skipped
func (w *statusWatch) event(ev *proto.MembershipV2_WatchStatusEvent, peer string) {
	switch ev.Kind {
	case proto.MembershipV2_WatchStatusEvent_Snapshot:
		// a node with the stream answered: the nodes without it may be
		// skipped again, however long this stream lasts
		w.mu.Lock()
		w.skips = 0
		w.mu.Unlock()
		w.hint(ev, peer)
	case proto.MembershipV2_WatchStatusEvent_Update:
		w.hint(ev, peer)
	}
	if ev.Degraded {
		w.stats.degradedSeen.Inc()
	}
	if ev.Kind > 0 && int(ev.Kind) < len(w.stats.events) {
		w.stats.events[ev.Kind].Inc()
	}
}

func (w *statusWatch) recoveredLocked() {
	if w.failing {
		log.Info("membership watch: recovered")
	}
	w.failures, w.skips, w.failing = 0, 0, false
}

// hint acts on a Snapshot or an Update. The versions are for the logs only:
// every hint refetches, equal versions included.
func (w *statusWatch) hint(ev *proto.MembershipV2_WatchStatusEvent, peer string) {
	// logged first: the log time is the arrival time
	log.Infow("membership watch: event",
		"kind", ev.Kind.String(),
		"degraded", ev.Degraded,
		"membershipVersion", shortVersion(ev.MembershipVersion),
		"grantRevision", ev.GrantRevision,
		"grantUntil", ev.GrantUntil,
		"peer", peer)
	w.requestFetch()
	if ev.GrantRevision > 0 && ev.GrantRevision != w.grantRevision && grantInForce(ev.GrantUntil, w.now().wall.Unix()) {
		// once per revision: a repeated wait would take the grant that has
		// arrived as its baseline
		w.grantRevision = ev.GrantRevision
		w.expectGrants()
	}
}

// grantInForce reports whether a grant that ends at until (unix seconds, 0 =
// none) has not ended at now (unix seconds)
func grantInForce(until uint64, now int64) bool {
	return now < 0 || until > uint64(now)
}

// shortVersion cuts the opaque version for the logs
func shortVersion(v string) string {
	return v[:min(len(v), 8)]
}

// finish schedules what follows an attempt
func (w *statusWatch) finish(end watchEnd, gen uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.peer = ""
	now := w.now()
	switch {
	case w.ctx.Err() != nil:
		end = watchEnd{reason: watchEndStop, peer: end.peer}
	case w.gen != gen && end.reason != watchEndStop:
		// a newer window opened meanwhile: how the attempt of the old one
		// ended sets no wait and no failure for it
		end = watchEnd{reason: watchEndKick, peer: end.peer}
	case end.snapshot && now.elapsedSince(end.opened) >= watchMinStreamLife:
		w.recoveredLocked()
		if end.err == io.EOF { //nolint:errorlint // only a plain io.EOF is the node's end
			// the node ended it: its lifetime, or a shutdown. A stream that
			// ends sooner is a failure, so a node that ends them early is
			// backed off. A lost conn can wrap io.EOF too: it is a failure.
			end.reason, end.err = watchEndEnded, nil
		}
	}
	if end.peer != "" {
		log.Infow("membership watch: close", "reason", end.reason.String(), "peer", end.peer, "error", end.err)
	}
	switch end.reason {
	case watchEndStop, watchEndDeadline:
		w.state = watchClosed
	case watchEndKick:
		w.hasRetryAt = false
	case watchEndEnded:
		delay := watchEndedMinRetry + time.Duration(w.rnd()*float64(watchEndedMaxRetry-watchEndedMinRetry))
		w.retryAt, w.hasRetryAt = now.add(delay), true
		w.state = watchWaiting
	default:
		w.failedLocked(now, end)
	}
}

func (w *statusWatch) failedLocked(now clockReading, end watchEnd) {
	err := end.err
	kind, delay := classifyWatchErr(err)
	w.stats.fails[kind].Inc()
	switch {
	case kind == watchFailUnsupported && end.peer != "" && w.skips < watchMaxNodeSkips:
		// one node answered that it has no stream, and the client skips it
		// from now on: try at once, another node may have it. With none
		// left, the open itself says unsupported, and the wait applies.
		w.skips++
		delay = 0
	case kind == watchFailUnsupported:
		w.skips = 0
	case delay == 0:
		base := watchBackoff[min(w.failures, len(watchBackoff)-1)]
		w.failures++
		delay = time.Duration(float64(base) * (0.75 + 0.5*w.rnd()))
	}
	w.retryAt, w.hasRetryAt = now.add(delay), delay > 0
	w.state = watchWaiting
	fields := []any{"kind", kind.String(), "retryIn", delay, "error", err}
	switch {
	case w.failing:
		log.Debugw("membership watch: still failing", fields...)
	case kind == watchFailUnsupported || kind == watchFailDisabled:
		// expected while the nodes are being upgraded: polling goes on
		log.Infow("membership watch: not available", fields...)
	default:
		log.Warnw("membership watch: failed", fields...)
	}
	w.failing = true
}

type watchStat struct {
	// State: closed, dialing, open or backoff
	State         string           `json:"state"`
	Peer          string           `json:"peer,omitempty"`
	Opens         int64            `json:"opens"`
	Fails         map[string]int64 `json:"fails"`
	Events        map[string]int64 `json:"events"`
	DegradedSeen  int64            `json:"degradedSeen"`
	HintFetches   map[string]int64 `json:"hintFetches,omitempty"`
	WindowLeftSec int64            `json:"windowLeftSec"`
}

func (w *statusWatch) stat() *watchStat {
	if w == nil {
		return nil
	}
	st := &watchStat{
		Opens:        w.stats.opens.Load(),
		Fails:        map[string]int64{},
		Events:       map[string]int64{},
		DegradedSeen: w.stats.degradedSeen.Load(),
	}
	for f := watchFail(0); f < watchFailCount; f++ {
		st.Fails[f.String()] = w.stats.fails[f].Load()
	}
	for _, k := range watchEventKinds {
		st.Events[k.String()] = w.stats.events[k].Load()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st.State, st.Peer = w.state.String(), w.peer
	if now := w.now(); w.hasWindow && !now.reached(w.deadline) {
		st.WindowLeftSec = int64(now.until(w.deadline) / time.Second)
	} else {
		st.State = watchClosed.String()
	}
	return st
}
