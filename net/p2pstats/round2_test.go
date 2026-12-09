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
