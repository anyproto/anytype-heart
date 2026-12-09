// Package accountp2p connects this account's own devices over iroh. The
// devices find each other through the signed pkarr account record; a device
// is admitted when the handshake proves the account's signing key.
//
// The connections live in any-sync's single pool, one per device: the
// transport is registered under any-sync's iroh name, the address book gives
// each device either its LAN addresses or its ticket, and the connector is the
// only caller that dials iroh. See docs/AccountDeviceP2P.md.
package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc"
	"github.com/anyproto/any-sync/net/rpc/server"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/nodeconf"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

const CName = "net.accountp2p"

// appInBackground is the app state last reported to this process. It
// outlives the service: an account that is restarted inside the process
// (a network change, an account switch) gets a new service, which must start
// from the state the app is in, not from "foreground".
var appInBackground atomic.Bool

// NoteAppState records the app state reported to the process, also while no
// account runs.
func NoteAppState(state int) {
	switch domain.CompState(state) {
	case domain.CompStateAppWentBackground:
		appInBackground.Store(true)
	case domain.CompStateAppWentForeground:
		appInBackground.Store(false)
	}
}

// Timings of the endpoint lifecycle; variables so tests can shorten them.
var (
	// backgroundGrace is how long a mobile app may stay in the background
	// before the endpoint closes: a quick switch to another app and back
	// keeps its connections.
	backgroundGrace = 3 * time.Second
	// bindRetryMin / bindRetryMax bound the backoff of a failed endpoint bind.
	bindRetryMin = time.Second
	bindRetryMax = time.Minute
)

// withdrawRetryMin / withdrawRetryMax bound the pause between attempts to
// withdraw the own entry while the relays do not take it; variables so tests
// can shorten them.
var (
	withdrawRetryMin = time.Minute
	withdrawRetryMax = 10 * time.Minute
)

// withdrawTimeout bounds the publish that takes a device that opted out from
// the record. It is longer than one relay request may take, so a relay that
// does not answer the lookup cannot use up the time for the publish to the
// ones that did.
const withdrawTimeout = 25 * time.Second

// DeviceObserver hears about the iroh connections to own devices. The
// callbacks run without any lock of the service held.
type DeviceObserver interface {
	// DeviceConnected reports a live connection, dialed or accepted. It is
	// called again when a new connection replaces the one reported before.
	DeviceConnected(p peer.Peer)
	// DeviceDisconnected reports that this connection closed. It names the
	// connection, not the device: by the time it runs a newer connection to
	// the same device may be live and reported, and what an observer keeps
	// for that one must not be dropped with the old one.
	DeviceDisconnected(p peer.Peer)
}

type peerDialer interface {
	Dial(ctx context.Context, peerId string) (peer.Peer, error)
}

type peerServer interface {
	ServeConn(ctx context.Context, conn net.Conn) (err error)
	DrpcConfig() rpc.Config
}

type peerPool interface {
	Pick(ctx context.Context, id string) (peer.Peer, error)
	AddPeer(ctx context.Context, p peer.Peer) error
}

type observerRegistry interface {
	Add(o peerobserver.Observer)
}

type connectivityHooks interface {
	RegisterConnectivityHook(hook func(online bool))
}

// deviceNetworkStateCName mirrors core/device.CName (import cycle).
const deviceNetworkStateCName = "networkState"

// session is one open endpoint with the goroutines that live on it.
type session struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type Service struct {
	conf      globalConfig
	cfg       config.GlobalP2P
	transport *Transport
	book      *AddrBook
	layer     *accountLayer
	pool      peerPool
	// dialer replaces the checked transport in tests; nil otherwise
	dialer peerDialer
	// beforeDeviceNotify and beforePoolAdd are seams for tests: they run
	// after a connection became live and before its observers are called,
	// and right before a dialed connection is handed to the pool
	beforeDeviceNotify func(p peer.Peer)
	beforePoolAdd      func(p peer.Peer)
	server             peerServer
	observer           peerobserver.Notifier
	// nodeIds reports whether a peer id is one of the network's nodes
	nodeIds func(peerId string) bool
	stats   debugstat.StatService
	// rec counts what the layer does (net/p2pstats); the no-op when the
	// collector is not part of the app
	rec    p2pobs.Recorder
	self   string
	mobile bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// kick wakes the lifecycle goroutine: the desired state may have changed
	kick chan struct{}
	// session is owned by the lifecycle goroutine
	session *session
	// adopting is the open session as the peer observer sees it (under mu):
	// the workers that adopt accepted connections belong to it, and end
	// with it
	adopting *session

	// sessionMu orders the session reports (reportSessionStarted); taken
	// before mu
	sessionMu       sync.Mutex
	mu              sync.Mutex
	closed          bool
	opened          bool
	foreground      bool
	backgroundSince time.Time
	reopen          bool
	// intended: global P2P is on and the endpoint is meant to be open, as
	// the recorder was last told (reportSessionStarted, reportSessionEnded)
	intended  bool
	observers []DeviceObserver
	// accountReady: the account is usable on this device (see AccountReady)
	accountReady atomic.Bool

	connectorState
}

// New returns the three components of the layer: the address book, the
// transport and the service.
func New() (*AddrBook, *Transport, *Service) {
	book := NewAddrBook()
	tr := newTransport()
	s := &Service{
		transport:      tr,
		book:           book,
		kick:           make(chan struct{}, 1),
		foreground:     true,
		rec:            p2pobs.Nop{},
		mobile:         runtime.GOOS == "android" || runtime.GOOS == "ios",
		connectorState: newConnectorState(),
	}
	if appInBackground.Load() {
		// The account is started, or restarted inside the process, while
		// the app is in the background. The report that said so went to the
		// service before this one; the grace it started is long over.
		s.foreground = false
		s.backgroundSince = time.Now().Add(-backgroundGrace)
	}
	tr.allowIncoming = s.allowIncoming
	tr.allowHandshake = s.allowHandshake
	tr.retiredIncoming = func() { s.rec.IncomingFilter(p2pobs.IncomingClosed) }
	tr.admitHandshake = s.admitHandshake
	return book, tr, s
}

func (s *Service) Name() string { return CName }

func (s *Service) Init(a *app.App) error {
	s.conf = app.MustComponent[globalConfig](a)
	s.cfg = s.conf.GlobalP2PConfig()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.rec = p2pobs.FromApp(a)
	if !s.cfg.Enabled {
		// the network offers no global P2P: the preference is still stored
		return nil
	}
	s.pool = a.MustComponent(pool.CName).(pool.Pool)
	s.server = a.MustComponent(server.CName).(server.DRPCServer)
	s.observer = peerobserver.FromApp(a)
	nodes := a.MustComponent(nodeconf.CName).(nodeconf.NodeConf)
	// by id, not by address: a node the configuration lists without an
	// address is a node all the same
	s.nodeIds = func(peerId string) bool {
		return isConfiguredNode(nodes, peerId)
	}
	keys := app.MustComponent[accountservice.Service](a).Account()
	s.self = keys.PeerId
	var err error
	s.layer, err = newAccountLayer(keys.SignKey, keys.PeerId, s.cfg, s.conf.GetNodeConf().NetworkId, s.conf.GetRepoPath(), s.transport.ticket, s.onDevices)
	if err != nil {
		return fmt.Errorf("init account layer: %w", err)
	}
	s.layer.ready = s.accountReady.Load
	packaged, _ := s.conf.(interface{ GlobalP2PPackaged() bool })
	s.layer.observe(s.rec, packaged != nil && packaged.GlobalP2PPackaged())
	s.layer.isNode = s.nodeIds
	// written before the first publication of this device's entry, removed
	// after its withdrawal: an opt-out finds out from it whether a
	// withdrawal is owed, whenever and however the device opted out
	s.layer.beforeOwnEntry = func() error { return s.conf.SetGlobalP2PPublishedOn(s.layer.scope, true) }
	s.book.setOnChange(s.peerAddrChanged)
	if registry, ok := a.Component(peerobserver.CName).(observerRegistry); ok {
		registry.Add(s)
	}
	if nc, ok := a.Component(deviceNetworkStateCName).(connectivityHooks); ok {
		nc.RegisterConnectivityHook(s.connectivityChanged)
	}
	if stats, err := app.GetComponent[debugstat.StatService](a); err == nil {
		s.stats = stats
		stats.AddProvider(s)
	}
	return nil
}

func (s *Service) Run(context.Context) error {
	s.rec.Adoption(s.adoption())
	s.reportWithdrawalDebt()
	if !s.cfg.Enabled {
		// no lifecycle goroutine: the account's clocks follow the app state
		// directly (StateChange)
		s.mu.Lock()
		active := !s.mobile || s.foreground
		s.mu.Unlock()
		s.rec.AccountActive(active)
		return nil
	}
	s.wg.Add(1)
	go s.lifecycle()
	return nil
}

func (s *Service) Close(context.Context) error {
	if s.stats != nil {
		s.stats.RemoveProvider(s)
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	// The session ends before its dials are cancelled: a dial that is
	// pending at the stop counts as pending, not as a dial that ended it.
	s.reportSessionEnded(p2pobs.SessionEndStopped)
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	if s.layer != nil {
		s.layer.client.Close()
	}
	return nil
}

// AccountReady tells the layer that the account is ready on this device: its
// Tech Space and account Object are there. From then on the device publishes
// itself in the account record. Before that it only reads the record and
// dials out, so a device that is still restoring the account, or gave up,
// is not an entry its siblings would dial.
func (s *Service) AccountReady() {
	if s.accountReady.Swap(true) {
		return
	}
	signal(s.resolve)
}

// AddObserver registers an observer. Call it at Init.
func (s *Service) AddObserver(o DeviceObserver) {
	s.mu.Lock()
	s.observers = append(s.observers, o)
	s.mu.Unlock()
}

// Enabled reports whether this device takes part in global P2P: the network
// offers it and the device did not opt out. The endpoint may still be closed,
// for example while a mobile app is in the background.
func (s *Service) Enabled() bool {
	return s.cfg.Enabled && !s.conf.GlobalP2POptedOut()
}

// SetEnabled persists the preference first and applies it at once, without a
// restart.
func (s *Service) SetEnabled(enabled bool) error {
	if enabled && s.conf.GlobalP2PConfigError() != nil {
		// The network's block is unusable and was only tolerated because
		// this device had opted out. Clearing the opt-out would change
		// nothing now and fail the next start.
		return fmt.Errorf("set global p2p preference: %w", s.conf.GlobalP2PConfigError())
	}
	if err := s.conf.SetGlobalP2POptOut(!enabled); err != nil {
		return fmt.Errorf("set global p2p preference: %w", err)
	}
	s.rec.Adoption(s.adoption())
	s.reportWithdrawalDebt()
	// The lifecycle goroutine withdraws the entry of a device that opted
	// out, whether or not the endpoint is open right now (a mobile app in
	// the background has closed it already).
	s.wakeLifecycle()
	return nil
}

// adoption is where this device stands with global P2P.
func (s *Service) adoption() p2pobs.Adoption {
	switch {
	case s.conf.GlobalP2PConfigError() != nil:
		return p2pobs.AdoptionInvalid
	case !s.cfg.Enabled:
		return p2pobs.AdoptionNetworkUnavailable
	case s.conf.GlobalP2POptedOut():
		return p2pobs.AdoptionUserOptOut
	}
	return p2pobs.AdoptionOn
}

// withdrawalDebt is the part of the configuration that knows whether a
// withdrawal is owed.
type withdrawalDebt interface {
	GlobalP2PWithdrawalOwed() (relaySets int, owed bool)
}

// reportWithdrawalDebt tells the recorder whether this device owes the
// withdrawal of its entry, and on how many relay sets.
func (s *Service) reportWithdrawalDebt() {
	debt, ok := s.conf.(withdrawalDebt)
	if !ok {
		return
	}
	relaySets, owed := debt.GlobalP2PWithdrawalOwed()
	s.rec.WithdrawalPending(owed, relaySets)
}

// StateChange follows the app state: on mobile the endpoint and the relay
// connection exist in the foreground only.
func (s *Service) StateChange(state int) {
	NoteAppState(state)
	if s.mobile && !s.cfg.Enabled {
		// nothing to open or close; the account's clocks still follow the app
		switch domain.CompState(state) {
		case domain.CompStateAppWentBackground:
			s.rec.AccountActive(false)
		case domain.CompStateAppWentForeground:
			s.rec.AccountActive(true)
		}
	}
	if !s.mobile || !s.cfg.Enabled {
		return
	}
	switch domain.CompState(state) {
	case domain.CompStateAppWentBackground:
		s.mu.Lock()
		if s.foreground {
			s.foreground = false
			s.backgroundSince = time.Now()
		}
		s.mu.Unlock()
		// the lifecycle goroutine decides when the grace is over; a
		// foreground report in between leaves nothing for it to do
		time.AfterFunc(backgroundGrace, s.wakeLifecycle)
	case domain.CompStateAppWentForeground:
		s.mu.Lock()
		if !s.foreground {
			s.foreground = true
			// The process may have been suspended before the grace timer
			// fired: the endpoint then looks open, with dead sockets under
			// it. A long background always gets a fresh endpoint.
			if sinceWithSleep(s.backgroundSince) >= backgroundGrace {
				s.reopen = true
			}
		}
		s.mu.Unlock()
		s.wakeLifecycle()
	}
}

func (s *Service) wakeLifecycle() { signal(s.kick) }

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// wantOpen is the desired state of the endpoint. The latest state wins: the
// lifecycle goroutine reads it after every wake-up, so a burst of events
// costs one transition.
func (s *Service) wantOpen(now time.Time) (want, reopen bool) {
	d := s.desired(now)
	return d.want, d.reopen
}

// desiredState is what the lifecycle goroutine works towards.
type desiredState struct {
	// want: the endpoint is meant to be open; reopen: and it must be a new
	// one
	want, reopen bool
	// active: the account runs, which on mobile means the app is in the
	// foreground or within the grace after it
	active bool
	// optedOut: the device opted out of global P2P
	optedOut bool
}

// desired reads the desired state. It consumes the reopen flag, so it is
// read once per pass of the lifecycle goroutine.
func (s *Service) desired(time.Time) (d desiredState) {
	d.optedOut = s.conf.GlobalP2POptedOut()
	s.mu.Lock()
	defer s.mu.Unlock()
	d.reopen, s.reopen = s.reopen, false
	d.active = !(s.mobile && !s.foreground && sinceWithSleep(s.backgroundSince) >= backgroundGrace)
	if s.closed || d.optedOut || !d.active {
		d.reopen = false
		return d
	}
	d.want = true
	return d
}

// sinceWithSleep is the time since t, counting the time the device slept. Go's
// monotonic clock stands still during sleep on iOS and Android, so a phone
// that slept for an hour would look like it was in the background for a
// moment; the wall clock counts the sleep. The larger of the two is taken, so
// a wall clock set back does not shorten the interval.
func sinceWithSleep(t time.Time) time.Duration {
	now := time.Now()
	return max(now.Sub(t), now.Round(0).Sub(t.Round(0)))
}

// lifecycle is the only goroutine that opens and closes the endpoint. It
// runs on the service's own context, so a bind that fails at start keeps
// being retried for as long as the service lives.
func (s *Service) lifecycle() {
	defer s.wg.Done()
	bindDelay := bindRetryMin
	withdrawDelay := withdrawRetryMin
	var retry, withdrawRetry <-chan time.Time
	// what the recorder was last told
	active, activeTold := false, false
	for {
		d := s.desired(time.Now())
		want, reopen := d.want, d.reopen
		if !activeTold || active != d.active {
			active, activeTold = d.active, true
			s.rec.AccountActive(active)
		}
		if !want || reopen {
			// Before the teardown: closing the session cancels the dial in
			// flight, and the session is to be classified as it was when it
			// ended, with that dial pending.
			reason := p2pobs.SessionEndBackground
			if d.optedOut {
				reason = p2pobs.SessionEndDisabled
			}
			s.reportSessionEnded(reason)
		}
		if s.session != nil && (!want || reopen) {
			s.closeSession()
		}
		withdrawRetry = nil
		if s.withdrawIfOwed() {
			withdrawDelay = withdrawRetryMin
		} else {
			// the relays did not take it: again later, and at once when the
			// network is back (connectivityChanged)
			withdrawRetry = time.After(withdrawDelay)
			withdrawDelay = min(2*withdrawDelay, withdrawRetryMax)
		}
		if want {
			// Only here, after the session of before was closed: a long
			// suspension leaves sockets behind that look live, and a session
			// that started on the foreground report would find its devices
			// "already connected".
			s.reportSessionStarted()
		}
		retry = nil
		if s.session == nil && want {
			s.rec.EndpointOpenAttempt()
			if err := s.openSession(); err != nil {
				var failed *openError
				if errors.As(err, &failed) {
					s.rec.EndpointOpenFailed(failed.stage)
				}
				log.Warn("iroh endpoint unavailable, retrying", zap.Duration("in", bindDelay), zap.Error(err))
				retry = time.After(bindDelay)
				bindDelay = min(2*bindDelay, bindRetryMax)
			} else {
				bindDelay = bindRetryMin
			}
		}
		select {
		case <-s.ctx.Done():
			// Close has reported the end already; this is a no-op then
			s.reportSessionEnded(p2pobs.SessionEndStopped)
			if s.session != nil {
				s.closeSession()
			}
			return
		case <-s.kick:
		case <-retry:
		case <-withdrawRetry:
		}
	}
}

// reportSessionStarted tells the recorder that the session the lifecycle
// intends starts, unless it was told so already or the service closes. The
// session reports are made one at a time (sessionMu), so a start can never
// come after the end that Close reports.
func (s *Service) reportSessionStarted() {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	s.mu.Lock()
	start := !s.intended && !s.closed
	if start {
		s.intended = true
	}
	s.mu.Unlock()
	if start {
		s.rec.SessionStarted(s.lastConnGen())
	}
}

// reportSessionEnded tells the recorder that the intended session ended,
// once.
func (s *Service) reportSessionEnded(reason p2pobs.SessionEnd) {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	s.mu.Lock()
	ended := s.intended
	s.intended = false
	s.mu.Unlock()
	if ended {
		s.rec.SessionEnded(reason)
	}
}

// lastConnGen is the generation of the newest connection that entered the
// live set.
func (s *Service) lastConnGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connGen
}

func (s *Service) openSession() error {
	if err := s.transport.open(s.ctx); err != nil {
		return fmt.Errorf("open iroh endpoint: %w", err)
	}
	ctx, cancel := context.WithCancel(s.ctx)
	ss := &session{ctx: ctx, cancel: cancel}
	s.session = ss
	s.mu.Lock()
	s.opened = true
	s.adopting = ss
	s.mu.Unlock()
	s.rec.EndpointOpened()
	updates := s.transport.ticketUpdates()
	ss.wg.Add(3)
	go func() {
		defer ss.wg.Done()
		s.layer.run(ctx, s.resolve)
	}()
	go func() {
		defer ss.wg.Done()
		relayTicker := time.NewTicker(relayPoll)
		defer relayTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-updates:
				s.ticketChanged()
			case now := <-relayTicker.C:
				s.sampleRelay(now)
			}
		}
	}()
	go func() {
		defer ss.wg.Done()
		s.connectLoop(ctx)
	}()
	return nil
}

// withdrawIfOwed takes this device's entry out of the account record when
// the device opted out and may still be in the record. It reports false when
// a withdrawal is owed and did not go through.
//
// What is owed is read from the repository (GlobalP2PPublishedOn), not from a
// flag of this process: the device may have opted out at runtime, with an
// AccountSelect that started it opted out, or while it was offline and then
// restarted. In each case the entry it published earlier would stay dialable
// for its siblings until it expired.
//
// It needs no endpoint, only the relays, and runs with no session: the
// record cycle and this are the layer's only users, one at a time.
func (s *Service) withdrawIfOwed() (settled bool) {
	s.mu.Lock()
	idle := s.session == nil && !s.closed
	s.mu.Unlock()
	// per relay set: the entry is withdrawn where this run can reach it, and
	// a set this run is not configured with stays owed until a run is
	if !idle || s.layer == nil || !s.conf.GlobalP2POptedOut() || !s.conf.GlobalP2PPublishedOn(s.layer.scope) {
		return true
	}
	ctx, cancel := context.WithTimeout(s.ctx, withdrawTimeout)
	err := s.layer.withdrawOnce(ctx)
	cancel()
	s.layer.client.Close()
	if err != nil {
		log.Info("own account record entry not withdrawn", zap.Error(err))
		// still owed, and maybe only since this run published: the debt is
		// reported while the retries go on
		s.reportWithdrawalDebt()
		return s.ctx.Err() != nil
	}
	// only now: the tombstone is on the relays of this set
	if err = s.conf.SetGlobalP2PPublishedOn(s.layer.scope, false); err != nil {
		// the withdrawal is repeated at the next start: harmless
		log.Warn("record the withdrawal of the own account record entry", zap.Error(err))
	}
	s.reportWithdrawalDebt()
	return true
}

// closeSession stops the record cycle and the connector, then closes the
// endpoint with every connection on it. No lock is held while anything here
// closes.
func (s *Service) closeSession() {
	ss := s.session
	s.session = nil
	// no adoption worker joins the session from here on
	s.mu.Lock()
	s.adopting = nil
	s.mu.Unlock()
	ss.cancel()
	ss.wg.Wait()
	s.mu.Lock()
	s.opened = false
	live := make([]peer.Peer, 0, len(s.live))
	for _, p := range s.live {
		live = append(live, p)
	}
	s.mu.Unlock()
	for _, p := range live {
		_ = p.Close()
	}
	s.transport.close()
	// every connection of the endpoint is gone with it, whatever its watcher
	// has reported so far
	s.rec.EndpointClosed(s.lastConnGen())
	// the tickets go: every device falls back to its LAN list, if it has one
	s.book.setTickets(nil)
	s.rec.RecordReset()
	s.resetConnector()
	s.layer.client.Close()
}

// onDevices receives the siblings the account record names; observed says
// that a read of the record backs them (accountLayer.onChange).
func (s *Service) onDevices(devices []deviceTicket, observed bool) {
	s.mu.Lock()
	opened := s.opened
	s.mu.Unlock()
	if !opened {
		return
	}
	s.book.setTickets(devices)
	// Every device here has a ticket built from a relay the network lists.
	// The count is one of siblings: an entry that names a node is never
	// dialed. And it is reported only when a read of the record backs it: an
	// empty list after a lookup that reached no relay says nothing about the
	// account, and leaves the count of the last read as it is.
	if observed {
		siblings := 0
		for _, d := range devices {
			if !s.isNode(d.peerId) {
				siblings++
			}
		}
		s.rec.RecordTickets(siblings)
	}
	signal(s.wake)
}

// ConnectedDevices lists the own devices with a live iroh connection.
func (s *Service) ConnectedDevices() []peer.Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]peer.Peer, 0, len(s.live))
	for _, p := range s.live {
		if !p.IsClosed() {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b peer.Peer) int {
		switch {
		case a.Id() < b.Id():
			return -1
		case a.Id() > b.Id():
			return 1
		}
		return 0
	})
	return out
}

// ConnectedDevice returns the live iroh connection to an own device.
func (s *Service) ConnectedDevice(peerId string) (peer.Peer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.live[peerId]
	if !ok || p.IsClosed() {
		return nil, false
	}
	return p, true
}

type serviceStat struct {
	Enabled        bool      `json:"enabled"`
	OptedOut       bool      `json:"optedOut"`
	EndpointOpen   bool      `json:"endpointOpen"`
	RelayConnected bool      `json:"relayConnected"`
	KnownDevices   int       `json:"knownDevices"`
	LiveDevices    int       `json:"liveDevices"`
	Outbound       int       `json:"outbound"`
	InBackoff      int       `json:"inBackoff"`
	LastResolve    time.Time `json:"lastResolve"`
	LastPublish    time.Time `json:"lastPublish"`
}

func (s *Service) ProvideStat() any {
	st := serviceStat{
		Enabled:        s.cfg.Enabled,
		OptedOut:       s.conf.GlobalP2POptedOut(),
		RelayConnected: s.transport.relayConnected(),
		KnownDevices:   s.book.knownDevices(),
	}
	now := time.Now()
	s.mu.Lock()
	st.EndpointOpen = s.opened
	for _, p := range s.live {
		if !p.IsClosed() {
			st.LiveDevices++
		}
	}
	st.Outbound = len(s.outbound)
	for _, r := range s.retry {
		if r.next.After(now) {
			st.InBackoff++
		}
	}
	s.mu.Unlock()
	if s.layer != nil {
		s.layer.mu.RLock()
		st.LastResolve, st.LastPublish = s.layer.resolved, s.layer.published
		s.layer.mu.RUnlock()
	}
	return st
}

func (s *Service) StatId() string   { return CName }
func (s *Service) StatType() string { return CName }

// nodeLister is the part of the node configuration that names the nodes.
type nodeLister interface {
	Configuration() nodeconf.Configuration
	NodeTypes(nodeId string) []nodeconf.NodeType
	PeerAddresses(peerId string) ([]string, bool)
}

// isConfiguredNode reports whether the peer id is one of the network's
// nodes: any id the configuration lists, also an entry with neither a type
// nor an address.
func isConfiguredNode(nodes nodeLister, peerId string) bool {
	if len(nodes.NodeTypes(peerId)) > 0 {
		return true
	}
	if _, hasAddrs := nodes.PeerAddresses(peerId); hasAddrs {
		return true
	}
	for _, node := range nodes.Configuration().Nodes {
		if node.PeerId == peerId {
			return true
		}
	}
	return false
}

// IsIroh reports whether the connection runs over iroh.
func IsIroh(p peer.Peer) bool {
	if p == nil {
		return false
	}
	ctx := p.Context()
	return ctx != nil && isIrohAddr(peer.CtxPeerAddr(ctx))
}

func isIrohAddr(addr string) bool {
	return len(addr) >= len(IrohPrefix) && addr[:len(IrohPrefix)] == IrohPrefix
}

var _ transport.Transport = (*Transport)(nil)
