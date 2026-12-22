// Package syncgrants is the one place heart asks whether a write of the account is worth
// sending to the nodes: it wraps the receipt client of any-sync and tells its subscribers,
// in a fixed order, when the answer may have changed. It also tells the app, with the
// event accountSyncGrantsUpdate, when the answer for the account has changed, and every
// new session what it is.
package syncgrants

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"

	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

const CName = "core.syncgrants"

// DeviceNetworkStateCName mirrors core/device.CName: that package reaches the consumers
// of this one, so the component is looked up by name. A test in core/device keeps the
// two equal.
const DeviceNetworkStateCName = "networkState"

var log = logging.Logger(CName)

// coordinatorDeniedRefreshEvery bounds the receipt fetches that coordinator denials cause.
const coordinatorDeniedRefreshEvery = time.Minute

// Account is the effective write state of the account: CanWrite(perm, "").
type Account struct{ SyncWrite, FileWrite bool }

type Change struct{ Prev, Cur Account }

// Stage orders the subscribers of one change.
type Stage int

const (
	StageRoutes  Stage = iota // peer managers re-plan
	StageStatus               // space and object status
	StageWriters              // file queue, ACL jobs
	StageResume               // head sync kick

	stageCount
)

type Service interface {
	app.ComponentRunnable
	// CanWrite reports whether a write with the permission to the space is worth sending
	// to the nodes; an empty space id asks for the account.
	CanWrite(perm authproto.Permission, spaceId string) bool
	// Refused reports whether the coordinator has clearly refused the write: it enforces
	// grants and its last answer holds none that could cover it. Unlike !CanWrite it is false
	// for a receipt that covered the write and ended without a renewal, and for the denial
	// of a node. A receipt that never covered it stays a refusal after its end. Only the
	// decision that a space is read-only on this device reads it.
	Refused(perm authproto.Permission, spaceId string) bool
	Account() Account
	// Subscribe calls fn on the service's goroutine after every change, the stages in order.
	// A call is made also when the account state is the same: subscribers re-read CanWrite.
	// cancel waits for a call of fn in flight and must not be called from inside fn.
	Subscribe(stage Stage, fn func(Change)) (cancel func())
	// WriteDenied tells that the node peer refused a write for a missing grant.
	WriteDenied(peerId string, perm authproto.Permission, spaceId string)
	// CoordinatorDenied refreshes the receipt, once a minute at most, while CanWrite still says yes.
	CoordinatorDenied(spaceId string)
	// ExpectGrants fetches the receipt until it gives a right it did not give before.
	ExpectGrants()
	// Refresh fetches the receipt now.
	Refresh()
}

// ErrWriteGrantRequired is returned for a change to a space that is read-only on this
// device until the account has a write grant. It is also list.ErrInsufficientPermissions.
var ErrWriteGrantRequired = fmt.Errorf("write grant required: %w", list.ErrInsufficientPermissions)

// IsDenied reports whether err is a write denial for a missing grant. Unlike
// auth.IsGrantDenied it also finds the denial in an error that wraps several.
func IsDenied(err error) bool {
	return auth.IsGrantDenied(err) || errors.Is(err, auth.ErrGrantRequired)
}

// networkConnectivity is the part of the device network state that tells of reconnects.
type networkConnectivity interface {
	RegisterConnectivityHook(hook func(online bool))
}

type subscriber struct {
	fn func(Change)
	// mu is held while fn runs
	mu       sync.Mutex
	canceled bool
}

func (sub *subscriber) call(change Change) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if !sub.canceled {
		sub.fn(change)
	}
}

type service struct {
	client        authclient.Client
	connectivity  networkConnectivity
	cancelObserve func()
	now           func() time.Time
	wake          chan struct{}
	stop          chan struct{}
	// done is closed when the loop ends; nil until Run
	done chan struct{}
	// last is the account state of the last pass; the loop owns it
	last Account

	mu              sync.Mutex
	subscribers     [stageCount][]*subscriber
	lastCoordDenied time.Time
	// passes counts the passes that are over
	passes uint64
	// notified counts the signals; covering is the count the running pass began with,
	// acked the count the last finished pass began with
	notified uint64
	covering uint64
	acked    uint64
	// pending tells that a pass is due, running that one is under way
	pending bool
	running bool

	// eventSender and sessions are nil in an app without them (tests)
	eventSender event.Sender
	sessions    session.HookRunner
	// sendMu is held by the hook of a new session from its read of the account state to
	// the end of its send, and by the loop around the comparison with the last broadcast
	// and the broadcast of the state its pass read before: a send to a session and a
	// broadcast do not interleave, and the hook sees what was broadcast last
	sendMu sync.Mutex
	// sent is the state of the last broadcast; hasSent is false until the first one
	sent    Account
	hasSent bool
	// resend tells the next pass to broadcast also a state equal to sent: a session was
	// told another one in between
	resend bool
	// closed stops the hook of a new session: the hook runner does not forget it
	closed bool
}

func New() Service {
	return &service{
		now:  time.Now,
		wake: make(chan struct{}, 1),
		stop: make(chan struct{}),
		last: Account{SyncWrite: true, FileWrite: true},
	}
}

func (s *service) Name() string {
	return CName
}

func (s *service) Init(a *app.App) error {
	if s.cancelObserve != nil {
		s.cancelObserve()
	}
	s.client = a.MustComponent(authclient.CName).(authclient.Client)
	// the callback runs on the worker of the client: it only signals
	s.cancelObserve = s.client.Observe(func(authclient.State) { s.signal() })
	// optional: absent in local-only and test apps
	if c := a.Component(DeviceNetworkStateCName); c != nil {
		var ok bool
		if s.connectivity, ok = c.(networkConnectivity); !ok {
			log.Warn("networkState component has no connectivity hooks; the sync receipt is not refreshed on reconnect")
		}
	}
	// optional: absent in test apps
	s.eventSender, s.sessions = nil, nil
	if sender, err := app.GetComponent[event.Sender](a); err == nil {
		s.eventSender = sender
	}
	if sessions, err := app.GetComponent[session.HookRunner](a); err == nil {
		s.sessions = sessions
	}
	return nil
}

func (s *service) Run(context.Context) error {
	if s.done != nil {
		return nil
	}
	s.done = make(chan struct{})
	go s.loop()
	if s.connectivity != nil {
		// the receipt client does not watch connections
		s.connectivity.RegisterConnectivityHook(func(online bool) {
			if online {
				s.Refresh()
			}
		})
	}
	if s.eventSender != nil && s.sessions != nil {
		s.sessions.RegisterHook(s.sendAccountToSession)
	}
	// the initial change
	s.signal()
	return nil
}

func (s *service) Close(context.Context) error {
	if s.cancelObserve != nil {
		s.cancelObserve()
		s.cancelObserve = nil
	}
	s.sendMu.Lock()
	s.closed = true
	s.sendMu.Unlock()
	// Close also follows a failed Init of a later component: there is no loop to wait for then
	if s.done == nil {
		return nil
	}
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	<-s.done
	return nil
}

func (s *service) CanWrite(perm authproto.Permission, spaceId string) bool {
	// before Init nothing is known, and what is not known is allowed
	if s.client == nil {
		return true
	}
	return s.client.CanWrite(perm, spaceId)
}

func (s *service) Refused(perm authproto.Permission, spaceId string) bool {
	// before Init nothing is known, and what is not known is no refusal
	if s.client == nil {
		return false
	}
	return s.client.Refused(perm, spaceId)
}

func (s *service) Account() Account {
	return Account{
		SyncWrite: s.CanWrite(authproto.Permission_SyncWrite, ""),
		FileWrite: s.CanWrite(authproto.Permission_FileWrite, ""),
	}
}

func (s *service) Subscribe(stage Stage, fn func(Change)) (cancel func()) {
	sub := &subscriber{fn: fn}
	s.mu.Lock()
	s.subscribers[stage] = append(s.subscribers[stage], sub)
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.subscribers[stage] = slices.DeleteFunc(slices.Clone(s.subscribers[stage]), func(other *subscriber) bool {
			return other == sub
		})
		s.mu.Unlock()
		// waits for a call in flight
		sub.mu.Lock()
		sub.canceled = true
		sub.mu.Unlock()
	}
}

func (s *service) WriteDenied(peerId string, perm authproto.Permission, spaceId string) {
	if s.client != nil {
		s.client.WriteDenied(peerId, perm, spaceId)
	}
}

func (s *service) CoordinatorDenied(spaceId string) {
	if !s.CanWrite(authproto.Permission_SyncWrite, spaceId) {
		return
	}
	now := s.now()
	s.mu.Lock()
	due := s.lastCoordDenied.IsZero() || now.Sub(s.lastCoordDenied) >= coordinatorDeniedRefreshEvery
	if due {
		s.lastCoordDenied = now
	}
	s.mu.Unlock()
	if due {
		s.Refresh()
	}
}

func (s *service) ExpectGrants() {
	if s.client != nil {
		s.client.ExpectGrants()
	}
}

func (s *service) Refresh() {
	if s.client != nil {
		s.client.Refresh()
	}
}

// Passes returns the number of passes that are over.
func (s *service) Passes() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.passes
}

// Idle reports whether no pass is running and none is due.
func (s *service) Idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.pending && !s.running
}

// Notified returns the number of signals so far.
func (s *service) Notified() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notified
}

// Acked returns the number of signals that a finished pass began after.
func (s *service) Acked() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acked
}

// signal asks for a pass; one that is due already covers this one. It never blocks.
func (s *service) signal() {
	s.mu.Lock()
	s.notified++
	wake := !s.pending
	s.pending = true
	s.mu.Unlock()
	if !wake {
		// a pass is due and has not begun: it will see this signal too
		return
	}
	// pending was false, so the loop has taken the last wake: the slot is free
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// loop is the one goroutine the subscribers are called on.
func (s *service) loop() {
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		case <-s.wake:
		}
		s.pass()
	}
}

// pass tells every subscriber of the current state, the stages in order.
func (s *service) pass() {
	s.mu.Lock()
	s.pending, s.running = false, true
	s.covering = s.notified
	subscribers := s.subscribers
	s.mu.Unlock()

	change := Change{Prev: s.last, Cur: s.Account()}
	for _, stage := range subscribers {
		for _, sub := range stage {
			sub.call(change)
		}
	}
	s.last = change.Cur
	s.broadcastAccount(change.Cur)

	s.mu.Lock()
	s.passes++
	s.acked = s.covering
	s.running = false
	s.mu.Unlock()
}

// broadcastAccount tells every session the write state of the account the subscribers of
// the pass were just told, when it differs from what the sessions were told last: once at
// the start, and then on a change. A state that changed during the pass is not read here:
// its own pass, which is due, announces it after its subscribers.
func (s *service) broadcastAccount(account Account) {
	if s.eventSender == nil {
		return
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.hasSent && !s.resend && account == s.sent {
		return
	}
	s.sent, s.hasSent, s.resend = account, true, false
	s.eventSender.Broadcast(accountEvent(account))
}

// sendAccountToSession tells a new session the write state of the account as it is now.
// The state can differ from the last broadcast with no pass on its way: past the end of a
// receipt the client fetches before it notifies. A pass is asked for, and the next
// broadcast goes out whatever it says, so that this session is not left on a state nobody
// else was told. A pass that was already running may be the one that uses up that
// permission, with the state it read before; the pass asked for here reads a newer one
// and announces it if it differs from that broadcast.
func (s *service) sendAccountToSession(ctx session.Context) error {
	s.sendMu.Lock()
	if s.closed {
		s.sendMu.Unlock()
		return nil
	}
	account := s.Account()
	s.eventSender.SendToSession(ctx.ID(), accountEvent(account))
	apart := s.hasSent && account != s.sent
	if apart {
		s.resend = true
	}
	s.sendMu.Unlock()
	if apart {
		s.signal()
	}
	return nil
}

func accountEvent(account Account) *pb.Event {
	return event.NewEventSingleMessage("", &pb.EventMessageValueOfAccountSyncGrantsUpdate{
		AccountSyncGrantsUpdate: &pb.EventAccountSyncGrantsUpdate{
			SyncWrite: account.SyncWrite,
			FileWrite: account.FileWrite,
		},
	})
}
