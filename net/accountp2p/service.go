package accountp2p

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/rpc/server"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
)

const CName = "net.accountp2p"

// SpacePeerObserver consumes the exact authenticated connection. The peer ID
// alone may also name a LAN connection in the shared pool.
type SpacePeerObserver interface {
	AccountNetworkRestored()
	AccountPeerAdmitted(peer.Peer)
	AccountPeerConnected(context.Context, peer.Peer)
	AccountPeerDisconnected(peer.Peer)
}

type retry struct {
	next  time.Time
	delay time.Duration
}

type Service struct {
	stats       debugstat.StatService
	transport   *Transport
	layer       *accountLayer
	server      server.DRPCServer
	connections peerobserver.Notifier
	dialPeer    func(context.Context, string, string) (peer.Peer, error)
	observer    SpacePeerObserver
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup

	admissionMu       sync.Mutex
	mu                sync.Mutex
	closed            bool
	discoveryComplete bool
	networkGeneration uint64
	tickets           map[string]string
	pending           map[string]time.Time
	live              map[string]peer.Peer
	outbound          map[string]bool
	retry             map[string]retry
	attempts          []time.Time
	demandAttempts    []time.Time
	extra             map[string]bool
	demands           map[*demand]struct{}
	changed           chan struct{}
	wake              chan struct{}
	resolve           chan struct{}
}

type demand struct{ skip map[string]bool }

func New() (*Transport, *Service) {
	s := &Service{
		tickets: map[string]string{}, pending: map[string]time.Time{},
		live: map[string]peer.Peer{}, outbound: map[string]bool{}, extra: map[string]bool{}, retry: map[string]retry{}, demands: map[*demand]struct{}{},
		wake: make(chan struct{}, 1), resolve: make(chan struct{}, 1), changed: make(chan struct{}),
	}
	s.transport = &Transport{inner: iroh.New(), isKnown: s.known, onAuthenticated: s.pendingInbound}
	return s.transport, s
}

func (s *Service) Enabled() bool { return s.layer != nil }

func (s *Service) Name() string { return CName }
func (s *Service) Init(a *app.App) error {
	cfg := app.MustComponent[globalConfig](a)
	g := cfg.GlobalP2PConfig()
	if !g.Enabled || !s.transport.cfg.Enabled {
		return nil
	}
	s.server = app.MustComponent[server.DRPCServer](a)
	s.connections = peerobserver.FromApp(a)
	s.dialPeer = s.dialAuthenticated
	keys := app.MustComponent[accountservice.Service](a).Account()
	var err error
	s.layer, err = newAccountLayer(keys.SignKey, keys.PeerId, g, cfg.GetNodeConf().NetworkId, cfg.GetRepoPath(), s.transport.inner.Ticket, s.setTickets)
	if err != nil {
		return err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.transport.SetAccepter(s)
	if observer, err := app.GetComponent[SpacePeerObserver](a); err == nil {
		s.observer = observer
	}
	if stats, err := app.GetComponent[debugstat.StatService](a); err == nil {
		s.stats = stats
		stats.AddProvider(s)
	}
	if nc, err := app.GetComponent[interface{ RegisterConnectivityHook(func(bool)) }](a); err == nil {
		nc.RegisterConnectivityHook(s.connectivityChanged)
	}
	return nil
}

func (s *Service) Run(ctx context.Context) error {
	if s.layer == nil {
		return nil
	}
	s.wg.Add(3)
	go func() { defer s.wg.Done(); s.layer.run(s.ctx, s.resolve) }()
	go func() {
		defer s.wg.Done()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-s.transport.inner.TicketUpdates():
				s.Wake()
			}
		}
	}()
	go func() { defer s.wg.Done(); s.connectLoop(s.ctx) }()
	return nil
}

func (s *Service) Close(context.Context) error {
	if s.stats != nil {
		s.stats.RemoveProvider(s)
	}
	s.mu.Lock()
	s.closed = true
	s.broadcastLocked()
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
	return nil
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// A failed dial belongs to the old network. Retain the rolling attempt budget
// and immediately reconsider routes after the device recovery worker's flush.
func (s *Service) connectivityChanged(online bool) {
	if !online {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.networkGeneration++
	clear(s.retry)
	s.broadcastLocked()
	s.mu.Unlock()
	s.Wake()
	if s.observer != nil {
		s.observer.AccountNetworkRestored()
	}
}
func (s *Service) Changes() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func (s *Service) Wake()            { signal(s.resolve); signal(s.wake) }
func (s *Service) broadcastLocked() { close(s.changed); s.changed = make(chan struct{}) }

func (s *Service) known(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && (s.tickets[id] != "" || s.live[id] != nil)
}
func (s *Service) pendingInbound(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || (s.live[id] == nil && s.pending[id].IsZero() && len(s.live)+len(s.pending) >= 12) {
		return false
	}
	s.pending[id] = time.Now().Add(15 * time.Second)
	signal(s.wake)
	return true
}

// Accept receives only inbound connections admitted by the stock iroh handshake.
func (s *Service) Accept(mc transport.MultiConn) error {
	p, err := peer.NewPeer(withConnectionID(mc), s.server)
	if err != nil {
		return err
	}
	if err = s.track(s.ctx, p, false, false, 0); err != nil {
		_ = p.Close()
	}
	return err
}

func (s *Service) dialAuthenticated(ctx context.Context, id, ticket string) (peer.Peer, error) {
	mc, err := s.transport.Dial(peer.CtxWithExpectedPeerId(ctx, id), ticket)
	if err != nil {
		return nil, err
	}
	p, err := peer.NewPeer(withConnectionID(mc), s.server)
	if err != nil {
		_ = mc.Close()
	}
	return p, err
}

func (s *Service) setTickets(tickets map[string]string, complete bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	old := s.tickets
	s.tickets = tickets
	s.discoveryComplete = complete
	for id, t := range old {
		if t != tickets[id] {
			delete(s.retry, id)
		}
	}
	s.broadcastLocked()
	signal(s.wake)
}

func (s *Service) connectLoop(ctx context.Context) {
	for ctx.Err() == nil {
		id, onDemand, delay := s.nextDial()
		if id != "" {
			s.dial(ctx, id, onDemand)
			continue
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

func (s *Service) nextDial() (string, bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	delay := time.Minute
	for id, until := range s.pending {
		if now.After(until) {
			delete(s.pending, id)
			s.broadcastLocked()
		} else {
			delay = min(delay, 100*time.Millisecond)
		}
	}
	s.attempts = slices.DeleteFunc(s.attempts, func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	s.demandAttempts = slices.DeleteFunc(s.demandAttempts, func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	if len(s.live)+len(s.pending) >= 12 {
		return "", false, delay
	}
	if len(s.attempts) >= 6 {
		return "", false, min(delay, s.attempts[0].Add(time.Minute).Sub(now))
	}
	ids := slices.Sorted(maps.Keys(s.tickets))
	for _, id := range ids {
		if s.live[id] != nil || !s.pending[id].IsZero() {
			continue
		}
		if r := s.retry[id]; r.next.After(now) {
			delay = min(delay, r.next.Sub(now))
			continue
		}
		onDemand := len(s.outbound)-len(s.extra) >= 4
		if onDemand {
			need := false
			for d := range s.demands {
				if !d.skip[id] {
					need = true
					break
				}
			}
			if !need || len(s.live)+len(s.pending) >= 8 {
				continue
			}
			if len(s.demandAttempts) >= 3 {
				delay = min(delay, s.demandAttempts[0].Add(time.Minute).Sub(now))
				continue
			}
			s.demandAttempts = append(s.demandAttempts, now)
		}
		s.attempts = append(s.attempts, now)
		return id, onDemand, 0
	}
	return "", false, delay
}

func (s *Service) dial(ctx context.Context, id string, onDemand bool) {
	s.mu.Lock()
	generation, ticket := s.networkGeneration, s.tickets[id]
	s.mu.Unlock()
	dctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	start := time.Now()
	s.connections.Notify(peerobserver.Event{Kind: peerobserver.KindDialStarted, PeerId: id, Scheme: transport.Iroh, AddrCount: 1})
	p, err := s.dialPeer(dctx, id, ticket)
	if err == nil {
		err = s.track(ctx, p, true, onDemand, time.Since(start))
		if err == nil {
			return
		}
		_ = p.Close()
	}
	s.connections.Notify(peerobserver.Event{Kind: peerobserver.KindDialFailed, PeerId: id, Scheme: transport.Iroh, Err: err, Dur: time.Since(start)})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || errors.Is(err, errAdmissionCapacity) || generation != s.networkGeneration || s.tickets[id] != ticket {
		return
	}
	r := s.retry[id]
	if r.delay == 0 {
		r.delay = 30 * time.Second
	} else {
		r.delay = min(2*r.delay, 30*time.Minute)
	}
	r.next = time.Now().Add(r.delay)
	s.retry[id] = r
	s.broadcastLocked()
}

func (s *Service) track(ctx context.Context, p peer.Peer, out, onDemand bool, elapsed time.Duration) error {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	s.mu.Lock()
	id := p.Id()
	delete(s.pending, id)
	old := s.live[id]
	if s.closed || ctx.Err() != nil {
		s.mu.Unlock()
		return context.Canceled
	}
	// Another inbound authentication can fill a slot while this dial is in flight.
	if old == nil && (len(s.live)+len(s.pending) >= 12 || onDemand && len(s.live)+len(s.pending) >= 8) {
		s.mu.Unlock()
		return errAdmissionCapacity
	}
	if old == p {
		s.mu.Unlock()
		return nil
	}
	if old != nil && !old.IsClosed() && (s.outbound[id] == out || out != (s.layer.self < id)) {
		s.mu.Unlock()
		return errors.New("already connected to account device")
	}
	s.live[id] = p
	delete(s.extra, id)
	if onDemand {
		s.extra[id] = true
		p.SetTTL(5 * time.Minute)
	}
	if out {
		s.outbound[id] = true
	} else {
		delete(s.outbound, id)
	}
	delete(s.retry, id)
	s.broadcastLocked()
	s.wg.Add(1)
	s.mu.Unlock()
	event := peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: id, Scheme: transport.Iroh, Inbound: !out, Dur: elapsed}
	if version, err := peer.CtxProtoVersion(p.Context()); err == nil {
		event.ProtoVersion = version
	}
	s.connections.Notify(event)
	if s.observer != nil {
		s.observer.AccountPeerAdmitted(p)
	}
	if old != nil {
		_ = old.Close()
	}
	go func() {
		defer s.wg.Done()
		pctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			gc := time.NewTicker(time.Minute)
			defer gc.Stop()
			for {
				select {
				case <-gc.C:
					_, _ = p.TryClose(30 * time.Minute)
				case <-p.CloseChan():
					cancel()
					return
				case <-pctx.Done():
					return
				}
			}
		}()
		if s.observer != nil {
			s.observer.AccountPeerConnected(pctx, p)
		}
		<-pctx.Done()
		_ = p.Close()
		cancel()
		<-done
		s.mu.Lock()
		if s.live[id] == p {
			delete(s.live, id)
			delete(s.outbound, id)
			delete(s.extra, id)
			s.broadcastLocked()
		}
		s.mu.Unlock()
		if s.observer != nil {
			s.observer.AccountPeerDisconnected(p)
		}
		s.connections.Notify(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: id, Scheme: transport.Iroh, Inbound: !out})
		signal(s.wake)
	}()
	return nil
}

var (
	errAdmissionCapacity   = errors.New("account connection capacity reached")
	ErrDiscoveryIncomplete = errors.New("account device discovery timed out without a known candidate")
	ErrNoSibling           = errors.New("no other account device available")
	ErrSiblingUnavailable  = errors.New("an untried account device is currently unavailable")
)

type persistentDemandKey struct{}

// WithPendingRead keeps a first-source waiter registered through a failed dial's
// backoff. The connector's existing attempt budget and retry timer still govern it.
func WithPendingRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, persistentDemandKey{}, true)
}

// Demand asks the single connector to bring up an additional sibling after
// a missing Space, Object or block. Concurrent consumers share attempts.
func (s *Service) Demand(ctx context.Context, skip map[string]bool) (peer.Peer, error) {
	s.mu.Lock()
	d := &demand{skip: maps.Clone(skip)}
	s.demands[d] = struct{}{}
	defer func() { delete(s.demands, d); s.mu.Unlock() }()
	for {
		waitErr := ctx.Err()
		if s.closed || s.layer == nil {
			if waitErr != nil {
				return nil, waitErr
			}
			return nil, ErrNoSibling
		}
		for id, p := range s.live {
			if !skip[id] && !p.IsClosed() {
				if waitErr != nil {
					return nil, waitErr
				}
				return p, nil
			}
		}
		var known, haveCandidate bool
		for id, until := range s.pending {
			if !skip[id] && until.After(time.Now()) {
				known, haveCandidate = true, true
				break
			}
		}
		for id := range s.tickets {
			if skip[id] {
				continue
			}
			known = true
			if !s.retry[id].next.After(time.Now()) {
				haveCandidate = true
				break
			}
		}
		if waitErr != nil {
			if !known && !s.discoveryComplete && errors.Is(waitErr, context.DeadlineExceeded) {
				return nil, errors.Join(waitErr, ErrDiscoveryIncomplete)
			}
			return nil, waitErr
		}
		if known && ((!haveCandidate && ctx.Value(persistentDemandKey{}) != true) || len(s.outbound)-len(s.extra) >= 4 && len(s.live)+len(s.pending) >= 8) {
			return nil, ErrSiblingUnavailable
		}
		if !known && s.discoveryComplete {
			return nil, ErrNoSibling
		}
		signal(s.wake)
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		s.mu.Lock()
	}
}
func (s *Service) ProvideStat() any {
	s.mu.Lock()
	live := len(s.live)
	s.mu.Unlock()
	a := s.layer
	if a == nil {
		return nil
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return struct {
		RelayConnected            bool
		KnownDevices, LiveDevices int
		LastResolve, LastPublish  time.Time
	}{s.transport.inner.RelayConnected(), a.known, live, a.resolved, a.published}
}

func (s *Service) StatId() string   { return CName }
func (s *Service) StatType() string { return CName }
