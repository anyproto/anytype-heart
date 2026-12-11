package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/pool"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/device/deviceinfo"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
	"github.com/anyproto/anytype-heart/pkg/lib/initialparams"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/techspace"
	"github.com/anyproto/anytype-heart/util/keyvaluestore"
)

/*
The device list: the devices of the account, and for each one what this
device knows of how far it is in sync.

Where the data comes from:
  - the roster: every device writes a report, a row of its own in the Tech
    Space's key-value store (report.go). A device is listed once its row is
    here, and only such a device counts as an own device.
  - nickname and hidden flag: documents in the account Object, set from any
    device (accountobject/devices.go).
  - the direct sync state: what this device observed itself, kept in the
    common database and never synced (syncstate.go).
  - online: asked from the connection pool when the list is asked for.

The list is pulled: List composes it when called and waits for nothing. A
change is announced with an empty Event.Device.ListChanged, and the client
calls List again. The event carries no device data, since events reach every
session and the list is for full sessions only.

All state is in maps under one mutex, a leaf: nothing is read, written, sent
or called back while it is held.

Three goroutines run while the account does:
  - the loop reads and writes the reports and reads the settings;
  - the flusher saves the state, so that slow reads never delay a save;
  - the announcer sends the events. Close does not wait for it: on mobile an
    event is delivered inline, the client may call back into heart from its
    handler, and that call waits for the lock the account stop holds while
    it closes this service.

The old devices list (a devices Object in the Tech Space, with a cache in the
common database) is retired: this service neither reads nor writes it. The
Object's changes still apply (state.AddDevice and the DeviceAdd/DeviceUpdate
change types), since older clients keep writing them.
*/

const deviceService = "deviceService"

var log = logging.Logger(deviceService)

const (
	// hostedSyncEnv turns hosted sync off for the device list when set to
	// "0". It is a debug switch: it changes what the list reports, not how
	// heart syncs.
	hostedSyncEnv = "ANYTYPE_HOSTED_SYNC"

	tickInterval = time.Minute
	// eventInterval is the least time between two list-changed events
	eventInterval = time.Second
	// lateConnectDelay is how long after a connection event one more
	// list-changed event is sent: the event comes before the pool has the
	// connection, which can take ten seconds, and List asks the pool
	lateConnectDelay = 12 * time.Second
	// pickTimeout bounds one pool lookup: it never dials, but it waits for a
	// dial in flight for the same peer
	pickTimeout = 50 * time.Millisecond
	// settingTimeout bounds the write of a setting: the wait for the Tech
	// Space, the open of the account Object and the push of the change. A
	// caller without a deadline (the mobile bridge) must not hang on it.
	settingTimeout = 5 * time.Second
)

var (
	// ErrUnknownDevice is returned for a device id that has no report.
	ErrUnknownDevice = errors.New("unknown device")
	// ErrNotReady is returned while the reports have not been read yet, so
	// that an id cannot be told from an unknown one.
	ErrNotReady = errors.New("device list is not ready")
)

type Service interface {
	app.ComponentRunnable
	// List returns the device list as it is now.
	List(ctx context.Context) (statuses []*model.DeviceStatus, mode model.DeviceStatusSyncMode)
	// UpdateName sets the nickname of a device; "" removes it.
	UpdateName(ctx context.Context, id, name string) error
	// SetHidden hides a device from the list, or shows it again.
	SetHidden(ctx context.Context, id string, hidden bool) error
}

// accountObjects gives access to the account Object.
type accountObjects interface {
	DoAccountObject(ctx context.Context, apply func(accountObject techspace.AccountObject) error) error
}

// peerPicker is the part of the connection pool the list needs.
type peerPicker interface {
	Pick(ctx context.Context, id string) (peer.Peer, error)
}

// spaceViews tells what is known of a space's view.
type spaceViews interface {
	GetSpaceViewDetails(spaceId string) (*domain.Details, error)
}

// observerRegistry is the peer observer fan-out (net/peerobservermux).
type observerRegistry interface {
	Add(o peerobserver.Observer)
}

func NewDevices() Service {
	return newDevices()
}

func newDevices() *devices {
	return &devices{
		devices:   map[string]*deviceState{},
		tracked:   map[string]*deviceState{},
		settings:  map[string]domain.DeviceSettings{},
		dirty:     map[string]struct{}{},
		flushing:  make(chan struct{}, 1),
		changed:   make(chan struct{}, 1),
		settingsC: make(chan struct{}, 1),
		reportNow: make(chan struct{}, 1),
		now:       time.Now,
		after:     time.After,
		afterFunc: func(delay time.Duration, f func()) (stop func()) {
			timer := time.AfterFunc(delay, f)
			return func() { timer.Stop() }
		},
	}
}

type devices struct {
	// set in Init and read-only after it
	localPeerId string
	accountId   string
	techSpaceId string
	hosted      bool
	platform    string
	appVersion  string
	store       keyvaluestore.Store[[]byte]
	// stateLost: the saved state could not be opened or read. Nothing is
	// saved in this run (openState, loadState).
	stateLost   bool
	pool        peerPicker
	eventSender event.Sender
	spaceViews  spaceViews
	// techSpace waits for the Tech Space and returns its key-value service
	// and the access to the account Object
	techSpace func(ctx context.Context) (reportStore, accountObjects, error)
	// detect finds out what this device is
	detect func(ctx context.Context) deviceinfo.Info
	// the clock and the timers, replaced in tests
	now       func() time.Time
	after     func(delay time.Duration) <-chan time.Time
	afterFunc func(delay time.Duration, f func()) (stop func())

	// flushing is held by the one flush that runs (flush)
	flushing chan struct{}

	// mu guards everything below. It is a leaf: no I/O, no callback and no
	// event send while it is held.
	mu sync.Mutex
	// closed: the account run this service belongs to is over. Every
	// callback checks it first: the peer observer cannot be removed, and a
	// space may still report while the app closes.
	closed bool
	// devices are the other devices of the account, by peer id: the roster,
	// and the devices of the saved state whose row has not been read yet
	devices map[string]*deviceState
	// tracked are the devices of them that are active: a local change is
	// pending for these (afterEvidenceLocked)
	tracked map[string]*deviceState
	// rosterLoaded: the reports have been read once
	rosterLoaded bool
	// settings are the nicknames and hidden flags, by peer id
	settings map[string]domain.DeviceSettings
	// local is what this device is
	local deviceinfo.Info
	// ownReport is this device's stored row, ownReportTs its timestamp in
	// microseconds
	ownReport      deviceReport
	ownReportTs    int64
	ownReportKnown bool
	// cloudSyncAt is this device's latest equal comparison with a node in a
	// content space; savedCloudSyncAt the value last marked to be saved
	cloudSyncAt      int64
	savedCloudSyncAt int64
	// pendingTotal counts the pending trees of all devices
	pendingTotal int
	// dirty are the ids of the documents to write or delete (flush)
	dirty map[string]struct{}
	// stopLateEvent cancels the one more list-changed event that follows a
	// connection
	stopLateEvent func()
	// cancel ends the goroutines Run started; nil when Run did not start
	// them
	cancel context.CancelFunc
	// reports is the store the subscription was made on, to undo it
	reports reportStore

	// joined counts what Close waits for: the loop, the flusher and the
	// lookups after a closed connection. Not the announcer.
	joined sync.WaitGroup

	// signals, each of one slot: to the announcer, and to the loop
	changed   chan struct{}
	settingsC chan struct{}
	reportNow chan struct{}
}

func (d *devices) Name() (name string) {
	return deviceService
}

func (d *devices) Init(a *app.App) error {
	spaceService := app.MustComponent[space.Service](a)
	walletService := a.MustComponent(wallet.CName).(wallet.Wallet)
	cfg := app.MustComponent[*config.Config](a)
	provider := app.MustComponent[anystoreprovider.Provider](a)

	d.localPeerId = walletService.GetDevicePrivkey().GetPublic().PeerId()
	d.accountId = walletService.GetAccountPrivkey().GetPublic().Account()
	d.techSpaceId = spaceService.TechSpaceId()
	d.hosted = hostedSync(cfg)
	params := initialparams.Get()
	d.platform, d.appVersion = params.Platform, params.Version
	d.detect = func(ctx context.Context) deviceinfo.Info {
		return deviceinfo.Detect(ctx, params.DeviceModel, params.DeviceKind)
	}
	d.eventSender = app.MustComponent[event.Sender](a)
	d.pool = a.MustComponent(pool.CName).(pool.Pool)
	d.spaceViews = app.MustComponent[objectstore.ObjectStore](a)
	d.techSpace = func(ctx context.Context) (reportStore, accountObjects, error) {
		techSpace, err := spaceService.GetTechSpace(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("get tech space: %w", err)
		}
		account := spaceService.TechSpace()
		if account == nil {
			return nil, nil, errors.New("tech space is not started")
		}
		return techSpace.KeyValueService(), account, nil
	}

	d.openState(context.Background(), provider.GetCommonDb())

	if registry, ok := a.Component(peerobserver.CName).(observerRegistry); ok {
		registry.Add(d)
	}
	if hooks, err := app.GetComponent[session.HookRunner](a); err == nil {
		hooks.RegisterHook(d.sendListChangedToSession)
	}
	return nil
}

// openState opens the saved state and loads it. The state is this device's
// own observations: when it cannot be opened or read, the list starts over
// and keeps what it learns in memory for this run, which is no reason to fail
// the account start.
func (d *devices) openState(ctx context.Context, db anystore.DB) {
	store, err := openStore(ctx, db)
	if err != nil {
		d.stateLost = true
		log.Errorf("device list: runs without its saved state: %v", err)
		return
	}
	d.store = store
	if err = d.loadState(ctx); err != nil {
		log.Errorf("device list: %v", err)
	}
}

// hostedSync says whether the account syncs through nodes. With it off, the
// devices sync only with each other, and the list warns about a device that
// may lack this device's changes. This is the one place that decides the
// mode.
func hostedSync(cfg *config.Config) bool {
	if cfg.IsLocalOnlyMode() {
		return false
	}
	return os.Getenv(hostedSyncEnv) != "0"
}

// Run starts the service's goroutines and returns at once. The context is
// the account start's: when that start was canceled already, nothing is
// started, and Close finds nothing to stop.
func (d *devices) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("run device service: %w", err)
	}
	// the goroutines outlive the start, so they get a context of their own
	runCtx, cancel := context.WithCancel(context.Background())
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		cancel()
		return nil
	}
	d.cancel = cancel
	d.joined.Add(2)
	d.mu.Unlock()
	go d.loop(runCtx)
	go d.flushLoop(runCtx)
	go d.announce(runCtx)
	return nil
}

// Close ends the account run. It must cope with a service whose Init or Run
// failed or never ran: the app closes every component when a later one fails
// to start.
//
// It does not wait for the announcer. An event that is being delivered may
// be blocked in a client's handler that waits for this very Close to finish.
func (d *devices) Close(context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	cancel := d.cancel
	if d.stopLateEvent != nil {
		d.stopLateEvent()
	}
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	d.joined.Wait()
	// read after the loop ended: the loop sets it
	d.mu.Lock()
	reports := d.reports
	d.mu.Unlock()
	if reports != nil {
		if err := reports.UnsubscribeFromKey(reportKey, reportSubscription); err != nil {
			log.Warnf("unsubscribe from device reports: %v", err)
		}
	}
	// the account Object clears its observer when it closes
	d.markStampsDirty()
	ctx, cancelFlush := context.WithTimeout(context.Background(), stateFlushTimeout)
	defer cancelFlush()
	if err := d.flush(ctx); err != nil {
		return fmt.Errorf("close device service: %w", err)
	}
	return nil
}

// StateChange is called when the app changes its state. Going to the
// background, the OS may suspend the process as soon as the call returns, so
// what is pending is written before: the durability component, which runs
// after this one, then makes it power-safe.
func (d *devices) StateChange(state int) {
	if domain.CompState(state) != domain.CompStateAppWentBackground {
		return
	}
	// the budget starts here: it covers everything this call does
	ctx, cancel := context.WithTimeout(context.Background(), backgroundFlushTimeout)
	defer cancel()
	d.markStampsDirty()
	if err := d.flush(ctx); err != nil {
		log.Warnf("device list: going to the background: %v", err)
	}
}

// flushLoop saves the state every stateFlushInterval. It has a goroutine of
// its own: the loop can wait long for the account Object or the Tech Space,
// and what is pending must reach the disk meanwhile.
func (d *devices) flushLoop(ctx context.Context) {
	defer d.joined.Done()
	ticker := time.NewTicker(stateFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			flushCtx, cancel := context.WithTimeout(ctx, stateFlushTimeout)
			if err := d.flush(flushCtx); err != nil && ctx.Err() == nil {
				log.Warnf("device list: %v", err)
			}
			cancel()
		}
	}
}

// announce sends the list-changed events: one at once when the list
// changed, and then none for eventInterval, after which whatever changed
// meanwhile is announced with one more.
//
// Nobody waits for this goroutine. Broadcast runs the mobile client's
// handler inline, the handler may call into heart, and during an account
// stop that call waits for the stop to finish. The event is an invalidation
// without content, so nothing is lost when one is late or, at the end of an
// account run, never sent.
func (d *devices) announce(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.changed:
		}
		d.sendListChanged()
		select {
		case <-ctx.Done():
			return
		case <-d.after(eventInterval):
		}
	}
}

// loop reads and writes the reports and reads the settings.
func (d *devices) loop(ctx context.Context) {
	defer d.joined.Done()

	info := d.detect(ctx)
	d.mu.Lock()
	d.local = info
	d.mu.Unlock()

	// blocks until the account has its Tech Space, which on a device that
	// joins the account is when it was pulled
	reports, account, err := d.techSpace(ctx)
	for err != nil {
		if ctx.Err() != nil {
			// the account stops, or its start was canceled: nothing to
			// report
			return
		}
		log.Warnf("device list: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(tickInterval):
		}
		reports, account, err = d.techSpace(ctx)
	}
	// subscribed before the first read: a subscription has no replay, and a
	// row written between the two would be missed until the next tick
	if err = reports.SubscribeForKey(reportKey, reportSubscription, d.onReport); err != nil {
		log.Warnf("subscribe to device reports: %v", err)
	} else {
		d.mu.Lock()
		d.reports = reports
		d.mu.Unlock()
	}

	settings := &settingsReader{d: d, account: account}
	settings.changed(ctx)
	d.tick(ctx, reports)

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			settings.retry(ctx)
			d.tick(ctx, reports)
		case <-d.reportNow:
			if err := d.writeReport(ctx, reports); err != nil && ctx.Err() == nil {
				log.Warnf("device list: %v", err)
			}
		case <-d.settingsC:
			settings.changed(ctx)
		}
	}
}

// tick is the service's periodic pass: it reads the reports again, which
// brings in a row that could not be read before, writes this device's report
// when it is due, and lets go of what no longer needs tracking.
func (d *devices) tick(ctx context.Context, reports reportStore) {
	if err := d.readReports(ctx, reports); err != nil && ctx.Err() == nil {
		log.Warnf("device list: %v", err)
	}
	if err := d.writeReport(ctx, reports); err != nil && ctx.Err() == nil {
		log.Warnf("device list: %v", err)
	}
	d.expire()
	d.dropDeletedSpaces()
}

// expire re-checks the active window of every device. A device that left it
// is no longer tracked: its pending trees are dropped.
func (d *devices) expire() {
	now := d.now()
	changed := false
	d.mu.Lock()
	for peerId, dev := range d.devices {
		active := dev.active(now)
		if active != dev.wasActive {
			dev.wasActive = active
			changed = true
		}
		// A device nothing is known of (its pending set was saved, its own
		// document was not) is given until the reports are read.
		if dev.expired(now) || (!active && d.rosterLoaded) {
			d.dropAllPendingLocked(peerId, dev)
		}
		if active {
			d.tracked[peerId] = dev
		} else {
			delete(d.tracked, peerId)
		}
	}
	d.mu.Unlock()
	if changed {
		d.notify()
	}
}

// dropDeletedSpaces forgets what is kept per space for the spaces the
// account left or deleted: no comparison will ever confirm their pending
// trees, nor find them equal again. A space that is merely not loaded keeps
// its state.
func (d *devices) dropDeletedSpaces() {
	d.mu.Lock()
	spaceIds := map[string]struct{}{}
	for _, dev := range d.devices {
		for spaceId := range dev.pending {
			spaceIds[spaceId] = struct{}{}
		}
		// also a space that only differs: it was never pending when the
		// difference is a tree this device lacks
		for spaceId := range dev.differing {
			spaceIds[spaceId] = struct{}{}
		}
	}
	d.mu.Unlock()

	var gone []string
	for spaceId := range spaceIds {
		if d.spaceGone(spaceId) {
			gone = append(gone, spaceId)
		}
	}
	if len(gone) == 0 {
		return
	}
	d.mu.Lock()
	for peerId, dev := range d.devices {
		for _, spaceId := range gone {
			d.dropPendingLocked(peerId, dev, spaceId)
			delete(dev.differing, spaceId)
		}
	}
	d.mu.Unlock()
	d.notify()
}

// spaceGone reports whether the space's view says the account left or
// deleted it. Anything else, a view that cannot be read included, keeps the
// space.
func (d *devices) spaceGone(spaceId string) bool {
	if d.spaceViews == nil {
		return false
	}
	details, err := d.spaceViews.GetSpaceViewDetails(spaceId)
	if err != nil || details == nil {
		return false
	}
	switch details.GetInt64(bundle.RelationKeySpaceAccountStatus) {
	case int64(model.SpaceStatus_SpaceDeleted), int64(model.SpaceStatus_SpaceRemoving):
		return true
	}
	return details.GetInt64(bundle.RelationKeySpaceRemoteStatus) == int64(model.SpaceStatus_RemoteDeleted)
}

// settingsReader keeps the settings read from the account Object up to
// date, for the loop. A read can fail (the Object is not here yet, its open
// timed out), and a failed read after a hide must not leave the device
// visible until the Object happens to change again: the read stays due
// until one succeeds.
type settingsReader struct {
	d       *devices
	account accountObjects
	// observing: the observer of the account Object is registered
	observing bool
	// due: the settings changed, or were never read, and no read has
	// succeeded since
	due bool
}

// changed is called when the account Object changed, and once at the start.
func (r *settingsReader) changed(ctx context.Context) {
	r.due = true
	r.retry(ctx)
}

// retry reads the settings if a read is due; the tick calls it.
func (r *settingsReader) retry(ctx context.Context) {
	if !r.due {
		return
	}
	if r.d.readSettings(ctx, r.account, !r.observing) {
		r.observing, r.due = true, false
	}
}

// readSettings reads the nicknames and hidden flags from the account Object.
// With observe it also registers for their changes, in the same locked visit
// of the Object, so that no change falls between the read and the
// registration. It reports whether the visit succeeded.
func (d *devices) readSettings(ctx context.Context, account accountObjects, observe bool) bool {
	var settings map[string]domain.DeviceSettings
	err := account.DoAccountObject(ctx, func(accountObject techspace.AccountObject) error {
		var err error
		if settings, err = accountObject.DeviceSettings(ctx); err != nil {
			return fmt.Errorf("read device settings: %w", err)
		}
		if observe {
			accountObject.SetDevicesObserver(d.onSettingsChanged)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			log.Warnf("device list: account object: %v", err)
		}
		return false
	}
	d.applySettings(settings)
	return true
}

// applySettings takes the settings read from the account Object. Only a
// difference is announced: the Object's observer fires for every change of
// the Object, most of which (the inbox offset) concern no device.
func (d *devices) applySettings(read map[string]domain.DeviceSettings) {
	settings := make(map[string]domain.DeviceSettings, len(read))
	for peerId, s := range read {
		s.Name = clip(s.Name)
		if s != (domain.DeviceSettings{}) {
			settings[peerId] = s
		}
	}
	changed := false
	d.mu.Lock()
	if !d.closed {
		// saved with the device, so that a row shows its settings from the
		// start of the next run, before the account Object is read
		mark := func(peerId string) {
			changed = true
			if peerId == d.localPeerId {
				d.dirty[selfDocId] = struct{}{}
			} else if _, known := d.devices[peerId]; known {
				d.markDeviceDirtyLocked(peerId)
			}
		}
		for peerId, s := range settings {
			if d.settings[peerId] != s {
				mark(peerId)
			}
		}
		for peerId := range d.settings {
			if _, still := settings[peerId]; !still {
				mark(peerId)
			}
		}
		d.settings = settings
	}
	d.mu.Unlock()
	if changed {
		d.notify()
	}
}

// onSettingsChanged is the account Object's observer. It runs with the
// Object's lock held, inside the push or the update that changed the store:
// it only wakes the loop, which reads the settings in a visit of its own.
func (d *devices) onSettingsChanged() {
	d.signal(d.settingsC)
}

// ObservePeerEvent implements peerobserver.Observer. It must not touch the
// pool for the peer named, nor block: List asks the pool when it is called.
func (d *devices) ObservePeerEvent(ev peerobserver.Event) {
	if ev.Kind != peerobserver.KindConnected && ev.Kind != peerobserver.KindClosed {
		return
	}
	d.mu.Lock()
	dev, own := d.devices[ev.PeerId]
	if !own || d.closed {
		d.mu.Unlock()
		return
	}
	d.stampConnectedLocked(ev.PeerId, dev, d.now())
	if ev.Kind == peerobserver.KindClosed {
		// The connection that closed may be one that another replaced: the
		// device is then still here, and so is what its comparisons found.
		// The pool knows, and is asked off this callback.
		d.joined.Add(1)
		go d.connectionClosed(ev.PeerId)
	} else {
		// the pool gets the connection after the event
		if d.stopLateEvent != nil {
			d.stopLateEvent()
		}
		d.stopLateEvent = d.afterFunc(lateConnectDelay, d.notify)
	}
	d.mu.Unlock()
	d.notify()
}

// connectionClosed runs after a connection of an own device closed. When no
// connection to the device is left, what the comparisons of the connection
// found is forgotten: it says nothing about the next one.
func (d *devices) connectionClosed(peerId string) {
	defer d.joined.Done()
	if d.online(context.Background(), peerId) {
		return
	}
	d.mu.Lock()
	if dev, ok := d.devices[peerId]; ok && !d.closed {
		clear(dev.differing)
	}
	d.mu.Unlock()
	d.notify()
}

// notify asks for a list-changed event. It never blocks and sends nothing
// itself: the announcer does, at most once per eventInterval.
func (d *devices) notify() {
	d.signal(d.changed)
}

func (d *devices) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func listChangedEvent() *pb.Event {
	return event.NewEventSingleMessage("", &pb.EventMessageValueOfDeviceListChanged{
		DeviceListChanged: &pb.EventDeviceListChanged{},
	})
}

// sendListChanged tells every session to call List again. It is never called
// with the mutex held: on mobile the event is delivered inline, and the
// client may call List from its handler.
func (d *devices) sendListChanged() {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed || d.eventSender == nil {
		return
	}
	d.eventSender.Broadcast(listChangedEvent())
}

// sendListChangedToSession is the session hook: a client that asked for the
// list before its event stream was registered asks again.
func (d *devices) sendListChangedToSession(ctx session.Context) error {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed || d.eventSender == nil {
		return nil
	}
	d.eventSender.SendToSession(ctx.ID(), listChangedEvent())
	return nil
}

// UpdateName sets the nickname of a device; "" removes it.
func (d *devices) UpdateName(ctx context.Context, id, name string) error {
	name = clip(name)
	return d.setSetting(ctx, id, func(ctx context.Context, accountObject techspace.AccountObject) error {
		return accountObject.SetDeviceName(ctx, id, name)
	})
}

// SetHidden hides a device from the list, or shows it again.
func (d *devices) SetHidden(ctx context.Context, id string, hidden bool) error {
	return d.setSetting(ctx, id, func(ctx context.Context, accountObject techspace.AccountObject) error {
		return accountObject.SetDeviceHidden(ctx, id, hidden)
	})
}

// setSetting writes one setting of a device to the account Object. One
// deadline covers the wait for the Tech Space, the open of the Object and
// the push of the change. The wait for the Object's lock is not covered: the
// lock cannot be waited for with a deadline.
func (d *devices) setSetting(ctx context.Context, id string, set func(ctx context.Context, accountObject techspace.AccountObject) error) error {
	if err := d.checkDevice(id); err != nil {
		return fmt.Errorf("check device: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, settingTimeout)
	defer cancel()
	_, account, err := d.techSpace(ctx)
	if err != nil {
		return fmt.Errorf("account object: %w", err)
	}
	err = account.DoAccountObject(ctx, func(accountObject techspace.AccountObject) error {
		// never on top of a bare root: what is written there is a branch
		// parallel to the account's real Object
		if err := techspace.AccountObjectReady(accountObject); err != nil {
			return fmt.Errorf("account object is not ready: %w", err)
		}
		if err := ctx.Err(); err != nil {
			// the wait for the Object's lock outlasted the deadline
			return fmt.Errorf("out of time: %w", err)
		}
		return set(ctx, accountObject)
	})
	if err != nil {
		return fmt.Errorf("set device setting: %w", err)
	}
	return nil
}

// checkDevice tells a device of the account from an id nobody reported
// under.
func (d *devices) checkDevice(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if id == "" {
		return ErrUnknownDevice
	}
	if _, known := d.devices[id]; known || id == d.localPeerId {
		return nil
	}
	if !d.rosterLoaded {
		return ErrNotReady
	}
	return ErrUnknownDevice
}
