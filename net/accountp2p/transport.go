package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/tmc/go-iroh/endpointticket"
	"github.com/tmc/go-iroh/netaddr"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

var (
	errDifferentAccount = errors.New("iroh handshake did not prove the selected account")
	// errAccountKeyMismatch is errDifferentAccount for the one case in which
	// the other account's key was seen. Its text is the same.
	errAccountKeyMismatch = keyMismatchError{}
	errUnconfiguredRelay  = errors.New("iroh ticket has no configured relay")
	log                   = logger.NewNamed("net.accountp2p")
)

type keyMismatchError struct{}

func (keyMismatchError) Error() string { return errDifferentAccount.Error() }
func (keyMismatchError) Unwrap() error { return errDifferentAccount }

// maxTicketSize bounds a ticket before it is decoded: tickets come from the
// account record and its cache.
const maxTicketSize = 2048

// closeTimeout bounds the shutdown of one endpoint.
const closeTimeout = 5 * time.Second

type globalConfig interface {
	GlobalP2PConfig() config.GlobalP2P
	GlobalP2POptedOut() bool
	SetGlobalP2POptOut(optOut bool) error
	GlobalP2PPublishedOn(scope string) bool
	SetGlobalP2PPublishedOn(scope string, published bool) error
	GlobalP2PConfigError() error
	GetNodeConf() nodeconf.Configuration
	GetRepoPath() string
}

// Transport is the iroh transport any-sync's peer service uses: it is
// registered under transport.IrohCName. It admits only this account's own
// devices, in both directions, and dials only relay-only tickets whose relays
// the active network lists.
//
// The stock iroh transport underneath cannot run again once closed (its run
// context is made in Init and cancelled in Close), while the endpoint has to
// close and reopen at runtime: the preference toggle, and the app going to the
// background on mobile. So every open builds a new stock instance. The peer
// service sets the accepter once, at its Init; it is handed to each instance.
type Transport struct {
	a       *app.App
	cfg     config.GlobalP2P
	account crypto.PubKey

	// newInner is a seam for tests
	newInner func() iroh.Iroh

	// filters of the service; set before the first open
	allowIncoming  func(peerId string) bool
	allowHandshake func(peerId string, sameAccount bool) bool
	// retiredIncoming is told of an incoming connection on an endpoint that
	// is not the current one any more: it is refused without the filter.
	// admitHandshake is allowHandshake with the check that the endpoint is
	// still the current one inside it, so that what is counted is the
	// verdict that is returned. Both are optional.
	retiredIncoming func()
	admitHandshake  func(peerId string, sameAccount bool, current func() bool) bool

	mu       sync.RWMutex
	accepter transport.Accepter
	inner    iroh.Iroh
}

func newTransport() *Transport {
	return &Transport{newInner: iroh.New}
}

func (t *Transport) Name() string { return transport.IrohCName }

func (t *Transport) Init(a *app.App) error {
	t.a = a
	t.cfg = app.MustComponent[globalConfig](a).GlobalP2PConfig()
	t.account = app.MustComponent[accountservice.Service](a).Account().SignKey.GetPublic()
	return nil
}

func (t *Transport) SetAccepter(a transport.Accepter) {
	t.mu.Lock()
	t.accepter = a
	t.mu.Unlock()
}

func (t *Transport) current() iroh.Iroh {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.inner
}

// open binds a new endpoint. ctx bounds the bind only.
func (t *Transport) open(ctx context.Context) error {
	t.mu.RLock()
	accepter, opened := t.accepter, t.inner != nil
	t.mu.RUnlock()
	if opened {
		return nil
	}
	if accepter == nil {
		return &openError{stage: p2pobs.EndpointSetup, err: errors.New("iroh transport has no accepter")}
	}
	inner := t.newInner()
	inner.SetAccepter(accepter)
	isCurrent := func() bool { return t.current() == inner }
	inner.SetIncomingFilter(func(peerId string) bool {
		if !isCurrent() {
			if t.retiredIncoming != nil {
				t.retiredIncoming()
			}
			return false
		}
		return t.allowIncoming(peerId)
	})
	inner.SetHandshakeFilter(func(peerId string, identity crypto.PubKey) bool {
		same := identity != nil && t.account.Equals(identity)
		if t.admitHandshake != nil {
			return t.admitHandshake(peerId, same, isCurrent)
		}
		return t.allowHandshake(peerId, same) && isCurrent()
	})
	if err := inner.Init(t.a); err != nil {
		return &openError{stage: p2pobs.EndpointSetup, err: fmt.Errorf("init iroh endpoint: %w", err)}
	}
	if err := inner.Run(ctx); err != nil {
		// a failed Run may have left goroutines of the instance behind
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		_ = inner.Close(closeCtx)
		cancel()
		return &openError{stage: p2pobs.EndpointBind, err: fmt.Errorf("bind iroh endpoint: %w", err)}
	}
	t.mu.Lock()
	t.inner = inner
	t.mu.Unlock()
	return nil
}

// openError is a failed open with the stage it failed in: before the bind,
// or in it. Its text is the cause's.
type openError struct {
	stage p2pobs.EndpointStage
	err   error
}

func (e *openError) Error() string { return e.err.Error() }
func (e *openError) Unwrap() error { return e.err }

// close shuts the current endpoint down, with every connection on it.
func (t *Transport) close() {
	t.mu.Lock()
	inner := t.inner
	t.inner = nil
	t.mu.Unlock()
	if inner == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	if err := inner.Close(ctx); err != nil {
		log.Debug("close iroh endpoint: " + err.Error())
	}
}

// ticket is the endpoint's own ticket, empty while closed or before the home
// relay session is up.
func (t *Transport) ticket() string {
	if inner := t.current(); inner != nil {
		return inner.Ticket()
	}
	return ""
}

// ticketUpdates is the current endpoint's update channel, nil while closed.
func (t *Transport) ticketUpdates() <-chan struct{} {
	if inner := t.current(); inner != nil {
		return inner.TicketUpdates()
	}
	return nil
}

func (t *Transport) relayConnected() bool {
	inner := t.current()
	return inner != nil && inner.RelayConnected()
}

// validateTicket accepts only what the account record can legitimately lead
// to: a small relay-only ticket whose relays the active network lists. It is
// checked at dial time, so it also covers tickets from the cache.
func (t *Transport) validateTicket(ticket string) error {
	if len(ticket) > maxTicketSize {
		return errUnconfiguredRelay
	}
	addr, err := endpointticket.Decode(ticket)
	if err != nil || addr.IsEmpty() {
		return errUnconfiguredRelay
	}
	// relay-only: an IP address or a custom transport address has no place
	// in a ticket built from the account record
	for _, transportAddr := range addr.Addrs() {
		relay, ok := transportAddr.(netaddr.RelayAddr)
		if !ok || !t.cfg.AllowsRelay(relay.URL.String()) {
			return errUnconfiguredRelay
		}
	}
	return nil
}

// Dial connects to an own device.
//
// Known limit of the stock transport (seen with any-sync v0.13.9 and go-iroh
// v0.3.0, and again with any-sync v0.13.11, go-iroh v0.5.1 and v0.6.1 and
// quic-go 0.66):
// once the remote device has reopened its endpoint, a dial from an endpoint
// that connected to the old one fails with "0-RTT rejected", every time,
// until this endpoint is reopened too: the resumed session belongs to the old
// endpoint and the stock Dial gives the connection up instead of continuing
// without early data. The device that reopened has an empty session cache and
// dials out fine, so the pair still connects, from that side. The connector
// counts the failed direction as an ordinary failure and backs off.
func (t *Transport) Dial(ctx context.Context, ticket string) (transport.MultiConn, error) {
	inner := t.current()
	if inner == nil {
		return nil, iroh.ErrNotRunning
	}
	if err := t.validateTicket(ticket); err != nil {
		return nil, err
	}
	mc, err := inner.Dial(ctx, ticket)
	if err != nil {
		return nil, fmt.Errorf("iroh dial: %w", err)
	}
	identity, err := peer.CtxPubKey(mc.Context())
	if err != nil || identity == nil || !t.account.Equals(identity) || t.current() != inner {
		_ = mc.Close()
		if err == nil && identity != nil && !t.account.Equals(identity) {
			// the handshake showed a key, and it is another account's
			return nil, errAccountKeyMismatch
		}
		return nil, errDifferentAccount
	}
	return mc, nil
}
