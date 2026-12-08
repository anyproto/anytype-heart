package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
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
	refusedWindowDefault = 2 * time.Second
	// tieWindow is how long after its own dial connected the tie-break
	// winner refuses the other side's inbound connection. It covers a dial
	// the loser started before the winner's connection reached it.
	tieWindow = dialTimeout + refusedWindowDefault
	// idleCheck bounds how long the loop sleeps without a wake-up.
	idleCheck = time.Minute
	// pickTimeout bounds a pool.Pick: it waits on a load in flight for the
	// same id, and "never dials" must not become "waits for a LAN dial".
	pickTimeout = 50 * time.Millisecond
	// adoptTimeout is how long an accepted connection is looked for in the
	// pool: the Connected event comes before the pool has it.
	adoptTimeout = 3 * time.Second
	// resolveKickInterval rate-limits the record lookups asked for by a
	// sibling that connected without being in the record this device holds.
	resolveKickInterval = 30 * time.Second
	// siblingMemory is how long a device that proved the account stays a
	// known sibling without connecting again.
	siblingMemory = 24 * time.Hour
)

// refusedWindow is refusedWindowDefault; a variable so tests can shorten it.
var refusedWindow = refusedWindowDefault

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
	// dialing is the device being dialed right now; it holds a connection
	// slot until its connection is in the pool or the dial failed
	dialing  string
	retry    map[string]retry
	attempts []time.Time
	relayUp  bool
	// siblings holds the devices that proved the account in a handshake,
	// with the time of the last proof. Such a device is known from then on,
	// whether or not the record this device holds names it yet.
	siblings map[string]time.Time
	// lastResolveKick is when a record lookup was last asked for because of
	// a sibling the record does not name
	lastResolveKick time.Time
	// handoffMu orders the two ways a connection to one device reaches the
	// pool: the tie-break loser holds it from its check for the winner's
	// admitted connection until its own connection is in the pool, and the
	// handshake filter takes it before admitting. So the winner's connection
	// is always added last, and stays.
	handoffMu sync.Mutex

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
		siblings: map[string]time.Time{},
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
	s.lastResolveKick = time.Time{}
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
	// The event comes before the pool replaced the device's old connection,
	// if it had one: the connection to adopt is the one that is not live yet.
	deadline := time.Now().Add(adoptTimeout)
	for time.Now().Before(deadline) && s.ctx.Err() == nil {
		s.mu.Lock()
		current := s.live[peerId]
		s.mu.Unlock()
		if p := s.pickIroh(peerId); p != nil && p != current {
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
	// the dial in flight holds its slot until the connection is live
	if s.dialing != "" {
		p, live := s.live[s.dialing]
		_, pending := s.pending[s.dialing]
		if (!live || p.IsClosed()) && !pending {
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
	if s.dialing == peerId {
		return true
	}
	return s.countLocked(now) < maxConnections
}

// knownLocked reports whether the peer is a device of this account as far as
// this device knows: the record names it, or it proved the account before.
func (s *Service) knownSibling(now time.Time, peerId string) bool {
	if s.book.Ticket(peerId) != "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.siblings[peerId]
	if ok && now.Sub(at) > siblingMemory {
		delete(s.siblings, peerId)
		return false
	}
	return ok
}

// hasLANConnection reports whether the pool holds a live connection to the
// peer that does not run over iroh.
func (s *Service) hasLANConnection(peerId string) bool {
	p := s.pick(peerId)
	return p != nil && !IsIroh(p)
}

// allowIncoming is the iroh incoming filter: it runs before any handshake.
// A device the account record names passes; an unknown peer passes under a
// small budget, and the handshake filter then admits it only if it proves
// this account.
func (s *Service) allowIncoming(peerId string) bool {
	// until its account is ready this device only dials out: it is no entry
	// in the record, and a sibling with an old ticket must not find it either
	if !s.accountReady.Load() {
		return false
	}
	// one connection per device: while a live LAN connection is pooled, the
	// device has no business on iroh
	if s.hasLANConnection(peerId) {
		return false
	}
	now := time.Now()
	// a failed identity check bars the id, whoever the record says it is
	if s.admission.isDenied(now, peerId) {
		return false
	}
	s.mu.Lock()
	ok := !s.closed && s.opened && s.hasRoomLocked(now, peerId)
	_, live := s.live[peerId]
	s.mu.Unlock()
	if !ok {
		return false
	}
	if live || s.knownSibling(now, peerId) {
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
	if !sameAccount || !s.accountReady.Load() {
		return false
	}
	// a LAN connection may have come up while the handshake ran: adding this
	// one would close it
	if s.hasLANConnection(peerId) {
		return false
	}
	// after the tie-break loser's own handoff, never during it
	s.handoffMu.Lock()
	defer s.handoffMu.Unlock()
	s.mu.Lock()
	if s.closed || !s.opened || s.wonTieLocked(now, peerId) || !s.hasRoomLocked(now, peerId) {
		s.mu.Unlock()
		return false
	}
	s.pending[peerId] = now.Add(pendingInbound)
	s.siblings[peerId] = now
	// its old failures say nothing any more: it is here
	delete(s.retry, peerId)
	s.mu.Unlock()
	signal(s.wake)
	if s.book.Ticket(peerId) == "" {
		// a sibling the record this device holds does not name: it published
		// itself after the last lookup. Without its ticket only it can dial.
		s.kickResolve(now)
	}
	return true
}

// kickResolve asks for a record lookup now, at most once per
// resolveKickInterval.
func (s *Service) kickResolve(now time.Time) {
	s.mu.Lock()
	if now.Sub(s.lastResolveKick) < resolveKickInterval {
		s.mu.Unlock()
		return
	}
	s.lastResolveKick = now
	s.mu.Unlock()
	signal(s.resolve)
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

// addLive records the iroh connection to a device and watches it. Only a
// connection that runs over iroh gets here: the account check is the
// transport's, and nothing else has passed it.
func (s *Service) addLive(p peer.Peer, outbound bool) {
	if !IsIroh(p) {
		return
	}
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
		// its backoff stays until the connection outlives refusedWindow:
		// a device that keeps closing right after the handshake must not
		// start over at the shortest delay every time
		s.outbound[id] = now
	} else {
		delete(s.outbound, id)
		delete(s.retry, id)
	}
	delete(s.pending, id)
	s.siblings[id] = now
	observers := slices.Clone(s.observers)
	s.wg.Add(1)
	s.mu.Unlock()
	log.Info("own device connected", zap.String("peerId", id), zap.Bool("outbound", outbound))
	for _, o := range observers {
		o.DeviceConnected(p)
	}
	go s.watchLive(p)
}

// watchLive drops a connection from the live set when it closes. The pool
// may hold the device's next connection by then (a reconnect replaces the old
// one, and the event for it can come before the replacement): it is adopted
// here, so a replaced connection never leaves the device unlisted.
func (s *Service) watchLive(p peer.Peer) {
	defer s.wg.Done()
	id := p.Id()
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
	opened := s.opened
	observers := slices.Clone(s.observers)
	s.mu.Unlock()
	// the observers get the connection, not the id: a later connection to
	// the same device is none of this callback's business
	for _, o := range observers {
		o.DeviceDisconnected(p)
	}
	if gone && opened {
		if next := s.waitIroh(s.ctx, id, 4*pickTimeout); next != nil && next != p {
			s.addLive(next, false)
		}
	}
	signal(s.wake)
}

func (s *Service) connectLoop(ctx context.Context) {
	for ctx.Err() == nil {
		s.sweep()
		id, ticket, delay := s.nextDial(time.Now())
		if id != "" {
			s.dial(ctx, id, ticket)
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

// sweep adopts connections the observer path missed, asks for the record
// again while a connected sibling is not in it, and forgets what is no longer
// needed.
func (s *Service) sweep() {
	now := time.Now()
	dialable := s.book.dialable()
	for _, id := range dialable {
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
	unlisted := false
	s.mu.Lock()
	for id, p := range s.live {
		if !p.IsClosed() && s.book.Ticket(id) == "" {
			unlisted = true
		}
	}
	// bounded bookkeeping: ids that are neither listed nor connected
	for id, r := range s.retry {
		if _, live := s.live[id]; !live && !slices.Contains(dialable, id) && !r.next.After(now) {
			delete(s.retry, id)
		}
	}
	for id, at := range s.siblings {
		if now.Sub(at) > siblingMemory {
			delete(s.siblings, id)
		}
	}
	s.mu.Unlock()
	if unlisted {
		s.kickResolve(now)
	}
}

// nextDial plans one dial: the first device, most recently seen first, that
// is reachable only through its ticket, not connected and not backing off.
// Without a home relay nothing is dialed: the failure would be this device's
// own. The ticket is the one the plan was made for.
func (s *Service) nextDial(now time.Time) (id, ticket string, delay time.Duration) {
	candidates := s.book.dialable()
	relayUp := s.transport.relayConnected()
	s.mu.Lock()
	defer s.mu.Unlock()
	if relayUp && !s.relayUp {
		// The home relay is back. The ticket does not change when the same
		// relay reconnects, so no ticket update announces it: the failures
		// collected while it was away were this device's own.
		clear(s.retry)
	}
	s.relayUp = relayUp
	delay = idleCheck
	if !relayUp {
		// no update announces the relay coming back either: look again soon
		return "", "", ownSideRetry
	}
	s.attempts = slices.DeleteFunc(s.attempts, func(t time.Time) bool { return now.Sub(t) >= time.Minute })
	if s.countLocked(now) >= maxConnections {
		return "", "", delay
	}
	outbound := 0
	for id := range s.outbound {
		if p, ok := s.live[id]; ok && !p.IsClosed() {
			outbound++
		}
	}
	if outbound >= maxOutbound {
		return "", "", delay
	}
	if len(s.attempts) >= dialsPerMinute {
		return "", "", max(min(delay, s.attempts[0].Add(time.Minute).Sub(now)), time.Millisecond)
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
		ticket := s.book.Ticket(id)
		if ticket == "" || s.isNode(id) {
			continue
		}
		s.attempts = append(s.attempts, now)
		s.dialing = id
		return id, ticket, 0
	}
	return "", "", max(delay, time.Millisecond)
}

// isNode reports whether the peer id is one of the network's nodes. A record
// entry naming a node is never dialed: the node's own addresses would win
// over the ticket, and a node is no device of the account.
func (s *Service) isNode(peerId string) bool {
	return s.nodeIds != nil && s.nodeIds(peerId)
}

// dial is the single iroh dial path. It goes through the account-checked
// transport and nothing else: the ticket is the one the plan was made for,
// the connection is over iroh, and the handshake proved the account before a
// peer exists that could serve a stream. Asking the peer service for "a
// connection to this id" would also hand out a node's or a LAN connection.
// The connection then goes to the pool as an incoming-style peer, so no pool
// load is ever in flight for a device and every Pick answers at once.
func (s *Service) dial(ctx context.Context, id, ticket string) {
	s.mu.Lock()
	generation := s.generation
	s.mu.Unlock()
	started := time.Now()
	s.observer.Notify(peerobserver.Event{Kind: peerobserver.KindDialStarted, PeerId: id, AddrCount: 1})

	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	p, err := s.dialDevice(dctx, id, ticket)
	cancel()
	if err != nil {
		s.observer.Notify(peerobserver.Event{Kind: peerobserver.KindDialFailed, PeerId: id, Err: err, Dur: time.Since(started)})
	}

	loser := s.self > id
	if err == nil {
		added, addErr := s.handOff(ctx, id, p, loser)
		switch {
		case addErr != nil:
			err = addErr
		case !added:
			// the other side's connection is the one that stays, or the
			// device moved to the LAN: not a failure
			s.dialDone(id)
			return
		default:
			protoVersion, _ := peer.CtxProtoVersion(p.Context())
			s.observer.Notify(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: id, Scheme: transport.Iroh, ProtoVersion: protoVersion, Dur: time.Since(started)})
			// before dialing is cleared, so the tie window has no gap
			s.addLive(p, true)
			s.dialDone(id)
			select {
			case <-p.CloseChan():
				err = errRefusedAfterHandshake
			case <-time.After(refusedWindow):
				// it stayed: the device is fine
				s.mu.Lock()
				delete(s.retry, id)
				s.mu.Unlock()
				return
			case <-ctx.Done():
				return
			}
		}
	}
	s.dialDone(id)
	if s.replacedLocally(ctx, id, loser, err) {
		return
	}
	s.dialFailed(ctx, id, ticket, generation, err)
}

// dialDevice dials a ticket through the checked transport and builds the
// peer. Every connection it returns runs over iroh and proved the account.
func (s *Service) dialDevice(ctx context.Context, id, ticket string) (peer.Peer, error) {
	if s.dialer != nil {
		return s.dialer.Dial(ctx, id)
	}
	mc, err := s.transport.Dial(peer.CtxWithExpectedPeerId(ctx, id), ticket)
	if err != nil {
		return nil, err
	}
	connPeerId, err := peer.CtxPeerId(mc.Context())
	if err != nil || connPeerId != id {
		_ = mc.Close()
		return nil, peerservice.ErrPeerIdMismatched
	}
	p, err := peer.NewPeer(mc, s.server)
	if err != nil {
		_ = mc.Close()
		return nil, fmt.Errorf("new peer: %w", err)
	}
	return p, nil
}

// handOff gives a dialed connection to the pool. added is false when it was
// given up instead, without that being a failure: the device moved to the
// LAN, or this device lost the tie-break and the winner's connection is
// here or admitted. The loser holds handoffMu from that check until its
// connection is in the pool, and the handshake filter takes the same lock
// before it admits: the winner's connection is added after the loser's,
// never before, so it is the one the pool keeps.
func (s *Service) handOff(ctx context.Context, id string, p peer.Peer, loser bool) (added bool, err error) {
	if !IsIroh(p) {
		_ = p.Close()
		return false, errNotIroh
	}
	if s.book.HasLAN(id) || s.hasLANConnection(id) {
		_ = p.Close()
		return false, nil
	}
	if loser {
		s.handoffMu.Lock()
		defer s.handoffMu.Unlock()
		now := time.Now()
		s.mu.Lock()
		until, admitted := s.pending[id]
		winnerComing := admitted && now.Before(until)
		s.mu.Unlock()
		if existing := s.pickIroh(id); existing != nil || winnerComing {
			_ = p.Close()
			if existing == nil {
				existing = s.waitIroh(ctx, id, refusedWindow)
			}
			if existing != nil {
				s.addLive(existing, false)
			}
			return false, nil
		}
	}
	if err = s.pool.AddPeer(ctx, p); err != nil {
		_ = p.Close()
		return false, fmt.Errorf("pool own device: %w", err)
	}
	return true, nil
}

var errNotIroh = errors.New("own device dial returned a connection that is not over iroh")

// replacedLocally reports whether a dial that failed, or whose connection
// closed right after the handshake, is no failure of the device:
//   - the connection was replaced in this device's own pool by a LAN
//     connection (the device showed up on the LAN), or the device is on the
//     LAN by now;
//   - this device lost a simultaneous connect and the winner's connection is
//     here by the end of the window.
func (s *Service) replacedLocally(ctx context.Context, id string, loser bool, err error) bool {
	if s.book.HasLAN(id) || s.hasLANConnection(id) {
		return true
	}
	if loser && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
		if existing := s.waitIroh(ctx, id, refusedWindow); existing != nil {
			s.addLive(existing, false)
			return true
		}
		return false
	}
	if existing := s.pickIroh(id); existing != nil {
		s.addLive(existing, false)
		return true
	}
	return false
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
// the device at the address that was dialed makes it back off. The rest are
// this device's own: the endpoint closed or never bound, the home relay is
// away, the network changed under the dial. And a dial to a ticket the record
// has replaced meanwhile says nothing about the new one.
func (s *Service) dialFailed(ctx context.Context, id, ticket string, generation uint64, err error) {
	ownSide := ctx.Err() != nil ||
		errors.Is(err, iroh.ErrNotRunning) ||
		errors.Is(err, peerservice.ErrAddrsNotFound) ||
		!s.transport.relayConnected()
	current := s.book.Ticket(id)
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
	if current != ticket {
		// the record moved the device to another ticket while this dial ran
		return
	}
	// One failure that is counted here although the device is fine: after a
	// sibling reopened its endpoint (the toggle, a mobile app back in the
	// foreground, a restart), a dial from this device, which holds a session
	// of the old endpoint, is refused with "0-RTT rejected", every time, until
	// this endpoint is reopened too. The stock iroh transport gives the
	// connection up instead of continuing without early data. The sibling
	// has an empty session cache and dials us fine, and its inbound connection
	// clears this backoff, so the pair connects from its side. The fix
	// belongs in any-sync's iroh transport.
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
