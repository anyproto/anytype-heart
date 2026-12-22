package payments

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/transport"
	ppclient2 "github.com/anyproto/any-sync/paymentservice/paymentserviceclient2"
	psp "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const watchTestTimeout = 5 * time.Second

// fakeTimers are the watch's timers on the fake clock
type fakeTimers struct {
	clock   *fakeClock
	mu      sync.Mutex
	timers  map[chan time.Time]time.Duration
	created int
}

func (ft *fakeTimers) newTimer(d time.Duration) (<-chan time.Time, func()) {
	c := make(chan time.Time, 1)
	ft.mu.Lock()
	ft.timers[c] = ft.clock.read().mono + d
	ft.created++
	ft.mu.Unlock()
	return c, func() {
		ft.mu.Lock()
		delete(ft.timers, c)
		ft.mu.Unlock()
	}
}

// fire delivers the timers that are due and returns how many
func (ft *fakeTimers) fire() (fired int) {
	now := ft.clock.read()
	ft.mu.Lock()
	defer ft.mu.Unlock()
	for c, due := range ft.timers {
		if due <= now.mono {
			c <- now.wall
			delete(ft.timers, c)
			fired++
		}
	}
	return fired
}

func (ft *fakeTimers) count() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.created
}

// armed is the number of timers that are neither stopped nor fired
func (ft *fakeTimers) armed() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return len(ft.timers)
}

// fakeStream is a status stream the test feeds
type fakeStream struct {
	events chan *psp.MembershipV2_WatchStatusEvent
	errs   chan error
	closed chan struct{}
	closes atomic.Int32
	once   sync.Once
}

func newFakeStream() *fakeStream {
	return &fakeStream{
		events: make(chan *psp.MembershipV2_WatchStatusEvent, 16),
		errs:   make(chan error, 1),
		closed: make(chan struct{}),
	}
}

func (st *fakeStream) Recv() (*psp.MembershipV2_WatchStatusEvent, error) {
	select {
	case ev := <-st.events:
		return ev, nil
	case err := <-st.errs:
		return nil, err
	case <-st.closed:
		return nil, context.Canceled
	}
}

func (st *fakeStream) PeerId() string { return "pp1" }

func (st *fakeStream) Close() error {
	st.closes.Add(1)
	st.once.Do(func() { close(st.closed) })
	return nil
}

func (st *fakeStream) isClosed() bool { return st.closes.Load() > 0 }

type openFunc = func(ctx context.Context) (ppclient2.StatusStream, error)

// fakeOpener answers the opens: the scripted answers first, then a new
// stream each time
type fakeOpener struct {
	mu      sync.Mutex
	calls   int
	script  []openFunc
	streams []*fakeStream
}

func (o *fakeOpener) open(ctx context.Context) (ppclient2.StatusStream, error) {
	o.mu.Lock()
	o.calls++
	var scripted openFunc
	if len(o.script) > 0 {
		scripted, o.script = o.script[0], o.script[1:]
	}
	o.mu.Unlock()
	if scripted != nil {
		return scripted(ctx)
	}
	st := newFakeStream()
	o.mu.Lock()
	o.streams = append(o.streams, st)
	o.mu.Unlock()
	return st, nil
}

// fail makes the next opens fail with errs, in order
func (o *fakeOpener) fail(errs ...error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, err := range errs {
		o.script = append(o.script, func(context.Context) (ppclient2.StatusStream, error) { return nil, err })
	}
}

func (o *fakeOpener) opens() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.calls
}

func (o *fakeOpener) all() []*fakeStream {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.streams)
}

type watchFixture struct {
	t       *testing.T
	w       *statusWatch
	clock   *fakeClock
	timers  *fakeTimers
	opener  *fakeOpener
	fetches atomic.Int32
	grants  atomic.Int32
	// atNextReading runs once, inside the watch's next reading of the clock
	atNextReading atomic.Pointer[func(now clockReading)]
}

func (fx *watchFixture) read() clockReading {
	now := fx.clock.read()
	if hook := fx.atNextReading.Swap(nil); hook != nil {
		(*hook)(now)
	}
	return now
}

// newWatchFixture starts a watch on a fake clock with no jitter: a transient
// backoff is exact, and the delay after the node ends a stream is 3s
func newWatchFixture(t *testing.T) *watchFixture {
	clock := newFakeClock()
	fx := &watchFixture{
		t:      t,
		clock:  clock,
		timers: &fakeTimers{clock: clock, timers: map[chan time.Time]time.Duration{}},
		opener: &fakeOpener{},
	}
	fx.w = newStatusWatch(context.Background(), fx.opener.open, func() { fx.fetches.Add(1) }, func() { fx.grants.Add(1) })
	fx.w.now = fx.read
	fx.w.newTimer = fx.timers.newTimer
	fx.w.rnd = func() float64 { return 0.5 }
	fx.w.Start()
	t.Cleanup(fx.stop)
	return fx
}

// stop stops the watch and checks that every stream was closed exactly once
func (fx *watchFixture) stop() {
	stopped := make(chan struct{})
	go func() {
		fx.w.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(watchTestTimeout):
		fx.t.Fatal("Stop did not return")
	}
	for i, st := range fx.opener.all() {
		assert.Equal(fx.t, int32(1), st.closes.Load(), "stream %d closed exactly once", i)
	}
}

func (fx *watchFixture) state() watchState {
	fx.w.mu.Lock()
	defer fx.w.mu.Unlock()
	return fx.w.state
}

func (fx *watchFixture) eventually(cond func() bool, msg string) {
	fx.t.Helper()
	require.Eventually(fx.t, cond, watchTestTimeout, time.Millisecond, msg)
}

// extend opens the window for d from now and waits until the loop has taken
// the new deadline: it arms a timer from it
func (fx *watchFixture) extend(d time.Duration) {
	fx.t.Helper()
	n := fx.timers.count()
	fx.w.Extend(fx.clock.read().add(d))
	fx.eventually(func() bool { return fx.timers.count() > n }, "the loop did not take the admission")
}

// parked reports whether the loop waits: on a timer, or for a window
func (fx *watchFixture) parked() bool {
	return fx.timers.armed() > 0 || fx.state() == watchClosed
}

// advance moves the clock once the loop waits, and delivers the timers that
// came due. Nothing else wakes the loop: a transition after an advance is the
// work of its own timer. It returns when the loop waits again.
func (fx *watchFixture) advance(d time.Duration) {
	fx.t.Helper()
	fx.eventually(fx.parked, "the loop does not wait")
	fx.clock.advance(d)
	if fx.timers.fire() > 0 {
		fx.eventually(fx.parked, "the loop did not settle after its timer")
	}
}

// waitDialing waits for the first attempt of a new fixture to wait for its
// dial (its first timer is armed)
func (fx *watchFixture) waitDialing() {
	fx.t.Helper()
	fx.eventually(func() bool { return fx.state() == watchDialing && fx.timers.count() > 0 }, "dialing")
}

// stream waits for the i-th opened stream
func (fx *watchFixture) stream(i int) *fakeStream {
	fx.t.Helper()
	fx.eventually(func() bool { return len(fx.opener.all()) > i && fx.state() == watchOpen }, "the stream was not opened")
	return fx.opener.all()[i]
}

func (fx *watchFixture) send(st *fakeStream, ev *psp.MembershipV2_WatchStatusEvent) {
	fx.t.Helper()
	before := fx.eventsSeen()
	st.events <- ev
	fx.eventually(func() bool { return fx.eventsSeen() > before || st.isClosed() }, "the event was not handled")
}

func (fx *watchFixture) eventsSeen() (n int64) {
	for i := range fx.w.stats.events {
		n += fx.w.stats.events[i].Load()
	}
	return n
}

func (fx *watchFixture) fails(kind watchFail) int64 { return fx.w.stats.fails[kind].Load() }

func watchEvent(kind psp.MembershipV2_WatchStatusEvent_Kind) *psp.MembershipV2_WatchStatusEvent {
	return &psp.MembershipV2_WatchStatusEvent{Kind: kind, MembershipVersion: "1:0123456789abcdef"}
}

func snapshotEvent() *psp.MembershipV2_WatchStatusEvent {
	return watchEvent(psp.MembershipV2_WatchStatusEvent_Snapshot)
}

func updateEvent() *psp.MembershipV2_WatchStatusEvent {
	return watchEvent(psp.MembershipV2_WatchStatusEvent_Update)
}

func TestStatusWatchWindow(t *testing.T) {
	t.Run("no window: never opens, Kick does nothing", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.w.Kick()
		fx.w.wake()
		time.Sleep(20 * time.Millisecond)
		assert.Zero(t, fx.opener.opens())
		assert.Equal(t, watchClosed, fx.state())
	})

	t.Run("closes exactly at the deadline: a change and a grant don't close it", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())

		// a status change and a grant in force arrive
		grant := updateEvent()
		grant.GrantRevision, grant.GrantUntil = 2, uint64(fx.clock.read().wall.Add(time.Hour).Unix())
		fx.send(st, grant)
		assert.Equal(t, int32(2), fx.fetches.Load())
		assert.Equal(t, int32(1), fx.grants.Load())

		fx.advance(30*time.Minute - time.Second)
		assert.False(t, st.isClosed(), "open until the deadline")
		assert.Equal(t, watchOpen, fx.state())
		fx.send(st, updateEvent())
		assert.Equal(t, int32(3), fx.fetches.Load())

		fx.advance(time.Second)
		fx.eventually(st.isClosed, "closed at the deadline")
		assert.Equal(t, watchClosed, fx.state())
		assert.Equal(t, 1, fx.opener.opens(), "no reconnect after the window")
		assert.Zero(t, fx.fails(watchFailTransient))
	})

	t.Run("an admission extends the window and never shortens it", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(10 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())

		fx.advance(9 * time.Minute)
		fx.extend(10 * time.Minute) // ends at 19m
		fx.extend(time.Minute)      // shorter: no effect
		fx.advance(9*time.Minute + 59*time.Second)
		assert.False(t, st.isClosed())
		assert.Equal(t, int64(1), fx.w.stat().WindowLeftSec)

		fx.advance(time.Second)
		fx.eventually(st.isClosed, "closed at the extended deadline")
		assert.Equal(t, 1, fx.opener.opens())
	})

	t.Run("a suspend past the deadline: an event that waited is not acted on", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())

		// the monotonic clock, and so the deadline timer, paused
		fx.clock.sleep(31 * time.Minute)
		grant := updateEvent()
		grant.GrantRevision, grant.GrantUntil = 2, uint64(fx.clock.read().wall.Add(time.Hour).Unix())
		st.events <- grant

		fx.eventually(st.isClosed, "closed when the event shows the window is over")
		fx.eventually(func() bool { return fx.state() == watchClosed }, "no window")
		assert.Equal(t, int32(1), fx.fetches.Load(), "no fetch outside the window")
		assert.Zero(t, fx.grants.Load())
		assert.Equal(t, 1, fx.opener.opens())
	})

	t.Run("a suspend past the deadline: the return to the foreground closes the stream", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())

		fx.clock.sleep(31 * time.Minute)
		fx.w.Kick()

		fx.eventually(st.isClosed, "closed on the Kick")
		fx.eventually(func() bool { return fx.state() == watchClosed }, "no window")
		assert.Equal(t, 1, fx.opener.opens(), "no reconnect")
		assert.Zero(t, fx.w.stat().WindowLeftSec)
	})

	t.Run("a new admission after a suspend past the deadline: the old stream is replaced at once", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		old := fx.stream(0)
		fx.send(old, snapshotEvent())

		// the loop has not seen that the window is over when the next one opens
		fx.clock.sleep(31 * time.Minute)
		fx.extend(30 * time.Minute)

		fx.eventually(old.isClosed, "the stream of the old window is closed")
		fx.send(fx.stream(1), snapshotEvent())
		assert.Equal(t, int32(2), fx.fetches.Load(), "the new window starts with a Snapshot")
		for kind := watchFail(0); kind < watchFailCount; kind++ {
			assert.Zero(t, fx.fails(kind))
		}
	})

	t.Run("a new admission after a suspend past the deadline: an event of the old stream is dropped", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		old := fx.stream(0)
		fx.send(old, snapshotEvent())

		// an Update of the old window is ready when the next window opens
		fx.clock.sleep(31 * time.Minute)
		grant := updateEvent()
		grant.GrantRevision, grant.GrantUntil = 2, uint64(fx.clock.read().wall.Add(time.Hour).Unix())
		// the event reaches the loop before the wake of the admission
		fx.w.mu.Lock()
		fx.w.extendLocked(fx.clock.read().add(30 * time.Minute))
		fx.w.mu.Unlock()
		old.events <- grant

		fx.eventually(old.isClosed, "the stream of the old window is closed")
		fx.eventually(func() bool { return len(fx.opener.all()) == 2 && fx.state() == watchOpen }, "the new stream")
		assert.Equal(t, int32(1), fx.fetches.Load(), "nothing is done for the old window's event")
		assert.Zero(t, fx.grants.Load())
		fx.send(fx.stream(1), snapshotEvent())
		assert.Equal(t, int32(2), fx.fetches.Load())
	})

	// replaceAtNextReading opens a new window at the watch's next reading of
	// the clock, as an admission that takes the lock just before the watch
	// does: the watch then decides with the lock held
	replaceAtNextReading := func(fx *watchFixture) {
		hook := func(now clockReading) {
			fx.w.gen++
			fx.w.hasWindow, fx.w.deadline = true, now.add(30*time.Minute)
		}
		fx.atNextReading.Store(&hook)
	}

	t.Run("a window replaced as an old event is checked: the event is dropped", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		old := fx.stream(0)
		fx.send(old, snapshotEvent())
		fx.eventually(fx.parked, "the loop waits")

		fx.clock.sleep(31 * time.Minute)
		replaceAtNextReading(fx)
		grant := updateEvent()
		grant.GrantRevision, grant.GrantUntil = 2, uint64(fx.clock.read().wall.Add(time.Hour).Unix())
		old.events <- grant

		fx.eventually(old.isClosed, "the stream of the old window is closed")
		fx.eventually(func() bool { return len(fx.opener.all()) == 2 && fx.state() == watchOpen }, "the new stream")
		assert.Equal(t, int32(1), fx.fetches.Load(), "nothing is done for the old window's event")
		assert.Zero(t, fx.grants.Load())
	})

	t.Run("a window replaced as an old stream fails: the new window starts at once, without the old failure", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		old := fx.stream(0)
		fx.send(old, snapshotEvent())
		fx.eventually(fx.parked, "the loop waits")

		replaceAtNextReading(fx)
		old.errs <- errors.New("connection lost")

		// no clock advance: there is no backoff to wait out
		fx.eventually(func() bool { return len(fx.opener.all()) == 2 && fx.state() == watchOpen }, "the new stream")
		assert.Zero(t, fx.fails(watchFailTransient))
	})

	t.Run("a new window after one that ended unseen starts with a clean backoff", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.opener.fail(net.ErrUnableToConnect, net.ErrUnableToConnect, net.ErrUnableToConnect, net.ErrUnableToConnect)
		fx.extend(30 * time.Minute)
		for _, step := range []time.Duration{time.Second, 2 * time.Second} {
			fx.eventually(func() bool { return fx.state() == watchWaiting }, "waiting")
			fx.advance(step)
		}
		fx.eventually(func() bool { return fx.opener.opens() == 3 && fx.state() == watchWaiting }, "three failures")

		// the window ends during a suspend; the next admission comes before the loop looks
		fx.clock.sleep(31 * time.Minute)
		fx.extend(30 * time.Minute)
		fx.eventually(func() bool { return fx.opener.opens() == 4 && fx.state() == watchWaiting }, "the first failure of the new window")

		// its backoff is the first step, not the fourth
		opens := fx.opener.opens()
		fx.advance(time.Second - time.Millisecond)
		assert.Equal(t, opens, fx.opener.opens())
		fx.advance(time.Millisecond)
		fx.eventually(func() bool { return fx.opener.opens() == opens+1 }, "retried after 1s")
	})

	t.Run("a suspend past the deadline during a wait: the return to the foreground ends the window", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.opener.fail(ppclient2.ErrStatusWatchUnsupported)
		fx.extend(3 * time.Minute)
		fx.eventually(func() bool { return fx.state() == watchWaiting }, "waiting")

		fx.clock.sleep(4 * time.Minute)
		fx.w.Kick()

		fx.eventually(func() bool { return fx.state() == watchClosed }, "no window")
		assert.Equal(t, 1, fx.opener.opens())
	})

	t.Run("a new window after the old one ended opens again", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(time.Minute)
		first := fx.stream(0)
		fx.send(first, snapshotEvent())
		fx.advance(time.Minute)
		fx.eventually(first.isClosed, "first window ended")

		fx.extend(time.Minute)
		second := fx.stream(1)
		fx.send(second, snapshotEvent())
		assert.Equal(t, int32(2), fx.fetches.Load(), "every new stream's Snapshot refreshes")
	})

	t.Run("local-only: an admission opens nothing", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.w.localOnly = func() bool { return true }
		fx.w.Extend(fx.clock.read().add(30 * time.Minute))
		fx.w.wake()
		time.Sleep(20 * time.Millisecond)
		assert.Zero(t, fx.opener.opens())
		assert.Zero(t, fx.w.stat().WindowLeftSec)
	})
}

func TestStatusWatchEvents(t *testing.T) {
	t.Run("Snapshot and Update ask for a fetch each, an unknown kind for nothing", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)

		fx.send(st, snapshotEvent())
		assert.Equal(t, int32(1), fx.fetches.Load())
		// equal versions still refetch: they are hints
		fx.send(st, updateEvent())
		fx.send(st, updateEvent())
		assert.Equal(t, int32(3), fx.fetches.Load())
		// a kind this version doesn't know keeps the stream: 3 and 4 are the
		// Heartbeat and Closing an older node sends
		for _, kind := range []psp.MembershipV2_WatchStatusEvent_Kind{psp.MembershipV2_WatchStatusEvent_KindUnknown, 3, 4, 99} {
			st.events <- &psp.MembershipV2_WatchStatusEvent{Kind: kind}
		}
		fx.send(st, updateEvent())
		assert.Equal(t, int32(4), fx.fetches.Load())
		assert.False(t, st.isClosed())
		assert.Zero(t, fx.grants.Load(), "no grant in the events")

		stat := fx.w.stat()
		assert.Equal(t, "open", stat.State)
		assert.Equal(t, "pp1", stat.Peer)
		assert.Equal(t, int64(1), stat.Opens)
		assert.Equal(t, map[string]int64{"Snapshot": 1, "Update": 3}, stat.Events)
	})

	t.Run("a grant hint counts only for a grant in force", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			revision uint64
			until    time.Duration
			want     int32
		}{
			{name: "delivered and not ended", revision: 3, until: time.Hour, want: 1},
			{name: "no revision", revision: 0, until: time.Hour},
			{name: "not delivered yet", revision: 3, until: 0},
			{name: "ended", revision: 3, until: -time.Second},
		} {
			for _, kind := range []psp.MembershipV2_WatchStatusEvent_Kind{psp.MembershipV2_WatchStatusEvent_Snapshot, psp.MembershipV2_WatchStatusEvent_Update} {
				t.Run(tc.name+"/"+kind.String(), func(t *testing.T) {
					fx := newWatchFixture(t)
					fx.extend(30 * time.Minute)
					st := fx.stream(0)
					if kind != psp.MembershipV2_WatchStatusEvent_Snapshot {
						fx.send(st, snapshotEvent())
					}
					ev := watchEvent(kind)
					ev.GrantRevision = tc.revision
					if tc.until != 0 {
						ev.GrantUntil = uint64(fx.clock.read().wall.Add(tc.until).Unix())
					}
					fx.send(st, ev)
					assert.Equal(t, tc.want, fx.grants.Load())
				})
			}
		}
	})

	t.Run("a grant hint is acted on once per revision, also across streams", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		grant := func(kind psp.MembershipV2_WatchStatusEvent_Kind, revision uint64, until time.Duration) *psp.MembershipV2_WatchStatusEvent {
			ev := watchEvent(kind)
			ev.GrantRevision = revision
			if until != 0 {
				ev.GrantUntil = uint64(fx.clock.read().wall.Add(until).Unix())
			}
			return ev
		}
		// revision 3 is computed and not delivered yet, then delivered
		fx.send(st, grant(psp.MembershipV2_WatchStatusEvent_Snapshot, 3, 0))
		assert.Zero(t, fx.grants.Load())
		fx.send(st, grant(psp.MembershipV2_WatchStatusEvent_Update, 3, time.Hour))
		assert.Equal(t, int32(1), fx.grants.Load())
		fx.send(st, grant(psp.MembershipV2_WatchStatusEvent_Update, 3, time.Hour))
		assert.Equal(t, int32(1), fx.grants.Load(), "the same revision again")

		// a reconnect repeats the revision in its Snapshot
		fx.w.Kick()
		st = fx.stream(1)
		fx.send(st, grant(psp.MembershipV2_WatchStatusEvent_Snapshot, 3, time.Hour))
		assert.Equal(t, int32(1), fx.grants.Load())

		fx.send(st, grant(psp.MembershipV2_WatchStatusEvent_Update, 4, time.Hour))
		assert.Equal(t, int32(2), fx.grants.Load(), "a revision that moved")
		assert.Equal(t, int32(5), fx.fetches.Load(), "every hint still fetches the status")
	})

	t.Run("a degraded stream is counted and still used", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		ev := snapshotEvent()
		ev.Degraded = true
		fx.send(st, ev)
		assert.Equal(t, int32(1), fx.fetches.Load())
		assert.Equal(t, int64(1), fx.w.stat().DegradedSeen)
	})

	t.Run("a first event that is not a Snapshot reconnects", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, updateEvent())
		fx.eventually(func() bool { return fx.fails(watchFailProtocol) == 1 }, "a protocol failure")
		assert.True(t, st.isClosed(), "the stream is dropped")
		assert.Zero(t, fx.fetches.Load())

		fx.advance(time.Second)
		fx.send(fx.stream(1), snapshotEvent())
		assert.Equal(t, int32(1), fx.fetches.Load())
	})
}

func TestStatusWatchRetry(t *testing.T) {
	// expectRetryAfter checks that the next open comes after exactly d
	expectRetryAfter := func(fx *watchFixture, d time.Duration) {
		fx.t.Helper()
		fx.eventually(func() bool { return fx.state() == watchWaiting }, "waiting for the retry")
		opens := fx.opener.opens()
		fx.advance(d - time.Millisecond)
		assert.Equal(fx.t, opens, fx.opener.opens(), "no attempt before %s", d)
		fx.advance(time.Millisecond)
		fx.eventually(func() bool { return fx.opener.opens() == opens+1 }, "an attempt after the delay")
	}

	t.Run("transient failures back off 1, 2, 4, 8, 16, 30, 30s; a stream that worked resets", func(t *testing.T) {
		fx := newWatchFixture(t)
		steps := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
		for range len(steps) {
			fx.opener.fail(net.ErrUnableToConnect)
		}
		fx.extend(30 * time.Minute)
		for _, step := range steps {
			expectRetryAfter(fx, step)
		}
		assert.Equal(t, int64(len(steps)), fx.fails(watchFailTransient))

		// the stream works for a minute: the next failure starts from 1s again
		st := fx.stream(0)
		fx.send(st, snapshotEvent())
		fx.advance(watchMinStreamLife)
		st.errs <- errors.New("connection lost")
		fx.eventually(st.isClosed, "the failed stream is closed")
		expectRetryAfter(fx, time.Second)
	})

	t.Run("a stream that fails before its Snapshot keeps the backoff", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.opener.fail(net.ErrUnableToConnect)
		fx.extend(30 * time.Minute)
		expectRetryAfter(fx, time.Second)
		st := fx.stream(0)
		st.errs <- errors.New("connection lost")
		fx.eventually(st.isClosed, "closed")
		expectRetryAfter(fx, 2*time.Second)
	})

	t.Run("no Snapshot within 45s of the open reconnects", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)

		fx.advance(44 * time.Second)
		assert.False(t, st.isClosed())
		fx.advance(time.Second)
		fx.eventually(st.isClosed, "no Snapshot for 45s")
		assert.Equal(t, int64(1), fx.fails(watchFailTransient))
		expectRetryAfter(fx, time.Second)
	})

	t.Run("a silent stream after its Snapshot is kept until the deadline", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())

		fx.advance(10 * time.Minute)
		fx.advance(19*time.Minute + 59*time.Second)
		assert.False(t, st.isClosed(), "no watchdog after the Snapshot")
		assert.Equal(t, watchOpen, fx.state())

		fx.advance(time.Second)
		fx.eventually(st.isClosed, "closed at the deadline")
		assert.Equal(t, watchClosed, fx.state())
		assert.Equal(t, 1, fx.opener.opens())
		for kind := watchFail(0); kind < watchFailCount; kind++ {
			assert.Zero(t, fx.fails(kind))
		}
	})

	t.Run("a dial that hangs is dropped after 45s", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.opener.script = append(fx.opener.script, func(ctx context.Context) (ppclient2.StatusStream, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		fx.extend(30 * time.Minute)
		fx.waitDialing()
		fx.advance(45 * time.Second)
		expectRetryAfter(fx, time.Second)
	})

	t.Run("the node ends a stream open for over a minute: back after 1 to 5s, not a failure", func(t *testing.T) {
		for _, tc := range []struct {
			rnd  float64
			want time.Duration
		}{{0, time.Second}, {0.5, 3 * time.Second}, {0.999, 4996 * time.Millisecond}} {
			fx := newWatchFixture(t)
			fx.w.rnd = func() float64 { return tc.rnd }
			fx.extend(30 * time.Minute)
			st := fx.stream(0)
			fx.send(st, snapshotEvent())
			fx.advance(61 * time.Second)
			st.errs <- io.EOF
			fx.eventually(st.isClosed, "closed on the node's end")

			fx.eventually(func() bool { return fx.state() == watchWaiting }, "waiting")
			stat := fx.w.stat()
			assert.Equal(t, "backoff", stat.State)
			assert.Positive(t, stat.WindowLeftSec, "the window stays open")
			expectRetryAfter(fx, tc.want)
			for kind := watchFail(0); kind < watchFailCount; kind++ {
				assert.Zero(t, fx.fails(kind))
			}
			fx.send(fx.stream(1), snapshotEvent())
			assert.Equal(t, int32(2), fx.fetches.Load(), "the new stream's Snapshot refreshes")
		}
	})

	t.Run("a conn lost after a minute is a failure, not the node's end", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())
		fx.advance(61 * time.Second)
		// how the client reports a sub conn whose transport closed
		st.errs <- transport.NewConnClosedError(fmt.Errorf("manager closed: %w", io.EOF))
		fx.eventually(st.isClosed, "closed")
		expectRetryAfter(fx, time.Second)
		assert.Equal(t, int64(1), fx.fails(watchFailTransient))
	})

	t.Run("the node ends streams within a minute of the Snapshot: failures that back off", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		for i, step := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			st := fx.stream(i)
			fx.send(st, snapshotEvent())
			fx.advance(59 * time.Second)
			st.errs <- io.EOF
			fx.eventually(st.isClosed, "closed")
			expectRetryAfter(fx, step)
		}
		assert.Equal(t, int64(3), fx.fails(watchFailTransient))
		assert.Equal(t, int32(3), fx.fetches.Load(), "one fetch per Snapshot")
	})

	t.Run("the node ends the stream before its Snapshot: a failure that backs off", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		for i, step := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			st := fx.stream(i)
			st.errs <- io.EOF
			fx.eventually(st.isClosed, "closed")
			expectRetryAfter(fx, step)
		}
		assert.Equal(t, int64(3), fx.fails(watchFailTransient))
		assert.Zero(t, fx.fetches.Load())
	})

	t.Run("unsupported and disabled retry after 5 min, the limit after 30s", func(t *testing.T) {
		for _, tc := range []struct {
			err  error
			kind watchFail
			wait time.Duration
		}{
			{ppclient2.ErrStatusWatchUnsupported, watchFailUnsupported, 5 * time.Minute},
			{psp.ErrStatusWatchDisabled, watchFailDisabled, 5 * time.Minute},
			{psp.ErrStatusWatchLimit, watchFailLimit, 30 * time.Second},
		} {
			t.Run(tc.kind.String()+" on the open", func(t *testing.T) {
				fx := newWatchFixture(t)
				fx.opener.fail(tc.err, tc.err)
				fx.extend(30 * time.Minute)
				expectRetryAfter(fx, tc.wait)
				// no growth: the same wait again
				expectRetryAfter(fx, tc.wait)
				assert.Equal(t, int64(2), fx.fails(tc.kind))
				assert.Zero(t, fx.fails(watchFailTransient))
			})
			if tc.kind == watchFailUnsupported {
				continue
			}
			t.Run(tc.kind.String()+" on the first Recv", func(t *testing.T) {
				fx := newWatchFixture(t)
				fx.extend(30 * time.Minute)
				st := fx.stream(0)
				st.errs <- tc.err
				fx.eventually(st.isClosed, "closed")
				expectRetryAfter(fx, tc.wait)
				assert.Equal(t, int64(1), fx.fails(tc.kind))
				assert.Zero(t, fx.fetches.Load())
			})
		}
	})

	t.Run("a node without the stream: the next node is tried at once", func(t *testing.T) {
		// an old node answers on the first Recv, and the client then skips it
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		old := fx.stream(0)
		old.errs <- ppclient2.ErrStatusWatchUnsupported
		fx.eventually(old.isClosed, "closed")

		fx.send(fx.stream(1), snapshotEvent())
		assert.Equal(t, int64(1), fx.fails(watchFailUnsupported))
		assert.Equal(t, int32(1), fx.fetches.Load())
	})

	t.Run("no node with the stream: one pass over the nodes, then 5 min", func(t *testing.T) {
		fx := newWatchFixture(t)
		// the second open finds no node left
		fx.opener.script = append(fx.opener.script, nil, func(context.Context) (ppclient2.StatusStream, error) {
			return nil, ppclient2.ErrStatusWatchUnsupported
		})
		fx.extend(30 * time.Minute)
		old := fx.stream(0)
		old.errs <- ppclient2.ErrStatusWatchUnsupported
		fx.eventually(func() bool { return fx.fails(watchFailUnsupported) == 2 }, "both answers")
		expectRetryAfter(fx, 5*time.Minute)
		assert.Zero(t, fx.fetches.Load())
	})

	t.Run("nodes that keep refusing on Recv: 4 immediate retries, then 5 min", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		// the first stream and 4 retries at once, each refused on its Recv
		for i := range 5 {
			st := fx.stream(i)
			st.errs <- ppclient2.ErrStatusWatchUnsupported
			fx.eventually(st.isClosed, "closed")
		}
		expectRetryAfter(fx, 5*time.Minute)
		assert.Equal(t, 6, fx.opener.opens())
	})

	t.Run("a Snapshot lets nodes without the stream be skipped again, even on a short stream", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		// 3 refusals use 3 of the 4 immediate retries
		for i := range 3 {
			st := fx.stream(i)
			st.errs <- ppclient2.ErrStatusWatchUnsupported
			fx.eventually(st.isClosed, "closed")
		}
		// a node with the stream: Snapshot, then an early end (a failure)
		st := fx.stream(3)
		fx.send(st, snapshotEvent())
		st.errs <- io.EOF
		fx.eventually(st.isClosed, "closed")
		expectRetryAfter(fx, time.Second)
		// 4 immediate retries again, then 5 min
		for i := 4; i < 9; i++ {
			st := fx.stream(i)
			st.errs <- ppclient2.ErrStatusWatchUnsupported
			fx.eventually(st.isClosed, "closed")
		}
		expectRetryAfter(fx, 5*time.Minute)
		assert.Equal(t, 10, fx.opener.opens())
	})

	t.Run("the specified delays are the defaults", func(t *testing.T) {
		assert.Equal(t, 45*time.Second, watchOpenTimeout)
		assert.Equal(t, 5*time.Minute, watchUnsupportedRetry)
		assert.Equal(t, 30*time.Second, watchLimitRetry)
		assert.Equal(t, time.Minute, watchMinStreamLife)
		assert.Equal(t, time.Second, watchEndedMinRetry)
		assert.Equal(t, 5*time.Second, watchEndedMaxRetry)
		assert.Equal(t, 4, watchMaxNodeSkips)
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}, watchBackoff)
	})

	t.Run("the backoff is within a quarter of its step", func(t *testing.T) {
		for _, tc := range []struct {
			rnd  float64
			want time.Duration
		}{{0, 750 * time.Millisecond}, {0.999, 1249500 * time.Microsecond}} {
			fx := newWatchFixture(t)
			fx.w.rnd = func() float64 { return tc.rnd }
			fx.opener.fail(net.ErrUnableToConnect)
			fx.extend(30 * time.Minute)
			expectRetryAfter(fx, tc.want)
		}
	})

	t.Run("the window ends during a backoff: no attempt after it", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.opener.fail(ppclient2.ErrStatusWatchUnsupported)
		fx.extend(3 * time.Minute)
		fx.eventually(func() bool { return fx.state() == watchWaiting }, "waiting")
		fx.advance(3 * time.Minute)
		assert.Equal(t, watchClosed, fx.state())
		fx.advance(10 * time.Minute)
		assert.Equal(t, 1, fx.opener.opens())

		// the 5 min have passed: a new window opens at once
		fx.extend(3 * time.Minute)
		fx.send(fx.stream(0), snapshotEvent())
	})

	t.Run("the unsupported wait outlives the window", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.opener.fail(ppclient2.ErrStatusWatchUnsupported)
		fx.extend(time.Minute)
		fx.eventually(func() bool { return fx.state() == watchWaiting }, "waiting")
		fx.advance(time.Minute)
		assert.Equal(t, watchClosed, fx.state())

		fx.extend(30 * time.Minute)
		expectRetryAfter(fx, 4*time.Minute)
	})
}

func TestStatusWatchKick(t *testing.T) {
	t.Run("an open stream is replaced at once, with no failure", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())

		fx.w.Kick()
		fx.eventually(st.isClosed, "the old stream is closed")
		fx.send(fx.stream(1), snapshotEvent())
		assert.Equal(t, int32(2), fx.fetches.Load())
		for kind := watchFail(0); kind < watchFailCount; kind++ {
			assert.Zero(t, fx.fails(kind))
		}
	})

	t.Run("a hanging dial is canceled and retried", func(t *testing.T) {
		fx := newWatchFixture(t)
		canceled := make(chan struct{})
		fx.opener.script = append(fx.opener.script, func(ctx context.Context) (ppclient2.StatusStream, error) {
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		})
		fx.extend(30 * time.Minute)
		fx.waitDialing()
		fx.w.Kick()
		select {
		case <-canceled:
		case <-time.After(watchTestTimeout):
			t.Fatal("the dial was not canceled")
		}
		fx.send(fx.stream(0), snapshotEvent())
	})

	t.Run("a wait is cut short", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.opener.fail(ppclient2.ErrStatusWatchUnsupported)
		fx.extend(30 * time.Minute)
		fx.eventually(func() bool { return fx.state() == watchWaiting }, "waiting")
		fx.w.Kick()
		fx.send(fx.stream(0), snapshotEvent())
	})
}

// TestStatusWatchStop covers an account switch (payments.Close) in every
// state of the watch
func TestStatusWatchStop(t *testing.T) {
	stopPromptly := func(t *testing.T, fx *watchFixture, before int) {
		t.Helper()
		start := time.Now()
		fx.stop()
		assert.Less(t, time.Since(start), time.Second)
		// polled here: Eventually runs its condition on a goroutine of its own
		deadline := time.Now().Add(watchTestTimeout)
		for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		require.LessOrEqual(t, runtime.NumGoroutine(), before, "goroutines left behind")
		assert.Equal(t, "closed", fx.w.stat().State)
	}

	t.Run("without a window", func(t *testing.T) {
		before := runtime.NumGoroutine()
		fx := newWatchFixture(t)
		stopPromptly(t, fx, before)
	})

	t.Run("during the dial", func(t *testing.T) {
		before := runtime.NumGoroutine()
		fx := newWatchFixture(t)
		dialCanceled := make(chan struct{})
		fx.opener.script = append(fx.opener.script, func(ctx context.Context) (ppclient2.StatusStream, error) {
			<-ctx.Done()
			close(dialCanceled)
			return nil, ctx.Err()
		})
		fx.extend(30 * time.Minute)
		fx.waitDialing()
		stopPromptly(t, fx, before)
		select {
		case <-dialCanceled:
		case <-time.After(watchTestTimeout):
			t.Fatal("the dial was not canceled")
		}
		assert.Equal(t, 1, fx.opener.opens())
	})

	t.Run("a dial that completes as the watch stops: its stream is closed", func(t *testing.T) {
		before := runtime.NumGoroutine()
		fx := newWatchFixture(t)
		late := newFakeStream()
		fx.opener.script = append(fx.opener.script, func(ctx context.Context) (ppclient2.StatusStream, error) {
			<-ctx.Done()
			return late, nil
		})
		fx.extend(30 * time.Minute)
		fx.waitDialing()
		stopPromptly(t, fx, before)
		assert.Equal(t, int32(1), late.closes.Load())
	})

	t.Run("during Recv", func(t *testing.T) {
		before := runtime.NumGoroutine()
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())
		stopPromptly(t, fx, before)
		assert.Equal(t, int32(1), st.closes.Load())
	})

	t.Run("during Recv, as the stream fails", func(t *testing.T) {
		before := runtime.NumGoroutine()
		fx := newWatchFixture(t)
		fx.extend(30 * time.Minute)
		st := fx.stream(0)
		fx.send(st, snapshotEvent())
		st.errs <- errors.New("connection lost")
		stopPromptly(t, fx, before)
		assert.Equal(t, int32(1), st.closes.Load())
	})

	t.Run("during a backoff", func(t *testing.T) {
		before := runtime.NumGoroutine()
		fx := newWatchFixture(t)
		fx.opener.fail(net.ErrUnableToConnect)
		fx.extend(30 * time.Minute)
		fx.eventually(func() bool { return fx.state() == watchWaiting }, "backing off")
		stopPromptly(t, fx, before)
		assert.Equal(t, 1, fx.opener.opens())
	})

	t.Run("after Stop an admission and a Kick do nothing", func(t *testing.T) {
		fx := newWatchFixture(t)
		fx.stop()
		fx.w.Extend(fx.clock.read().add(30 * time.Minute))
		fx.w.Kick()
		time.Sleep(20 * time.Millisecond)
		assert.Zero(t, fx.opener.opens())
	})

	t.Run("never started", func(t *testing.T) {
		w := newStatusWatch(context.Background(), (&fakeOpener{}).open, func() {}, func() {})
		w.Stop()
		var none *statusWatch
		none.Stop()
		none.Kick()
		assert.Nil(t, none.stat())
	})
}
