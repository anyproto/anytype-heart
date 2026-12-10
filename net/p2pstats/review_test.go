package p2pstats

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// failingStore is a store whose operations fail as a test says.
type failingStore struct {
	*memStore
	loadErr   error
	deleteErr error
}

func (f *failingStore) Load(ctx context.Context) (*Window, bool, error) {
	if f.loadErr != nil {
		return nil, false, f.loadErr
	}
	return f.memStore.Load(ctx)
}

func (f *failingStore) Delete(ctx context.Context) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.memStore.Delete(ctx)
}

func TestCollectorNeverFailsTheStart(t *testing.T) {
	t.Run("an app without a database or an account: Init and Run succeed, and nothing is counted", func(t *testing.T) {
		// given
		s := New(func() int { return 2 })
		s.sender = &fakeSender{enabled: true, version: testAppVersion}

		// when
		initErr := s.Init(new(app.App))
		runErr := s.Run(context.Background())
		s.DialSettled(p2pobs.DialOKStable, time.Second)

		// then
		require.NoError(t, initErr)
		require.NoError(t, runErr)
		assert.False(t, s.Recording())
		require.NoError(t, s.Close(context.Background()))
	})
	t.Run("a collection that cannot be opened: the collector stays inactive", func(t *testing.T) {
		// given: a database that is closed already
		db, err := anystore.Open(context.Background(), filepath.Join(t.TempDir(), "common.db"), nil)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		s := New(func() int { return 2 })
		s.sender = &fakeSender{enabled: true, version: testAppVersion}
		s.commonDb = func() anystore.DB { return db }

		// when
		runErr := s.Run(context.Background())

		// then
		require.NoError(t, runErr)
		assert.False(t, s.Recording())
	})
	t.Run("without consent no collection is made", func(t *testing.T) {
		// given
		ctx := context.Background()
		db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "common.db"), nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		s := New(func() int { return 2 })
		s.sender = &fakeSender{enabled: false}
		s.commonDb = func() anystore.DB { return db }

		// when
		require.NoError(t, s.Run(ctx))

		// then
		_, err = db.OpenCollection(ctx, collectionName)
		assert.ErrorIs(t, err, anystore.ErrCollectionNotFound)
	})
	t.Run("without consent the window of an earlier run is deleted from the database", func(t *testing.T) {
		// given
		ctx := context.Background()
		db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "common.db"), nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		store, err := newWindowStore(db)
		require.NoError(t, err)
		w := newWindow("2026-12-08", testVersion, testRelays)
		require.NoError(t, store.Save(ctx, &w))
		s := New(func() int { return 2 })
		s.sender = &fakeSender{enabled: false}
		s.commonDb = func() anystore.DB { return db }

		// when
		require.NoError(t, s.Run(ctx))

		// then
		_, found, err := store.Load(ctx)
		require.NoError(t, err)
		assert.False(t, found)
	})
}

func TestStoredWindowThatCannotBeReadIsNotWrittenOver(t *testing.T) {
	// given: a window is stored, and the database fails the read once
	before := newWindow("2026-12-09", testVersion, testRelays)
	before.Counters.Dials[p2pobs.DialOKStable] = 5
	var failing *failingStore
	fx := newFixture(t, withStored(t, before), func(fx *fixture) {
		failing = &failingStore{memStore: fx.store, loadErr: errors.New("disk i/o error")}
		fx.Service.store = failing
	})

	// when: the run goes on and closes
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.check(true)
	require.NoError(t, fx.Close(context.Background()))

	// then: nothing was counted, and what was stored is as it was
	assert.False(t, fx.Recording())
	assert.Equal(t, uint32(5), fx.store.stored(t).Counters.Dials[p2pobs.DialOKStable])
	assert.Zero(t, fx.store.saves)
}

func TestConsentOffDeletionIsRetriedAtClose(t *testing.T) {
	// given: the deletion fails at the start
	before := newWindow("2026-12-08", testVersion, testRelays)
	var failing *failingStore
	fx := newFixture(t, withStored(t, before), withoutConsent, func(fx *fixture) {
		failing = &failingStore{memStore: fx.store, deleteErr: errors.New("disk i/o error")}
		fx.Service.store = failing
	})
	require.NotEmpty(t, fx.store.bytes())

	// when: it works again by the time the account closes
	failing.deleteErr = nil
	require.NoError(t, fx.Close(context.Background()))

	// then
	assert.Empty(t, fx.store.bytes(), "the window of a device without consent is still stored")
}

func TestWindowIsSentWithTheAccountsOwnEnvelope(t *testing.T) {
	t.Run("the sender gets this account's envelope", func(t *testing.T) {
		// given: a window that is due
		old := newWindow("2026-12-06", testVersion, testRelays)
		fx := newFixture(t, withStored(t, old), func(fx *fixture) {
			fx.userId, fx.deviceId = "account-a", "device-a"
		})
		want := []anymetry.Envelope{{
			AppVersion: testAppVersion, StartVersion: "0.50.0", DeviceId: "device-a", Platform: "desktop", UserId: "account-a",
		}}

		// when: the writer's first check
		fx.check(true)

		// then
		assert.Equal(t, want, fx.sender.sentEnvelopes())
		assert.Len(t, fx.sender.events(), 1)
	})
}

func TestActivityAfterMidnightBelongsToTheNewDay(t *testing.T) {
	// given: a Space on its node from noon on, and a read on day one
	fx := newFixture(t)
	fx.SpaceRoute("space", 1, p2pobs.CoverageNode)
	fx.FileRead(p2pobs.FileNode, p2pobs.BackupUnknown, 10)

	// when: a dial settles five minutes after midnight, long before the
	// hourly check, which comes at 00:40
	fx.clock.advance(12*time.Hour + 5*time.Minute)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.FileRead(p2pobs.FileNode, p2pobs.BackupUnknown, 10)
	fx.clock.advance(35 * time.Minute)
	fx.check(true)

	// then: day one has its twelve hours and its read, and not the dial
	require.Len(t, fx.sender.events(), 1)
	props := wire(t, fx.sender.events()[0])
	assert.Equal(t, "2026-12-09", string(props["collection_day"].GetStringBytes()))
	assert.Equal(t, "720", props["cov_node_min"].String())
	assert.Equal(t, "1", props["file_node"].String())
	assert.NotContains(t, props, "dial_ok_stable")
	stored := fx.store.stored(t)
	assert.Equal(t, "2026-12-10", stored.Day)
	assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialOKStable])
	assert.Equal(t, uint32(1), stored.Counters.FileReads[fileNode])
	assert.Equal(t, int64(40*time.Minute), stored.Counters.CoverageNs[p2pobs.CoverageNode])
}

func TestWindowOfAnEarlierVersionIsSentAsThatRunLeftIt(t *testing.T) {
	// given: the earlier version ran with global P2P on and knew one sibling
	old := newWindow("2026-12-09", "desktop:0.49.0/middle:v0.44.0", testRelays)
	old.Counters.Adoption = int8(p2pobs.AdoptionOn)
	old.Counters.DevicesKnown = 1
	fx := newFixture(t, withStored(t, old))

	// when: this version starts opted out, and reports that before any check
	fx.Adoption(p2pobs.AdoptionUserOptOut)
	fx.RecordTickets(0)
	fx.check(true)

	// then: the old window says what was true for it
	require.Len(t, fx.sender.events(), 1)
	props := wire(t, fx.sender.events()[0])
	assert.Equal(t, "on", string(props["adoption"].GetStringBytes()))
	assert.Equal(t, "1", string(props["devices_known"].GetStringBytes()))
	assert.Equal(t, "desktop:0.49.0/middle:v0.44.0", string(props["collected_version"].GetStringBytes()))
}

func TestSameBuildAfterAnAccountRestartKeepsItsWindow(t *testing.T) {
	// given: a window of today, and an app whose any-sync part is empty, as
	// in every app of a process after the first
	before := newWindow("2026-12-09", testVersion, testRelays)
	before.Counters.Dials[p2pobs.DialOKStable] = 3
	fx := newFixture(t, withStored(t, before), func(fx *fixture) { fx.sender.version = testVersion + "/any-sync:" })

	// when
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.check(true)

	// then: no second window for the same build
	assert.Empty(t, fx.sender.events())
	assert.Equal(t, uint32(4), fx.store.stored(t).Counters.Dials[p2pobs.DialOKStable])
}

func TestTimeWithoutAHeartbeatIsNotCounted(t *testing.T) {
	const second = int64(time.Second)
	// given: a collector whose clocks are read every ten seconds
	fx := newFixture(t)
	fx.mu.Lock()
	fx.heartbeat = 10 * time.Second
	fx.mu.Unlock()
	fx.SpaceRoute("space", 1, p2pobs.CoverageNode)
	fx.Adoption(p2pobs.AdoptionOn)
	want := [p2pobs.NumCoverage]int64{p2pobs.CoverageNode: (10 + 10 + 5) * second}

	// when: two beats, then two hours in which the process did not run,
	// after which a callback comes before anything reports the sleep
	fx.clock.advance(10 * time.Second)
	fx.Heartbeat()
	fx.clock.advance(10 * time.Second)
	fx.Heartbeat()
	fx.clock.advance(2 * time.Hour)
	fx.HomeRelay(true)
	fx.WakeGap(2 * time.Hour)
	fx.clock.advance(5 * time.Second)
	fx.check(false)

	// then: the two hours are nobody's, whichever came first
	got := fx.counters()
	assert.Equal(t, want, got.CoverageNs)
	assert.Equal(t, (10+10+5)*second, got.AdoptionNs[p2pobs.AdoptionOn])
}

func TestSessionIsCountedAtItsDeadlineNotWhenItConnects(t *testing.T) {
	t.Run("an opt-out after the connection and before the deadline takes the session out", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.clock.advance(5 * time.Second)
		fx.DeviceLive("sibling", 1, false)

		// when
		fx.clock.advance(5 * time.Second)
		fx.SessionEnded(p2pobs.SessionEndDisabled)

		// then: no outcome, no time to connect, no iroh-needed session
		got := fx.counters()
		assert.Empty(t, sessionsOf(got))
		assert.Zero(t, got.FirstConnMs.Total())
		assert.Zero(t, got.NoLANIroh)
	})
	t.Run("a LAN proof after the iroh connection and before the deadline: iroh was not the only way", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.clock.advance(5 * time.Second)
		fx.DeviceLive("sibling", 1, false)
		want := map[string]uint32{"iroh": 1}
		wantTime := Hist{0, 0, 0, 1}

		// when
		fx.clock.advance(5 * time.Second)
		fx.LANProof("sibling", true)
		fx.timers.fire(0)

		// then: the outcome is the first connection's, timed when it came
		got := fx.counters()
		assert.Equal(t, want, sessionsOf(got))
		assert.Equal(t, wantTime, got.FirstConnMs)
		assert.Zero(t, got.NoLANIroh)
	})
	t.Run("dialed, nothing failed and nothing came: pending, not a failed dial", func(t *testing.T) {
		// given: the dial gave way to an inbound connection that was admitted
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.EndpointOpened()
		fx.DialStarted()
		fx.DialSettled(p2pobs.DialInboundWon, 0)
		fx.Planned(p2pobs.Plan{Dialable: 1, Considered: 1, Pending: 1})
		want := map[string]uint32{"none_pending": 1}

		// when
		fx.clock.advance(sessionDeadline)
		fx.timers.fire(0)

		// then
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
}

func TestConnectionMadeAfterTheSleepSurvivesTheResume(t *testing.T) {
	// given: a desktop session with one device, and a sleep
	fx := newFixture(t)
	fx.RecordTickets(1)
	fx.DeviceLive("old", 3, false)
	fx.LANProof("lan-old", true)
	fx.LANConn("lan-old", 1, true)
	fx.SessionStarted(0)
	fx.WakeGap(0)
	want := map[string]uint32{"already": 2}

	// when: a sibling reconnects into the fresh pool, over iroh and over the
	// LAN, before the flush is reported, with the generation the reporter
	// has reached by then
	fx.DeviceLive("fresh", 4, true)
	fx.LANConn("lan-fresh", 2, true)
	fx.SessionStarted(4)
	fx.DeviceGone("old", 3)
	fx.timers.fire(1)

	// then: the session after the sleep found them live
	fx.mu.Lock()
	_, freshKept := fx.devices["fresh"]
	_, oldKept := fx.devices["old"]
	_, lanFreshKept := fx.lanConns["lan-fresh"]
	_, lanOldKept := fx.lanConns["lan-old"]
	fx.mu.Unlock()
	assert.True(t, freshKept)
	assert.False(t, oldKept)
	assert.True(t, lanFreshKept)
	assert.False(t, lanOldKept)
	assert.Equal(t, want, sessionsOf(fx.counters()))
}

func TestHandoverTimers(t *testing.T) {
	t.Run("a LAN close while global P2P is off starts no timer", func(t *testing.T) {
		// given: an opted-out desktop with an own device on the LAN
		fx := newFixture(t)
		fx.LANProof("sibling", true)
		fx.LANConn("sibling", 1, true)

		// when: the LAN goes, the user opts in a minute later, iroh connects
		fx.LANConn("sibling", 1, false)
		fx.clock.advance(time.Minute)
		fx.SessionStarted(0)
		fx.DeviceLive("sibling", 1, false)

		// then: the minute it was switched off is no handover
		got := fx.counters()
		assert.Zero(t, got.LANToIrohMs.Total())
		assert.Zero(t, got.LANToIrohCensored)
	})
	t.Run("a timer that ran out is counted at the next check, with no peer event", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.SessionStarted(0)
		fx.LANProof("sibling", true)
		fx.LANConn("sibling", 1, true)
		fx.LANConn("sibling", 1, false)

		// when
		fx.clock.advance(time.Hour)
		fx.check(true)

		// then
		assert.Equal(t, uint32(1), fx.store.stored(t).Counters.LANToIrohCensored)
	})
}

func TestRelayLatencyIsRecordedForEveryAnswerAndNone(t *testing.T) {
	// given
	fx := newFixture(t)
	want := Hist{0, 0, 0, 2, 1}

	// when: a slow error, a slow answer and a timeout
	fx.RelayGet(0, p2pobs.RelayGetError, 5*time.Second)
	fx.RelayGet(0, p2pobs.RelayGetOK, 5*time.Second)
	fx.RelayGet(0, p2pobs.RelayGetTimeout, 10*time.Second)

	// then
	assert.Equal(t, want, fx.counters().Relays[0].GetMs)
}

func TestWindowIsSentWithTheRelaysItWasCollectedWith(t *testing.T) {
	// given: a window of a version that packaged two relays, with answers of
	// the second; this version packages one
	old := newWindow("2026-12-06", testVersion, 2)
	old.Counters.Relays[1].Get[p2pobs.RelayGetOK] = 7
	fx := newFixture(t, withStored(t, old), func(fx *fixture) { fx.relays = 1 })

	// when
	fx.check(true)

	// then: the second relay's answers are sent
	require.Len(t, fx.sender.events(), 1)
	assert.Equal(t, "7", wire(t, fx.sender.events()[0])["relay_1_get_ok"].String())
	assert.Equal(t, 1, fx.store.stored(t).Relays)
}

func TestBlockReadsAndHeadSyncNeverTakeTheCollectorsLock(t *testing.T) {
	// given: the lock is held, as by a route update or a checkpoint copy
	fx := newFixture(t)
	fx.mu.Lock()
	done := make(chan struct{})

	// when
	go func() {
		defer close(done)
		fx.FileRead(p2pobs.FileNode, p2pobs.BackupBackedUp, 100)
		fx.DeviceReadFailed(p2pobs.DeviceReadNotFound)
		fx.HeadSyncRound(p2pobs.HeadSyncEqual, 50)
	}()

	// then: they return all the same
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		fx.mu.Unlock()
		t.Fatal("a block read or a head-sync round waited for the collector's lock")
	}
	fx.mu.Unlock()
	got := fx.counters()
	assert.Equal(t, uint32(1), got.FileReads[fileNode])
	assert.Equal(t, uint64(100), got.FileBytes[bytesNode])
	assert.Equal(t, uint32(1), got.DeviceReadErrs[p2pobs.DeviceReadNotFound])
	assert.Equal(t, uint32(1), got.HeadSync[p2pobs.HeadSyncEqual])
	assert.Equal(t, uint64(50), got.HeadSyncBytes)
	allocs := testing.AllocsPerRun(100, func() {
		fx.FileRead(p2pobs.FileNode, p2pobs.BackupBackedUp, 100)
		fx.HeadSyncRound(p2pobs.HeadSyncEqual, 50)
	})
	assert.Zero(t, allocs)
}

func TestCloseNeverSendsAlsoWithACheckAskedFor(t *testing.T) {
	// given: a running writer, a window whose day is over, and a check that
	// was asked for and waits for the one that runs (the test holds checkMu)
	clock := &fakeClock{now: day1}
	sender := &fakeSender{enabled: true, version: testAppVersion}
	store := &memStore{}
	s := &Service{
		Collector: newCollector(clock.Now, (&fakeTimers{}).afterFunc, false, testRelays),
		sender:    sender,
		store:     store,
		kickCh:    make(chan struct{}, 1),
	}
	s.Collector.kick = s.requestWrite
	require.NoError(t, s.Run(context.Background()))
	s.DialSettled(p2pobs.DialOKStable, time.Second)
	s.checkMu.Lock()
	unlocked := false
	t.Cleanup(func() {
		if !unlocked {
			s.checkMu.Unlock()
		}
	})
	clock.advance(48 * time.Hour)
	s.requestWrite()
	require.Eventually(t, func() bool { return len(s.kickCh) == 0 }, 5*time.Second, time.Millisecond, "the writer did not take the check")
	closed := make(chan struct{})

	// when: Close begins while that check waits
	go func() {
		defer close(closed)
		_ = s.Close(context.Background())
	}()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.closing
	}, 5*time.Second, time.Millisecond, "Close waits for the running check before it stops the checks that wait")
	unlocked = true
	s.checkMu.Unlock()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}

	// then: the window is kept for the next start, not sent
	assert.Empty(t, sender.events(), "a window was sent during Close")
	assert.Equal(t, "2026-12-09", store.stored(t).Day)
}

func TestDayThatEndedUnsentIsKeptOverTheNewOneAtClose(t *testing.T) {
	// given: a callback after midnight closed day one, and no check ran
	fx := newFixture(t)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.clock.advance(13 * time.Hour)
	fx.DialSettled(p2pobs.DialFailedOther, 0)

	// when
	require.NoError(t, fx.Close(context.Background()))

	// then: nothing is sent, and the complete day is what is stored
	assert.Empty(t, fx.sender.events())
	stored := fx.store.stored(t)
	assert.Equal(t, "2026-12-09", stored.Day)
	assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialOKStable])
}
