package treesyncer

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

const gatedSpace = "spaceId"

// gatedFixture is a tree syncer whose peer is the node of the space, with the real
// syncgrants service. The trees its rounds read are recorded.
type gatedFixture struct {
	*fixture
	grants *syncgrantstest.Fixture
	node   rpctest.MockPeer

	mu   sync.Mutex
	read []string
}

func newGatedFixture(t *testing.T) *gatedFixture {
	fx := &gatedFixture{fixture: newFixture(t, gatedSpace), grants: syncgrantstest.New(t)}
	fx.treeSyncer.grants = fx.grants.Service
	fx.nodeConf.EXPECT().NodeIds(gatedSpace).Return([]string{fx.node.Id()}).AnyTimes()
	fx.treeManager.EXPECT().GetTree(gomock.Any(), gatedSpace, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, id string) (any, error) {
			fx.mu.Lock()
			defer fx.mu.Unlock()
			fx.read = append(fx.read, id)
			return nil, fmt.Errorf("not loaded in this test")
		}).AnyTimes()
	t.Cleanup(func() {
		// a test that timed out on a deadlock leaves the syncer's lock held: do not wait on it
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			_ = fx.Close(context.Background())
		}()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Log("the tree syncer did not close")
		}
	})
	return fx
}

func (fx *gatedFixture) refuse() {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, gatedSpace, false)
}

// readIds starts the pools, waits until every queued read is done and returns the trees
// they asked for.
func (fx *gatedFixture) readIds(t *testing.T) []string {
	fx.StartSync()
	require.Eventually(t, func() bool {
		fx.Lock()
		defer fx.Unlock()
		for _, pools := range []map[string]*executor{fx.headPools, fx.requestPools} {
			for _, pool := range pools {
				pool.Lock()
				queued := len(pool.objs)
				pool.Unlock()
				if queued > 0 {
					return false
				}
			}
		}
		return true
	}, 5*time.Second, time.Millisecond)
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]string(nil), fx.read...)
}

func gatedRound(number uint64) treesyncer.GatedRound {
	return treesyncer.GatedRound{Number: number, Existing: []string{"existing1"}, Missing: []string{"missing1"}, Withheld: []string{"withheld1"}}
}

func TestTreeSyncer_SyncGated(t *testing.T) {
	ctx := context.Background()

	t.Run("SyncGated requests existing and missing and never a withheld object", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Once()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))

		// then
		assert.ElementsMatch(t, []string{"existing1", "missing1"}, fx.readIds(t))
	})
	t.Run("SyncGated reports the round through UpdateSpaceDetailsGated and confirms nothing", func(t *testing.T) {
		// given: no UpdateSpaceDetails and no RemoveAllExcept are expected
		fx := newGatedFixture(t)
		fx.refuse()
		want := treesyncer.GatedRound{Number: 1, Existing: []string{"existing1"}, Missing: []string{"missing1"}, Withheld: []string{"withheld1"}}
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, want).Once()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))
	})
	t.Run("the space settings object is left out of the reported round", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		round := treesyncer.GatedRound{Number: 1, Existing: []string{"settingsId", "existing1"}, Missing: []string{"missing1"}, Withheld: []string{"withheld1", "settingsId"}, OtherUnread: true}
		want := treesyncer.GatedRound{Number: 1, Existing: []string{"existing1"}, Missing: []string{"missing1"}, Withheld: []string{"withheld1"}, OtherUnread: true}
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, want).Once()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, round))

		// then: it is still read
		assert.ElementsMatch(t, []string{"settingsId", "existing1", "missing1"}, fx.readIds(t))
	})
	t.Run("an older round sets no status and still queues its reads", func(t *testing.T) {
		// given: one updater call, for the later round
		fx := newGatedFixture(t)
		fx.refuse()
		later := treesyncer.GatedRound{Number: 5, Existing: []string{"existing5"}}
		older := treesyncer.GatedRound{Number: 4, Existing: []string{"existing4"}, Withheld: []string{"withheld4"}}
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.MatchedBy(func(round treesyncer.GatedRound) bool {
			return round.Number == 5
		})).Once()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, later))
		require.NoError(t, fx.SyncGated(ctx, fx.node, older))

		// then
		assert.ElementsMatch(t, []string{"existing5", "existing4"}, fx.readIds(t))
	})
	t.Run("a round with the number of the last one is not older", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Times(2)

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(3)))
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(3)))
	})
	t.Run("a gated call after the space became writable sets no status", func(t *testing.T) {
		// given: writable; no updater call is expected
		fx := newGatedFixture(t)

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))

		// then: it still reads
		assert.ElementsMatch(t, []string{"existing1", "missing1"}, fx.readIds(t))
	})
	t.Run("a writable call does not hide a later refused round", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))
		fx.refuse()
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Once()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(2)))
	})
	t.Run("SyncUnchanged does nothing", func(t *testing.T) {
		// given: no call to the updater, the remover or the tree manager is expected
		fx := newGatedFixture(t)
		fx.refuse()

		// when
		require.NoError(t, fx.SyncUnchanged(ctx, fx.node, 7))

		// then
		assert.Empty(t, fx.readIds(t))
	})
	t.Run("SyncGated leaves the round's slices as they were", func(t *testing.T) {
		// given: Existing has spare capacity, as any-sync builds it
		fx := newGatedFixture(t)
		fx.refuse()
		rounds := &fakeRounds{}
		fx.rounds = rounds
		existing := make([]string, 2, 8)
		existing[0], existing[1] = "existing1", "existing2"
		round := treesyncer.GatedRound{Number: 1, Existing: existing, Missing: []string{"missing1"}, Withheld: []string{"withheld1", "withheld2"}}
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Once()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, round))

		// then: nothing was written behind the length of Existing
		assert.Equal(t, []string{"existing1", "existing2", "", "", "", "", "", ""}, existing[:8])
		assert.Equal(t, []string{"withheld1", "withheld2"}, round.Withheld)
		assert.Equal(t, []string{"missing1"}, round.Missing)
	})
	t.Run("a tree syncer without observers runs a gated round", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		require.Nil(t, fx.headSync)
		require.Nil(t, fx.rounds)
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Once()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))
	})
	t.Run("the round observer hears that the space is not equal while objects are withheld", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		rounds := &fakeRounds{}
		fx.rounds = rounds
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Once()
		want := []roundCall{{spaceId: gatedSpace, peerId: fx.node.Id(), responsible: true, existing: []string{"existing1", "withheld1"}, missing: []string{"missing1"}}}

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))

		// then
		assert.Equal(t, want, rounds.calls)
	})
	t.Run("an older round and a writable one tell the observers nothing", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		rounds, headSync := &fakeRounds{}, &fakeHeadSync{}
		fx.rounds, fx.headSync = rounds, headSync
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(5)))
		fx.refuse()

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(4)))

		// then
		assert.Empty(t, rounds.calls)
		assert.Empty(t, headSync.calls)
	})
}

// fakeGatedHeadSync is a head sync observer that takes gated rounds on their own.
type fakeGatedHeadSync struct {
	fakeHeadSync
	gated []headSyncCall
}

func (f *fakeGatedHeadSync) OnGatedHeadSync(spaceId, peerId string, missing []string) {
	f.gated = append(f.gated, headSyncCall{spaceId: spaceId, peerId: peerId, missing: missing})
}

func TestTreeSyncer_GatedHeadSyncObserver(t *testing.T) {
	ctx := context.Background()

	t.Run("a gated tech-space round reports through OnGatedHeadSync", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		observer := &fakeGatedHeadSync{}
		fx.headSync = observer
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Once()
		want := []headSyncCall{{spaceId: gatedSpace, peerId: fx.node.Id(), missing: []string{"missing1"}}}

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))

		// then
		assert.Equal(t, want, observer.gated)
		assert.Empty(t, observer.calls)
	})
	t.Run("an observer without OnGatedHeadSync gets OnHeadSync", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		observer := &fakeHeadSync{}
		fx.headSync = observer
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Once()
		want := []headSyncCall{{spaceId: gatedSpace, peerId: fx.node.Id(), missing: []string{"missing1"}, responsible: true}}

		// when
		require.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))

		// then
		assert.Equal(t, want, observer.calls)
	})
}

func TestTreeSyncer_SyncAllWhileRefused(t *testing.T) {
	ctx := context.Background()

	t.Run("a node's SyncAll while the space is refused only downloads and sets no status", func(t *testing.T) {
		// given: no UpdateSpaceDetails and no RemoveAllExcept are expected. The head sync of
		// existing1 would offer the node its heads, and the node would ask for its changes
		fx := newGatedFixture(t)
		fx.refuse()
		rounds, headSync := &fakeRounds{}, &fakeGatedHeadSync{}
		fx.rounds, fx.headSync = rounds, headSync
		want := []roundCall{{spaceId: gatedSpace, peerId: fx.node.Id(), responsible: true, existing: []string{"existing1"}, missing: []string{"missing1"}}}

		// when
		require.NoError(t, fx.SyncAll(ctx, fx.node, []string{"existing1"}, []string{"missing1"}))

		// then
		assert.Equal(t, want, rounds.calls)
		assert.Empty(t, headSync.calls)
		assert.Empty(t, headSync.gated)
		assert.Equal(t, []string{"missing1"}, fx.readIds(t))
	})
	t.Run("a node's SyncAll while writable: as before", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		rounds, headSync := &fakeRounds{}, &fakeHeadSync{}
		fx.rounds, fx.headSync = rounds, headSync
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetails([]string{"existing1"}, []string{"missing1"}, gatedSpace).Once()
		fx.syncStatus.EXPECT().RemoveAllExcept(fx.node.Id(), []string{"existing1"}).Once()

		// when
		require.NoError(t, fx.SyncAll(ctx, fx.node, []string{"existing1"}, []string{"missing1"}))

		// then
		assert.Len(t, rounds.calls, 1)
		assert.Len(t, headSync.calls, 1)
		assert.ElementsMatch(t, []string{"existing1", "missing1"}, fx.readIds(t))
	})
	t.Run("a device's SyncAll while refused: as before", func(t *testing.T) {
		// given: a peer that is no node of the space
		fx := newGatedFixture(t)
		fx.refuse()
		device := &siblingPeer{id: "ownDevice"}
		rounds, headSync := &fakeRounds{}, &fakeHeadSync{}
		fx.rounds, fx.headSync = rounds, headSync
		fx.syncStatus.EXPECT().RemoveAllExcept("ownDevice", []string{"existing1"}).Once()

		// when
		require.NoError(t, fx.SyncAll(ctx, device, []string{"existing1"}, []string{"missing1"}))

		// then
		assert.Len(t, rounds.calls, 1)
		assert.Len(t, headSync.calls, 1)
		assert.ElementsMatch(t, []string{"existing1", "missing1"}, fx.readIds(t))
	})
}

func TestTreeSyncer_GatedConcurrency(t *testing.T) {
	ctx := context.Background()
	within := func(t *testing.T, d time.Duration, run func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			run()
		}()
		select {
		case <-done:
		case <-time.After(d):
			t.Fatal("the rounds did not end: a deadlock")
		}
	}

	t.Run("a gated round is reported without the syncer's lock", func(t *testing.T) {
		// given: the updater's call takes the syncer's lock, as a round of another peer would
		fx := newGatedFixture(t)
		fx.refuse()
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Run(func(string, treesyncer.GatedRound) {
			fx.IsRunning()
		}).Once()

		// when / then
		within(t, 5*time.Second, func() {
			assert.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(1)))
		})
	})
	t.Run("a device round and a gated round run concurrently", func(t *testing.T) {
		// given
		fx := newGatedFixture(t)
		fx.refuse()
		device := &siblingPeer{id: "ownDevice"}
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Maybe()
		fx.syncStatus.EXPECT().RemoveAllExcept("ownDevice", mock.Anything).Maybe()

		// when
		within(t, 10*time.Second, func() {
			var wg sync.WaitGroup
			for i := range 50 {
				wg.Add(2)
				go func() {
					defer wg.Done()
					assert.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(uint64(i))))
				}()
				go func() {
					defer wg.Done()
					assert.NoError(t, fx.SyncAll(ctx, device, []string{"existing1"}, nil))
				}()
			}
			wg.Wait()
		})
	})
	t.Run("two gated rounds and a writable SyncAll at once: no deadlock", func(t *testing.T) {
		// given: the space flips while the rounds run
		fx := newGatedFixture(t)
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetailsGated(gatedSpace, mock.Anything).Maybe()
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetails(mock.Anything, mock.Anything, gatedSpace).Maybe()
		fx.syncStatus.EXPECT().RemoveAllExcept(fx.node.Id(), mock.Anything).Maybe()

		// when
		within(t, 10*time.Second, func() {
			var wg sync.WaitGroup
			for i := range 50 {
				wg.Add(4)
				go func() {
					defer wg.Done()
					fx.grants.SetWritable(authproto.Permission_SyncWrite, gatedSpace, i%2 == 0)
				}()
				go func() {
					defer wg.Done()
					assert.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(uint64(i))))
				}()
				go func() {
					defer wg.Done()
					assert.NoError(t, fx.SyncGated(ctx, fx.node, gatedRound(uint64(i+1))))
				}()
				go func() {
					defer wg.Done()
					assert.NoError(t, fx.SyncAll(ctx, fx.node, []string{"existing1"}, nil))
				}()
			}
			wg.Wait()
		})
	})
}

// startObservingRemover is a synced tree remover that hears of the start of the sync.
type startObservingRemover struct {
	SyncedTreeRemover
	onStart func()
	starts  int
}

func (r *startObservingRemover) SyncStarted() {
	r.starts++
	r.onStart()
}

func TestTreeSyncer_StartSync(t *testing.T) {
	t.Run("StartSync announces the start once the lock is released", func(t *testing.T) {
		// given: the observer takes the syncer's lock
		fx := newGatedFixture(t)
		var running bool
		remover := &startObservingRemover{SyncedTreeRemover: fx.syncStatus}
		remover.onStart = func() { running = fx.IsRunning() }
		fx.syncedTreeRemover = remover

		// when
		done := make(chan struct{})
		go func() {
			defer close(done)
			fx.StartSync()
		}()

		// then
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("StartSync called the observer with its lock held")
		}
		assert.Equal(t, 1, remover.starts)
		assert.True(t, running)
	})
	t.Run("a remover without SyncStarted is fine", func(t *testing.T) {
		// given: the mock has no such method
		fx := newGatedFixture(t)

		// when
		fx.StartSync()

		// then
		assert.True(t, fx.IsRunning())
	})
}
