package p2pstats

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

func TestFinishedDayIsNotWrittenOverByALaterCheckAtClose(t *testing.T) {
	// given: a callback after midnight closed day one; Close has begun, and
	// the check that was asked for ran before the stop check and stored day
	// one
	fx := newFixture(t)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.clock.advance(13 * time.Hour)
	fx.DialSettled(p2pobs.DialFailedOther, 0)
	fx.mu.Lock()
	fx.closing = true // as Close does before the stop check
	fx.mu.Unlock()
	fx.check(true)
	require.Equal(t, "2026-12-09", fx.store.stored(t).Day)

	// when: the new day counts some more, and the stop check runs
	fx.clock.advance(5 * time.Second)
	fx.Heartbeat()
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.check(false)

	// then: nothing is sent, and the complete day is still what is stored
	assert.Empty(t, fx.sender.events())
	stored := fx.store.stored(t)
	assert.Equal(t, "2026-12-09", stored.Day)
	assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialOKStable])
}

func TestRunWritesNothing(t *testing.T) {
	// given: a window of an earlier day is stored, and the database does not
	// answer a write
	old := newWindow("2026-12-06", testVersion, testRelays)
	old.Counters.Dials[p2pobs.DialOKStable] = 5
	data, err := encodeWindow(&old)
	require.NoError(t, err)
	hold := make(chan struct{})
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(hold) }) })
	sender := &fakeSender{enabled: true, version: testAppVersion}
	var sentAtFirstSave []int
	store := &memStore{data: data}
	store.beforeSave = func() {
		<-hold
		store.mu.Lock()
		sentAtFirstSave = append(sentAtFirstSave, len(sender.events()))
		store.mu.Unlock()
	}
	s := &Service{
		Collector: newCollector((&fakeClock{now: day1}).Now, (&fakeTimers{}).afterFunc, false, testRelays),
		sender:    sender,
		store:     store,
		kickCh:    make(chan struct{}, 1),
	}
	s.Collector.kick = s.requestWrite
	ran := make(chan error, 1)

	// when
	go func() { ran <- s.Run(context.Background()) }()

	// then: Run returns while the write waits
	select {
	case err := <-ran:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run waits for a write of the window")
	}
	release.Do(func() { close(hold) })
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.saves > 0
	}, 5*time.Second, time.Millisecond, "the new window was never stored")
	require.NoError(t, s.Close(context.Background()))
	// the due window went out before the window that replaces it was stored
	store.mu.Lock()
	assert.Equal(t, 1, sentAtFirstSave[0])
	store.mu.Unlock()
	require.Len(t, sender.events(), 1)
	assert.Equal(t, "5", wire(t, sender.events()[0])["dial_ok_stable"].String())
	assert.Equal(t, "2026-12-09", store.stored(t).Day)
}

func TestDueWindowIsKeptWhenTheCollectorClosesFirst(t *testing.T) {
	// given: a window of an earlier day is due, and no check ran yet
	old := newWindow("2026-12-06", testVersion, testRelays)
	old.Counters.Dials[p2pobs.DialOKStable] = 5
	fx := newFixture(t, withStored(t, old))
	fx.DialSettled(p2pobs.DialOKStable, time.Second)

	// when
	require.NoError(t, fx.Close(context.Background()))

	// then: nothing is sent during Close, and the next start finds it
	assert.Empty(t, fx.sender.events())
	stored := fx.store.stored(t)
	assert.Equal(t, "2026-12-06", stored.Day)
	assert.Equal(t, uint32(5), stored.Counters.Dials[p2pobs.DialOKStable])
}

// closedWindows is a copy of the windows that were rotated out and wait for
// the writer.
func (fx *fixture) closedWindows() []Window {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]Window(nil), fx.closed...)
}

func TestMidnight(t *testing.T) {
	const second = int64(time.Second)
	withHeartbeat := func(fx *fixture) { fx.heartbeat = 10 * time.Second }
	t.Run("a gap across midnight is counted in neither day", func(t *testing.T) {
		// given: the last beat at 23:59:40
		fx := newFixture(t, withHeartbeat)
		fx.Adoption(p2pobs.AdoptionOn)
		fx.clock.advance(12*time.Hour - 20*time.Second)
		fx.Heartbeat()

		// when: the next beat comes at 00:00:20, and one more ten seconds later
		fx.clock.advance(40 * time.Second)
		fx.Heartbeat()
		fx.clock.advance(10 * time.Second)
		fx.Heartbeat()

		// then
		closed := fx.closedWindows()
		require.Len(t, closed, 1)
		assert.Zero(t, closed[0].Counters.AdoptionNs[p2pobs.AdoptionOn])
		assert.Equal(t, 10*second, fx.counters().AdoptionNs[p2pobs.AdoptionOn])
	})
	t.Run("an interval that ends at midnight belongs to the day that ends", func(t *testing.T) {
		// given: the last beat at 23:59:55
		fx := newFixture(t, withHeartbeat)
		fx.Adoption(p2pobs.AdoptionOn)
		fx.clock.advance(12*time.Hour - 5*time.Second)
		fx.Heartbeat()

		// when: the next one at 00:00:00
		fx.clock.advance(5 * time.Second)
		fx.Heartbeat()

		// then
		closed := fx.closedWindows()
		require.Len(t, closed, 1)
		assert.Equal(t, 5*second, closed[0].Counters.AdoptionNs[p2pobs.AdoptionOn])
		assert.Zero(t, fx.counters().AdoptionNs[p2pobs.AdoptionOn])
	})
	t.Run("a handover that runs out after midnight is counted in the new day", func(t *testing.T) {
		// given: a LAN connection that closes at 23:50:03, so its handover
		// runs out at 00:00:03
		fx := newFixture(t)
		fx.SessionStarted(0)
		fx.LANProof("sibling", true)
		fx.LANConn("sibling", 1, true)
		fx.clock.advance(12*time.Hour - 10*time.Minute + 3*time.Second)
		fx.LANConn("sibling", 1, false)

		// when: the first callback of the new day comes at 00:00:04
		fx.clock.advance(10*time.Minute + time.Second)
		fx.Heartbeat()

		// then
		closed := fx.closedWindows()
		require.Len(t, closed, 1)
		assert.Zero(t, closed[0].Counters.LANToIrohCensored)
		assert.Equal(t, uint32(1), fx.counters().LANToIrohCensored)
	})
}

func TestSessionDeadlineIsATime(t *testing.T) {
	t.Run("a connection after the deadline does not settle the session, also when the timer is late", func(t *testing.T) {
		// given: an eligible session that never dialed
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.EndpointOpened()
		want := map[string]uint32{"none_never_attempted": 1}

		// when: a device connects at 61 s, before the timer has run
		fx.clock.advance(sessionDeadline + time.Second)
		fx.DeviceLive("sibling", 1, false)
		fx.timers.fire(0)

		// then
		got := fx.counters()
		assert.Equal(t, want, sessionsOf(got))
		assert.Zero(t, got.FirstConnMs.Total())
	})
	t.Run("a LAN proof after the deadline leaves iroh the only way", func(t *testing.T) {
		// given: an iroh connection at 5 s
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.clock.advance(5 * time.Second)
		fx.DeviceLive("sibling", 1, false)

		// when: a LAN proof at 61 s, before the timer has run
		fx.clock.advance(sessionDeadline - 5*time.Second + time.Second)
		fx.LANProof("sibling", true)
		fx.timers.fire(0)

		// then
		got := fx.counters()
		assert.Equal(t, map[string]uint32{"iroh": 1}, sessionsOf(got))
		assert.Equal(t, uint32(1), got.NoLANIroh)
	})
	t.Run("an opt-out before the deadline wins over a disable that the lifecycle reports after it", func(t *testing.T) {
		// given: an iroh connection at 5 s
		fx := newFixture(t)
		fx.Adoption(p2pobs.AdoptionOn)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.clock.advance(5 * time.Second)
		fx.DeviceLive("sibling", 1, false)

		// when: the user opts out at 59 s, the deadline passes, and the
		// lifecycle ends the session at 62 s
		fx.clock.advance(54 * time.Second)
		fx.Adoption(p2pobs.AdoptionUserOptOut)
		fx.clock.advance(time.Second)
		fx.timers.fire(0)
		fx.clock.advance(2 * time.Second)
		fx.SessionEnded(p2pobs.SessionEndDisabled)

		// then: not counted
		got := fx.counters()
		assert.Empty(t, sessionsOf(got))
		assert.Zero(t, got.NoLANIroh)
		assert.Zero(t, got.FirstConnMs.Total())
	})
}

func TestResumedWindowKeepsTheSlotOfAPackagedRelayAdded(t *testing.T) {
	// given: a window of today that a list of one relay collected, resumed
	// by a run whose list has two
	before := newWindow("2026-12-09", testVersion, 1)
	before.Counters.Relays[0].Get[p2pobs.RelayGetOK] = 3
	fx := newFixture(t, withStored(t, before))

	// when: the new relay answers, and the day ends
	fx.RelayGet(1, p2pobs.RelayGetOK, 100*time.Millisecond)
	fx.clock.advance(24 * time.Hour)
	fx.check(true)

	// then: both relays have their slot
	require.Len(t, fx.sender.events(), 1)
	props := wire(t, fx.sender.events()[0])
	assert.Equal(t, "3", props["relay_0_get_ok"].String())
	require.Contains(t, props, "relay_1_get_ok", "the slot of the relay that was added is dropped")
	assert.Equal(t, "1", props["relay_1_get_ok"].String())
	assert.NotContains(t, props, "relay_custom_get_ok")
}
