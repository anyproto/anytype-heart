package objectsyncstatus

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
)

const (
	withheldSpace = "spaceId"
	nodePeer      = "nodePeer"
	ownDevice     = "ownDevice"
	lanPeer       = "lanPeer"
)

// newWithheldFixture is a space with one node; every other peer is an own device or a LAN peer.
func newWithheldFixture(t *testing.T) *fixture {
	fx := newFixture(t, withheldSpace)
	fx.nodeConfService.EXPECT().NodeIds(withheldSpace).Return([]string{nodePeer}).AnyTimes()
	return fx
}

func (fx *fixture) refuse() {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, withheldSpace, false)
}

// start starts the sync of the space, as the tree syncer does.
func (fx *fixture) start() {
	fx.syncDetailsUpdater.EXPECT().SpaceStarted(withheldSpace).Once()
	if fx.refused() {
		fx.syncDetailsUpdater.EXPECT().SweepSpace(withheldSpace, []string{}).Once()
	}
	fx.SyncStarted()
}

// writeHeads writes the heads of the tree, as the tree does before it reports a change.
func (fx *fixture) writeHeads(treeId string) {
	fx.heads.write(headstorage.HeadsEntry{Id: treeId, Heads: []string{"head1"}})
}

func (fx *fixture) arrivedIds() []string {
	fx.Lock()
	defer fx.Unlock()
	ids := make([]string, 0, len(fx.arrived))
	for id := range fx.arrived {
		ids = append(ids, id)
	}
	return ids
}

func TestWithheld_SiblingArrival(t *testing.T) {
	for _, sender := range []string{ownDevice, lanPeer} {
		t.Run("refused, after SyncStarted: a new tree from "+sender+" is marked", func(t *testing.T) {
			// given: the mark goes through the updater's bounded path, never as a status
			fx := newWithheldFixture(t)
			fx.refuse()
			fx.start()
			fx.syncDetailsUpdater.EXPECT().ChangedByPeer("id", withheldSpace).Once()

			// when
			fx.writeHeads("id")
			fx.ObjectReceive(sender, "id", []string{"head1"})

			// then: and it is kept for the next refusal
			assert.Equal(t, []string{"id"}, fx.arrivedIds())
		})
		t.Run("refused, after SyncStarted: a change to an existing tree from "+sender+" is marked", func(t *testing.T) {
			// given
			fx := newWithheldFixture(t)
			fx.refuse()
			fx.start()
			fx.syncDetailsUpdater.EXPECT().ChangedByPeer("id", withheldSpace).Once()

			// when
			fx.writeHeads("id")
			fx.HeadsApply(sender, "id", []string{"head1"}, true)

			// then
			assert.Equal(t, []string{"id"}, fx.arrivedIds())
		})
		t.Run("refused: a change from "+sender+" that did not add everything is marked too", func(t *testing.T) {
			// given
			fx := newWithheldFixture(t)
			fx.refuse()
			fx.start()
			fx.syncDetailsUpdater.EXPECT().ChangedByPeer("id", withheldSpace).Once()

			// when
			fx.writeHeads("id")
			fx.HeadsApply(sender, "id", []string{"head1"}, false)
		})
	}
	t.Run("refused: a change to the settings object marks nothing", func(t *testing.T) {
		// given: no status is expected
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.start()

		// when
		fx.writeHeads(testSpaceSettingsId)
		fx.HeadsApply(ownDevice, testSpaceSettingsId, []string{"head1"}, true)

		// then
		assert.Empty(t, fx.arrivedIds())
	})
	t.Run("writable: a change to the settings object is no arrival", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.start()

		// when
		fx.writeHeads(testSpaceSettingsId)
		fx.HeadsApply(ownDevice, testSpaceSettingsId, []string{"head1"}, true)

		// then
		assert.Empty(t, fx.arrivedIds())
	})
	t.Run("writable: an arrival waits in arrived and fills tempSynced as before", func(t *testing.T) {
		// given: no status is expected
		fx := newWithheldFixture(t)
		fx.start()

		// when
		fx.writeHeads("id1")
		fx.ObjectReceive(ownDevice, "id1", []string{"head1"})
		fx.writeHeads("id2")
		fx.HeadsApply(lanPeer, "id2", []string{"head1"}, true)

		// then
		assert.ElementsMatch(t, []string{"id1", "id2"}, fx.arrivedIds())
		assert.Contains(t, fx.tempSynced, "id1")
		assert.Contains(t, fx.tempSynced, "id2")
	})
}

func TestWithheld_Echoes(t *testing.T) {
	t.Run("an echo marks nothing", func(t *testing.T) {
		// given: refused and started; no status is expected
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.start()

		// when: no heads were written before either call
		// a heads-only update with the peer's older heads
		fx.HeadsApply(ownDevice, "id", []string{"olderHead"}, false)
		// a full update of changes this side already has
		fx.HeadsApply(ownDevice, "id", []string{"head1"}, true)
		fx.ObjectReceive(lanPeer, "id", []string{"head1"})

		// then
		assert.Empty(t, fx.arrivedIds())
	})
	t.Run("writable: an echo is no arrival", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.start()

		// when
		fx.HeadsApply(ownDevice, "id", []string{"head1"}, true)

		// then
		assert.Empty(t, fx.arrivedIds())
		assert.Contains(t, fx.tempSynced, "id")
	})
	t.Run("the write of the heads counts for one callback", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.start()
		fx.syncDetailsUpdater.EXPECT().ChangedByPeer("id", withheldSpace).Once()

		// when: a change, then an echo of it
		fx.writeHeads("id")
		fx.HeadsApply(ownDevice, "id", []string{"head1"}, true)
		fx.HeadsApply(lanPeer, "id", []string{"head1"}, true)
	})
	t.Run("a local change takes the write of its heads", func(t *testing.T) {
		// given: the status of the local change, and nothing for the echo
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.start()
		fx.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSyncing, withheldSpace).Once()

		// when: the device that got the change sends its heads back
		fx.writeHeads("id")
		fx.HeadsChange("id", []string{"head1"})
		fx.HeadsApply(ownDevice, "id", []string{"head1"}, true)
	})
	t.Run("a head-storage update of a deleted entry records nothing", func(t *testing.T) {
		// given: no status is expected
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.start()

		// when
		fx.heads.write(headstorage.HeadsEntry{Id: "id1", DeletedStatus: headstorage.DeletedStatusQueued})
		fx.heads.write(headstorage.HeadsEntry{Id: "id2", DeletedStatus: headstorage.DeletedStatusDeleted})
		fx.HeadsApply(ownDevice, "id1", []string{"head1"}, true)
		fx.HeadsApply(ownDevice, "id2", []string{"head1"}, true)

		// then
		fx.Lock()
		defer fx.Unlock()
		assert.Empty(t, fx.syncStatusService.headsWritten)
	})
}

func TestWithheld_NodeDelivery(t *testing.T) {
	t.Run("a node's HeadsApply and ObjectReceive after a head-storage update mark nothing and take the record", func(t *testing.T) {
		// given: refused; the node's delivery gives no Syncing
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.start()
		fx.syncDetailsUpdater.EXPECT().ReceivedFromNode("id2", withheldSpace).Once()

		// when
		fx.writeHeads("id1")
		fx.HeadsApply(nodePeer, "id1", []string{"head1"}, true)
		fx.writeHeads("id2")
		fx.ObjectReceive(nodePeer, "id2", []string{"head1"})
		// the echoes an own device then sends mark nothing: the records are taken
		fx.HeadsApply(ownDevice, "id1", []string{"head1"}, true)
		fx.HeadsApply(ownDevice, "id2", []string{"head1"}, true)

		// then
		assert.Empty(t, fx.arrivedIds())
	})
	for _, allAdded := range []bool{true, false} {
		t.Run("refused: a node's HeadsApply queues no status", func(t *testing.T) {
			// given: no status is expected, and the heads this device waits for stay
			fx := newWithheldFixture(t)
			fx.refuse()
			fx.start()
			fx.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSyncing, withheldSpace).Once()
			fx.HeadsChange("id", []string{"head1"})
			want := treeHeadsEntry{heads: []string{"head1"}, syncStatus: StatusNotSynced}

			// when
			fx.HeadsApply(nodePeer, "id", []string{"head1"}, allAdded)

			// then
			assert.Equal(t, want, fx.treeHeads["id"])
		})
	}
	t.Run("refused: a node's ObjectReceive queues Synced with overAbsent", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.start()
		fx.syncDetailsUpdater.EXPECT().ReceivedFromNode("id", withheldSpace).Once()

		// when
		fx.ObjectReceive(nodePeer, "id", []string{"head1"})
	})
	t.Run("writable: both queue as on develop", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.start()
		fx.syncDetailsUpdater.EXPECT().UpdateDetails("id1", domain.ObjectSyncStatusSynced, withheldSpace).Once()
		fx.syncDetailsUpdater.EXPECT().ReceivedFromNode("id2", withheldSpace).Once()

		// when
		fx.HeadsApply(nodePeer, "id1", []string{"head1"}, true)
		fx.HeadsApply(nodePeer, "id1", []string{"head1"}, false)
		fx.ObjectReceive(nodePeer, "id2", []string{"head1"})
	})
	t.Run("a node's delivery of the settings object queues nothing", func(t *testing.T) {
		// given: no status is expected
		fx := newWithheldFixture(t)

		// when
		fx.ObjectReceive(nodePeer, testSpaceSettingsId, []string{"head1"})
	})
}

func TestWithheld_Start(t *testing.T) {
	t.Run("before SyncStarted an arrival fills tempSynced and arrived; SyncStarted in a refused space hands it over and requests the sweep", func(t *testing.T) {
		// given: refused, and not started: the arrival queues no status
		fx := newWithheldFixture(t)
		fx.refuse()
		fx.writeHeads("id1")
		fx.ObjectReceive(ownDevice, "id1", []string{"head1"})
		fx.writeHeads("id2")
		fx.HeadsApply(ownDevice, "id2", []string{"head1"}, true)
		require.ElementsMatch(t, []string{"id1", "id2"}, fx.arrivedIds())
		require.Contains(t, fx.tempSynced, "id1")
		fx.syncDetailsUpdater.EXPECT().SpaceStarted(withheldSpace).Once()
		fx.syncDetailsUpdater.EXPECT().SweepSpace(withheldSpace, []string{"id1", "id2"}).Once()

		// when
		fx.SyncStarted()

		// then: handed over and kept, and tempSynced is not flushed
		assert.ElementsMatch(t, []string{"id1", "id2"}, fx.arrivedIds())
		assert.Contains(t, fx.tempSynced, "id1")
		assert.Contains(t, fx.tempSynced, "id2")
	})
	t.Run("SyncStarted in a writable space reports SpaceStarted and requests nothing", func(t *testing.T) {
		// given: no sweep is expected
		fx := newWithheldFixture(t)
		fx.writeHeads("id1")
		fx.ObjectReceive(ownDevice, "id1", []string{"head1"})
		fx.syncDetailsUpdater.EXPECT().SpaceStarted(withheldSpace).Once()

		// when
		fx.SyncStarted()

		// then: the arrival waits for a refusal
		assert.Equal(t, []string{"id1"}, fx.arrivedIds())
	})
}

func TestWithheld_Flip(t *testing.T) {
	t.Run("a pass that turns the space refused hands arrived over and requests the sweep", func(t *testing.T) {
		// given: writable, started, with an arrival
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.start()
		fx.writeHeads("id1")
		fx.ObjectReceive(ownDevice, "id1", []string{"head1"})
		fx.syncDetailsUpdater.EXPECT().SweepSpace(withheldSpace, []string{"id1"}).Once()

		// when
		fx.refuse()
		fx.grants.Fire(t)

		// then: kept until a round with the node confirms it
		assert.Equal(t, []string{"id1"}, fx.arrivedIds())
	})
	t.Run("an arrival handed over at a refusal is handed over again at the next one, and no longer once a round with the node has confirmed it", func(t *testing.T) {
		// given: the first refusal handed the arrivals over, and the grant returned
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.start()
		for _, id := range []string{"equal1", "differs1"} {
			fx.writeHeads(id)
			fx.HeadsApply(ownDevice, id, []string{"head1"}, false)
		}
		fx.syncDetailsUpdater.EXPECT().SweepSpace(withheldSpace, []string{"differs1", "equal1"}).Times(2)
		fx.refuse()
		fx.grants.Fire(t)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, withheldSpace, true)
		fx.grants.Fire(t)

		// when: the refusal comes again with no round in between, and once more after
		// a round with the node found one of the two equal
		fx.refuse()
		fx.grants.Fire(t)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, withheldSpace, true)
		fx.grants.Fire(t)
		fx.RemoveAllExcept(nodePeer, []string{"differs1"})
		fx.syncDetailsUpdater.EXPECT().SweepSpace(withheldSpace, []string{"differs1"}).Once()
		fx.refuse()
		fx.grants.Fire(t)
	})
	t.Run("a change that came while refused is handed over at the next refusal too", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.refuse()
		fx.start()
		fx.syncDetailsUpdater.EXPECT().ChangedByPeer("id1", withheldSpace).Once()
		fx.writeHeads("id1")
		fx.HeadsApply(ownDevice, "id1", []string{"head1"}, false)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, withheldSpace, true)
		fx.grants.Fire(t)
		fx.syncDetailsUpdater.EXPECT().SweepSpace(withheldSpace, []string{"id1"}).Once()

		// when
		fx.refuse()
		fx.grants.Fire(t)
	})
	t.Run("every pass while refused requests the sweep again", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.refuse()
		fx.start()
		fx.syncDetailsUpdater.EXPECT().SweepSpace(withheldSpace, []string{}).Times(2)

		// when
		fx.grants.Fire(t)
		fx.grants.Fire(t)
	})
	t.Run("a pass that leaves the space writable requests nothing", func(t *testing.T) {
		// given: no sweep is expected
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.start()
		fx.writeHeads("id1")
		fx.ObjectReceive(ownDevice, "id1", []string{"head1"})

		// when
		fx.grants.Fire(t)

		// then
		assert.Equal(t, []string{"id1"}, fx.arrivedIds())
	})
	t.Run("a pass before SyncStarted does nothing", func(t *testing.T) {
		// given: refused and not started; no sweep is expected
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.refuse()
		fx.writeHeads("id1")
		fx.ObjectReceive(ownDevice, "id1", []string{"head1"})

		// when
		fx.grants.Fire(t)

		// then
		assert.Equal(t, []string{"id1"}, fx.arrivedIds())
	})
	t.Run("a closed space hears of no pass and tells the updater that it stopped", func(t *testing.T) {
		// given: no sweep is expected after the close
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.refuse()
		fx.start()
		fx.syncDetailsUpdater.EXPECT().SpaceStopped(withheldSpace).Once()

		// when
		require.NoError(t, fx.Close(context.Background()))
		fx.grants.Fire(t)
	})
}

func TestWithheld_RemoveAllExcept(t *testing.T) {
	t.Run("RemoveAllExcept from a node clears arrived for the ids it confirms", func(t *testing.T) {
		// given: writable, with two arrivals
		fx := newWithheldFixture(t)
		fx.start()
		for _, id := range []string{"equal1", "differs1"} {
			fx.writeHeads(id)
			fx.ObjectReceive(ownDevice, id, []string{"head1"})
		}
		fx.syncDetailsUpdater.EXPECT().UpdateDetails("equal1", domain.ObjectSyncStatusSynced, withheldSpace).Once()

		// when: a round with the node finds one of them different
		fx.RemoveAllExcept(nodePeer, []string{"differs1"})

		// then
		assert.Equal(t, []string{"differs1"}, fx.arrivedIds())
	})
	t.Run("RemoveAllExcept from another peer confirms nothing", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.start()
		fx.writeHeads("id1")
		fx.ObjectReceive(ownDevice, "id1", []string{"head1"})

		// when
		fx.RemoveAllExcept(ownDevice, nil)

		// then
		assert.Equal(t, []string{"id1"}, fx.arrivedIds())
	})
}

func TestWithheld_NotEnforced(t *testing.T) {
	t.Run("not enforced: no sweep, arrivals fill tempSynced, HeadsChange queues Syncing", func(t *testing.T) {
		// given
		fx := newWithheldFixture(t)
		fx.grants.Start(t)
		fx.start()
		fx.syncDetailsUpdater.EXPECT().UpdateDetails("id1", domain.ObjectSyncStatusSyncing, withheldSpace).Once()

		// when
		fx.writeHeads("id1")
		fx.HeadsChange("id1", []string{"head1"})
		fx.writeHeads("id2")
		fx.HeadsApply(ownDevice, "id2", []string{"head1"}, true)
		fx.grants.Fire(t)

		// then
		assert.Contains(t, fx.tempSynced, "id2")
	})
}

// The tree syncer finds the start observer and the head storage finds its observer by
// these method sets: a renamed method would turn the sweep or the echo detection off.
var (
	_ interface{ SyncStarted() } = (*syncStatusService)(nil)
	_ headstorage.Observer       = (*syncStatusService)(nil)
)
