package treesyncer

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage/mock_statestorage"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/synctree/mock_synctree"
	"github.com/anyproto/any-sync/commonspace/object/treemanager/mock_treemanager"
	"github.com/anyproto/any-sync/commonspace/peermanager/mock_peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/block/object/treesyncer/mock_treesyncer"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

type fixture struct {
	*treeSyncer

	peerManagerMock    *mock_peermanager.MockPeerManager
	missingMock        *mock_synctree.MockSyncTree
	existingMock       *mock_synctree.MockSyncTree
	treeManager        *mock_treemanager.MockTreeManager
	nodeConf           *mock_nodeconf.MockService
	syncStatus         *mock_treesyncer.MockSyncedTreeRemover
	syncDetailsUpdater *mock_treesyncer.MockSyncDetailsUpdater
	stateStorage       *mock_statestorage.MockStateStorage
}

// newFixture builds the tree syncer in an app. extra are registered in that
// app before Init, which is how an optional observer reaches the syncer.
func newFixture(t *testing.T, spaceId string, extra ...app.Component) *fixture {
	ctrl := gomock.NewController(t)
	treeManager := mock_treemanager.NewMockTreeManager(ctrl)
	peerManager := mock_peermanager.NewMockPeerManager(ctrl)
	missingMock := mock_synctree.NewMockSyncTree(ctrl)
	existingMock := mock_synctree.NewMockSyncTree(ctrl)
	nodeConf := mock_nodeconf.NewMockService(ctrl)
	nodeConf.EXPECT().Name().Return("nodeConf").AnyTimes()
	syncStatus := mock_treesyncer.NewMockSyncedTreeRemover(t)
	syncDetailsUpdater := mock_treesyncer.NewMockSyncDetailsUpdater(t)
	spaceStorage := mock_spacestorage.NewMockSpaceStorage(ctrl)
	stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
	spaceStorage.EXPECT().StateStorage().AnyTimes().Return(stateStorage)
	stateStorage.EXPECT().SettingsId().AnyTimes().Return("settingsId")

	missingMock.EXPECT().Lock().AnyTimes()
	missingMock.EXPECT().Unlock().AnyTimes()
	existingMock.EXPECT().Lock().AnyTimes()
	existingMock.EXPECT().Unlock().AnyTimes()

	a := new(app.App)
	a.Register(testutil.PrepareMock(context.Background(), a, treeManager)).
		Register(testutil.PrepareMock(context.Background(), a, spaceStorage)).
		Register(testutil.PrepareMock(context.Background(), a, syncStatus)).
		Register(testutil.PrepareMock(context.Background(), a, nodeConf)).
		Register(testutil.PrepareMock(context.Background(), a, peerManager)).
		Register(testutil.PrepareMock(context.Background(), a, syncDetailsUpdater))
	for _, component := range extra {
		a.Register(component)
	}
	syncer := NewTreeSyncer(spaceId)
	err := syncer.Init(a)
	require.NoError(t, err)

	return &fixture{
		treeSyncer:         syncer.(*treeSyncer),
		missingMock:        missingMock,
		existingMock:       existingMock,
		treeManager:        treeManager,
		nodeConf:           nodeConf,
		syncStatus:         syncStatus,
		syncDetailsUpdater: syncDetailsUpdater,
		stateStorage:       stateStorage,
		peerManagerMock:    peerManager,
	}
}

func TestTreeSyncer(t *testing.T) {
	spaceId := "spaceId"
	peerId := "peerId"
	existingId := "existing"
	missingId := "missing"
	pr := rpctest.MockPeer{}

	t.Run("delayed sync", func(t *testing.T) {
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, existingId).Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId).Return(nil, fmt.Errorf("not found"))
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{})
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, []string{existingId}).Return()
		err := fx.SyncAll(context.Background(), pr, []string{existingId}, []string{missingId})
		require.NoError(t, err)
		require.NotNil(t, fx.requestPools[peerId])
		require.NotNil(t, fx.headPools[peerId])

		fx.StartSync()
		time.Sleep(100 * time.Millisecond)
		fx.Close(ctx)
	})

	t.Run("delayed sync empty derived", func(t *testing.T) {
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, existingId).Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId).Return(fx.missingMock, nil)
		fx.missingMock.EXPECT().Len().Return(1)
		fx.missingMock.EXPECT().Root().Return(&objecttree.Change{Id: "id"})
		fx.missingMock.EXPECT().Id().Return("id")
		fx.missingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{})
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, []string{existingId}).Return()
		err := fx.SyncAll(context.Background(), pr, []string{existingId}, []string{missingId})
		require.NoError(t, err)
		require.NotNil(t, fx.requestPools[peerId])
		require.NotNil(t, fx.headPools[peerId])

		fx.StartSync()
		time.Sleep(100 * time.Millisecond)
		fx.Close(ctx)
	})

	t.Run("delayed sync notify sync status", func(t *testing.T) {
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, existingId).Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId).Return(fx.missingMock, nil)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{peerId})
		fx.missingMock.EXPECT().Len().Return(2)
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetails([]string{existingId}, []string{missingId}, spaceId)
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, []string{existingId}).Return()
		err := fx.SyncAll(context.Background(), pr, []string{existingId}, []string{missingId})
		require.NoError(t, err)
		require.NotNil(t, fx.requestPools[peerId])
		require.NotNil(t, fx.headPools[peerId])

		fx.StartSync()
		time.Sleep(100 * time.Millisecond)
		fx.Close(ctx)
	})

	t.Run("sync after run", func(t *testing.T) {
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, existingId).Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId).Return(fx.missingMock, nil)
		fx.missingMock.EXPECT().Len().Return(2)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{})
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, []string{existingId}).Return()

		fx.StartSync()
		err := fx.SyncAll(context.Background(), pr, []string{existingId}, []string{missingId})
		require.NoError(t, err)
		require.NotNil(t, fx.requestPools[peerId])
		require.NotNil(t, fx.headPools[peerId])

		time.Sleep(100 * time.Millisecond)
		fx.Close(ctx)
	})

	t.Run("sync same ids", func(t *testing.T) {
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, existingId).Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId).Return(fx.missingMock, nil)
		fx.missingMock.EXPECT().Len().Return(2)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{})
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, []string{existingId, existingId}).Return()

		fx.StartSync()
		err := fx.SyncAll(context.Background(), pr, []string{existingId, existingId}, []string{missingId, missingId, missingId})
		require.NoError(t, err)
		require.NotNil(t, fx.requestPools[peerId])
		require.NotNil(t, fx.headPools[peerId])

		time.Sleep(100 * time.Millisecond)
		fx.Close(ctx)
	})

	t.Run("sync spaceSettingsId", func(t *testing.T) {
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return(nil)
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, mock.Anything).RunAndReturn(func(s string, strings []string) {
			require.Empty(t, strings)
		})
		ch := make(chan struct{})
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, "spaceSettingsId").Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).DoAndReturn(func(ctx context.Context, peer peer.Peer) error {
			close(ch)
			return nil
		})

		fx.StartSync()
		err := fx.SyncAll(context.Background(), pr, []string{"spaceSettingsId"}, nil)
		require.NoError(t, err)
		<-ch
		fx.Close(ctx)
	})

	t.Run("sync concurrent ids", func(t *testing.T) {
		ctx := context.Background()
		ch := make(chan struct{}, 2)
		fx := newFixture(t, spaceId)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, existingId).Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId+"1").DoAndReturn(func(ctx context.Context, spaceId, treeId string) (objecttree.ObjectTree, error) {
			<-ch
			return fx.missingMock, nil
		})
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId+"2").DoAndReturn(func(ctx context.Context, spaceId, treeId string) (objecttree.ObjectTree, error) {
			<-ch
			return fx.missingMock, nil
		})
		fx.missingMock.EXPECT().Len().AnyTimes().Return(2)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{})
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, []string{existingId}).Return()

		fx.StartSync()
		err := fx.SyncAll(context.Background(), pr, []string{existingId}, []string{missingId + "1", missingId + "2"})
		require.NoError(t, err)
		require.NotNil(t, fx.requestPools[peerId])
		require.NotNil(t, fx.headPools[peerId])
		time.Sleep(100 * time.Millisecond)
		fx.Close(ctx)
		for i := 0; i < 2; i++ {
			ch <- struct{}{}
		}
	})

	t.Run("sync context cancel", func(t *testing.T) {
		ctx := context.Background()
		var events []string
		fx := newFixture(t, spaceId)
		mutex := sync.Mutex{}
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, missingId).DoAndReturn(func(ctx context.Context, spaceId, treeId string) (objecttree.ObjectTree, error) {
			<-ctx.Done()
			mutex.Lock()
			events = append(events, "after done")
			mutex.Unlock()
			return fx.missingMock, nil
		})
		fx.missingMock.EXPECT().Len().Return(2)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return(nil)
		var existing []string
		fx.syncStatus.EXPECT().RemoveAllExcept(peerId, mock.Anything).RunAndReturn(func(s string, strings []string) {
			require.Empty(t, strings)
		})

		fx.StartSync()
		err := fx.SyncAll(context.Background(), pr, existing, []string{missingId})
		require.NoError(t, err)
		require.NotNil(t, fx.requestPools[peerId])
		require.NotNil(t, fx.headPools[peerId])
		time.Sleep(100 * time.Millisecond)
		mutex.Lock()
		events = append(events, "before close")
		mutex.Unlock()
		fx.Close(ctx)
		time.Sleep(100 * time.Millisecond)
		mutex.Lock()
		require.Equal(t, []string{"before close", "after done"}, events)
		mutex.Unlock()
	})

	t.Run("refresh tree", func(t *testing.T) {
		pr := rpctest.MockPeer{}
		ch := make(chan struct{})
		fx := newFixture(t, spaceId)
		fx.peerManagerMock.EXPECT().GetResponsiblePeers(gomock.Any()).Return([]peer.Peer{pr}, nil)
		fx.treeManager.EXPECT().GetTree(gomock.Any(), spaceId, existingId).Return(fx.existingMock, nil)
		fx.existingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).DoAndReturn(func(ctx context.Context, peer peer.Peer) error {
			close(ch)
			return nil
		})
		fx.StartSync()
		require.NoError(t, fx.RefreshTrees([]string{existingId}))
		<-ch
	})
}

func TestRequestTreeSyncsCachedRoots(t *testing.T) {
	for _, tc := range []struct {
		name     string
		derived  bool
		length   int
		rootId   string
		wantSync bool
	}{
		{name: "ordinary cached root", length: 1, rootId: "object", wantSync: true},
		{name: "derived cached root", derived: true, length: 1, rootId: "object", wantSync: true},
		{name: "complete ordinary tree", length: 2, rootId: "object"},
		{name: "complete derived tree", derived: true, length: 2, rootId: "object"},
		{name: "single non-root snapshot", length: 1, rootId: "snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t, "space")
			t.Cleanup(func() { require.NoError(t, fx.Close(context.Background())) })
			pr := rpctest.MockPeer{}
			fx.treeManager.EXPECT().GetTree(gomock.Any(), "space", "object").Return(fx.missingMock, nil)
			// Both kinds of root must sync. This remains optional because the
			// decision must not depend on whether the object is derived.
			fx.missingMock.EXPECT().IsDerived().AnyTimes().Return(tc.derived)
			fx.missingMock.EXPECT().Len().Return(tc.length)
			if tc.length == 1 {
				fx.missingMock.EXPECT().Root().Return(&objecttree.Change{Id: tc.rootId})
				fx.missingMock.EXPECT().Id().Return("object")
			}
			if tc.wantSync {
				fx.missingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).Return(nil)
			}

			fx.requestTree(pr, "object")
		})
	}
}

func TestRequestTreeLoadFailureDoesNotSync(t *testing.T) {
	fx := newFixture(t, "space")
	t.Cleanup(func() { require.NoError(t, fx.Close(context.Background())) })
	fx.treeManager.EXPECT().GetTree(gomock.Any(), "space", "object").Return(nil, fmt.Errorf("load failed"))

	fx.requestTree(rpctest.MockPeer{}, "object")
}

func TestSyncAllRetriesCachedRootAfterQueueFailure(t *testing.T) {
	fx := newFixture(t, "space")
	t.Cleanup(func() { require.NoError(t, fx.Close(context.Background())) })
	pr := rpctest.MockPeer{}
	fx.treeManager.EXPECT().GetTree(gomock.Any(), "space", "object").Return(fx.missingMock, nil).Times(2)
	fx.missingMock.EXPECT().Len().Return(1).Times(2)
	fx.missingMock.EXPECT().Root().Return(&objecttree.Change{Id: "object"}).Times(2)
	fx.missingMock.EXPECT().Id().Return("object").Times(2)
	fx.nodeConf.EXPECT().NodeIds("space").Return(nil).Times(2)
	fx.syncStatus.EXPECT().RemoveAllExcept(pr.Id(), mock.Anything).Return().Times(2)
	attempts := make(chan error, 2)
	queueErr := fmt.Errorf("queue unavailable")
	gomock.InOrder(
		fx.missingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).DoAndReturn(func(context.Context, peer.Peer) error {
			attempts <- queueErr
			return queueErr
		}),
		fx.missingMock.EXPECT().SyncWithPeer(gomock.Any(), pr).DoAndReturn(func(context.Context, peer.Peer) error {
			attempts <- nil
			return nil
		}),
	)
	fx.StartSync()

	for attempt := 0; attempt < 2; attempt++ {
		require.NoError(t, fx.SyncAll(context.Background(), pr, nil, []string{"object"}))
		select {
		case err := <-attempts:
			if attempt == 0 {
				require.ErrorIs(t, err, queueErr)
			} else {
				require.NoError(t, err)
			}
		case <-time.After(time.Second):
			t.Fatal("cached root did not queue a sync request")
		}
		// Wait until the executor releases this id, so the following diff
		// round proves a failed attempt did not leave it permanently queued.
		require.Eventually(t, func() bool {
			fx.Lock()
			exec := fx.requestPools[pr.Id()]
			fx.Unlock()
			exec.Lock()
			defer exec.Unlock()
			return len(exec.objs) == 0
		}, time.Second, time.Millisecond)
	}
}

func TestPrioritizeFront(t *testing.T) {
	t.Run("hot ids move to front in priority order, rest keep original order", func(t *testing.T) {
		// given
		existing := []string{"a", "b", "c", "d", "e"}
		priority := []string{"d", "b"}
		want := []string{"d", "b", "a", "c", "e"}

		// when
		got := prioritizeFront(existing, priority)

		// then
		require.Equal(t, want, got)
	})

	t.Run("priority ids absent from existing are ignored", func(t *testing.T) {
		// given
		existing := []string{"a", "b", "c"}
		priority := []string{"z", "b", "y"}
		want := []string{"b", "a", "c"}

		// when
		got := prioritizeFront(existing, priority)

		// then
		require.Equal(t, want, got)
	})

	t.Run("empty priority keeps original order", func(t *testing.T) {
		// given
		existing := []string{"a", "b", "c"}

		// when
		got := prioritizeFront(existing, nil)

		// then
		require.Equal(t, []string{"a", "b", "c"}, got)
	})

	t.Run("empty existing returns empty", func(t *testing.T) {
		// when
		got := prioritizeFront(nil, []string{"a"})

		// then
		require.Empty(t, got)
	})
}

type headSyncCall struct {
	spaceId, peerId string
	missing         []string
	responsible     bool
}

type fakeHeadSync struct {
	calls []headSyncCall
}

func (f *fakeHeadSync) OnHeadSync(spaceId, peerId string, missing []string, responsible bool) {
	f.calls = append(f.calls, headSyncCall{spaceId: spaceId, peerId: peerId, missing: missing, responsible: responsible})
}

func TestTreeSyncer_HeadSyncObserver(t *testing.T) {
	spaceId := "spaceId"
	existingId := "existing"
	missingId := "missing"
	pr := rpctest.MockPeer{}

	t.Run("a responsible node's diff is forwarded with the missing ids", func(t *testing.T) {
		// given
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fake := &fakeHeadSync{}
		fx.headSync = fake
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{pr.Id()})
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetails([]string{existingId}, []string{missingId}, spaceId)
		fx.syncStatus.EXPECT().RemoveAllExcept(pr.Id(), []string{existingId}).Return()

		// when
		require.NoError(t, fx.SyncAll(ctx, pr, []string{existingId}, []string{missingId}))

		// then
		want := []headSyncCall{{spaceId: spaceId, peerId: pr.Id(), missing: []string{missingId}, responsible: true}}
		assert.Equal(t, want, fake.calls)
		fx.Close(ctx)
	})

	t.Run("a LAN peer's diff is forwarded as not responsible", func(t *testing.T) {
		// given
		ctx := context.Background()
		fx := newFixture(t, spaceId)
		fake := &fakeHeadSync{}
		fx.headSync = fake
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{})
		fx.syncStatus.EXPECT().RemoveAllExcept(pr.Id(), []string{existingId}).Return()

		// when
		require.NoError(t, fx.SyncAll(ctx, pr, []string{existingId}, []string{missingId}))

		// then
		require.Len(t, fake.calls, 1)
		assert.False(t, fake.calls[0].responsible)
		fx.Close(ctx)
	})
}

// treeCountingPeer is a peer that counts what a head-sync round led to, as
// the peer manager's counter of an own device over iroh does.
type treeCountingPeer struct {
	rpctest.MockPeer
	trees []int
}

func (p *treeCountingPeer) ObserveTreesSynced(trees int) { p.trees = append(p.trees, trees) }

func TestTreeSyncer_ReportsSyncedTrees(t *testing.T) {
	// given
	fx := newFixture(t, "spaceId")
	pr := &treeCountingPeer{}
	fx.nodeConf.EXPECT().NodeIds("spaceId").Return([]string{})
	fx.syncStatus.EXPECT().RemoveAllExcept("peerId", []string{"existing"}).Return()
	want := []int{3}

	// when
	err := fx.SyncAll(context.Background(), pr, []string{"existing"}, []string{"missing1", "missing2"})

	// then
	require.NoError(t, err)
	require.Equal(t, want, pr.trees)
}

// siblingPeer is a peer that is no node, with a connection a test can close.
type siblingPeer struct {
	peer.Peer
	id     string
	closed bool
}

func (p *siblingPeer) Id() string     { return p.id }
func (p *siblingPeer) IsClosed() bool { return p.closed }

func TestTreeSyncer_ReleasesThePoolsOfPeersThatAreGone(t *testing.T) {
	// given: a round ran with each of two siblings and with a node
	fx := newFixture(t, "spaceId")
	fx.nodeConf.EXPECT().NodeIds("spaceId").Return([]string{"node"}).AnyTimes()
	fx.syncStatus.EXPECT().RemoveAllExcept(mock.Anything, mock.Anything).Return()
	fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetails(mock.Anything, mock.Anything, "spaceId").Return().Maybe()
	gone := &siblingPeer{id: "gone"}
	stays := &siblingPeer{id: "stays"}
	node := &siblingPeer{id: "node"}
	for _, p := range []*siblingPeer{gone, stays, node} {
		require.NoError(t, fx.SyncAll(context.Background(), p, nil, nil))
	}
	want := []string{"node", "stays"}

	// when: one sibling and the node disconnect, and another round runs
	gone.closed, node.closed = true, true
	require.NoError(t, fx.SyncAll(context.Background(), stays, nil, nil))

	// then: the sibling's workers are released; a node's id comes back
	fx.Lock()
	defer fx.Unlock()
	assert.ElementsMatch(t, want, lo.Keys(fx.headPools))
	assert.ElementsMatch(t, want, lo.Keys(fx.requestPools))
}

type roundCall struct {
	spaceId, peerId   string
	responsible       bool
	existing, missing []string
}

type fakeRounds struct {
	calls []roundCall
}

func (f *fakeRounds) Init(*app.App) error { return nil }
func (f *fakeRounds) Name() string        { return "fakeRounds" }

func (f *fakeRounds) RoundDone(spaceId, peerId string, responsible bool, existing, missing []string) {
	f.calls = append(f.calls, roundCall{spaceId: spaceId, peerId: peerId, responsible: responsible, existing: existing, missing: missing})
}

func TestTreeSyncer_RoundObserver(t *testing.T) {
	spaceId := "spaceId"
	pr := rpctest.MockPeer{}

	t.Run("a peer's comparison is forwarded with both lists", func(t *testing.T) {
		// given
		ctx := context.Background()
		fake := &fakeRounds{}
		// through the app, as the device service is found in production
		fx := newFixture(t, spaceId, fake)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{})
		fx.syncStatus.EXPECT().RemoveAllExcept(pr.Id(), []string{"existing"}).Return()
		want := []roundCall{{spaceId: spaceId, peerId: pr.Id(), existing: []string{"existing"}, missing: []string{"missing"}}}

		// when
		require.NoError(t, fx.SyncAll(ctx, pr, []string{"existing"}, []string{"missing"}))

		// then
		assert.Equal(t, want, fake.calls)
		fx.Close(ctx)
	})

	t.Run("an equal comparison with a node is forwarded as responsible, with empty lists", func(t *testing.T) {
		// given
		ctx := context.Background()
		fake := &fakeRounds{}
		// through the app, as the device service is found in production
		fx := newFixture(t, spaceId, fake)
		fx.nodeConf.EXPECT().NodeIds(spaceId).Return([]string{pr.Id()})
		fx.syncDetailsUpdater.EXPECT().UpdateSpaceDetails(mock.Anything, mock.Anything, spaceId)
		fx.syncStatus.EXPECT().RemoveAllExcept(pr.Id(), mock.Anything).Return()

		// when
		require.NoError(t, fx.SyncAll(ctx, pr, nil, nil))

		// then
		require.Len(t, fake.calls, 1)
		assert.True(t, fake.calls[0].responsible)
		assert.Empty(t, fake.calls[0].existing)
		assert.Empty(t, fake.calls[0].missing)
		fx.Close(ctx)
	})
}
