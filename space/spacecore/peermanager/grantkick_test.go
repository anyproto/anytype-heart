package peermanager

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/headsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/syncgrants"
)

// countingHeadSync counts the diff rounds; a round blocks while gate is set.
type countingHeadSync struct {
	headSyncStub
	mu      sync.Mutex
	rounds  int
	started chan struct{}
	gate    chan struct{}
}

func newCountingHeadSync() *countingHeadSync {
	return &countingHeadSync{started: make(chan struct{}, 16)}
}

func (h *countingHeadSync) DiffSync(ctx context.Context) error {
	h.mu.Lock()
	h.rounds++
	gate := h.gate
	h.mu.Unlock()
	h.started <- struct{}{}
	if gate != nil {
		<-gate
	}
	return nil
}

func (h *countingHeadSync) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rounds
}

// block makes the rounds that start from now on wait for the returned release.
func (h *countingHeadSync) block() (release func()) {
	gate := make(chan struct{})
	h.mu.Lock()
	h.gate = gate
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		h.gate = nil
		h.mu.Unlock()
		close(gate)
	}
}

func (h *countingHeadSync) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-h.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no diff round started")
	}
}

type kickFixture struct {
	*grantsFixture
	headSync *countingHeadSync
}

// newKickFixture is a manager with a head sync, in a provider that hears of grant changes.
func newKickFixture(t *testing.T, refused bool) *kickFixture {
	f := &kickFixture{grantsFixture: newGrantsFixture(t), headSync: newCountingHeadSync()}
	f.cm.headSync = f.headSync
	if refused {
		f.refuse()
	}
	// as the registration does
	f.cm.pushRefused = refused
	// subscribed before the loop starts: the initial pass of syncgrants reaches the provider
	f.cm.p.subscribeGrants()
	f.grants.Start(t)
	return f
}

// settled waits until no kick runs and returns the number of rounds so far.
func (f *kickFixture) settled(t *testing.T) int {
	t.Helper()
	require.Eventually(t, func() bool {
		f.cm.kickMu.Lock()
		defer f.cm.kickMu.Unlock()
		return !f.cm.diffKickRunning
	}, 5*time.Second, time.Millisecond)
	return f.headSync.count()
}

func (f *kickFixture) allow() {
	f.grants.SetWritable(authproto.Permission_SyncWrite, deviceSpace, true)
}

func TestClientPeerManager_GrantKick(t *testing.T) {
	t.Run("a space that becomes writable gets one diff sync", func(t *testing.T) {
		// given
		f := newKickFixture(t, true)

		// when
		f.allow()
		f.grants.Fire(t)
		f.headSync.waitStarted(t)

		// then
		assert.Equal(t, 1, f.settled(t))
		assert.Equal(t, int64(1), f.cm.p.stats.grantDiffKicks.Load())
		assert.Equal(t, int64(0), f.cm.p.stats.reconnectDiffKicks.Load())
	})
	t.Run("a change that leaves the space refused, or writable, kicks nothing", func(t *testing.T) {
		// given
		refused := newKickFixture(t, true)
		writable := newKickFixture(t, false)

		// when
		refused.grants.Fire(t)
		refused.grants.Fire(t)
		writable.grants.Fire(t)
		writable.grants.Fire(t)

		// then
		assert.Equal(t, 0, refused.settled(t))
		assert.Equal(t, 0, writable.settled(t))
		assert.Equal(t, int64(0), refused.cm.p.stats.grantDiffKicks.Load())
	})
	t.Run("not enforced: no kick at start", func(t *testing.T) {
		// given: a manager that began writable; the start of syncgrants is a pass too
		f := newKickFixture(t, false)

		// when
		f.grants.Fire(t)

		// then
		assert.Equal(t, 0, f.settled(t))
	})
	t.Run("a space that turns refused and writable again gets a diff sync each time it is writable again", func(t *testing.T) {
		// given
		f := newKickFixture(t, false)

		// when
		f.refuse()
		f.grants.Fire(t)
		afterRefusal := f.settled(t)
		f.allow()
		f.grants.Fire(t)
		f.headSync.waitStarted(t)

		// then
		assert.Equal(t, 0, afterRefusal)
		assert.Equal(t, 1, f.settled(t))
	})
	t.Run("a grant for another space kicks nothing", func(t *testing.T) {
		// given
		f := newKickFixture(t, true)

		// when
		f.grants.SetWritable(authproto.Permission_SyncWrite, "otherSpace", true)
		f.grants.SetWritable(authproto.Permission_FileWrite, deviceSpace, true)
		f.grants.Fire(t)

		// then
		assert.Equal(t, 0, f.settled(t))
	})
	t.Run("not enforced: two reconnects during a running kick give one DiffSync", func(t *testing.T) {
		// given
		f := newKickFixture(t, false)
		release := f.headSync.block()

		// when
		f.cm.kickDiffSyncOnReconnect()
		f.headSync.waitStarted(t)
		f.cm.kickDiffSyncOnReconnect()
		f.cm.kickDiffSyncOnReconnect()
		release()

		// then
		assert.Equal(t, 1, f.settled(t))
		assert.Equal(t, int64(1), f.cm.p.stats.reconnectDiffKicks.Load())
	})
	t.Run("a kick that started while refused runs once more when the grant arrives during it", func(t *testing.T) {
		// given: a reconnect kick runs; under refusal it pushes nothing
		f := newKickFixture(t, true)
		release := f.headSync.block()
		f.cm.kickDiffSyncOnReconnect()
		f.headSync.waitStarted(t)

		// when
		f.allow()
		f.grants.Fire(t)
		release()

		// then: twice, not three times
		f.headSync.waitStarted(t)
		assert.Equal(t, 2, f.settled(t))
	})
	t.Run("two grant changes during a running kick give one more, not two", func(t *testing.T) {
		// given
		f := newKickFixture(t, true)
		release := f.headSync.block()
		f.cm.kickDiffSyncOnReconnect()
		f.headSync.waitStarted(t)

		// when: writable, refused, writable again
		f.allow()
		f.grants.Fire(t)
		f.refuse()
		f.grants.Fire(t)
		f.allow()
		f.grants.Fire(t)
		release()

		// then
		f.headSync.waitStarted(t)
		assert.Equal(t, 2, f.settled(t))
	})
	t.Run("a grant that arrives while the kick is exiting still gives one more round", func(t *testing.T) {
		// given: many grants race the end of a kick
		for range 200 {
			f := newKickFixture(t, true)
			f.cm.kickDiffSyncOnReconnect()

			// when: the kick may be running, exiting or over
			f.allow()
			f.cm.onGrantsChanged()

			// then: a round started after the grant, whichever it was
			require.Eventually(t, func() bool {
				f.cm.kickMu.Lock()
				defer f.cm.kickMu.Unlock()
				return !f.cm.diffKickRunning && !f.cm.diffKickAgain
			}, 5*time.Second, 100*time.Microsecond)
			require.Equal(t, 2, f.headSync.count())
		}
	})
	t.Run("a grant right after the round of a kick ends is not lost", func(t *testing.T) {
		// given: the grant comes at a growing distance from the end of the round
		for i := range 100 {
			f := newKickFixture(t, true)
			f.cm.kickDiffSyncOnReconnect()
			f.headSync.waitStarted(t)
			time.Sleep(time.Duration(i) * 20 * time.Microsecond)

			// when
			f.allow()
			f.cm.onGrantsChanged()

			// then
			require.Eventually(t, func() bool { return f.headSync.count() == 2 }, 5*time.Second, 100*time.Microsecond,
				"the grant found the kick exiting and no round followed")
		}
	})
	t.Run("the spaces are synced after the routes, the statuses and the writers heard of the grant", func(t *testing.T) {
		// given: a writer that looks at the manager when it hears of the change
		f := newKickFixture(t, true)
		var refusedWhenWritersHeard []bool
		f.grants.Subscribe(syncgrants.StageWriters, func(syncgrants.Change) {
			f.cm.kickMu.Lock()
			defer f.cm.kickMu.Unlock()
			refusedWhenWritersHeard = append(refusedWhenWritersHeard, f.cm.pushRefused)
		})

		// when
		f.allow()
		f.grants.Fire(t)

		// then: the manager had not taken the grant yet
		assert.Equal(t, []bool{true}, refusedWhenWritersHeard)
		assert.Equal(t, 1, f.settled(t))
	})
	t.Run("a manager without a head sync takes a grant", func(t *testing.T) {
		// given: a manager that a pull of a missing space starts
		f := newKickFixture(t, true)
		f.cm.headSync = nil

		// when / then: no panic
		f.allow()
		f.grants.Fire(t)
	})
	t.Run("a closed provider hears of no grant", func(t *testing.T) {
		// given
		f := newKickFixture(t, true)
		require.NoError(t, f.cm.p.Close(ctx))

		// when
		f.allow()
		f.grants.Fire(t)

		// then
		assert.Equal(t, 0, f.settled(t))
	})
}

func TestClientPeerManager_RegistrationReadsTheGrant(t *testing.T) {
	t.Run("a refusal between Init and the registration, then a grant: one kick", func(t *testing.T) {
		// given: the manager is not registered yet when the space turns refused, so
		// it does not hear of that pass
		f := newKickFixture(t, false)
		f.cm.p.unregisterManager(f.cm)
		f.refuse()
		f.grants.Fire(t)

		// when
		f.cm.p.registerManager(f.cm)
		f.allow()
		f.grants.Fire(t)
		f.headSync.waitStarted(t)

		// then
		assert.Equal(t, 1, f.settled(t))
	})
	t.Run("a manager registered while writable hears a later refusal and grant", func(t *testing.T) {
		// given
		f := newKickFixture(t, true)
		f.cm.p.unregisterManager(f.cm)
		f.allow()

		// when: registered writable, whatever it held before
		f.cm.p.registerManager(f.cm)
		f.grants.Fire(t)

		// then: no flip was seen
		assert.Equal(t, 0, f.settled(t))
	})
}

var (
	_ headsync.HeadSync  = (*countingHeadSync)(nil)
	_ syncgrants.Service = syncgrants.Nop{}
)
