package accountp2p

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"go.uber.org/zap"
)

const (
	// maxConnections bounds the own devices connected or being admitted.
	maxConnections = 12
	// maxOutbound is how many connections this device keeps dialed itself.
	maxOutbound = 4
	// dialsPerMinute is the connector's dial budget.
	dialsPerMinute = 6
	dialTimeout    = 6 * time.Second
	// backoffMin / backoffMax bound the exponential backoff of a device that
	// fails to answer.
	backoffMin = 30 * time.Second
	backoffMax = 30 * time.Minute
	// ownSideRetry is the pause after a dial that failed for a reason on
	// this device's side. It is not a backoff: it does not grow.
	ownSideRetry = 5 * time.Second
	// pendingInbound is how long a device the handshake filter admitted
	// counts as connected before the pool hands its connection over.
	pendingInbound = 15 * time.Second
	// refusedWindow is how long after a successful dial a close still counts
	// as the device refusing the connection.
	refusedWindow = 2 * time.Second
	// tieWindow is how long after its own dial connected the tie-break
	// winner refuses the other side's inbound connection. It covers a dial
	// the loser started before the winner's connection reached it.
	tieWindow = dialTimeout + 2*time.Second
	// idleCheck bounds how long the loop sleeps without a wake-up.
	idleCheck = time.Minute
	// pickTimeout bounds a pool.Pick: it waits on a load in flight for the
	// same id, and "never dials" must not become "waits for a LAN dial".
	pickTimeout = 50 * time.Millisecond
	// adoptTimeout is how long an accepted connection is looked for in the
	// pool: the Connected event comes before the pool has it.
	adoptTimeout = 3 * time.Second
)

var errRefusedAfterHandshake = errors.New("device closed the connection after the handshake")

type retry struct {
	next  time.Time
	delay time.Duration
}

// connectorState is the connector's part of the service, guarded by
// Service.mu.
type connectorState struct {
	// generation counts network changes: a dial that failed on the previous
	// network says nothing about the device
	generation uint64
	// live holds the iroh connection to each device, dialed or accepted
	live map[string]peer.Peer
	// outbound holds, for each live connection this device dialed, when it
	// connected
	outbound map[string]time.Time
	// pending holds the devices the handshake filter just admitted
	pending map[string]time.Time
	// dialing is the device being dialed right now
	dialing  string
	retry    map[string]retry
	attempts []time.Time
	relayUp  bool

	admission unknownBudget
	wake      chan struct{}
	resolve   chan struct{}
}

func newConnectorState() connectorState {
	return connectorState{
		live:     map[string]peer.Peer{},
		outbound: map[string]time.Time{},
		pending:  map[string]time.Time{},
		retry:    map[string]retry{},
		wake:     make(chan struct{}, 1),
		resolve:  make(chan struct{}, 1),
	}
}

// resetConnector forgets everything tied to the endpoint that just closed.
func (s *Service) resetConnector() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.pending)
	clear(s.retry)
	s.dialing = ""
	s.relayUp = false
}

// Wake asks for a record lookup and a new dial plan now.
func (s *Service) Wake() {
	signal(s.resolve)
	signal(s.wake)
}

// connectivityChanged: a failed dial belongs to the old network. The dial
// budget stays, the backoff goes.
func (s *Service) connectivityChanged(online bool) {
	if !online {
		return
	}
	s.mu.Lock()
	s.generation++
	clear(s.retry)
	s.mu.Unlock()
	s.Wake()
}

// peerAddrChanged is the address book's callback: the device moved between
// its LAN list and its ticket, or its ticket changed. Its old failures say
// nothing about the new address.
func (s *Service) peerAddrChanged(peerId string) {
	s.mu.Lock()
	delete(s.retry, peerId)
	s.mu.Unlock()
	signal(s.wake)
}

// ticketChanged follows the own endpoint: when the home relay comes back,
// the failures collected while it was away were this device's own.
func (s *Service) ticketChanged() {
	up := s.transport.relayConnected()
	s.mu.Lock()
	recovered := up && !s.relayUp
	s.relayUp = up
	if recovered {
		clear(s.retry)
	}
	s.mu.Unlock()
	s.Wake()
}

// ObservePeerEvent picks up the connections the stock peer service accepted.
// It must not touch the pool for the peer named, nor block: the pool lookup
// runs on its own goroutine.
func (s *Service) ObservePeerEvent(ev peerobserver.Event) {
	if ev.Kind != peerobserver.KindConnected || !ev.Inbound || ev.Scheme != transport.Iroh {
		return
	}
	s.mu.Lock()
	if s.closed || !s.opened {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		s.adoptInbound(ev.PeerId)
	}()
}

func (s *Service) adoptInbound(peerId string) {
	deadline := time.Now().Add(adoptTimeout)
	for time.Now().Before(deadline) && s.ctx.Err() == nil {
		if p := s.pickIroh(peerId); p != nil {
			s.addLive(p, false)
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(pickTimeout):
		}
	}
}

// pick returns the pooled connection to a peer, nil when there is none. It
// never dials.
func (s *Service) pick(peerId string) peer.Peer {
	ctx, cancel := context.WithTimeout(s.ctx, pickTimeout)
	defer cancel()
	p, err := s.pool.Pick(ctx, peerId)
	if err != nil || p == nil || p.IsClosed() {
		return nil
	}
	return p
}

// pickIroh returns the pooled connection to a peer when it runs over iroh.
func (s *Service) pickIroh(peerId string) peer.Peer {
	if p := s.pick(peerId); p != nil && IsIroh(p) {
		return p
	}
	return nil
}

// countLocked is the number of devices connected or being admitted.
func (s *Service) countLocked(now time.Time) int {
	n := 0
	for _, p := range s.live {
		if !p.IsClosed() {
			n++
		}
	}
	for id, until := range s.pending {
		if !now.Before(until) {
			delete(s.pending, id)
			continue
		}
		if p, ok := s.live[id]; !ok || p.IsClosed() {
			n++
		}
	}
	return n
}

// hasRoomLocked reports whether the device may connect: a device that is
// already counted never takes a second slot, so a reconnect is not refused
// by its own stale connection.
func (s *Service) hasRoomLocked(now time.Time, peerId string) bool {
	if p, ok := s.live[peerId]; ok && !p.IsClosed() {
		return true
	}
	if until, ok := s.pending[peerId]; ok && now.Before(until) {
		return true
	}
	return s.countLocked(now) < maxConnections
}

// allowIncoming is the iroh incoming filter: it runs before any handshake.
// A device the account record names passes; an unknown peer passes under a
// small budget, and the handshake filter then admits it only if it proves
// this account.
func (s *Service) allowIncoming(peerId string) bool {
	// one connection per device: while a live LAN connection is pooled, the
	// device has no business on iroh
	if p := s.pick(peerId); p != nil && !IsIroh(p) {
		return false
	}
	now := time.Now()
	s.mu.Lock()
	ok := !s.closed && s.opened && s.hasRoomLocked(now, peerId)
	_, live := s.live[peerId]
	s.mu.Unlock()
	if !ok {
		return false
	}
	if live || s.book.Ticket(peerId) != "" {
		return true
	}
	return s.admission.allow(now, peerId)
}

// allowHandshake is the iroh handshake filter: sameAccount says whether the
// handshake proved this account's signing key. That proof is the whole
// admission; the spaces a device holds are never checked.
func (s *Service) allowHandshake(peerId string, sameAccount bool) bool {
	now := time.Now()
	s.admission.settle(now, peerId, sameAccount)
	if !sameAccount {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.opened {
		return false
	}
	if s.wonTieLocked(now, peerId) {
		return false
	}
	if !s.hasRoomLocked(now, peerId) {
		return false
	}
	s.pending[peerId] = now.Add(pendingInbound)
	signal(s.wake)
	return true
}

// wonTieLocked reports whether this device holds the winning side of a
// simultaneous connect with the peer: the connection dialed by the smaller
// peer id wins. It is true only while this device's own dial to the peer is
// in flight, or connected within tieWindow. Outside of that an inbound
// connection always replaces the old one, whoever dialed it: that is a
// reconnect, and the old connection is stale on the other side.
func (s *Service) wonTieLocked(now time.Time, peerId string) bool {
	if s.self >= peerId {
		return false
	}
	if s.dialing == peerId {
		return true
	}
	at, dialed := s.outbound[peerId]
	if !dialed || now.Sub(at) >= tieWindow {
		return false
	}
	p, ok := s.live[peerId]
	return ok && !p.IsClosed()
}

// addLive records the iroh connection to a device and watches it.
func (s *Service) addLive(p peer.Peer, outbound bool) {
	id := p.Id()
	now := time.Now()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if cur, ok := s.live[id]; ok && cur == p {
		s.mu.Unlock()
		return
	}
	s.live[id] = p
	if outbound {
		s.outbound[id] = now
	} else {
		delete(s.outbound, id)
	}
	delete(s.pending, id)
	delete(s.retry, id)
	observers := slices.Clone(s.observers)
	s.wg.Add(1)
	s.mu.Unlock()
	log.Info("own device connected", zap.String("peerId", id), zap.Bool("outbound", outbound))
	for _, o := range observers {
		o.DeviceConnected(p)
	}
	go func() {
		defer s.wg.Done()
		select {
		case <-p.CloseChan():
		case <-s.ctx.Done():
			return
		}
		s.mu.Lock()
		gone := s.live[id] == p
		if gone {
			delete(s.live, id)
			delete(s.outbound, id)
		}
		observers := slices.Clone(s.observers)
		s.mu.Unlock()
		if !gone {
			// replaced by a newer connection, which was reported already
			return
		}
		for _, o := range observers {
			o.DeviceDisconnected(id)
		}
		signal(s.wake)
	}()
}

func (s *Service) connectLoop(ctx context.Context) {
	for ctx.Err() == nil {
		s.sweep()
		id, delay := s.nextDial(time.Now())
		if id != "" {
			s.dial(ctx, id)
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// sweep adopts connections the observer path missed.
func (s *Service) sweep() {
	for _, id := range s.book.dialable() {
		s.mu.Lock()
		p, ok := s.live[id]
		s.mu.Unlock()
		if ok && !p.IsClosed() {
			continue
		}
		if p := s.pickIroh(id); p != nil {
			s.addLive(p, false)
		}
	}
}

// nextDial plans one dial: the first device, most recently seen first, that
// is reachable only through its ticket, not connected and not backing off.
// Without a home relay nothing is dialed: the failure would be this device's
// own.
func (s *Service) nextDial(now time.Time) (string, time.Duration) {
	candidates := s.book.dialable()
	relayUp := s.transport.relayConnected()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.relayUp = relayUp
	delay := idleCheck
	if !relayUp {
		return "", delay
	}
	s.attempts = slices.DeleteFunc(s.attempts, func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	if s.countLocked(now) >= maxConnections {
		return "", delay
	}
	outbound := 0
	for id := range s.outbound {
		if p, ok := s.live[id]; ok && !p.IsClosed() {
			outbound++
		}
	}
	if outbound >= maxOutbound {
		return "", delay
	}
	if len(s.attempts) >= dialsPerMinute {
		return "", max(min(delay, s.attempts[0].Add(time.Minute).Sub(now)), time.Millisecond)
	}
	for _, id := range candidates {
		if p, ok := s.live[id]; ok && !p.IsClosed() {
			continue
		}
		if until, ok := s.pending[id]; ok && now.Before(until) {
			delay = min(delay, until.Sub(now))
			continue
		}
		if r := s.retry[id]; r.next.After(now) {
			delay = min(delay, r.next.Sub(now))
			continue
		}
		s.attempts = append(s.attempts, now)
		s.dialing = id
		return id, 0
	}
	return "", max(delay, time.Millisecond)
}

// dial is the single iroh dial path: the peer service is called directly,
// with the only ctx that carries CtxWithGlobalDial, and the connection is
// handed to the pool as an incoming-style peer. Going around pool.Get means
// no pool load is ever in flight for a device, so every Pick answers at once.
func (s *Service) dial(ctx context.Context, id string) {
	s.mu.Lock()
	generation := s.generation
	s.mu.Unlock()

	dctx, cancel := context.WithTimeout(peerservice.CtxWithGlobalDial(ctx), dialTimeout)
	p, err := s.dialer.Dial(dctx, id)
	cancel()

	loser := s.self > id
	if err == nil {
		if existing := s.pickIroh(id); loser && existing != nil {
			// simultaneous connect, and the other side's connection is the
			// one that stays: adding ours would close it
			_ = p.Close()
			s.dialDone(id)
			s.addLive(existing, false)
			return
		}
		if s.book.HasLAN(id) {
			// the device moved to the LAN while the dial ran: one
			// connection per device, and the LAN one wins
			_ = p.Close()
			s.dialDone(id)
			return
		}
		if err = s.pool.AddPeer(ctx, p); err != nil {
			_ = p.Close()
		} else {
			// before dialing is cleared, so the tie window has no gap
			s.addLive(p, true)
			s.dialDone(id)
			select {
			case <-p.CloseChan():
				err = errRefusedAfterHandshake
			case <-time.After(refusedWindow):
				return
			case <-ctx.Done():
				return
			}
		}
	}
	s.dialDone(id)
	// A dial the other side refused, or closed right away, is the losing
	// side of a simultaneous connect when the winner's connection is here by
	// the end of the window. That is a connection, not a failure.
	if loser && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
		if existing := s.waitIroh(ctx, id, refusedWindow); existing != nil {
			s.addLive(existing, false)
			return
		}
	} else if existing := s.pickIroh(id); existing != nil {
		s.addLive(existing, false)
		return
	}
	s.dialFailed(ctx, id, generation, err)
}

func (s *Service) dialDone(id string) {
	s.mu.Lock()
	if s.dialing == id {
		s.dialing = ""
	}
	s.mu.Unlock()
}

// waitIroh waits for a pooled iroh connection to the peer.
func (s *Service) waitIroh(ctx context.Context, id string, wait time.Duration) peer.Peer {
	deadline := time.Now().Add(wait)
	for {
		if p := s.pickIroh(id); p != nil {
			return p
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pickTimeout):
		}
	}
}

// dialFailed settles a failed dial. Only a failure that says something about
// the device makes it back off. The rest are this device's own: the endpoint
// closed or never bound, the home relay is away, the network changed under
// the dial, the address book moved the device to its LAN list.
func (s *Service) dialFailed(ctx context.Context, id string, generation uint64, err error) {
	ownSide := ctx.Err() != nil ||
		errors.Is(err, iroh.ErrNotRunning) ||
		errors.Is(err, peerservice.ErrAddrsNotFound) ||
		!s.transport.relayConnected()
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if generation != s.generation {
		// the backoff was cleared for the new network; leave it clear
		return
	}
	// One failure that is counted here although the device is fine: after a
	// sibling reopened its endpoint (the toggle, a mobile app back in the
	// foreground, a restart), a dial from this device, which holds a session
	// of the old endpoint, is refused with "0-RTT rejected", every time, until
	// this endpoint is reopened too. The stock iroh transport gives the
	// connection up instead of continuing without early data. The sibling
	// has an empty session cache and dials us fine, and its inbound connection
	// clears this backoff (addLive), so the pair connects from its side. The
	// fix belongs in any-sync's iroh transport.
	r := s.retry[id]
	if ownSide {
		r.next = now.Add(ownSideRetry)
		s.retry[id] = r
		log.Debug("own device dial not possible", zap.String("peerId", id), zap.Error(err))
		return
	}
	if r.delay == 0 {
		r.delay = backoffMin
	} else {
		r.delay = min(2*r.delay, backoffMax)
	}
	r.next = now.Add(r.delay)
	s.retry[id] = r
	log.Debug("own device dial failed", zap.String("peerId", id), zap.Duration("backoff", r.delay), zap.Error(err))
}
