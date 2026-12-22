package detailsupdater

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

func archivedObject(id string, st stored) objectstore.TestObject {
	obj := object(id, st)
	obj[bundle.RelationKeyIsArchived] = domain.Bool(true)
	return obj
}

func TestSpaceJob_MarksYieldToConfirmations(t *testing.T) {
	t.Run("an archived object flushed while refused is not turned syncing by a worker that runs after the grant", func(t *testing.T) {
		// given: no subscription of syncing objects holds an archived one, so a
		// Syncing written now would stay
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, archivedObject("arrived1", isSynced))
		fx.refuse(testSpaceId)
		fx.SweepSpace(testSpaceId, []string{"arrived1"})
		fx.process(spaceJobKeyPrefix + testSpaceId)

		// when: the grant comes before the worker writes
		fx.grant(testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "arrived1"))
	})
	t.Run("a mark does not replace a queued confirmation", func(t *testing.T) {
		// given: the first round after the grant has queued Synced for the object
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, archivedObject("arrived1", grantRequired))
		fx.UpdateDetails("arrived1", domain.ObjectSyncStatusSynced, testSpaceId)

		// when: a job that was asked for while refused runs now
		fx.SweepSpace(testSpaceId, []string{"arrived1"})
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "arrived1"))
	})
	t.Run("refused: a mark wins over a queued confirmation", func(t *testing.T) {
		// given: a confirmation queued before the refusal
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("arrived1", isSynced))
		fx.UpdateDetails("arrived1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.refuse(testSpaceId)

		// when
		fx.SweepSpace(testSpaceId, []string{"arrived1"})
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "arrived1"))
	})
	t.Run("refused: a status queued after a mark replaces the entry and keeps the mark", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			before stored
			mark   func(fx *fixture)
		}{
			{"a sweep mark, then a delayed round's Synced", isSyncing, func(fx *fixture) { fx.SweepSpace(testSpaceId, nil) }},
			{"a peer's change, then a delayed round's Synced", isSynced, func(fx *fixture) { fx.ChangedByPeer("id1", testSpaceId) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given: the mark waits in the queue; the space is in its second run
				fx := newFixture(t)
				fx.uncached(t, testSpaceId, nil)
				fx.addObjects(t, testSpaceId, object("id1", tc.before))
				fx.SpaceStopped(testSpaceId)
				fx.makeReady(testSpaceId)
				fx.refuse(testSpaceId)
				tc.mark(fx)
				fx.process(spaceJobKeyPrefix + testSpaceId)
				require.Equal(t, []string{"id1"}, fx.pendingKeys())

				// when: a round that passed its check while writable queues Synced
				fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
				fx.drain()

				// then
				assert.Equal(t, grantRequired, fx.stored(t, "id1"))
			})
		}
	})
	t.Run("a status queued after a mark of an ended run does not keep that mark", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("id1", testSpaceId)
		fx.SpaceStopped(testSpaceId)

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("writable: a status queued after a mark is written as given", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSyncing))
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("id1", testSpaceId)

		// when
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSynced, testSpaceId)
		fx.grant(testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("a swept object whose status changed before the worker wrote is left alone", func(t *testing.T) {
		// given: the sweep found the object syncing
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("syncing1", isSyncing))
		fx.refuse(testSpaceId)
		fx.SweepSpace(testSpaceId, nil)
		fx.process(spaceJobKeyPrefix + testSpaceId)

		// when: it is no longer syncing when the worker holds it
		fx.addObjects(t, testSpaceId, object("syncing1", isOversized))
		fx.drain()

		// then
		assert.Equal(t, isOversized, fx.stored(t, "syncing1"))
	})
}

// blockedSpace makes spaceId a space whose Get waits until release is closed or the
// caller's context ends, and counts the calls.
func blockedSpace(t *testing.T, fx *fixture, spaceId string) (release chan struct{}, attempts *atomic.Int32) {
	release, attempts = make(chan struct{}), &atomic.Int32{}
	spc := mock_clientspace.NewMockSpace(t)
	spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
		return proc()
	}).Maybe()
	fx.spaceService.EXPECT().Get(mock.Anything, spaceId).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
		attempts.Add(1)
		select {
		case <-release:
			return spc, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}).Maybe()
	fx.spaceStatusUpdater.EXPECT().Refresh(spaceId).Maybe()
	fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(spaceId, mock.Anything).Maybe()
	return release, attempts
}

// setJobWaits shortens the waits of the space job, and the pause between two batches of
// the worker with them: the tests then measure the job and not the pause.
func setJobWaits(t *testing.T, wait, retry time.Duration) {
	oldWait, oldRetry, oldBatch := spaceJobWait, spaceJobRetry, batchTime
	spaceJobWait, spaceJobRetry, batchTime = wait, retry, time.Millisecond
	t.Cleanup(func() { spaceJobWait, spaceJobRetry, batchTime = oldWait, oldRetry, oldBatch })
}

func (fx *fixture) isReady(spaceId string) bool {
	fx.lock.Lock()
	defer fx.lock.Unlock()
	_, ready := fx.ready[spaceId]
	return ready
}

func (fx *fixture) hasJob(spaceId string) bool {
	fx.lock.Lock()
	defer fx.lock.Unlock()
	return fx.jobs[spaceId] != nil
}

func TestSpaceJob_StoppedSpace(t *testing.T) {
	const blocked = "blockedSpace"

	// stoppedInGet makes blocked a space that is told stopped while a caller is inside
	// Get, which then answers with the space (late) or with the end of the wait
	stoppedInGet := func(t *testing.T, fx *fixture, late bool) {
		spc := mock_clientspace.NewMockSpace(t)
		fx.spaceService.EXPECT().Get(mock.Anything, blocked).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			fx.SpaceStopped(blocked)
			if late {
				return spc, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()
	}
	t.Run("a space that stops while its job waits for it: a late success marks nothing", func(t *testing.T) {
		// given: the worker's steps are driven here, so the job is over when process returns
		fx := newFixture(t)
		timers := fx.fakeRetryTimers()
		stoppedInGet(t, fx, true)
		fx.refuse(blocked)
		fx.SweepSpace(blocked, []string{"arrived1"})

		// when
		fx.process(spaceJobKeyPrefix + blocked)

		// then: not ready, nothing queued, nothing to come
		assert.False(t, fx.isReady(blocked))
		assert.False(t, fx.hasJob(blocked))
		assert.Empty(t, fx.pendingKeys())
		assert.Zero(t, timers.count())
	})
	t.Run("a space that stops while its job waits for it: a timeout does not bring the job back", func(t *testing.T) {
		// given
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		fx := newFixture(t)
		timers := fx.fakeRetryTimers()
		stoppedInGet(t, fx, false)
		fx.refuse(blocked)
		fx.SweepSpace(blocked, []string{"arrived1"})

		// when
		fx.process(spaceJobKeyPrefix + blocked)

		// then: no retry is set and no job is kept
		assert.Zero(t, timers.count())
		assert.False(t, fx.hasJob(blocked))
		assert.Empty(t, fx.pendingKeys())
	})
	t.Run("a space reopened while the job of its last run still waits gets its own job", func(t *testing.T) {
		// given: the old job is inside Get when the space stops and starts again
		setJobWaits(t, time.Minute, time.Minute)
		fx := newUpdateDetailsFixture(t)
		release, attempts := blockedSpace(t, fx, blocked)
		fx.addObjects(t, blocked, objectOf(blocked, "arrived1", isSynced), objectOf(blocked, "arrived2", isSynced))
		fx.refuse(blocked)
		fx.SweepSpace(blocked, []string{"arrived1"})
		require.Eventually(t, func() bool { return attempts.Load() == 1 }, 5*time.Second, time.Millisecond)

		// when
		fx.SpaceStopped(blocked)
		fx.SweepSpace(blocked, []string{"arrived2"})
		close(release)

		// then: the work of the new run is done, the old run's is not
		require.Eventually(t, func() bool { return fx.storedIn(t, blocked, "arrived2") == grantRequired }, 5*time.Second, time.Millisecond)
		assert.True(t, fx.isReady(blocked))
		fx.lock.Lock()
		_, oldQueued := fx.entries["arrived1"]
		fx.lock.Unlock()
		assert.False(t, oldQueued)
		require.Eventually(t, func() bool { return len(fx.pendingKeys()) == 0 }, 5*time.Second, time.Millisecond)
		assert.Equal(t, isSynced, fx.storedIn(t, blocked, "arrived1"))
	})
}

func TestSpaceJob_GatedRoundOfASpaceThatIsNotReady(t *testing.T) {
	const blocked = "blockedSpace"

	t.Run("a gated round of a space whose load never finishes does not hold the worker", func(t *testing.T) {
		// given: a space that is not ready, with an object that is already syncing
		setJobWaits(t, 30*time.Millisecond, time.Minute)
		fx := newUpdateDetailsFixture(t)
		_, attempts := blockedSpace(t, fx, blocked)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(blocked)

		// when: the round lists it withheld, and another space changes
		fx.UpdateSpaceDetailsGated(blocked, treesyncer.GatedRound{Number: 1, Withheld: []string{"withheld1"}})
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)

		// then: the other space is written, and the mark waits in the job
		require.Eventually(t, func() bool { return fx.stored(t, "id1") == isSyncing }, 2*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool { return attempts.Load() >= 1 && fx.hasJob(blocked) }, 5*time.Second, time.Millisecond)
		fx.lock.Lock()
		_, direct := fx.entries["withheld1"]
		fx.lock.Unlock()
		assert.False(t, direct)
	})
	t.Run("a gated round of a ready space marks at once", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("withheld1", isSynced))
		fx.refuse(testSpaceId)
		fx.SpaceStarted(testSpaceId)
		fx.drain()

		// when
		fx.UpdateSpaceDetailsGated(testSpaceId, treesyncer.GatedRound{Number: 1, Withheld: []string{"withheld1"}})

		// then
		assert.Equal(t, []string{"withheld1"}, fx.pendingKeys())
		assert.False(t, fx.hasJob(testSpaceId))
	})
}

func TestSpaceJob_Retry(t *testing.T) {
	const blocked = "blockedSpace"

	t.Run("a sweep whose query fails is kept and tried again", func(t *testing.T) {
		// given: the store cannot be read at first
		setJobWaits(t, time.Second, 20*time.Millisecond)
		fx := newUpdateDetailsFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("syncing1", isSyncing), object("arrived1", isSynced))
		fx.refuse(testSpaceId)
		var failures atomic.Int32
		failures.Store(2)
		query := fx.querySyncing
		fx.querySyncing = func(spaceId string) ([]string, error) {
			if failures.Add(-1) >= 0 {
				return nil, errors.New("the index is closed")
			}
			return query(spaceId)
		}

		// when
		fx.SweepSpace(testSpaceId, []string{"arrived1"})

		// then: the sweep and the arrivals are done once the store answers
		require.Eventually(t, func() bool {
			return fx.stored(t, "syncing1") == grantRequired && fx.stored(t, "arrived1") == grantRequired
		}, 5*time.Second, 5*time.Millisecond)
		assert.Less(t, failures.Load(), int32(0))
	})
	t.Run("a job that times out twice has one retry pending, the later one", func(t *testing.T) {
		// given: the first attempt timed out and set its retry
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		fx := newUpdateDetailsFixture(t)
		timers := fx.fakeRetryTimers()
		_, attempts := blockedSpace(t, fx, blocked)
		fx.refuse(blocked)
		fx.SweepSpace(blocked, nil)
		require.Eventually(t, func() bool { return timers.count() == 1 }, 5*time.Second, time.Millisecond)

		// when: a request runs the job again at once, and it times out again
		fx.SweepSpace(blocked, nil)
		require.Eventually(t, func() bool { return timers.count() == 2 }, 5*time.Second, time.Millisecond)

		// then: the retry of the first attempt was called off, the one of the second is
		// set for the full retry time and is the only one kept
		first, second := timers.get(0), timers.get(1)
		assert.True(t, first.stopped.Load())
		assert.False(t, second.stopped.Load())
		assert.Equal(t, time.Hour, second.after)
		fx.lock.Lock()
		kept := maps.Clone(fx.retryTimers)
		fx.lock.Unlock()
		assert.Equal(t, map[string]retryTimer{blocked: second}, kept)
		assert.Equal(t, int32(2), attempts.Load())

		// and when it fires the job runs again
		second.fire()
		require.Eventually(t, func() bool { return attempts.Load() == 3 }, 5*time.Second, time.Millisecond)
	})
	t.Run("the marks of a gated round are written once the space is ready", func(t *testing.T) {
		// given: the round came before the space was ready
		setJobWaits(t, 20*time.Millisecond, 20*time.Millisecond)
		fx := newUpdateDetailsFixture(t)
		release, attempts := blockedSpace(t, fx, blocked)
		withheld := object("withheld1", isSynced)
		withheld[bundle.RelationKeySpaceId] = domain.String(blocked)
		fx.addObjects(t, blocked, withheld)
		fx.refuse(blocked)
		fx.UpdateSpaceDetailsGated(blocked, treesyncer.GatedRound{Number: 1, Withheld: []string{"withheld1"}})
		require.Eventually(t, func() bool { return attempts.Load() >= 1 }, 5*time.Second, time.Millisecond)

		// when
		close(release)

		// then
		require.Eventually(t, func() bool { return fx.storedIn(t, blocked, "withheld1") == grantRequired }, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("closing the updater calls off the pending retries", func(t *testing.T) {
		// given
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		fx := newFixture(t)
		timers := fx.fakeRetryTimers()
		_, attempts := blockedSpace(t, fx, blocked)
		require.NoError(t, fx.Run(context.Background()))
		fx.refuse(blocked)
		fx.SweepSpace(blocked, nil)
		require.Eventually(t, func() bool {
			fx.lock.Lock()
			defer fx.lock.Unlock()
			return attempts.Load() == 1 && len(fx.retryTimers) == 1
		}, 5*time.Second, time.Millisecond)

		// when
		require.NoError(t, fx.Close(context.Background()))

		// then
		assert.True(t, timers.get(0).stopped.Load())
		fx.lock.Lock()
		defer fx.lock.Unlock()
		assert.Empty(t, fx.retryTimers)
	})
}

// fakeRetryTimer is a retry that fires when the test says so.
type fakeRetryTimer struct {
	after   time.Duration
	fire    func()
	stopped atomic.Bool
}

func (f *fakeRetryTimer) Stop() bool { return !f.stopped.Swap(true) }

type fakeRetryTimers struct {
	lock   sync.Mutex
	timers []*fakeRetryTimer
}

func (f *fakeRetryTimers) count() int {
	f.lock.Lock()
	defer f.lock.Unlock()
	return len(f.timers)
}

func (f *fakeRetryTimers) get(i int) *fakeRetryTimer {
	f.lock.Lock()
	defer f.lock.Unlock()
	return f.timers[i]
}

// fakeRetryTimers makes the retries of the space jobs timers that the test fires.
func (fx *fixture) fakeRetryTimers() *fakeRetryTimers {
	timers := &fakeRetryTimers{}
	fx.lock.Lock()
	defer fx.lock.Unlock()
	fx.afterFunc = func(after time.Duration, fire func()) retryTimer {
		timer := &fakeRetryTimer{after: after, fire: fire}
		timers.lock.Lock()
		defer timers.lock.Unlock()
		timers.timers = append(timers.timers, timer)
		return timer
	}
	return timers
}

// reopenedSpace makes spaceId a space whose Get answers at once until stuck is set, and
// from then on waits for the caller's context to end: a space that stopped and whose
// next load does not finish. waits counts the calls that had to wait.
func reopenedSpace(t *testing.T, fx *fixture, spaceId string) (stuck *atomic.Bool, waits *atomic.Int32) {
	stuck, waits = &atomic.Bool{}, &atomic.Int32{}
	spc := mock_clientspace.NewMockSpace(t)
	spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
		return proc()
	}).Maybe()
	fx.spaceService.EXPECT().Get(mock.Anything, spaceId).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
		if !stuck.Load() {
			return spc, nil
		}
		waits.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}).Maybe()
	fx.spaceStatusUpdater.EXPECT().Refresh(spaceId).Maybe()
	fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(spaceId, mock.Anything).Maybe()
	return stuck, waits
}

func objectOf(spaceId, id string, st stored) objectstore.TestObject {
	obj := object(id, st)
	obj[bundle.RelationKeySpaceId] = domain.String(spaceId)
	return obj
}

// runWorker starts the worker of a fixture that drove its first steps itself.
func (fx *fixture) runWorker(t *testing.T) {
	require.NoError(t, fx.Run(context.Background()))
	t.Cleanup(func() { require.NoError(t, fx.Close(context.Background())) })
}

func TestSpaceJob_MarksOfAnEndedRun(t *testing.T) {
	const reopened = "reopenedSpace"

	t.Run("a space stops after its job queued the marks and reopens with a load that never ends: the marks are dropped and another space's status is written", func(t *testing.T) {
		// given: the job of the first run has queued its marks
		setJobWaits(t, 30*time.Millisecond, time.Hour)
		fx := newFixture(t)
		stuck, waits := reopenedSpace(t, fx, reopened)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, reopened, objectOf(reopened, "arrived1", isSynced), objectOf(reopened, "syncing1", isSyncing))
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(reopened)
		fx.SweepSpace(reopened, []string{"arrived1"})
		fx.process(spaceJobKeyPrefix + reopened)
		require.Equal(t, []string{"arrived1", "syncing1"}, fx.pendingKeys())

		// when: the space stops and its next load does not finish; another space changes
		fx.SpaceStopped(reopened)
		stuck.Store(true)
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.runWorker(t)

		// then: the worker went on, and never waited for the space on behalf of a mark
		require.Eventually(t, func() bool { return fx.stored(t, "id1") == isSyncing }, 2*time.Second, 5*time.Millisecond)
		assert.Zero(t, waits.Load())
		assert.Empty(t, fx.pendingKeys())
		assert.False(t, fx.hasJob(reopened))
		assert.Equal(t, isSynced, fx.storedIn(t, reopened, "arrived1"))
		assert.Equal(t, isSyncing, fx.storedIn(t, reopened, "syncing1"))
	})
	t.Run("a mark of an ended run that sits on a queued status is dropped, the status is written", func(t *testing.T) {
		// given: a status a caller queued, which is written as given also while refused,
		// and the mark of the job on it
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("arrived1", isSynced))
		fx.refuse(testSpaceId)
		fx.UpdateDetails("arrived1", domain.ObjectSyncStatusError, testSpaceId)
		fx.SweepSpace(testSpaceId, []string{"arrived1"})
		fx.process(spaceJobKeyPrefix + testSpaceId)

		// when: the space stops and starts again before the worker writes
		fx.SpaceStopped(testSpaceId)
		fx.drain()

		// then: with the mark it would have been the status of a refused space
		want := stored{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNull}
		assert.Equal(t, want, fx.stored(t, "arrived1"))
	})
	t.Run("a mark made after the restart is of the new run and applies", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("arrived1", isSynced), object("arrived2", isSynced))
		fx.refuse(testSpaceId)
		fx.SweepSpace(testSpaceId, []string{"arrived1", "arrived2"})
		fx.process(spaceJobKeyPrefix + testSpaceId)
		fx.SpaceStopped(testSpaceId)

		// when: the new run marks one of the two again
		fx.SweepSpace(testSpaceId, []string{"arrived2"})
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "arrived1"))
		assert.Equal(t, grantRequired, fx.stored(t, "arrived2"))
	})
	t.Run("a mark whose space stops while the worker waits for it is dropped", func(t *testing.T) {
		// given: a space that does not answer, and that is told stopped during the wait
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		const stopping = "stoppingSpace"
		fx := newFixture(t)
		fx.addObjects(t, stopping, objectOf(stopping, "arrived1", isSynced))
		fx.makeReady(stopping)
		fx.refuse(stopping)
		fx.ChangedByPeer("arrived1", stopping)
		fx.spaceService.EXPECT().Get(mock.Anything, stopping).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			fx.SpaceStopped(stopping)
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()

		// when
		fx.process("arrived1")

		// then: nothing of the ended run is kept
		assert.False(t, fx.hasJob(stopping))
		assert.Empty(t, fx.pendingKeys())
	})
	t.Run("a space stops after the worker took the entry and its lookup answers with the reopened space: nothing of the ended run is written", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			queue func(fx *fixture, spaceId string)
			want  stored
		}{
			{"a mark alone is dropped", func(fx *fixture, spaceId string) {
				fx.ChangedByPeer("id1", spaceId)
			}, isSynced},
			{"a caller's status is written without the mark", func(fx *fixture, spaceId string) {
				fx.ChangedByPeer("id1", spaceId)
				fx.UpdateDetails("id1", domain.ObjectSyncStatusError, spaceId)
			}, stored{has: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNull}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given: the stop is told while the worker is inside Get, which succeeds
				const stopping = "stoppingSpace"
				fx := newFixture(t)
				fx.addObjects(t, stopping, objectOf(stopping, "id1", isSynced))
				fx.spaceStatusUpdater.EXPECT().Refresh(stopping).Maybe()
				fx.makeReady(stopping)
				fx.refuse(stopping)
				tc.queue(fx, stopping)
				spc := mock_clientspace.NewMockSpace(t)
				spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
					return proc()
				}).Maybe()
				fx.spaceService.EXPECT().Get(mock.Anything, stopping).RunAndReturn(func(context.Context, string) (clientspace.Space, error) {
					fx.SpaceStopped(stopping)
					return spc, nil
				}).Once()

				// when
				fx.process("id1")

				// then
				assert.Equal(t, tc.want, fx.storedIn(t, stopping, "id1"))
				assert.False(t, fx.hasJob(stopping))
			})
		}
	})
	t.Run("a mark whose space no longer answers does not hold the worker: it goes back to the job of the space", func(t *testing.T) {
		// given: the marks are queued, and the space is replaced before its stop is told
		setJobWaits(t, 30*time.Millisecond, time.Hour)
		fx := newFixture(t)
		stuck, waits := reopenedSpace(t, fx, reopened)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, reopened, objectOf(reopened, "arrived1", isSynced), objectOf(reopened, "arrived2", isSynced), objectOf(reopened, "syncing1", isSyncing))
		fx.addObjects(t, testSpaceId, object("id1", isSynced))
		fx.refuse(reopened)
		fx.SweepSpace(reopened, []string{"arrived1", "arrived2"})
		fx.process(spaceJobKeyPrefix + reopened)

		// when
		stuck.Store(true)
		fx.UpdateDetails("id1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.runWorker(t)

		// then: one mark waited its bounded time, the others followed it into the job
		// without waiting, and the job has had its own bounded wait
		require.Eventually(t, func() bool { return fx.stored(t, "id1") == isSyncing }, 2*time.Second, 5*time.Millisecond)
		var kept spaceJob
		require.Eventually(t, func() bool {
			fx.lock.Lock()
			defer fx.lock.Unlock()
			job := fx.jobs[reopened]
			if job == nil || job.queued {
				return false
			}
			kept = spaceJob{sweep: job.sweep, changed: maps.Clone(job.changed)}
			return true
		}, 2*time.Second, time.Millisecond)
		assert.Equal(t, spaceJob{sweep: true, changed: map[string]struct{}{"arrived1": {}, "arrived2": {}}}, kept)
		assert.Equal(t, int32(2), waits.Load())
		assert.False(t, fx.isReady(reopened))

		// and once the space answers, a request runs the job and the marks are written
		stuck.Store(false)
		fx.SpaceStarted(reopened)
		require.Eventually(t, func() bool {
			return fx.storedIn(t, reopened, "arrived1") == grantRequired && fx.storedIn(t, reopened, "arrived2") == grantRequired && fx.storedIn(t, reopened, "syncing1") == grantRequired
		}, 2*time.Second, 5*time.Millisecond)
	})
}

func TestSpaceJob_Confirmations(t *testing.T) {
	jobKey := spaceJobKeyPrefix + testSpaceId
	// notReady is testSpaceId with withheld objects, before any job has resolved it
	notReady := func(t *testing.T, ids ...string) *fixture {
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		for _, id := range ids {
			fx.addObjects(t, testSpaceId, object(id, grantRequired))
		}
		return fx
	}

	t.Run("a round of a space that is not ready leaves its confirmations to the job, which queues them", func(t *testing.T) {
		// given
		fx := notReady(t, "equal1")

		// when
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)

		// then
		require.Equal(t, []string{jobKey}, fx.pendingKeys())
		fx.drain()
		assert.Equal(t, isSynced, fx.stored(t, "equal1"))
		assert.True(t, fx.isReady(testSpaceId))
	})
	t.Run("a status written after the round is not overwritten by the confirmation the job kept", func(t *testing.T) {
		// given
		fx := notReady(t, "equal1")
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)

		// when: the object changes and the worker writes that before the job runs
		fx.UpdateDetails("equal1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.process("equal1")
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "equal1"))
	})
	t.Run("a status queued while the job waits for the space is not replaced by its confirmation", func(t *testing.T) {
		// given: the job has taken its work
		fx := notReady(t, "equal1")
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		fx.lock.Lock()
		job := fx.jobs[testSpaceId]
		fx.lock.Unlock()

		// when: the status comes, then the job ends
		fx.UpdateDetails("equal1", domain.ObjectSyncStatusSyncing, testSpaceId)
		fx.lock.Lock()
		job.confirm([]string{"equal1"})
		fx.lock.Unlock()
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.stored(t, "equal1"))
	})
	t.Run("a round of a space that is not ready is newer than a status that waits in the queue", func(t *testing.T) {
		// given: the status of the object waits for the space anyway
		fx := notReady(t, "equal1")
		fx.UpdateDetails("equal1", domain.ObjectSyncStatusSyncing, testSpaceId)

		// when
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)

		// then: as on develop the round wins, and the job has nothing to keep
		assert.False(t, fx.hasJob(testSpaceId))
		fx.drain()
		assert.Equal(t, isSynced, fx.stored(t, "equal1"))
	})
	t.Run("a round of the new run confirms an object on which a mark of the ended run still waits", func(t *testing.T) {
		// given: the mark of the first run is in the queue when the space stops
		fx := notReady(t, "equal1")
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("equal1", testSpaceId)
		fx.SpaceStopped(testSpaceId)

		// when: the space is back and writable, and its round finds the object equal
		fx.grant(testSpaceId)
		fx.makeReady(testSpaceId)
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "equal1"))
	})
	t.Run("the confirmations of the newest round replace those of an earlier one", func(t *testing.T) {
		// given: a round confirmed two objects
		fx := notReady(t, "equal1", "equal2")
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)

		// when: one of them is no longer withheld at the next round
		fx.addObjects(t, testSpaceId, object("equal2", isOversized))
		require.Eventually(t, func() bool {
			_, withheld := fx.getTrackedObjects(testSpaceId)
			return !slices.Contains(withheld, "equal2")
		}, 2*time.Second, time.Millisecond)
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "equal1"))
		assert.Equal(t, isOversized, fx.stored(t, "equal2"))
	})
	t.Run("a round that confirms nothing clears what the job kept", func(t *testing.T) {
		// given
		fx := notReady(t, "equal1")
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)

		// when: the next round finds the object different; its status goes the usual way
		fx.UpdateSpaceDetails([]string{"equal1"}, nil, testSpaceId)

		// then
		fx.lock.Lock()
		defer fx.lock.Unlock()
		assert.Empty(t, fx.jobs[testSpaceId].confirmed)
		assert.Equal(t, domain.ObjectSyncStatusSyncing, fx.entries["equal1"].status)
	})
	t.Run("a job that comes back later keeps its confirmations, but not that of an object whose status was queued meanwhile", func(t *testing.T) {
		// given: a space that does not answer; while the job waits for it, one of the
		// two confirmed objects changes and another request for the space comes
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		const waiting = "waitingSpace"
		fx := newFixture(t)
		fx.fakeRetryTimers()
		fx.addObjects(t, waiting, objectOf(waiting, "equal1", grantRequired), objectOf(waiting, "equal2", grantRequired))
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(waiting, mock.Anything).Maybe()
		fx.spaceStatusUpdater.EXPECT().Refresh(waiting).Maybe()
		fx.spaceService.EXPECT().Get(mock.Anything, waiting).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			fx.UpdateDetails("equal1", domain.ObjectSyncStatusSyncing, waiting)
			fx.SpaceStarted(waiting)
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()
		fx.UpdateSpaceDetails(nil, nil, waiting)

		// when
		fx.process(spaceJobKeyPrefix + waiting)

		// then
		fx.lock.Lock()
		defer fx.lock.Unlock()
		require.NotNil(t, fx.jobs[waiting])
		assert.Equal(t, map[string]struct{}{"equal2": {}}, fx.jobs[waiting].confirmed)
	})
	t.Run("an object the job has both a change and a confirmation of: the status of a refused space while refused, Synced once writable", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			refused bool
			want    stored
		}{
			{"refused", true, grantRequired},
			{"writable", false, isSynced},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				fx := newFixture(t)
				fx.uncached(t, testSpaceId, nil)
				fx.addObjects(t, testSpaceId, object("id1", isSyncing))
				fx.refuse(testSpaceId)
				fx.ChangedByPeer("id1", testSpaceId)
				fx.lock.Lock()
				fx.jobs[testSpaceId].confirm([]string{"id1"})
				fx.lock.Unlock()

				// when
				if !tc.refused {
					fx.grant(testSpaceId)
				}
				fx.drain()

				// then
				assert.Equal(t, tc.want, fx.stored(t, "id1"))
			})
		}
	})
	t.Run("a round of a ready space confirms at once, also an object whose mark still waits", func(t *testing.T) {
		// given: a gated round marked the object, and the grant came before the worker;
		// the space is in its second run
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("marked1", grantRequired), object("equal1", grantRequired))
		fx.SpaceStopped(testSpaceId)
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("marked1", testSpaceId)
		fx.grant(testSpaceId)

		// when
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)

		// then
		assert.Equal(t, []string{"equal1", "marked1"}, fx.pendingKeys())
		fx.drain()
		assert.Equal(t, isSynced, fx.stored(t, "marked1"))
		assert.Equal(t, isSynced, fx.stored(t, "equal1"))
	})
	t.Run("a confirmation queued for a run that has ended is dropped", func(t *testing.T) {
		// given: a space the test does not let anybody ask for
		const stopped = "stoppedSpace"
		fx := newFixture(t)
		fx.addObjects(t, stopped, objectOf(stopped, "equal1", grantRequired))
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(stopped, mock.Anything).Maybe()
		fx.spaceStatusUpdater.EXPECT().Refresh(stopped).Maybe()
		fx.makeReady(stopped)
		fx.UpdateSpaceDetails(nil, nil, stopped)
		require.Equal(t, []string{"equal1"}, fx.pendingKeys())

		// when
		fx.SpaceStopped(stopped)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.storedIn(t, stopped, "equal1"))
	})
	t.Run("a confirmation of an ended run that still waits does not swallow the first confirmation of the new run", func(t *testing.T) {
		// given: the round of the first run queued the confirmation, and the space stopped
		fx := notReady(t, "equal1")
		fx.makeReady(testSpaceId)
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)
		require.Equal(t, []string{"equal1"}, fx.pendingKeys())
		fx.SpaceStopped(testSpaceId)

		// when: the space is open again and its round comes before it is ready
		fx.UpdateSpaceDetails(nil, nil, testSpaceId)

		// then: the job of the new run keeps the confirmation, and it is written
		fx.lock.Lock()
		job := fx.jobs[testSpaceId]
		fx.lock.Unlock()
		require.NotNil(t, job)
		assert.Equal(t, map[string]struct{}{"equal1": {}}, job.confirmed)
		fx.process("equal1")
		assert.Equal(t, grantRequired, fx.stored(t, "equal1"))
		fx.drain()
		assert.Equal(t, isSynced, fx.stored(t, "equal1"))
	})
	t.Run("a confirmation whose space no longer answers is not put back behind a status queued meanwhile", func(t *testing.T) {
		// given: the confirmation is queued; while the worker waits for the space, which
		// does not answer in time, the object changes
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		const slow = "slowSpace"
		fx := newFixture(t)
		fx.fakeRetryTimers()
		fx.addObjects(t, slow, objectOf(slow, "equal1", grantRequired))
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(slow, mock.Anything).Maybe()
		fx.spaceStatusUpdater.EXPECT().Refresh(slow).Maybe()
		fx.makeReady(slow)
		fx.UpdateSpaceDetails(nil, nil, slow)
		spc := mock_clientspace.NewMockSpace(t)
		spc.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
			return proc()
		}).Maybe()
		fx.spaceService.EXPECT().Get(mock.Anything, slow).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			fx.UpdateDetails("equal1", domain.ObjectSyncStatusSyncing, slow)
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()
		fx.spaceService.EXPECT().Get(mock.Anything, slow).Return(spc, nil)

		// when: the worker goes on in the order of its queue: the timed-out
		// confirmation, the status of the change, the job of the space
		fx.process("equal1")
		fx.process("equal1")
		fx.process(spaceJobKeyPrefix + slow)
		fx.drain()

		// then
		assert.Equal(t, isSyncing, fx.storedIn(t, slow, "equal1"))
	})
	t.Run("a confirmation whose space no longer answers goes back to the job also when a mark of the object was queued meanwhile", func(t *testing.T) {
		// given: a mark is no status, so the confirmation is not older than anything
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		const slow = "slowSpace"
		fx := newFixture(t)
		fx.fakeRetryTimers()
		fx.addObjects(t, slow, objectOf(slow, "equal1", grantRequired))
		fx.spaceStatusUpdater.EXPECT().UpdateMissingIds(slow, mock.Anything).Maybe()
		fx.spaceStatusUpdater.EXPECT().Refresh(slow).Maybe()
		fx.makeReady(slow)
		fx.UpdateSpaceDetails(nil, nil, slow)
		fx.spaceService.EXPECT().Get(mock.Anything, slow).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			fx.ChangedByPeer("equal1", slow)
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()

		// when
		fx.process("equal1")

		// then
		fx.lock.Lock()
		defer fx.lock.Unlock()
		require.NotNil(t, fx.jobs[slow])
		assert.Equal(t, map[string]struct{}{"equal1": {}}, fx.jobs[slow].confirmed)
	})
	t.Run("a confirmation whose space no longer answers goes back to the job", func(t *testing.T) {
		// given
		setJobWaits(t, 20*time.Millisecond, time.Hour)
		const reopened = "reopenedSpace"
		fx := newFixture(t)
		stuck, _ := reopenedSpace(t, fx, reopened)
		fx.addObjects(t, reopened, objectOf(reopened, "equal1", grantRequired))
		fx.makeReady(reopened)
		fx.UpdateSpaceDetails(nil, nil, reopened)

		// when
		stuck.Store(true)
		fx.process("equal1")

		// then
		fx.lock.Lock()
		defer fx.lock.Unlock()
		require.NotNil(t, fx.jobs[reopened])
		assert.Equal(t, map[string]struct{}{"equal1": {}}, fx.jobs[reopened].confirmed)
		assert.True(t, fx.jobs[reopened].queued)
	})
}

func TestSpaceJob_ChangedByPeer(t *testing.T) {
	t.Run("ready and refused: the object is marked at once and written", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("arrived1", isSynced))
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)

		// when
		fx.ChangedByPeer("arrived1", testSpaceId)

		// then
		assert.Equal(t, []string{"arrived1"}, fx.pendingKeys())
		fx.drain()
		assert.Equal(t, grantRequired, fx.stored(t, "arrived1"))
	})
	t.Run("the grant comes before the worker: nothing is written", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("arrived1", isSynced))
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("arrived1", testSpaceId)

		// when
		fx.grant(testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "arrived1"))
	})
	t.Run("a mark of an object that has the status already writes nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("arrived1", grantRequired))
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)

		// when
		fx.ChangedByPeer("arrived1", testSpaceId)
		fx.drain()

		// then: no new date
		details, err := fx.objectStore.SpaceIndex(testSpaceId).GetDetails("arrived1")
		require.NoError(t, err)
		assert.False(t, details.Has(bundle.RelationKeySyncDate))
	})
	t.Run("a tree the node delivers after a peer's change was marked keeps the mark: the status of a refused space over its absent status", func(t *testing.T) {
		// given: ready and refused, the mark of the peer's change waits in the queue
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", noStatus))
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("id1", testSpaceId)

		// when
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
	t.Run("the same across a stop of the space: the mark is of the ended run and the delivery is Synced", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", noStatus))
		fx.makeReady(testSpaceId)
		fx.refuse(testSpaceId)
		fx.ChangedByPeer("id1", testSpaceId)
		fx.SpaceStopped(testSpaceId)

		// when: the space is open again and the node delivers the tree
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.drain()

		// then
		assert.Equal(t, isSynced, fx.stored(t, "id1"))
	})
	t.Run("a tree the node delivered is not Synced first when a peer's change waits in the job of its space", func(t *testing.T) {
		// given: the space is not ready, so the change of the peer is kept by the job
		fx := newFixture(t)
		fx.uncached(t, testSpaceId, nil)
		fx.addObjects(t, testSpaceId, object("id1", noStatus))
		fx.refuse(testSpaceId)
		fx.ReceivedFromNode("id1", testSpaceId)
		fx.ChangedByPeer("id1", testSpaceId)

		// when: the worker takes the delivery first
		fx.process("id1")

		// then
		assert.Equal(t, noStatus, fx.stored(t, "id1"))
		fx.drain()
		assert.Equal(t, grantRequired, fx.stored(t, "id1"))
	})
}
