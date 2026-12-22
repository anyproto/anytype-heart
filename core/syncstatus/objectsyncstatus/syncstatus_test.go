package objectsyncstatus

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/headsync/statestorage/mock_statestorage"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage/mock_spacestorage"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/core/syncstatus/nodestatus"
	"github.com/anyproto/anytype-heart/core/syncstatus/objectsyncstatus/mock_objectsyncstatus"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

const (
	testSpaceSettingsId = "testSpaceSettingsId"
)

func Test_UseCases(t *testing.T) {
	t.Run("HeadsChange: new object", func(t *testing.T) {
		s := newFixture(t, "spaceId")
		s.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSyncing, "spaceId")

		s.HeadsChange("id", []string{"head1", "head2"})

		assert.NotNil(t, s.treeHeads["id"])
		assert.Equal(t, []string{"head1", "head2"}, s.treeHeads["id"].heads)
	})
	t.Run("HeadsChange then HeadsApply: responsible", func(t *testing.T) {
		s := newFixture(t, "spaceId")
		s.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSyncing, "spaceId")
		s.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSynced, "spaceId")

		s.HeadsChange("id", []string{"head1", "head2"})

		assert.NotNil(t, s.treeHeads["id"])
		assert.Equal(t, []string{"head1", "head2"}, s.treeHeads["id"].heads)

		s.nodeConfService.EXPECT().NodeIds("spaceId").Return([]string{"peerId"})

		s.HeadsApply("peerId", "id", []string{"head1", "head2"}, true)

		assert.NotNil(t, s.treeHeads["id"])
		assert.Equal(t, StatusSynced, s.treeHeads["id"].syncStatus)
	})
	t.Run("HeadsChange then HeadsApply: not responsible", func(t *testing.T) {
		s := newFixture(t, "spaceId")
		s.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSyncing, "spaceId")

		s.HeadsChange("id", []string{"head1", "head2"})

		assert.NotNil(t, s.treeHeads["id"])
		assert.Equal(t, []string{"head1", "head2"}, s.treeHeads["id"].heads)

		s.nodeConfService.EXPECT().NodeIds("spaceId").Return([]string{"peerId1"})

		s.HeadsApply("peerId", "id", []string{"head1", "head2"}, true)

		assert.NotNil(t, s.treeHeads["id"])
		assert.Equal(t, StatusNotSynced, s.treeHeads["id"].syncStatus)
		assert.Contains(t, s.tempSynced, "id")
	})
	t.Run("ObjectReceive: responsible", func(t *testing.T) {
		s := newFixture(t, "spaceId")
		s.nodeConfService.EXPECT().NodeIds("spaceId").Return([]string{"peerId"})
		// Synced, marked as the status of a tree the node has just delivered
		s.syncDetailsUpdater.EXPECT().ReceivedFromNode("id", "spaceId")

		s.ObjectReceive("peerId", "id", []string{"head1", "head2"})
	})
	t.Run("ObjectReceive: not responsible, but then sync with responsible", func(t *testing.T) {
		s := newFixture(t, "spaceId")
		s.nodeConfService.EXPECT().NodeIds("spaceId").Return([]string{"peerId1"})
		s.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSynced, "spaceId")

		s.ObjectReceive("peerId", "id", []string{"head1", "head2"})

		require.Contains(t, s.tempSynced, "id")

		s.nodeConfService.EXPECT().NodeIds("spaceId").Return([]string{"peerId1"})

		s.RemoveAllExcept("peerId1", []string{})
	})
	t.Run("HeadsChange: settings object is changed", func(t *testing.T) {
		s := newFixture(t, "spaceId")

		s.HeadsChange(testSpaceSettingsId, []string{"head1", "head2"})

		assert.NotNil(t, s.treeHeads[testSpaceSettingsId])
		assert.Equal(t, []string{"head1", "head2"}, s.treeHeads[testSpaceSettingsId].heads)
	})
}

func TestSyncStatusService_Run(t *testing.T) {
	t.Run("successful run", func(t *testing.T) {
		s := newFixture(t, "spaceId")
		s.syncDetailsUpdater.EXPECT().SpaceStopped("spaceId")

		err := s.Run(context.Background())

		assert.Nil(t, err)
		err = s.Close(context.Background())
		assert.Nil(t, err)
	})
}

func TestSyncStatusService_RemoveAllExcept(t *testing.T) {
	t.Run("no existing id", func(t *testing.T) {
		f := newFixture(t, "spaceId")
		f.treeHeads["id"] = treeHeadsEntry{syncStatus: StatusNotSynced, heads: []string{"heads"}}

		f.nodeConfService.EXPECT().NodeIds(f.spaceId).Return([]string{"peerId"})
		f.RemoveAllExcept("peerId", nil)

		assert.Equal(t, StatusSynced, f.treeHeads["id"].syncStatus)
	})
	t.Run("same ids", func(t *testing.T) {
		f := newFixture(t, "id")
		f.treeHeads["id"] = treeHeadsEntry{syncStatus: StatusNotSynced, heads: []string{"heads"}}

		f.nodeConfService.EXPECT().NodeIds(f.spaceId).Return([]string{"peerId"})
		f.RemoveAllExcept("peerId", []string{"id"})

		assert.Equal(t, StatusNotSynced, f.treeHeads["id"].syncStatus)
	})
	t.Run("sender not responsible", func(t *testing.T) {
		f := newFixture(t, "spaceId")
		f.treeHeads["id"] = treeHeadsEntry{syncStatus: StatusNotSynced, heads: []string{"heads"}}

		f.nodeConfService.EXPECT().NodeIds(f.spaceId).Return([]string{"peerId1"})
		f.RemoveAllExcept("peerId", nil)

		assert.Equal(t, StatusNotSynced, f.treeHeads["id"].syncStatus)
	})
}

func TestHeadsChange(t *testing.T) {
	fx := newFixture(t, "space1")
	fx.syncDetailsUpdater.EXPECT().UpdateDetails("obj1", domain.ObjectSyncStatusSyncing, "space1")
	inputHeads := []string{"b", "c", "a"}

	fx.HeadsChange("obj1", inputHeads)

	got, ok := fx.treeHeads["obj1"]
	require.True(t, ok)

	want := treeHeadsEntry{
		heads:      []string{"a", "b", "c"},
		syncStatus: StatusNotSynced,
	}
	assert.Equal(t, want, got)
	assert.Equal(t, []string{"b", "c", "a"}, inputHeads, "heads should be copied")

}

type fixture struct {
	*syncStatusService
	nodeConfService    *mock_nodeconf.MockService
	spaceStorage       *mock_spacestorage.MockSpaceStorage
	config             *config.Config
	syncDetailsUpdater *mock_objectsyncstatus.MockUpdater
	nodeStatus         nodestatus.NodeStatus
	grants             *syncgrantstest.Fixture
	heads              *fakeHeadStorage
}

// newFixture builds the status service in an app. extra are registered in
// that app before Init, which is how an optional observer reaches the service.
func newFixture(t *testing.T, spaceId string, extra ...app.Component) *fixture {
	ctrl := gomock.NewController(t)
	service := mock_nodeconf.NewMockService(ctrl)
	storage := mock_spacestorage.NewMockSpaceStorage(ctrl)
	stateStorage := mock_statestorage.NewMockStateStorage(ctrl)
	storage.EXPECT().StateStorage().AnyTimes().Return(stateStorage)
	heads := &fakeHeadStorage{}
	storage.EXPECT().HeadStorage().AnyTimes().Return(heads)
	stateStorage.EXPECT().SettingsId().AnyTimes().Return(testSpaceSettingsId)

	spaceState := &spacestate.SpaceState{SpaceId: spaceId}
	config := &config.Config{}
	detailsUpdater := mock_objectsyncstatus.NewMockUpdater(t)
	nodeStatus := nodestatus.NewNodeStatus()
	a := &app.App{}

	a.Register(testutil.PrepareMock(context.Background(), a, service)).
		Register(testutil.PrepareMock(context.Background(), a, storage)).
		Register(testutil.PrepareMock(context.Background(), a, detailsUpdater)).
		Register(nodeStatus).
		Register(config).
		Register(spaceState)
	// every space is writable until a test says otherwise
	grants := syncgrantstest.New(t)
	grants.Register(a)
	for _, component := range extra {
		a.Register(component)
	}

	err := nodeStatus.Init(a)
	assert.Nil(t, err)

	statusService := NewSyncStatusService()
	err = statusService.Init(a)
	assert.Nil(t, err)
	return &fixture{
		syncStatusService:  statusService.(*syncStatusService),
		nodeConfService:    service,
		spaceStorage:       storage,
		config:             config,
		syncDetailsUpdater: detailsUpdater,
		nodeStatus:         nodeStatus,
		grants:             grants,
		heads:              heads,
	}
}

// fakeHeadStorage keeps the observers of the head storage, so a test can write heads.
type fakeHeadStorage struct {
	headstorage.HeadStorage
	observers []headstorage.Observer
}

func (f *fakeHeadStorage) AddObserver(observer headstorage.Observer) {
	f.observers = append(f.observers, observer)
}

// write tells the observers that the heads of the tree were written.
func (f *fakeHeadStorage) write(entry headstorage.HeadsEntry) {
	for _, observer := range f.observers {
		observer.OnUpdate(entry)
	}
}

type treeChange struct {
	spaceId, treeId string
}

type fakeLocalChanges struct {
	calls []treeChange
}

func (f *fakeLocalChanges) Init(*app.App) error { return nil }
func (f *fakeLocalChanges) Name() string        { return "fakeLocalChanges" }

func (f *fakeLocalChanges) TreeChanged(spaceId, treeId string) {
	f.calls = append(f.calls, treeChange{spaceId: spaceId, treeId: treeId})
}

func TestSyncStatusService_LocalChangeObserver(t *testing.T) {
	t.Run("a local change is forwarded with its space", func(t *testing.T) {
		// given
		fake := &fakeLocalChanges{}
		// through the app, as the device service is found in production
		fx := newFixture(t, "spaceId", fake)
		fx.syncDetailsUpdater.EXPECT().UpdateDetails("id", domain.ObjectSyncStatusSyncing, "spaceId")
		want := []treeChange{{spaceId: "spaceId", treeId: "id"}}

		// when
		fx.HeadsChange("id", []string{"head1"})

		// then
		assert.Equal(t, want, fake.calls)
	})
	t.Run("a change applied from a peer is not a local change", func(t *testing.T) {
		// given
		fake := &fakeLocalChanges{}
		// through the app, as the device service is found in production
		fx := newFixture(t, "spaceId", fake)
		fx.nodeConfService.EXPECT().NodeIds("spaceId").Return([]string{"peerId1"})

		// when
		fx.HeadsApply("peerId", "id", []string{"head1"}, true)

		// then
		assert.Empty(t, fake.calls)
	})
}
