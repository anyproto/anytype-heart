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
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
)

const CName = "net.accountp2p"

type irohDialer interface {
	DialIroh(context.Context, string) (peer.Peer, error)
}

// SpacePeerObserver consumes the exact authenticated connection. The peer ID
// alone may also name a LAN connection in the shared pool.
type SpacePeerObserver interface {
	AccountPeerConnected(context.Context, peer.Peer)
	AccountPeerDisconnected(peer.Peer)
}

type retry struct {
	next  time.Time
	delay time.Duration
}

type Service struct {
	transport   *Transport
	layer       *accountLayer
	peerService peerservice.PeerService
	dialer      irohDialer
	pool        pool.Pool
	observer    SpacePeerObserver
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	lan      map[string][]string
	tickets  map[string]string
	pending  map[string]time.Time
	live     map[string]peer.Peer
	outbound map[string]bool
	retry    map[string]retry
	attempts []time.Time
	demands  map[*demand]struct{}
	changed  chan struct{}
	wake     chan struct{}
	resolve  chan struct{}
}

type demand struct{ skip map[string]bool }

func New() (*Transport, *Service) {
	s := &Service{
		lan: map[string][]string{}, tickets: map[string]string{}, pending: map[string]time.Time{},
		live: map[string]peer.Peer{}, outbound: map[string]bool{}, retry: map[string]retry{}, demands: map[*demand]struct{}{},
		wake: make(chan struct{}, 1), resolve: make(chan struct{}, 1), changed: make(chan struct{}),
	}
	s.transport = &Transport{inner: iroh.New(), isKnown: s.known, onAuthenticated: s.pendingInbound}
	return s.transport, s
}

func (s *Service) Enabled() bool { return s.layer != nil }

func (s *Service) Name() string { return CName }
func (s *Service) Init(a *app.App) error {
	s.peerService = app.MustComponent[peerservice.PeerService](a)
	cfg := app.MustComponent[globalConfig](a)
	g := cfg.GlobalP2PConfig()
	if !g.Enabled || !s.transport.cfg.Enabled {
		return nil
	}
	s.dialer, _ = s.peerService.(irohDialer)
	keys := app.MustComponent[accountservice.Service](a).Account()
	var err error
	s.layer, err = newAccountLayer(keys.SignKey, keys.PeerId, g, cfg.NetworkId(), cfg.GetRepoPath(), s.transport.inner.Ticket, s.setTickets)
	if err != nil {
		return err
	}
	s.pool = app.MustComponent[pool.Service](a)
	s.observer, _ = app.GetComponent[SpacePeerObserver](a)
	if nc, err := app.GetComponent[interface{ RegisterConnectivityHook(func(bool)) }](a); err == nil {
		nc.RegisterConnectivityHook(func(online bool) {
			if online {
				s.Wake()
			}
		})
	}
	return nil
}

func (s *Service) Run(ctx context.Context) error {
	if s.layer == nil {
		return nil
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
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

func (s *Service) SetLANAddrs(id string, addrs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if len(addrs) > 0 {
		s.lan[id] = slices.Clone(addrs)
	} else {
		delete(s.lan, id)
	}
	s.installLocked(id)
}
func (s *Service) installLocked(id string) {
	addrs := slices.Clone(s.lan[id])
	if ticket := s.tickets[id]; ticket != "" {
		addrs = append(addrs, transport.Iroh+"://"+ticket)
	}
	s.peerService.SetPeerAddrs(id, addrs)
}

func (s *Service) setTickets(tickets map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	old := s.tickets
	s.tickets = tickets
	for id, t := range old {
		if t != tickets[id] {
			s.installLocked(id)
			delete(s.retry, id)
		}
	}
	for id := range tickets {
		if old[id] == "" {
			s.installLocked(id)
		}
	}
	s.broadcastLocked()
	signal(s.wake)
}

func (s *Service) connectLoop(ctx context.Context) {
	for ctx.Err() == nil {
		s.collectIncoming(ctx)
		id, delay := s.nextDial()
		if id != "" {
			s.dial(ctx, id)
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

func (s *Service) collectIncoming(ctx context.Context) {
	s.mu.Lock()
	ids := slices.Collect(maps.Keys(s.pending))
	s.mu.Unlock()
	for _, id := range ids {
		p, err := s.pool.Pick(ctx, id)
		if err == nil && isIroh(p) && !p.IsClosed() {
			s.track(ctx, p, false)
		}
	}
}

func (s *Service) nextDial() (string, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	delay := time.Minute
	for id, until := range s.pending {
		if now.After(until) {
			delete(s.pending, id)
		} else {
			delay = min(delay, 100*time.Millisecond)
		}
	}
	s.attempts = slices.DeleteFunc(s.attempts, func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	if len(s.attempts) >= 6 {
		return "", min(delay, s.attempts[0].Add(time.Minute).Sub(now))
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
		if len(s.outbound) >= 4 {
			need := false
			for d := range s.demands {
				if !d.skip[id] {
					need = true
					break
				}
			}
			if !need || len(s.live) >= 11 {
				continue
			}
		}
		s.attempts = append(s.attempts, now)
		return id, 0
	}
	return "", delay
}

func (s *Service) dial(ctx context.Context, id string) {
	dctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	p, err := s.dialer.DialIroh(dctx, id)
	if err == nil {
		s.mu.Lock()
		inbound := s.pending[id].After(time.Now()) || s.live[id] != nil
		s.mu.Unlock()
		if inbound || ctx.Err() != nil {
			_ = p.Close()
			return
		}
		err = s.pool.AddPeer(dctx, p)
		if err == nil {
			s.track(ctx, p, true)
			return
		}
		_ = p.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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

func (s *Service) track(ctx context.Context, p peer.Peer, out bool) {
	s.mu.Lock()
	id := p.Id()
	delete(s.pending, id)
	if s.closed || s.live[id] == p {
		s.mu.Unlock()
		return
	}
	s.live[id] = p
	if out {
		s.outbound[id] = true
	} else {
		delete(s.outbound, id)
	}
	delete(s.retry, id)
	s.broadcastLocked()
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		pctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			select {
			case <-p.CloseChan():
				cancel()
			case <-pctx.Done():
			}
		}()
		if s.observer != nil {
			s.observer.AccountPeerConnected(pctx, p)
		}
		<-pctx.Done()
		cancel()
		<-done
		s.mu.Lock()
		if s.live[id] == p {
			delete(s.live, id)
			delete(s.outbound, id)
			s.broadcastLocked()
		}
		s.mu.Unlock()
		if s.observer != nil {
			s.observer.AccountPeerDisconnected(p)
		}
		signal(s.wake)
	}()
}

var ErrNoSibling = errors.New("no other account device available")

// Demand asks the single connector to bring up an additional sibling after
// a missing Space, Object or block. Concurrent consumers share attempts.
func (s *Service) Demand(ctx context.Context, skip map[string]bool) (peer.Peer, error) {
	s.mu.Lock()
	d := &demand{skip: maps.Clone(skip)}
	s.demands[d] = struct{}{}
	defer func() { delete(s.demands, d); s.mu.Unlock() }()
	for {
		if s.closed || s.layer == nil {
			return nil, ErrNoSibling
		}
		for id, p := range s.live {
			if !skip[id] && !p.IsClosed() {
				return p, nil
			}
		}
		haveCandidate := false
		for id := range s.tickets {
			if !skip[id] && !s.retry[id].next.After(time.Now()) {
				haveCandidate = true
				break
			}
		}
		if !haveCandidate && !s.layer.unresolved() {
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
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}
func (a *accountLayer) unresolved() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.resolved.IsZero()
}
