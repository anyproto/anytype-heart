package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree/mock_objecttree"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/device/deviceinfo"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace/keyvalueservice"
	"github.com/anyproto/anytype-heart/space/techspace"
	"github.com/anyproto/anytype-heart/space/techspace/mock_techspace"
	"github.com/anyproto/anytype-heart/util/keyvaluestore"
)

const (
	testLocal   = "localPeer"
	testAccount = "account"
	testTech    = "techSpace"
	testSpace   = "space1"
	testPhone   = "phonePeer"
	testTablet  = "tabletPeer"
)

// testStart is "now" at the start of every test.
var testStart = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

// testClock is the service's clock in the test's hand.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeReports is the Tech Space's key-value service: one row per writer.
type fakeReports struct {
	mu       sync.Mutex
	clock    *testClock
	rows     map[string]keyvalueservice.Value
	observer keyvalueservice.ObserverFunc
	sets     int
	setErr   error
	getErr   error
}

func (f *fakeReports) Get(context.Context, string) ([]keyvalueservice.Value, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	rows := make([]keyvalueservice.Value, 0, len(f.rows))
	for _, row := range f.rows {
		rows = append(rows, row)
	}
	return rows, nil
}

// Set writes this device's row, as the real service does: signed by the
// local device and account.
func (f *fakeReports) Set(_ context.Context, key string, value []byte) error {
	f.mu.Lock()
	if f.setErr != nil {
		f.mu.Unlock()
		return f.setErr
	}
	f.sets++
	row := keyvalueservice.Value{Key: key, Data: value, TimestampMicro: f.clock.Now().UnixMicro(), PeerId: testLocal, Identity: testAccount}
	f.rows[testLocal] = row
	observer := f.observer
	f.mu.Unlock()
	if observer != nil {
		observer(key, row)
	}
	return nil
}

func (f *fakeReports) SubscribeForKey(_ string, _ string, observer keyvalueservice.ObserverFunc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observer = observer
	return nil
}

func (f *fakeReports) UnsubscribeFromKey(string, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observer = nil
	return nil
}

func (f *fakeReports) setCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sets
}

func (f *fakeReports) ownRow(t *testing.T) deviceReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[testLocal]
	require.True(t, ok, "own report is not written")
	var report deviceReport
	require.NoError(t, json.Unmarshal(row.Data, &report))
	return report
}

// fakeAccount gives the one account Object to every visit.
type fakeAccount struct {
	object techspace.AccountObject
	err    error
}

func (f *fakeAccount) DoAccountObject(_ context.Context, apply func(accountObject techspace.AccountObject) error) error {
	if f.err != nil {
		return f.err
	}
	return apply(f.object)
}

// fakePool holds the peers that are connected.
type fakePool struct {
	mu   sync.Mutex
	live map[string]struct{}
}

func (f *fakePool) Pick(_ context.Context, id string) (peer.Peer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.live[id]; !ok {
		return nil, errors.New("not connected")
	}
	return rpctest.MockPeer{}, nil
}

func (f *fakePool) connect(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live[id] = struct{}{}
}

func (f *fakePool) disconnect(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, id)
}

type fakeSpaceViews struct {
	details map[string]*domain.Details
}

func (f *fakeSpaceViews) GetSpaceViewDetails(spaceId string) (*domain.Details, error) {
	details, ok := f.details[spaceId]
	if !ok {
		return nil, errors.New("spaceView not found")
	}
	return details, nil
}

type fixture struct {
	*devices
	clock      *testClock
	reports    *fakeReports
	account    *fakeAccount
	object     *mock_techspace.MockAccountObject
	pool       *fakePool
	sender     *mock_event.MockSender
	spaceViews *fakeSpaceViews
	db         anystore.DB

	eventsMu sync.Mutex
	events   []*pb.Event

	// eventTimer is the announcer's wait between two events: a test lets
	// it pass by sending to it
	eventTimer chan time.Time
	// lateMu guards what the last delayed event was set up with
	lateMu    sync.Mutex
	lateDelay time.Duration
	lateFunc  func()
}

// passEventInterval lets the announcer's wait between two events end. The
// timer has no buffer, so a true result is the announcer's acknowledgement
// that it took it; false says that the announcer was not waiting for it.
func (fx *fixture) passEventInterval() bool {
	select {
	case fx.eventTimer <- time.Time{}:
		return true
	case <-time.After(100 * time.Millisecond):
		return false
	}
}

type fixtureOption func(fx *fixture)

// withHosted makes the account sync through nodes.
func withHosted() fixtureOption {
	return func(fx *fixture) { fx.hosted = true }
}

// withDb runs the service on the database of an earlier one: a restart.
func withDb(db anystore.DB) fixtureOption {
	return func(fx *fixture) { fx.db = db }
}

// withClock starts the service's clock at another time.
func withClock(now time.Time) fixtureOption {
	return func(fx *fixture) { fx.clock.now = now }
}

// withLocalPeer runs the service under another device key.
func withLocalPeer(peerId string) fixtureOption {
	return func(fx *fixture) { fx.localPeerId = peerId }
}

func newTestDb(t *testing.T) anystore.DB {
	db, err := anystore.Open(context.Background(), filepath.Join(t.TempDir(), "common.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	return db
}

// newFixture builds the service as Init does, with fakes for what it
// depends on, in P2P mode. The loop is not started: a test calls the steps it
// needs, or startLoop.
func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	clock := &testClock{now: testStart}
	fx := &fixture{
		devices:    newDevices(),
		clock:      clock,
		reports:    &fakeReports{clock: clock, rows: map[string]keyvalueservice.Value{}},
		object:     mock_techspace.NewMockAccountObject(t),
		pool:       &fakePool{live: map[string]struct{}{}},
		sender:     mock_event.NewMockSender(t),
		spaceViews: &fakeSpaceViews{details: map[string]*domain.Details{}},
	}
	fx.account = &fakeAccount{object: fx.object}
	fx.localPeerId = testLocal
	fx.accountId = testAccount
	fx.techSpaceId = testTech
	fx.platform, fx.appVersion = "Mac", "0.52.3"
	fx.now = clock.Now
	for _, opt := range opts {
		opt(fx)
	}
	if fx.db == nil {
		fx.db = newTestDb(t)
	}
	fx.devices.pool = fx.pool
	fx.devices.eventSender = fx.sender
	fx.devices.spaceViews = fx.spaceViews
	fx.devices.techSpace = func(context.Context) (reportStore, accountObjects, error) {
		return fx.reports, fx.account, nil
	}
	fx.devices.detect = func(context.Context) deviceinfo.Info {
		return deviceinfo.Info{Model: "MacBook Air (M2, 2022)", Chip: "Apple M2", OSVersion: "26.7.1", Hostname: "laptop.local", Kind: model.DeviceStatus_Laptop}
	}
	fx.local = fx.devices.detect(context.Background())
	fx.eventTimer = make(chan time.Time)
	fx.devices.after = func(time.Duration) <-chan time.Time { return fx.eventTimer }
	fx.devices.afterFunc = func(delay time.Duration, f func()) (stop func()) {
		fx.lateMu.Lock()
		defer fx.lateMu.Unlock()
		fx.lateDelay, fx.lateFunc = delay, f
		return func() {}
	}

	var err error
	fx.store, err = openStore(context.Background(), fx.db)
	require.NoError(t, err)
	require.NoError(t, fx.loadState(context.Background()))

	fx.sender.EXPECT().Broadcast(mock.Anything).Run(func(e *pb.Event) {
		fx.eventsMu.Lock()
		defer fx.eventsMu.Unlock()
		fx.events = append(fx.events, e)
	}).Maybe()
	t.Cleanup(func() {
		require.NoError(t, fx.Close(context.Background()))
	})
	return fx
}

func (fx *fixture) eventCount() int {
	fx.eventsMu.Lock()
	defer fx.eventsMu.Unlock()
	return len(fx.events)
}

// report puts a device's row into the Tech Space and delivers it, as a row
// arriving from that device (or relayed by another one) does.
func (fx *fixture) report(t *testing.T, peerId string, report deviceReport, at time.Time) {
	data, err := json.Marshal(report)
	require.NoError(t, err)
	row := keyvalueservice.Value{Key: reportKey, Data: data, TimestampMicro: at.UnixMicro(), PeerId: peerId, Identity: testAccount}
	fx.reports.mu.Lock()
	fx.reports.rows[peerId] = row
	fx.reports.mu.Unlock()
	fx.onReport(reportKey, row)
}

// addPhone makes the phone a device of the account, with a report written
// now.
func (fx *fixture) addPhone(t *testing.T) {
	fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro", Kind: "phone", Platform: "iOS", AppVersion: "0.52.3"}, fx.clock.Now())
}

// statusOf returns the row of a device, nil when it is not listed.
func (fx *fixture) statusOf(peerId string) *model.DeviceStatus {
	statuses, _ := fx.List(context.Background())
	for _, status := range statuses {
		if status.Id == peerId {
			return status
		}
	}
	return nil
}

// restart closes the service and starts a new one on the same database.
func (fx *fixture) restart(t *testing.T, opts ...fixtureOption) *fixture {
	require.NoError(t, fx.Close(context.Background()))
	next := newFixture(t, append([]fixtureOption{withDb(fx.db), withClock(fx.clock.Now())}, opts...)...)
	// the Tech Space is the account's, not the process's
	next.reports.rows = fx.reports.rows
	return next
}

func TestDevices_List(t *testing.T) {
	t.Run("this device is listed before any report is read", func(t *testing.T) {
		// given
		fx := newFixture(t)
		want := []*model.DeviceStatus{{
			Id:         testLocal,
			Model:      "MacBook Air (M2, 2022)",
			Chip:       "Apple M2",
			Kind:       model.DeviceStatus_Laptop,
			Hostname:   "laptop.local",
			Platform:   "Mac",
			OsVersion:  "26.7.1",
			AppVersion: "0.52.3",
			IsCurrent:  true,
			Online:     true,
			Active:     true,
		}}

		// when
		got, mode := fx.List(context.Background())

		// then
		assert.Equal(t, want, got)
		assert.Equal(t, model.DeviceStatus_P2P, mode)
	})
	t.Run("a device with a report is listed with its fields", func(t *testing.T) {
		// given
		fx := newFixture(t)
		cloud := testStart.Add(-time.Hour).Unix()
		fx.report(t, testPhone, deviceReport{
			Model: "iPhone 17 Pro", Kind: "phone", Hostname: "", Platform: "iOS", OSVersion: "26.1", AppVersion: "0.52.1", LastCloudSyncAt: cloud,
		}, testStart)
		fx.settings = map[string]domain.DeviceSettings{testPhone: {Name: "Travel phone", Hidden: true}}
		want := &model.DeviceStatus{
			Id:              testPhone,
			Nickname:        "Travel phone",
			Model:           "iPhone 17 Pro",
			Kind:            model.DeviceStatus_Phone,
			Platform:        "iOS",
			OsVersion:       "26.1",
			AppVersion:      "0.52.1",
			Active:          true,
			Hidden:          true,
			LastCloudSyncAt: cloud,
		}

		// when
		got := fx.statusOf(testPhone)

		// then
		assert.Equal(t, want, got)
	})
	t.Run("this device is never hidden on itself", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.settings = map[string]domain.DeviceSettings{testLocal: {Name: "My laptop", Hidden: true}}

		// when
		got := fx.statusOf(testLocal)

		// then
		assert.Equal(t, "My laptop", got.Nickname)
		assert.False(t, got.Hidden)
	})
	t.Run("online comes from the pool when the list is asked for", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		before := fx.statusOf(testPhone).Online

		// when
		fx.pool.connect(testPhone)
		after := fx.statusOf(testPhone).Online

		// then
		assert.False(t, before)
		assert.True(t, after)
	})
	t.Run("hosted mode is reported and shows no pending changes", func(t *testing.T) {
		// given
		fx := newFixture(t, withHosted())
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")

		// when
		statuses, mode := fx.List(context.Background())

		// then
		assert.Equal(t, model.DeviceStatus_Hosted, mode)
		for _, status := range statuses {
			assert.Zero(t, status.PendingSince)
		}
	})
	t.Run("a device without evidence for ninety days is inactive", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		activeBefore := fx.statusOf(testPhone).Active

		// when
		fx.clock.Advance(activeWindow + time.Hour)
		got := fx.statusOf(testPhone)

		// then
		assert.True(t, activeBefore)
		assert.False(t, got.Active)
	})
	t.Run("a report relayed by a third device makes a device active and gives it no sync status", func(t *testing.T) {
		// given: the phone was last heard of long ago, and never compared
		fx := newFixture(t)
		fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro", Kind: "phone"}, testStart.Add(-activeWindow-time.Hour))
		inactive := fx.statusOf(testPhone).Active

		// when: a fresh row of the phone arrives, through the tablet
		fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro", Kind: "phone"}, testStart)
		got := fx.statusOf(testPhone)

		// then
		assert.False(t, inactive)
		assert.True(t, got.Active)
		assert.Zero(t, got.LastSyncedAt)
		assert.False(t, got.Syncing)
		assert.False(t, got.Online)
	})
}

func TestDevices_Reports(t *testing.T) {
	t.Run("the first report is written with what the device is", func(t *testing.T) {
		// given
		fx := newFixture(t)
		want := deviceReport{
			Model: "MacBook Air (M2, 2022)", Chip: "Apple M2", Kind: "laptop", Hostname: "laptop.local",
			Platform: "Mac", OSVersion: "26.7.1", AppVersion: "0.52.3",
		}

		// when
		fx.tick(context.Background(), fx.reports)

		// then
		assert.Equal(t, want, fx.reports.ownRow(t))
		assert.Equal(t, 1, fx.reports.setCount())
	})
	t.Run("nothing is written when nothing changed", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.tick(context.Background(), fx.reports)

		// when
		fx.clock.Advance(time.Hour)
		fx.tick(context.Background(), fx.reports)

		// then
		assert.Equal(t, 1, fx.reports.setCount())
	})
	t.Run("the row is refreshed after a day", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.tick(context.Background(), fx.reports)

		// when
		fx.clock.Advance(reportMaxAge + time.Minute)
		fx.tick(context.Background(), fx.reports)

		// then
		assert.Equal(t, 2, fx.reports.setCount())
	})
	t.Run("a changed app version is written at once", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.tick(context.Background(), fx.reports)

		// when
		fx.appVersion = "0.53.0"
		fx.tick(context.Background(), fx.reports)

		// then
		assert.Equal(t, "0.53.0", fx.reports.ownRow(t).AppVersion)
	})
	t.Run("the first cloud sync is written at once, later ones every fifteen minutes", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.tick(context.Background(), fx.reports)

		// when: the first equal comparison with a node
		fx.clock.Advance(time.Minute)
		first := fx.clock.Now().Unix()
		fx.RoundDone(testSpace, "node", true, nil, nil)
		require.NoError(t, fx.writeReport(context.Background(), fx.reports))
		afterFirst := fx.reports.ownRow(t).LastCloudSyncAt

		// and a later one, within the interval and past it
		fx.clock.Advance(5 * time.Minute)
		fx.RoundDone(testSpace, "node", true, nil, nil)
		require.NoError(t, fx.writeReport(context.Background(), fx.reports))
		withinInterval := fx.reports.ownRow(t).LastCloudSyncAt
		fx.clock.Advance(reportMinInterval)
		require.NoError(t, fx.writeReport(context.Background(), fx.reports))
		pastInterval := fx.reports.ownRow(t).LastCloudSyncAt

		// then
		assert.Equal(t, first, afterFirst)
		assert.Equal(t, first, withinInterval)
		assert.Equal(t, first+int64(5*time.Minute/time.Second), pastInterval)
	})
	t.Run("a comparison with a node that differs, or of the tech space, is no cloud sync", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when
		fx.RoundDone(testSpace, "node", true, []string{"tree1"}, nil)
		fx.RoundDone(testSpace, "node", true, nil, []string{"tree2"})
		fx.RoundDone(testTech, "node", true, nil, nil)

		// then
		assert.Zero(t, fx.statusOf(testLocal).LastCloudSyncAt)
	})
	t.Run("the cloud sync time survives a restart offline with a new app version", func(t *testing.T) {
		// given: a report with a cloud sync time is stored
		fx := newFixture(t)
		fx.tick(context.Background(), fx.reports)
		fx.RoundDone(testSpace, "node", true, nil, nil)
		require.NoError(t, fx.writeReport(context.Background(), fx.reports))
		want := fx.reports.ownRow(t).LastCloudSyncAt
		require.NotZero(t, want)

		// when: the device restarts with no node in reach and rewrites its row
		fx = fx.restart(t)
		fx.appVersion = "0.53.0"
		fx.clock.Advance(time.Hour)
		fx.tick(context.Background(), fx.reports)

		// then
		got := fx.reports.ownRow(t)
		assert.Equal(t, "0.53.0", got.AppVersion)
		assert.Equal(t, want, got.LastCloudSyncAt)
	})
	t.Run("a failed write is retried at the next tick", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.reports.setErr = errors.New("read key is not available")
		fx.tick(context.Background(), fx.reports)
		require.Zero(t, fx.reports.setCount())

		// when
		fx.reports.setErr = nil
		fx.tick(context.Background(), fx.reports)

		// then
		assert.Equal(t, 1, fx.reports.setCount())
	})
	t.Run("a row of another account and a broken row are not devices", func(t *testing.T) {
		// given
		fx := newFixture(t)
		data, err := json.Marshal(deviceReport{Model: "Stranger"})
		require.NoError(t, err)

		// when
		fx.onReport(reportKey, keyvalueservice.Value{Data: data, TimestampMicro: testStart.UnixMicro(), PeerId: "foreignPeer", Identity: "otherAccount"})
		fx.onReport(reportKey, keyvalueservice.Value{Data: []byte("{broken"), TimestampMicro: testStart.UnixMicro(), PeerId: "brokenPeer", Identity: testAccount})

		// then
		assert.Nil(t, fx.statusOf("foreignPeer"))
		assert.Nil(t, fx.statusOf("brokenPeer"))
	})
	t.Run("the row with the later timestamp wins, in either order of arrival", func(t *testing.T) {
		// given
		fx := newFixture(t)
		older := deviceReport{Model: "iPhone 17 Pro", AppVersion: "0.52.0"}
		newer := deviceReport{Model: "iPhone 17 Pro", AppVersion: "0.52.3"}

		// when
		fx.report(t, testPhone, newer, testStart)
		fx.report(t, testPhone, older, testStart.Add(-time.Hour))
		fx.report(t, testTablet, older, testStart.Add(-time.Hour))
		fx.report(t, testTablet, newer, testStart)

		// then
		assert.Equal(t, "0.52.3", fx.statusOf(testPhone).AppVersion)
		assert.Equal(t, "0.52.3", fx.statusOf(testTablet).AppVersion)
	})
	t.Run("a row that could not be read is picked up by a later tick", func(t *testing.T) {
		// given: the first read fails as a whole
		fx := newFixture(t)
		fx.addPhone(t)
		fx.devices.devices = map[string]*deviceState{}
		fx.reports.getErr = errors.New("no read key")
		fx.tick(context.Background(), fx.reports)
		require.Nil(t, fx.statusOf(testPhone))

		// when
		fx.reports.getErr = nil
		fx.tick(context.Background(), fx.reports)

		// then
		assert.NotNil(t, fx.statusOf(testPhone))
	})
	t.Run("a row dated in the future keeps the time it was first seen, also after a restart", func(t *testing.T) {
		// given: the phone's clock is a year ahead
		fx := newFixture(t)
		future := testStart.Add(365 * 24 * time.Hour)
		fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro", LastCloudSyncAt: future.Unix()}, future)
		seen := testStart.Unix()
		require.Equal(t, seen, fx.statusOf(testPhone).LastCloudSyncAt)

		// when: the laptop restarts much later and reads the same row again
		fx = fx.restart(t)
		fx.clock.Advance(activeWindow + time.Hour)
		fx.tick(context.Background(), fx.reports)
		got := fx.statusOf(testPhone)

		// then: the row does not look fresh again
		assert.Equal(t, seen, got.LastCloudSyncAt)
		assert.False(t, got.Active)
	})
}

func TestDevices_SyncState(t *testing.T) {
	t.Run("a local change is pending for an own device until a comparison confirms it", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.clock.Advance(time.Minute)
		changedAt := fx.clock.Now().Unix()

		// when
		fx.TreeChanged(testSpace, "tree1")
		fx.clock.Advance(time.Minute)
		fx.TreeChanged(testSpace, "tree1")
		pending := fx.statusOf(testPhone).PendingSince
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		confirmed := fx.statusOf(testPhone).PendingSince

		// then: the first change's time is kept, and an equal comparison clears it
		assert.Equal(t, changedAt, pending)
		assert.Zero(t, confirmed)
	})
	t.Run("a comparison confirms every tree it does not list as different", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		fx.clock.Advance(time.Minute)
		secondAt := fx.clock.Now().Unix()
		fx.TreeChanged(testSpace, "tree2")

		// when: the phone still lacks tree2
		fx.RoundDone(testSpace, testPhone, false, []string{"tree2", "tree3"}, nil)

		// then
		assert.Equal(t, secondAt, fx.statusOf(testPhone).PendingSince)
	})
	t.Run("a comparison with another member's device changes nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		want := fx.statusOf(testPhone)

		// when: an equal comparison, in the same space, with a peer that is no own device
		fx.clock.Advance(time.Minute)
		fx.RoundDone(testSpace, "memberPeer", false, nil, nil)

		// then
		assert.Equal(t, want, fx.statusOf(testPhone))
		assert.Nil(t, fx.statusOf("memberPeer"))
	})
	t.Run("this device is never tracked", func(t *testing.T) {
		// given: a one-device account, whose own row is in the tech space
		fx := newFixture(t)
		fx.tick(context.Background(), fx.reports)

		// when
		fx.TreeChanged(testSpace, "tree1")
		statuses, _ := fx.List(context.Background())

		// then
		require.Len(t, statuses, 1)
		assert.Zero(t, statuses[0].PendingSince)
		assert.Zero(t, statuses[0].LastSyncedAt)
		assert.False(t, statuses[0].Syncing)
		assert.Empty(t, fx.devices.devices)
	})
	t.Run("last synced is the latest equal comparison of a content space", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.pool.connect(testPhone)

		// when: the tech space is equal, a content space differs
		fx.RoundDone(testTech, testPhone, false, nil, nil)
		fx.RoundDone(testSpace, testPhone, false, nil, []string{"tree1"})
		differing := fx.statusOf(testPhone)

		// and then the content space is equal
		fx.clock.Advance(time.Minute)
		equalAt := fx.clock.Now().Unix()
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		equal := fx.statusOf(testPhone)

		// then
		assert.Zero(t, differing.LastSyncedAt)
		assert.True(t, differing.Syncing)
		assert.Equal(t, equalAt, equal.LastSyncedAt)
		assert.False(t, equal.Syncing)
	})
	t.Run("last synced is the latest of the equal comparisons of two content spaces, for a device and for the cloud", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)

		// when: space1 is equal first, space2 a minute later, then space1
		// differs again
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		fx.RoundDone(testSpace, "node", true, nil, nil)
		fx.clock.Advance(time.Minute)
		latest := fx.clock.Now().Unix()
		fx.RoundDone("space2", testPhone, false, nil, nil)
		fx.RoundDone("space2", "node", true, nil, nil)
		fx.clock.Advance(time.Minute)
		fx.RoundDone(testSpace, testPhone, false, []string{"tree1"}, nil)
		fx.RoundDone(testSpace, "node", true, []string{"tree1"}, nil)

		// then: the later equal comparison stands, and a difference takes
		// nothing back
		assert.Equal(t, latest, fx.statusOf(testPhone).LastSyncedAt)
		assert.Equal(t, latest, fx.statusOf(testLocal).LastCloudSyncAt)
	})
	t.Run("syncing shows only while online and is forgotten with the connection", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.RoundDone(testSpace, testPhone, false, []string{"tree1"}, nil)
		offline := fx.statusOf(testPhone).Syncing

		// when: the phone connects, then its only connection closes, then it
		// connects again
		fx.pool.connect(testPhone)
		online := fx.statusOf(testPhone).Syncing
		fx.pool.disconnect(testPhone)
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: testPhone})
		fx.joined.Wait()
		fx.pool.connect(testPhone)
		reconnected := fx.statusOf(testPhone).Syncing

		// then
		assert.False(t, offline)
		assert.True(t, online)
		assert.False(t, reconnected)
	})
	t.Run("the close of a connection that another one replaced changes nothing", func(t *testing.T) {
		// given: a LAN connection found a difference
		fx := newFixture(t)
		fx.addPhone(t)
		fx.pool.connect(testPhone)
		fx.RoundDone(testSpace, testPhone, false, []string{"tree1"}, nil)

		// when: an iroh connection to the same device gave way and closes,
		// with the LAN one still in the pool
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: testPhone})
		fx.joined.Wait()

		// then
		got := fx.statusOf(testPhone)
		assert.True(t, got.Online)
		assert.True(t, got.Syncing)
	})
	t.Run("syncing is not reported in hosted mode", func(t *testing.T) {
		// given
		fx := newFixture(t, withHosted())
		fx.addPhone(t)
		fx.pool.connect(testPhone)

		// when
		fx.RoundDone(testSpace, testPhone, false, []string{"tree1"}, nil)

		// then: the difference is not even kept
		got := fx.statusOf(testPhone)
		assert.True(t, got.Online)
		assert.False(t, got.Syncing)
		fx.mu.Lock()
		defer fx.mu.Unlock()
		assert.Empty(t, fx.devices.devices[testPhone].differing)
	})
	t.Run("leaving a space that differs ends syncing", func(t *testing.T) {
		// given: the phone has a tree this device lacks, so nothing is pending
		fx := newFixture(t)
		fx.addPhone(t)
		fx.pool.connect(testPhone)
		fx.RoundDone("leftSpace", testPhone, false, nil, []string{"tree1"})
		require.True(t, fx.statusOf(testPhone).Syncing)

		// when: the account leaves the space
		fx.spaceViews.details["leftSpace"] = domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeySpaceAccountStatus: domain.Int64(int64(model.SpaceStatus_SpaceRemoving)),
		})
		fx.dropDeletedSpaces()

		// then
		assert.False(t, fx.statusOf(testPhone).Syncing)
	})
	t.Run("a set that appears while a comparison is applied waits for the next one", func(t *testing.T) {
		// given: nothing is pending for the space, so the comparison's list
		// of differing trees is not kept
		fx := newFixture(t)
		fx.addPhone(t)
		fx.mu.Lock()
		dev := fx.devices.devices[testPhone]
		fx.addPendingLocked(testPhone, dev, testSpace, "tree1", fx.clock.Now().Unix())

		// when: the comparison is applied with trees differing and no list
		fx.applyRoundLocked(testSpace, testPhone, dev, nil, false, false)
		fx.mu.Unlock()

		// then: the tree stays pending
		assert.NotZero(t, fx.statusOf(testPhone).PendingSince)
	})
	t.Run("a change in the tech space is not pending", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)

		// when
		fx.TreeChanged(testTech, "accountObject")

		// then
		assert.Zero(t, fx.statusOf(testPhone).PendingSince)
	})
	t.Run("an inactive device is not tracked, and loses what was pending", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		require.NotZero(t, fx.statusOf(testPhone).PendingSince)

		// when
		fx.clock.Advance(activeWindow + time.Hour)
		fx.expire()
		fx.TreeChanged(testSpace, "tree2")

		// then
		assert.Zero(t, fx.statusOf(testPhone).PendingSince)
		assert.Zero(t, fx.pendingTotal)
	})
	t.Run("a set past its bound becomes everything since, cleared by an equal comparison", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		firstAt := fx.clock.Now().Unix()
		for i := 0; i <= maxPendingPerSpace; i++ {
			fx.TreeChanged(testSpace, "tree"+string(rune('a'+i%26))+time.Duration(i).String())
			fx.clock.Advance(time.Second)
		}
		fx.mu.Lock()
		set := fx.devices.devices[testPhone].pending[testSpace]
		allSince, trees, total := set.allSince, len(set.trees), fx.pendingTotal
		fx.mu.Unlock()

		// when: a comparison that still differs, then an equal one
		fx.RoundDone(testSpace, testPhone, false, []string{"other"}, nil)
		stillPending := fx.statusOf(testPhone).PendingSince
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		cleared := fx.statusOf(testPhone).PendingSince

		// then
		assert.Equal(t, firstAt, allSince)
		assert.Zero(t, trees)
		assert.Zero(t, total)
		assert.Equal(t, firstAt, stillPending)
		assert.Zero(t, cleared)
	})
	t.Run("the bound over all sets holds as well", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.mu.Lock()
		fx.pendingTotal = maxPendingTotal
		fx.mu.Unlock()

		// when
		fx.TreeChanged(testSpace, "tree1")

		// then
		fx.mu.Lock()
		set := fx.devices.devices[testPhone].pending[testSpace]
		fx.mu.Unlock()
		assert.NotZero(t, set.allSince)
		assert.Empty(t, set.trees)
	})
	t.Run("the sets of a deleted space are dropped, those of a space not loaded are kept", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged("deletedSpace", "tree1")
		fx.clock.Advance(time.Minute)
		keptAt := fx.clock.Now().Unix()
		fx.TreeChanged("notLoadedSpace", "tree2")
		fx.spaceViews.details["deletedSpace"] = domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeySpaceAccountStatus: domain.Int64(int64(model.SpaceStatus_SpaceDeleted)),
		})

		// when
		fx.dropDeletedSpaces()

		// then
		assert.Equal(t, keptAt, fx.statusOf(testPhone).PendingSince)
	})
}

func TestDevices_Persistence(t *testing.T) {
	t.Run("pending changes and times survive a restart", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		fx.clock.Advance(time.Minute)
		fx.TreeChanged(testSpace, "tree1")
		want := fx.statusOf(testPhone)
		require.NotZero(t, want.PendingSince)
		require.NotZero(t, want.LastSyncedAt)

		// when
		fx = fx.restart(t)
		fx.tick(context.Background(), fx.reports)

		// then
		assert.Equal(t, want, fx.statusOf(testPhone))
	})
	t.Run("a change made after a restart, before the reports are read, is recorded", func(t *testing.T) {
		// given: the phone is known from the last session
		fx := newFixture(t)
		fx.addPhone(t)
		fx = fx.restart(t)
		fx.clock.Advance(time.Minute)
		changedAt := fx.clock.Now().Unix()

		// when: a space reports a change before the loop read anything
		fx.TreeChanged(testSpace, "tree1")

		// then
		assert.Equal(t, changedAt, fx.statusOf(testPhone).PendingSince)
	})
	t.Run("a tree that is already pending causes no write", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		require.NoError(t, fx.flush(context.Background()))

		// when
		fx.TreeChanged(testSpace, "tree1")

		// then
		fx.mu.Lock()
		defer fx.mu.Unlock()
		assert.Empty(t, fx.dirty)
	})
	t.Run("a failed write is retried by the next flush", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		canceled, cancel := context.WithCancel(context.Background())
		cancel()

		// when
		err := fx.flush(canceled)
		fx.mu.Lock()
		stillDirty := len(fx.dirty)
		fx.mu.Unlock()
		require.NoError(t, fx.flush(context.Background()))

		// then
		require.Error(t, err)
		assert.NotZero(t, stillDirty)
		fx = fx.restart(t)
		assert.NotZero(t, fx.statusOf(testPhone).PendingSince)
	})
	t.Run("the state written under another device key is dropped", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		fx.TreeChanged(testSpace, "tree1")

		// when: the device key was regenerated
		fx = fx.restart(t, withLocalPeer("newLocalPeer"))
		knownBefore := len(fx.devices.devices)
		require.NoError(t, fx.flush(context.Background()))
		docs, err := fx.store.ListAllValues(context.Background())

		// then
		require.NoError(t, err)
		assert.Zero(t, knownBefore)
		assert.Empty(t, docs)
	})
	t.Run("pending changes are dropped when the account starts with hosted sync", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")

		// when
		fx = fx.restart(t, withHosted())
		fx = fx.restart(t)

		// then
		assert.Zero(t, fx.statusOf(testPhone).PendingSince)
	})
	t.Run("going to the background writes what is pending before the call returns", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")

		// when
		fx.StateChange(int(domain.CompStateAppWentBackground))

		// then: a service that reads the database now finds the change
		other := newFixture(t, withDb(fx.db))
		assert.NotZero(t, other.statusOf(testPhone).PendingSince)
	})
	t.Run("the cache of the retired devices list is dropped", func(t *testing.T) {
		// given
		db := newTestDb(t)
		retired, err := keyvaluestore.NewJson[string](db, retiredCollection)
		require.NoError(t, err)
		require.NoError(t, retired.Set(context.Background(), "peer", "old device"))

		// when
		newFixture(t, withDb(db))
		_, err = db.OpenCollection(context.Background(), retiredCollection)

		// then
		require.ErrorIs(t, err, anystore.ErrCollectionNotFound)
	})
}

func TestDevices_Settings(t *testing.T) {
	ready := func(fx *fixture) {
		fx.object.EXPECT().Tree().Return(nil)
		fx.object.EXPECT().GetAnalyticsId().Return("analyticsId", nil)
	}
	t.Run("a nickname is written to the account object", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		ready(fx)
		fx.object.EXPECT().SetDeviceName(mock.Anything, testPhone, "Travel phone").Return(nil)

		// when
		err := fx.UpdateName(context.Background(), testPhone, "Travel phone")

		// then
		require.NoError(t, err)
	})
	t.Run("this device can be renamed before its report is stored", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ready(fx)
		fx.object.EXPECT().SetDeviceName(mock.Anything, testLocal, "My laptop").Return(nil)

		// when
		err := fx.UpdateName(context.Background(), testLocal, "My laptop")

		// then
		require.NoError(t, err)
	})
	t.Run("the hidden flag is written to the account object", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		ready(fx)
		fx.object.EXPECT().SetDeviceHidden(mock.Anything, testPhone, true).Return(nil)

		// when
		err := fx.SetHidden(context.Background(), testPhone, true)

		// then
		require.NoError(t, err)
	})
	t.Run("an unknown device is refused once the reports are read, and not ready before", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when
		before := fx.UpdateName(context.Background(), "nobody", "name")
		fx.tick(context.Background(), fx.reports)
		afterName := fx.UpdateName(context.Background(), "nobody", "name")
		afterHidden := fx.SetHidden(context.Background(), "nobody", true)

		// then
		require.ErrorIs(t, before, ErrNotReady)
		require.ErrorIs(t, afterName, ErrUnknownDevice)
		require.ErrorIs(t, afterHidden, ErrUnknownDevice)
	})
	t.Run("nothing is written to an account object that is a bare root", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.object.EXPECT().Tree().Return(nil)
		fx.object.EXPECT().GetAnalyticsId().Return("", nil)

		// when
		err := fx.UpdateName(context.Background(), testPhone, "Travel phone")

		// then: SetDeviceName has no expectation, so a call would fail the test
		require.Error(t, err)
	})
	t.Run("settings are read and the observer registered in one visit", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.object.EXPECT().DeviceSettings(mock.Anything).Return(map[string]domain.DeviceSettings{testPhone: {Name: "Travel phone"}}, nil)
		fx.object.EXPECT().SetDevicesObserver(mock.Anything).Return()

		// when
		ok := fx.readSettings(context.Background(), fx.account, true)

		// then
		assert.True(t, ok)
		assert.Equal(t, "Travel phone", fx.statusOf(testPhone).Nickname)
	})
}

func TestDevices_Events(t *testing.T) {
	// startLoop runs the service with an account object that has no device
	// settings, and waits until the start has been announced and nothing
	// more is on its way: the announcer then waits for the next change.
	quiet := func(fx *fixture) {
		// every wait the announcer is in is ended, until it takes no more:
		// it then waits for a change
		for i := 0; i < 50 && fx.passEventInterval(); i++ {
		}
	}
	startLoop := func(t *testing.T, fx *fixture) {
		fx.object.EXPECT().DeviceSettings(mock.Anything).Return(map[string]domain.DeviceSettings{}, nil).Maybe()
		fx.object.EXPECT().SetDevicesObserver(mock.Anything).Return().Maybe()
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.eventCount() >= 1 }, 3*time.Second, 10*time.Millisecond)
		quiet(fx)
	}
	eventually := func(t *testing.T, fx *fixture, want int) bool {
		return assert.Eventually(t, func() bool { return fx.eventCount() == want }, 3*time.Second, 5*time.Millisecond)
	}
	never := func(t *testing.T, fx *fixture, moreThan int) bool {
		return assert.Never(t, func() bool { return fx.eventCount() > moreThan }, 300*time.Millisecond, 10*time.Millisecond)
	}

	t.Run("a change is announced at once, and what follows within the interval with one more event after it", func(t *testing.T) {
		// given
		fx := newFixture(t)
		startLoop(t, fx)
		start := fx.eventCount()

		// when, then: the first change goes out at once
		fx.notify()
		require.True(t, eventually(t, fx, start+1))

		// changes within the interval are held back, however many
		fx.notify()
		fx.notify()
		fx.notify()
		require.True(t, never(t, fx, start+1))

		// and go out as one event when the interval has passed
		fx.passEventInterval()
		require.True(t, eventually(t, fx, start+2))

		// an interval without a change sends nothing
		fx.passEventInterval()
		require.True(t, never(t, fx, start+2))

		// every event is the empty invalidation
		fx.eventsMu.Lock()
		defer fx.eventsMu.Unlock()
		for _, e := range fx.events {
			require.Len(t, e.Messages, 1)
			assert.Equal(t, &pb.EventDeviceListChanged{}, e.Messages[0].GetDeviceListChanged())
		}
	})
	t.Run("what changes a row is announced", func(t *testing.T) {
		// given
		fx := newFixture(t)
		startLoop(t, fx)
		announced := func(change func()) bool {
			quiet(fx)
			before := fx.eventCount()
			change()
			return assert.Eventually(t, func() bool { return fx.eventCount() > before }, 3*time.Second, 5*time.Millisecond)
		}

		// then
		assert.True(t, announced(func() { fx.addPhone(t) }), "report")
		assert.True(t, announced(func() {
			fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: testPhone})
		}), "connect")
		assert.True(t, announced(func() {
			fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: testPhone})
		}), "disconnect")
		assert.True(t, announced(func() { fx.TreeChanged(testSpace, "tree1") }), "pending change")
		assert.True(t, announced(func() { fx.RoundDone(testSpace, testPhone, false, nil, nil) }), "confirmed")
		assert.True(t, announced(func() {
			fx.applySettings(map[string]domain.DeviceSettings{testPhone: {Name: "Travel phone"}})
		}), "nickname")
		assert.True(t, announced(func() {
			fx.clock.Advance(activeWindow + time.Hour)
			fx.expire()
		}), "turned inactive")
	})
	t.Run("a connection is announced once more, twelve seconds later", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		startLoop(t, fx)

		// when: the connection event comes before the pool has the connection
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: testPhone})
		fx.lateMu.Lock()
		delay, late := fx.lateDelay, fx.lateFunc
		fx.lateMu.Unlock()
		require.NotNil(t, late)
		quiet(fx)
		before := fx.eventCount()
		late()

		// then
		assert.Equal(t, lateConnectDelay, delay)
		assert.True(t, eventually(t, fx, before+1))
	})
	t.Run("what changes no row is not announced", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.object.EXPECT().DeviceSettings(mock.Anything).Return(map[string]domain.DeviceSettings{testPhone: {Name: "Travel phone"}}, nil).Maybe()
		startLoop(t, fx)
		before := fx.eventCount()

		// when: a stranger connects, the account object changes without a
		// device setting changing, an equal comparison follows an equal one
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: "memberPeer"})
		fx.applySettings(map[string]domain.DeviceSettings{testPhone: {Name: "Travel phone"}})
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		fx.RoundDone(testSpace, testPhone, false, nil, nil)

		// then
		assert.True(t, never(t, fx, before))
	})
	t.Run("an event is sent with the state mutex free", func(t *testing.T) {
		// given: the mobile sender delivers events inline, and a client may
		// ask for the list from its handler
		fx := newFixture(t)
		fx.sender.ExpectedCalls = nil
		free := make(chan bool, 16)
		fx.sender.EXPECT().Broadcast(mock.Anything).Run(func(*pb.Event) {
			// not List itself: with the mutex held it would block here for
			// ever, and the test with it
			if fx.mu.TryLock() {
				fx.mu.Unlock()
				free <- true
				return
			}
			free <- false
		}).Maybe()
		// only the announcer runs: the loop takes the mutex for its own
		// work, which the probe could not tell from a send under the mutex
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go fx.announce(ctx)

		// when
		fx.notify()

		// then
		select {
		case ok := <-free:
			assert.True(t, ok, "the state mutex is held while an event is sent")
		case <-time.After(5 * time.Second):
			t.Fatal("no event was sent")
		}
	})
	t.Run("close does not wait for an event that is being delivered", func(t *testing.T) {
		// given: a client's handler that does not return. On mobile it
		// calls into heart, and that call waits for the account stop, which
		// holds its lock while it closes this service.
		fx := newFixture(t)
		fx.sender.ExpectedCalls = nil
		delivering, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		fx.sender.EXPECT().Broadcast(mock.Anything).Run(func(*pb.Event) {
			once.Do(func() { close(delivering) })
			<-release
		}).Maybe()
		// runs before the fixture's own cleanup: whatever happened, the
		// handler returns and nothing is left hanging
		t.Cleanup(func() { close(release) })
		fx.object.EXPECT().DeviceSettings(mock.Anything).Return(map[string]domain.DeviceSettings{}, nil).Maybe()
		fx.object.EXPECT().SetDevicesObserver(mock.Anything).Return().Maybe()
		require.NoError(t, fx.Run(context.Background()))
		select {
		case <-delivering:
		case <-time.After(5 * time.Second):
			t.Fatal("no event was sent")
		}

		// when
		closed := make(chan error, 1)
		go func() { closed <- fx.Close(context.Background()) }()

		// then
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Close waits for the event that is being delivered")
		}
	})
	t.Run("a new session is told to ask for the list", func(t *testing.T) {
		// given
		fx := newFixture(t)
		var sent []string
		fx.sender.EXPECT().SendToSession("token", mock.Anything).Run(func(token string, e *pb.Event) {
			if e.Messages[0].GetDeviceListChanged() != nil {
				sent = append(sent, token)
			}
		})

		// when
		err := fx.sendListChangedToSession(session.NewContext(session.WithSession("token")))

		// then
		require.NoError(t, err)
		assert.Equal(t, []string{"token"}, sent)
	})
}

func TestDevices_Lifecycle(t *testing.T) {
	t.Run("close of a service that was never initialised", func(t *testing.T) {
		// given
		service := NewDevices()

		// when
		err := service.Close(context.Background())

		// then
		require.NoError(t, err)
	})
	t.Run("close of a service that was initialised and never run, twice", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when
		first := fx.Close(context.Background())
		second := fx.Close(context.Background())

		// then
		require.NoError(t, first)
		require.NoError(t, second)
	})
	t.Run("close stops the loop and unsubscribes", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.object.EXPECT().DeviceSettings(mock.Anything).Return(map[string]domain.DeviceSettings{}, nil).Maybe()
		fx.object.EXPECT().SetDevicesObserver(mock.Anything).Return().Maybe()
		require.NoError(t, fx.Run(context.Background()))
		require.Eventually(t, func() bool { return fx.reports.setCount() == 1 }, 3*time.Second, 10*time.Millisecond)

		// when
		err := fx.Close(context.Background())

		// then
		require.NoError(t, err)
		fx.reports.mu.Lock()
		defer fx.reports.mu.Unlock()
		assert.Nil(t, fx.reports.observer)
	})
	t.Run("late callbacks after close change nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		require.NoError(t, fx.Close(context.Background()))
		eventsBefore := fx.eventCount()

		// when: a space, a peer and the tech space still report while the app closes
		fx.TreeChanged(testSpace, "tree1")
		fx.RoundDone(testSpace, testPhone, false, nil, nil)
		fx.RoundDone(testSpace, "node", true, nil, nil)
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: testPhone})
		fx.report(t, testTablet, deviceReport{Model: "iPad"}, fx.clock.Now())
		fx.sendListChanged()

		// then
		got := fx.statusOf(testPhone)
		assert.Zero(t, got.PendingSince)
		assert.Zero(t, got.LastSyncedAt)
		assert.Nil(t, fx.statusOf(testTablet))
		assert.Zero(t, fx.statusOf(testLocal).LastCloudSyncAt)
		assert.Equal(t, eventsBefore, fx.eventCount())
		fx.mu.Lock()
		defer fx.mu.Unlock()
		assert.Empty(t, fx.dirty)
		assert.Nil(t, fx.stopLateEvent)
	})
}

func TestReportDue(t *testing.T) {
	now := testStart
	base := deviceReport{Model: "MacBook Air (M2, 2022)", AppVersion: "0.52.3", LastCloudSyncAt: 100}
	withCloud := func(at int64) deviceReport {
		r := base
		r.LastCloudSyncAt = at
		return r
	}
	for _, tc := range []struct {
		name        string
		stored      deviceReport
		storedKnown bool
		storedAge   time.Duration
		current     deviceReport
		want        bool
	}{
		{name: "no stored row", current: base, want: true},
		{name: "nothing changed", stored: base, storedKnown: true, storedAge: time.Hour, current: base, want: false},
		{name: "a field changed", stored: base, storedKnown: true, current: deviceReport{Model: "MacBook Air (M2, 2022)", AppVersion: "0.53.0", LastCloudSyncAt: 100}, want: true},
		{name: "row older than a day", stored: base, storedKnown: true, storedAge: reportMaxAge, current: base, want: true},
		{name: "cloud time moved, row is fresh", stored: base, storedKnown: true, storedAge: time.Minute, current: withCloud(200), want: false},
		{name: "cloud time moved, row is fifteen minutes old", stored: base, storedKnown: true, storedAge: reportMinInterval, current: withCloud(200), want: true},
		{name: "first cloud time", stored: withCloud(0), storedKnown: true, storedAge: time.Minute, current: withCloud(200), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := reportDue(tc.stored, tc.storedKnown, now.Add(-tc.storedAge), tc.current, now)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDevices_SettingsRefresh(t *testing.T) {
	t.Run("a failed read stays due until one succeeds", func(t *testing.T) {
		// given: the phone was hidden on another device, and the read that
		// follows fails
		fx := newFixture(t)
		fx.addPhone(t)
		reader := &settingsReader{d: fx.devices, account: fx.account}
		fx.account.err = errors.New("account object is busy")

		// when
		reader.changed(context.Background())
		afterFailure := fx.statusOf(testPhone).Hidden
		dueAfterFailure := reader.due
		// the next tick retries, and now the read works
		fx.account.err = nil
		fx.object.EXPECT().DeviceSettings(mock.Anything).Return(map[string]domain.DeviceSettings{testPhone: {Hidden: true}}, nil).Once()
		fx.object.EXPECT().SetDevicesObserver(mock.Anything).Return().Once()
		reader.retry(context.Background())
		// and a tick with nothing due reads nothing: the mock would fail it
		reader.retry(context.Background())

		// then
		assert.False(t, afterFailure)
		assert.True(t, dueAfterFailure)
		assert.True(t, fx.statusOf(testPhone).Hidden)
		assert.False(t, reader.due)
		assert.True(t, reader.observing)
	})
	t.Run("a nickname longer than the bound is cut, on write and on read", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		long := strings.Repeat("ж", maxTextLen+50)
		want := strings.Repeat("ж", maxTextLen)
		fx.object.EXPECT().Tree().Return(nil)
		fx.object.EXPECT().GetAnalyticsId().Return("analyticsId", nil)
		fx.object.EXPECT().SetDeviceName(mock.Anything, testPhone, want).Return(nil)

		// when
		err := fx.UpdateName(context.Background(), testPhone, long)
		fx.applySettings(map[string]domain.DeviceSettings{testPhone: {Name: long}})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.statusOf(testPhone).Nickname)
	})
	t.Run("an account object with heads beyond its root and no analytics id is written to", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		tree := mock_objecttree.NewMockObjectTree(gomock.NewController(t))
		tree.EXPECT().Root().Return(&objecttree.Change{Id: "root"})
		tree.EXPECT().Heads().Return([]string{"head"})
		fx.object.EXPECT().Tree().Return(tree)
		fx.object.EXPECT().SetDeviceHidden(mock.Anything, testPhone, true).Return(nil)

		// when
		err := fx.SetHidden(context.Background(), testPhone, true)

		// then
		require.NoError(t, err)
	})
}

func TestDevices_LiveDevice(t *testing.T) {
	t.Run("a connected device is online and active, whatever its evidence", func(t *testing.T) {
		// given: the phone's only report is older than the active window
		fx := newFixture(t)
		fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro"}, testStart.Add(-activeWindow-time.Hour))
		fx.pool.disconnect(testPhone)
		offline := fx.statusOf(testPhone)

		// when
		fx.pool.connect(testPhone)
		got := fx.statusOf(testPhone)

		// then
		assert.False(t, offline.Active)
		assert.True(t, got.Online)
		assert.True(t, got.Active)
	})
	t.Run("a device that was connected before its old report was read is tracked", func(t *testing.T) {
		// given: the connection came first, and its event was a stranger's
		fx := newFixture(t)
		fx.pool.connect(testPhone)
		fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: testPhone})

		// when: the report that is then read is older than the active window
		fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro"}, testStart.Add(-activeWindow-time.Hour))
		fx.TreeChanged(testSpace, "tree1")

		// then: a change made now is pending for it
		assert.NotZero(t, fx.statusOf(testPhone).PendingSince)
	})
}

func TestDecodeReport(t *testing.T) {
	long := strings.Repeat("я", maxTextLen+10)
	for _, tc := range []struct {
		name    string
		data    string
		want    deviceReport
		wantErr bool
	}{
		{name: "a report", data: `{"model":"iPhone 17 Pro","kind":"phone","lastCloudSyncAt":100,"future":"field"}`, want: deviceReport{Model: "iPhone 17 Pro", Kind: "phone", LastCloudSyncAt: 100}},
		{name: "an empty object", data: `{}`, want: deviceReport{}},
		{name: "null is no report", data: `null`, wantErr: true},
		{name: "a number is no report", data: `42`, wantErr: true},
		{name: "an array is no report", data: `[{"model":"x"}]`, wantErr: true},
		{name: "nothing is no report", data: ``, wantErr: true},
		{name: "broken", data: `{"model":`, wantErr: true},
		{name: "a negative time is no time", data: `{"lastCloudSyncAt":-5}`, want: deviceReport{}},
		{name: "a long text is cut", data: `{"model":"` + long + `","hostname":"` + long + `"}`, want: deviceReport{Model: strings.Repeat("я", maxTextLen), Hostname: strings.Repeat("я", maxTextLen)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeReport([]byte(tc.data))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestHostedSync(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode pb.RpcAccountNetworkMode
		env  string
		want bool
	}{
		{name: "default network, variable not set", mode: pb.RpcAccount_DefaultConfig, env: "", want: true},
		{name: "default network, variable set to 1", mode: pb.RpcAccount_DefaultConfig, env: "1", want: true},
		{name: "default network, variable set to 0", mode: pb.RpcAccount_DefaultConfig, env: "0", want: false},
		{name: "custom network, variable set to 0", mode: pb.RpcAccount_CustomConfig, env: "0", want: false},
		{name: "local only, variable not set", mode: pb.RpcAccount_LocalOnly, env: "", want: false},
		{name: "local only, variable set to 1", mode: pb.RpcAccount_LocalOnly, env: "1", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(hostedSyncEnv, tc.env)
			got := hostedSync(&config.Config{NetworkMode: tc.mode})
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDevices_RunCancelled(t *testing.T) {
	t.Run("a start that was cancelled starts nothing, and close has nothing to stop", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// when
		runErr := fx.Run(ctx)
		closeErr := fx.Close(context.Background())

		// then
		require.ErrorIs(t, runErr, context.Canceled)
		require.NoError(t, closeErr)
		fx.mu.Lock()
		defer fx.mu.Unlock()
		assert.Nil(t, fx.cancel)
	})
	t.Run("close right after run, with the tech space not there yet", func(t *testing.T) {
		// given: the loop waits for a tech space that never comes
		fx := newFixture(t)
		fx.devices.techSpace = func(ctx context.Context) (reportStore, accountObjects, error) {
			<-ctx.Done()
			return nil, nil, fmt.Errorf("get tech space: %w", ctx.Err())
		}
		require.NoError(t, fx.Run(context.Background()))

		// when
		closed := make(chan error, 1)
		go func() { closed <- fx.Close(context.Background()) }()

		// then
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not return")
		}
	})
}

// brokenDb is a database whose collections cannot be opened or made.
type brokenDb struct {
	anystore.DB
}

func (brokenDb) Collection(context.Context, string, ...anystore.CollectionOptions) (anystore.Collection, error) {
	return nil, errors.New("disk is full")
}

func (brokenDb) OpenCollection(context.Context, string) (anystore.Collection, error) {
	return nil, errors.New("disk is full")
}

// stuckRetiredDb is a database whose retired devices cache cannot be dropped.
type stuckRetiredDb struct {
	anystore.DB
}

func (db stuckRetiredDb) OpenCollection(ctx context.Context, name string) (anystore.Collection, error) {
	coll, err := db.DB.OpenCollection(ctx, name)
	if err != nil || name != retiredCollection {
		return coll, err
	}
	return stuckCollection{Collection: coll}, nil
}

type stuckCollection struct {
	anystore.Collection
}

func (stuckCollection) Drop(context.Context) error {
	return errors.New("collection is in use")
}

func TestDevices_OpenState(t *testing.T) {
	t.Run("when the store cannot be opened the service runs in memory", func(t *testing.T) {
		// given
		fx := newFixture(t)
		d := newDevices()
		d.localPeerId, d.accountId, d.techSpaceId = testLocal, testAccount, testTech
		d.now = fx.clock.Now

		// when
		d.openState(context.Background(), brokenDb{DB: fx.db})
		data, err := json.Marshal(deviceReport{Model: "iPhone 17 Pro"})
		require.NoError(t, err)
		d.onReport(reportKey, keyvalueservice.Value{Data: data, TimestampMicro: fx.clock.Now().UnixMicro(), PeerId: testPhone, Identity: testAccount})
		d.TreeChanged(testSpace, "tree1")
		d.StateChange(int(domain.CompStateAppWentBackground))
		statuses, _ := d.List(context.Background())
		closeErr := d.Close(context.Background())

		// then
		require.Len(t, statuses, 2)
		assert.Equal(t, fx.clock.Now().Unix(), statuses[1].PendingSince)
		require.NoError(t, closeErr)
		assert.True(t, d.stateLost)
	})
	t.Run("a retired devices cache that cannot be dropped is left, and the state is saved", func(t *testing.T) {
		// given
		db := newTestDb(t)
		retired, err := keyvaluestore.NewJson[string](db, retiredCollection)
		require.NoError(t, err)
		require.NoError(t, retired.Set(context.Background(), "peer", "old device"))

		// when
		store, err := openStore(context.Background(), stuckRetiredDb{DB: db})
		require.NoError(t, err)
		require.NoError(t, store.Set(context.Background(), selfDocId, []byte("{}")))
		got, getErr := store.Get(context.Background(), selfDocId)

		// then
		require.NoError(t, getErr)
		assert.Equal(t, []byte("{}"), got)
	})
}

func TestDevices_ListTimes(t *testing.T) {
	t.Run("an inactive device shows no pending changes", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.addPhone(t)
		fx.TreeChanged(testSpace, "tree1")
		require.NotZero(t, fx.statusOf(testPhone).PendingSince)

		// when: the window passes, and the list is asked for before the tick
		fx.clock.Advance(activeWindow + time.Hour)
		got := fx.statusOf(testPhone)

		// then
		assert.False(t, got.Active)
		assert.Zero(t, got.PendingSince)
	})
	t.Run("a time before the release is unknown", func(t *testing.T) {
		// given: a clock that is years behind, here and on the phone
		old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		fx := newFixture(t, withClock(old))
		fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro", LastCloudSyncAt: old.Unix()}, old)
		fx.pool.connect(testPhone)

		// when
		fx.TreeChanged(testSpace, "tree1")
		fx.RoundDone("space2", testPhone, false, nil, nil)
		fx.RoundDone(testSpace, "node", true, nil, nil)
		phone, own := fx.statusOf(testPhone), fx.statusOf(testLocal)

		// then
		assert.Zero(t, phone.LastCloudSyncAt)
		assert.Zero(t, phone.LastSyncedAt)
		assert.Zero(t, phone.PendingSince)
		assert.Zero(t, own.LastCloudSyncAt)
	})
	t.Run("a row signed before 1970 shows no cloud sync time", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when
		fx.report(t, testPhone, deviceReport{Model: "iPhone 17 Pro"}, time.Unix(-100, 0))

		// then
		assert.Zero(t, fx.statusOf(testPhone).LastCloudSyncAt)
	})
	t.Run("the release day itself is a time", func(t *testing.T) {
		assert.Equal(t, releaseCutoff, sinceRelease(releaseCutoff))
		assert.Zero(t, sinceRelease(releaseCutoff-1))
		assert.Equal(t, time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC).Unix(), releaseCutoff)
	})
}
