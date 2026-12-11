package device

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/util/keyvaluestore"
)

// gatedStore is the saved state's store with a gate in front of its writes:
// a test holds a write back, or makes the write of one document fail.
type gatedStore struct {
	keyvaluestore.Store[[]byte]

	mu sync.Mutex
	// gate, when set, is what the next write waits for; entered is closed
	// when a write reached it
	gate    chan struct{}
	entered chan struct{}
	// failId is the document whose write fails
	failId string
	// afterSet, when set, runs after every write
	afterSet func()
}

// hold makes the next write wait until the returned release is called, and
// returns a channel that is closed when a write waits. The release can be
// called more than once, and is called when the test ends: a test that fails
// before it must not leave its writer waiting.
func (g *gatedStore) hold(t *testing.T) (entered <-chan struct{}, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gate, g.entered = make(chan struct{}), make(chan struct{})
	gate := g.gate
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return g.entered, release
}

// gateWait bounds a wait of the gate tests.
const gateWait = 10 * time.Second

// awaitGate waits until a write waits at the gate.
func awaitGate(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(gateWait):
		t.Fatal("no write reached the gate")
	}
}

// awaitFlush waits for the result of a flush started by the test.
func awaitFlush(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(gateWait):
		t.Fatal("the flush did not finish")
		return nil
	}
}

// awaitDone waits for a call started by the test to return.
func awaitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(gateWait):
		t.Fatal("the call did not return")
	}
}

func (g *gatedStore) Set(ctx context.Context, key string, value []byte) error {
	g.mu.Lock()
	gate, entered, failId := g.gate, g.entered, g.failId
	g.gate, g.entered = nil, nil
	g.mu.Unlock()
	if gate != nil {
		close(entered)
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if key == failId {
		return errors.New("disk is full")
	}
	err := g.Store.Set(ctx, key, value)
	if g.afterSet != nil {
		g.afterSet()
	}
	return err
}

// withGatedStore puts a gate in front of the fixture's store.
func (fx *fixture) withGatedStore() *gatedStore {
	gated := &gatedStore{Store: fx.store}
	fx.store = gated
	return gated
}

// pendingTrees is what is pending for the phone in the test space.
func (fx *fixture) pendingTrees() []string {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	dev, ok := fx.devices.devices[testPhone]
	if !ok || dev.pending[testSpace] == nil {
		return nil
	}
	trees := make([]string, 0, len(dev.pending[testSpace].trees))
	for treeId := range dev.pending[testSpace].trees {
		trees = append(trees, treeId)
	}
	return trees
}

func TestDevices_OverlappingFlushes(t *testing.T) {
	t.Run("a flush that starts during another one waits, and the later state is what is saved", func(t *testing.T) {
		// given: a periodic flush is writing tree1
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		store := fx.withGatedStore()
		entered, release := store.hold(t)
		periodic := make(chan error, 1)
		go func() { periodic <- fx.flush(context.Background()) }()
		awaitGate(t, entered)

		// when: a change is made, and the app goes to the background
		fx.TreeChanged(testSpace, "tree2")
		background := make(chan struct{})
		go func() {
			fx.StateChange(int(domain.CompStateAppWentBackground))
			close(background)
		}()
		// the background flush must not finish while the first one writes
		select {
		case <-background:
			t.Fatal("the background flush did not wait for the flush under way")
		case <-time.After(200 * time.Millisecond):
		}
		release()
		require.NoError(t, awaitFlush(t, periodic))
		awaitDone(t, background)

		// then: after a restart both trees are pending
		fx = fx.restart(t)
		assert.ElementsMatch(t, []string{"tree1", "tree2"}, fx.pendingTrees())
	})
	t.Run("a periodic flush that starts during a background flush waits as well", func(t *testing.T) {
		// given: the background flush is writing tree1
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		store := fx.withGatedStore()
		entered, release := store.hold(t)
		background := make(chan struct{})
		go func() {
			fx.StateChange(int(domain.CompStateAppWentBackground))
			close(background)
		}()
		awaitGate(t, entered)

		// when: tree1 is confirmed and tree2 changed, and the periodic flush
		// comes
		fx.RoundDone(testSpace, testPhone, false, []string{"other"}, nil)
		fx.TreeChanged(testSpace, "tree2")
		periodic := make(chan error, 1)
		go func() { periodic <- fx.flush(context.Background()) }()
		select {
		case <-periodic:
			t.Fatal("the periodic flush did not wait for the flush under way")
		case <-time.After(200 * time.Millisecond):
		}
		release()
		awaitDone(t, background)
		require.NoError(t, awaitFlush(t, periodic))

		// then: the later state is the one on disk
		fx = fx.restart(t)
		assert.ElementsMatch(t, []string{"tree2"}, fx.pendingTrees())
	})
	t.Run("a background flush that runs out of time leaves everything to the next flush", func(t *testing.T) {
		// given: a flush is stuck in a write
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		store := fx.withGatedStore()
		entered, release := store.hold(t)
		stuck := make(chan error, 1)
		go func() { stuck <- fx.flush(context.Background()) }()
		awaitGate(t, entered)
		fx.TreeChanged(testSpace, "tree2")

		// when: the app goes to the background; the call returns at its
		// deadline
		started := time.Now()
		fx.StateChange(int(domain.CompStateAppWentBackground))
		took := time.Since(started)
		fx.mu.Lock()
		dirty := len(fx.dirty)
		fx.mu.Unlock()
		release()
		require.NoError(t, awaitFlush(t, stuck))
		require.NoError(t, fx.flush(context.Background()))

		// then
		assert.Less(t, took, backgroundFlushTimeout+time.Second)
		assert.NotZero(t, dirty, "what the background flush could not write stays marked")
		fx = fx.restart(t)
		assert.ElementsMatch(t, []string{"tree1", "tree2"}, fx.pendingTrees())
	})
}

func TestDevices_FlushIsAtomic(t *testing.T) {
	t.Run("when one document fails, none of the flush is saved and all of it is marked again", func(t *testing.T) {
		// given: a new device with a pending tree: two documents to write
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		store := fx.withGatedStore()
		store.failId = deviceDocId(testPhone)

		// when
		err := fx.flush(context.Background())
		saved, readErr := fx.readDocs(context.Background())
		fx.mu.Lock()
		dirty := len(fx.dirty)
		fx.mu.Unlock()
		store.failId = ""

		// then
		require.Error(t, err)
		require.NoError(t, readErr)
		assert.Empty(t, saved)
		assert.Equal(t, 2, dirty)
	})
	t.Run("a flush whose deadline passed writes nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// when
		err := fx.flush(ctx)
		saved, readErr := fx.readDocs(context.Background())

		// then
		require.Error(t, err)
		require.NoError(t, readErr)
		assert.Empty(t, saved)
	})
}

func TestDevices_FlushDeadline(t *testing.T) {
	t.Run("a deadline that passes during the last write stops the commit", func(t *testing.T) {
		// given: one document to write, and the time runs out while it is
		// written
		fx := newFixture(t)
		fx.addPhone(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		store := fx.withGatedStore()
		store.afterSet = cancel

		// when
		err := fx.flush(ctx)
		store.afterSet = nil
		saved, readErr := fx.readDocs(context.Background())
		fx.mu.Lock()
		dirty := len(fx.dirty)
		fx.mu.Unlock()

		// then
		require.ErrorIs(t, err, context.Canceled)
		require.NoError(t, readErr)
		assert.Empty(t, saved)
		assert.Equal(t, 1, dirty)
	})
}

func TestDevices_LoadState(t *testing.T) {
	t.Run("a document that cannot be decoded is skipped and the others are kept", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		require.NoError(t, fx.flush(context.Background()))
		require.NoError(t, fx.store.Set(context.Background(), deviceDocId("brokenPeer"), []byte("{broken")))

		// when
		fx = fx.restart(t)

		// then
		assert.ElementsMatch(t, []string{"tree1"}, fx.pendingTrees())
		assert.Nil(t, fx.statusOf("brokenPeer"))
	})
	t.Run("a pending set whose device has no document keeps its device", func(t *testing.T) {
		// given: only the pending document was saved
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		require.NoError(t, fx.flush(context.Background()))
		require.NoError(t, fx.store.Delete(context.Background(), deviceDocId(testPhone)))
		fx.mu.Lock()
		clear(fx.dirty)
		fx.mu.Unlock()

		// when: the service restarts and reads the phone's report
		fx = fx.restart(t)
		before := fx.pendingTrees()
		fx.tick(context.Background(), fx.reports)

		// then
		assert.ElementsMatch(t, []string{"tree1"}, before)
		assert.ElementsMatch(t, []string{"tree1"}, fx.pendingTrees())
	})
	t.Run("when the state cannot be read, nothing saved is touched in that run", func(t *testing.T) {
		// given: a saved state
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		require.NoError(t, fx.Close(context.Background()))

		// when: a run whose read of the state fails, and which then records
		// and flushes
		store, err := openStore(context.Background(), fx.db)
		require.NoError(t, err)
		lost := newDevices()
		lost.localPeerId, lost.accountId, lost.techSpaceId = testLocal, testAccount, testTech
		lost.now = fx.clock.Now
		lost.store = store
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		loadErr := lost.loadState(canceled)
		lost.onReport(reportKey, fx.reports.rows[testPhone])
		lost.TreeChanged(testSpace, "tree2")
		flushErr := lost.flush(context.Background())

		// then: the next run finds what the first one saved
		require.Error(t, loadErr)
		require.NoError(t, flushErr)
		fx = newFixture(t, withDb(fx.db))
		assert.ElementsMatch(t, []string{"tree1"}, fx.pendingTrees())
	})
	t.Run("what was pending for a device that left the active window meanwhile does not come back with it", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")

		// when: heart is not running for more than ninety days, and at the
		// next start a fresh report of the phone is there
		require.NoError(t, fx.Close(context.Background()))
		later := fx.clock.Now().Add(activeWindow + time.Hour)
		next := newFixture(t, withDb(fx.db), withClock(later))
		next.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro", Kind: "phone"}, later)

		// then
		got := next.statusOf(testPhone)
		assert.True(t, got.Active)
		assert.Zero(t, got.PendingSince)
	})
	t.Run("the same holds while heart runs: fresh evidence does not revive an expired warning", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")

		// when: the window passes, and before the tick the phone reports
		fx.clock.Advance(activeWindow + time.Hour)
		fx.addPhone(t)

		// then
		got := fx.statusOf(testPhone)
		assert.True(t, got.Active)
		assert.Zero(t, got.PendingSince)
	})
	t.Run("the times of the last rounds are saved exactly when the account stops", func(t *testing.T) {
		// given: two equal rounds within the interval that throttles saving
		fx := newFixture(t)
		fx.addPhone(t)
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		fx.RoundDone(testSpace, "node", true, nil, nil)
		require.NoError(t, fx.flush(context.Background()))
		fx.clock.Advance(20 * time.Second)
		want := fx.clock.Now().Unix()
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		fx.RoundDone(testSpace, "node", true, nil, nil)

		// when
		fx = fx.restart(t)

		// then
		assert.Equal(t, want, fx.statusOf(testPhone).LastSyncedAt)
		assert.Equal(t, want, fx.statusOf(testLocal).LastCloudSyncAt)
	})
	t.Run("nickname and hidden flag are shown from the start of the next run", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.applySettings(map[string]domain.DeviceSettings{
			testPhone: {Name: "Travel phone", Hidden: true},
			testLocal: {Name: "My laptop"},
		})

		// when: a restart, before the account object is read
		fx = fx.restart(t)

		// then
		phone := fx.statusOf(testPhone)
		assert.Equal(t, "Travel phone", phone.Nickname)
		assert.True(t, phone.Hidden)
		assert.Equal(t, "My laptop", fx.statusOf(testLocal).Nickname)
	})
}

func TestDevices_CloudSyncTimeSources(t *testing.T) {
	// synced makes a fixture whose own report and saved state both carry a
	// cloud sync time, closes it, and returns it with that time.
	synced := func(t *testing.T) (*fixture, int64) {
		fx := newFixture(t)
		fx.tick(context.Background(), fx.reports)
		fx.RoundDone(testSpace, "node", true, nil, nil)
		require.NoError(t, fx.writeReport(context.Background(), fx.reports))
		want := fx.reports.ownRow(t).LastCloudSyncAt
		require.NotZero(t, want)
		require.NoError(t, fx.Close(context.Background()))
		return fx, want
	}
	t.Run("from the own report alone", func(t *testing.T) {
		// given: the saved state is gone
		fx, want := synced(t)
		require.NoError(t, fx.store.Delete(context.Background(), selfDocId))

		// when
		next := newFixture(t, withDb(fx.db), withClock(fx.clock.Now()))
		next.reports.rows = fx.reports.rows
		before := next.statusOf(testLocal).LastCloudSyncAt
		next.tick(context.Background(), next.reports)

		// then
		assert.Zero(t, before)
		assert.Equal(t, want, next.statusOf(testLocal).LastCloudSyncAt)
	})
	t.Run("from the saved state alone", func(t *testing.T) {
		// given: the own report is gone from the tech space
		fx, want := synced(t)

		// when
		next := newFixture(t, withDb(fx.db), withClock(fx.clock.Now()))
		before := next.statusOf(testLocal).LastCloudSyncAt
		next.tick(context.Background(), next.reports)

		// then: it is shown at once, and the rewritten report carries it
		assert.Equal(t, want, before)
		assert.Equal(t, want, next.reports.ownRow(t).LastCloudSyncAt)
	})
}
