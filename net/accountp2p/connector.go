package accountp2p

import (
	"context"
	"errors"
	"fmt"
	gonet "net"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	goiroh "github.com/tmc/go-iroh/iroh"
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
	// pool: the Connected event comes before the pool has it, and the stock
	// accept path may take ten seconds to add it.
	adoptTimeout = 12 * time.Second
	// lanHandoverRetry is the pause before a device is looked at again while
	// a LAN connection to it is still pooled, or after a dial that gave way
	// to the LAN. It is not a backoff: the LAN connection is expected to be
	// replaced or to close shortly, and its close wakes the connector.
	lanHandoverRetry = 2 * time.Second
	// relayPoll is how often the home relay's state is sampled, so that a
	// relay that dropped and came back is seen.
	relayPoll = time.Second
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

// deviceEvent is one notification for the device observers.
type deviceEvent struct {
	peer      peer.Peer
	connected bool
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
	dialing string
	// dialedPeer is the connection of the dial in flight, from the moment
	// it is handed to the pool. Whoever finds it in the pool first, the
	// dial itself or a watcher adopting what is pooled, records it as
	// dialed by this device.
	dialedPeer peer.Peer
	retry      map[string]retry
	attempts   []time.Time
	relayUp    bool
	// relayDownAt is when the home relay was last seen disconnected
	relayDownAt time.Time
	// deviceEvents holds the connect and disconnect notifications that are
	// not delivered yet, in the order the live set changed; delivering is
	// set while a goroutine delivers them (see deliverDeviceEvents)
	deviceEvents []deviceEvent
	delivering   bool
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
	s.dialedPeer = nil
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
	// a withdrawal that failed while offline is tried again now
	s.wakeLifecycle()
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
	s.sampleRelay(time.Now())
	s.Wake()
}

// sampleRelay reads the home relay's state. When the relay is back, the
// failures collected while it was away were this device's own. The ticket
// does not change when the same relay reconnects, so no ticket update
// announces that: the state is also sampled every relayPoll and before every
// dial plan.
func (s *Service) sampleRelay(now time.Time) (up bool) {
	up = s.transport.relayConnected()
	s.mu.Lock()
	recovered := s.noteRelayLocked(up, now)
	s.mu.Unlock()
	if recovered {
		signal(s.wake)
	}
	return up
}

// noteRelayLocked records a sample of the home relay's state and reports
// whether the relay just came back.
func (s *Service) noteRelayLocked(up bool, now time.Time) (recovered bool) {
	recovered = up && !s.relayUp
	s.relayUp = up
	if !up {
		s.relayDownAt = now
	}
	if recovered {
		clear(s.retry)
	}
	return recovered
}

// ObservePeerEvent picks up the connections the stock peer service accepted.
// It must not touch the pool for the peer named, nor block: the pool lookup
// runs on its own goroutine.
func (s *Service) ObservePeerEvent(ev peerobserver.Event) {
	if ev.Kind == peerobserver.KindClosed {
		// A connection closed. If it was a device's LAN connection, the
		// device is dialable over iroh from now on: the plan skipped it
		// while that connection was pooled.
		signal(s.wake)
		return
	}
	if ev.Kind != peerobserver.KindConnected || !ev.Inbound || ev.Scheme != transport.Iroh {
		return
	}
	// The worker belongs to the open session: it ends when the endpoint
	// closes (an opt-out, the app in the background), and never looks into
	// the pool of the session after it.
	s.mu.Lock()
	ss := s.adopting
	if s.closed || !s.opened || ss == nil {
		s.mu.Unlock()
		return
	}
	before := s.live[ev.PeerId]
	ss.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer ss.wg.Done()
		s.adoptInbound(ss.ctx, ev.PeerId, before)
	}()
}

// adoptInbound looks for the accepted connection in the pool. The event
// comes before the pool replaced the device's old connection, if it had one:
// the connection to adopt is one that was not live when the event came. It
// stops as soon as such a connection is live, whoever adopted it.
func (s *Service) adoptInbound(ctx context.Context, peerId string, before peer.Peer) {
	deadline := time.Now().Add(adoptTimeout)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		s.mu.Lock()
		current := s.live[peerId]
		s.mu.Unlock()
		if current != nil && current != before && !current.IsClosed() {
			// the sweep or a watcher got there first
			return
		}
		if p := s.pickIroh(peerId); p != nil && p != current {
			s.addLive(p, false)
			return
		}
		select {
		case <-ctx.Done():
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
	// A node is no device of the account. A connection accepted under a
	// node's id would be handed out by the pool to whoever asks for that
	// node, and what a file node answers is not verified.
	if s.isNode(peerId) {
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
		// no budget is spent on a known device, but its handshake is
		// watched: one that never reports a verdict bars the id for a while
		s.admission.expect(now, peerId)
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
	if !sameAccount || s.isNode(peerId) {
		return false
	}
	// The proof is recorded before anything can refuse the connection: no
	// room, the tie-break, a LAN connection. The device proved the account
	// whatever becomes of this connection, and when it comes back a moment
	// later it is a known sibling, not an unknown id on its second try.
	s.mu.Lock()
	s.siblings[peerId] = now
	s.mu.Unlock()
	if !s.accountReady.Load() {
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
	log.Debug("account record lookup asked for: a connected sibling is not in the record")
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
	if p == s.dialedPeer {
		// The connection this device is dialing, found in the pool by a
		// watcher before the dial recorded it. It is an outbound connection
		// all the same: it counts against the outbound limit, and it clears
		// no backoff before it outlived refusedWindow.
		outbound = true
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
	// queued under the lock that changed the live set: the observers hear
	// of the connections of one device in the order they became live
	s.deviceEvents = append(s.deviceEvents, deviceEvent{peer: p, connected: true})
	s.wg.Add(1)
	s.mu.Unlock()
	log.Info("own device connected", zap.String("peerId", id), zap.Bool("outbound", outbound))
	if s.beforeDeviceNotify != nil {
		s.beforeDeviceNotify(p)
	}
	s.deliverDeviceEvents()
	go s.watchLive(p)
}

// deliverDeviceEvents hands the queued notifications to the observers, in
// order, with no lock held. One goroutine delivers at a time: a caller that
// finds another one delivering leaves its events to it. Without the queue a
// goroutine that was slow between changing the live set and calling the
// observers could report an old connection after its replacement, and the
// observers would take the old one for the device's current connection.
func (s *Service) deliverDeviceEvents() {
	s.mu.Lock()
	if s.delivering {
		s.mu.Unlock()
		return
	}
	s.delivering = true
	for len(s.deviceEvents) > 0 {
		ev := s.deviceEvents[0]
		s.deviceEvents = s.deviceEvents[1:]
		observers := slices.Clone(s.observers)
		s.mu.Unlock()
		for _, o := range observers {
			if ev.connected {
				o.DeviceConnected(ev.peer)
			} else {
				o.DeviceDisconnected(ev.peer)
			}
		}
		s.mu.Lock()
	}
	s.delivering = false
	s.mu.Unlock()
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
	// the observers get the connection, not the id: a later connection to
	// the same device is none of this callback's business
	s.deviceEvents = append(s.deviceEvents, deviceEvent{peer: p})
	s.mu.Unlock()
	s.deliverDeviceEvents()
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
	// Besides the devices the record names: the ones the handshake filter
	// admitted and the ones that proved the account before. A sibling the
	// record does not name yet, whose connection reached the pool after the
	// observer stopped looking for it, is found here.
	candidates := slices.Clone(dialable)
	s.mu.Lock()
	for id := range s.pending {
		candidates = append(candidates, id)
	}
	for id := range s.siblings {
		candidates = append(candidates, id)
	}
	s.mu.Unlock()
	slices.Sort(candidates)
	for _, id := range slices.Compact(candidates) {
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
	// A device with a live LAN connection in the pool is not dialed: the
	// dial would be refused there, or given up here, for as long as that
	// connection lives, and a loop of such dials would use up the budget of
	// every other device. The address book says "LAN" only once discovery
	// marked the device; an inbound LAN connection is pooled before that,
	// and a device that just left the LAN is marked off before its
	// connection closes.
	onLAN := make(map[string]bool, len(candidates))
	for _, id := range candidates {
		onLAN[id] = s.hasLANConnection(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noteRelayLocked(relayUp, now)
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
		if onLAN[id] {
			// its close wakes the loop (ObservePeerEvent); this is the
			// fallback
			delay = min(delay, lanHandoverRetry)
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
	s.observer.Notify(peerobserver.Event{Kind: peerobserver.KindDialStarted, PeerId: id, Scheme: transport.Iroh, AddrCount: 1})

	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	p, err := s.dialDevice(dctx, id, ticket)
	cancel()
	if err != nil {
		s.observer.Notify(peerobserver.Event{Kind: peerobserver.KindDialFailed, PeerId: id, Scheme: transport.Iroh, Err: err, Dur: time.Since(started)})
	} else {
		// Reported before the connection can reach the pool, as the stock
		// accept path does: the pool reports its close, and a close that
		// came first would leave the peer counted as open for ever. Every
		// dial that started ends in a failure or in this.
		protoVersion, _ := peer.CtxProtoVersion(p.Context())
		s.observer.Notify(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: id, Scheme: transport.Iroh, ProtoVersion: protoVersion, Dur: time.Since(started)})
	}

	loser := s.self > id
	if err == nil {
		outcome, addErr := s.handOff(ctx, id, p, loser)
		if outcome != handedOff {
			// the pool never had it, so nothing else reports its close
			s.observer.Notify(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: id, Scheme: transport.Iroh})
		}
		switch {
		case addErr != nil:
			err = addErr
		case outcome != handedOff:
			// the other side's connection is the one that stays, or the
			// device moved to the LAN: not a failure, and not an attempt
			s.dialDone(id)
			s.dialGaveWay(id, outcome == gaveWayToLAN)
			return
		default:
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
	if replaced, byLAN := s.replacedLocally(ctx, id, err); replaced {
		s.dialGaveWay(id, byLAN)
		return
	}
	s.dialFailed(ctx, id, ticket, generation, started, err)
}

// dialGaveWay settles a dial that ended without a connection of its own and
// without a failure of the device: the device is on the LAN, or the other
// side's connection won the tie-break. Such a dial is not counted against
// the dial budget: a run of them must never leave the other devices without
// a dial for a minute. One that gave way to the LAN also waits a moment
// before the device is planned again.
func (s *Service) dialGaveWay(id string, toLAN bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.attempts); n > 0 {
		s.attempts = s.attempts[:n-1]
	}
	if toLAN {
		r := s.retry[id]
		r.next = time.Now().Add(lanHandoverRetry)
		s.retry[id] = r
	}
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

// handoffOutcome is what became of a dialed connection.
type handoffOutcome int

const (
	// handedOff: the connection is in the pool.
	handedOff handoffOutcome = iota
	// gaveWayToLAN: the device is on the LAN; the connection was closed.
	gaveWayToLAN
	// gaveWayToWinner: this device lost the tie-break and the winner's
	// connection is here or admitted; the connection was closed.
	gaveWayToWinner
	// notHandedOff: the handoff failed.
	notHandedOff
)

// handOff gives a dialed connection to the pool, or gives it up without
// that being a failure: the device moved to the LAN, or this device lost the
// tie-break and the winner's connection is here or admitted.
//
// The loser holds handoffMu from its check for the winner until its own
// connection is in the pool, and the handshake filter takes the same lock
// before it admits: the winner's connection is added after the loser's,
// never before, so it is the one the pool keeps. The lock covers that check
// and the add, and nothing else: a connection that is given up is closed,
// and the winner's is waited for and reported, after it is released, so the
// handshake of another device never waits behind them.
func (s *Service) handOff(ctx context.Context, id string, p peer.Peer, loser bool) (handoffOutcome, error) {
	if !IsIroh(p) {
		_ = p.Close()
		return notHandedOff, errNotIroh
	}
	// The connection gives way to the LAN only once a LAN connection is in
	// the pool. That discovery marked the device says nothing yet: on a
	// network that lets devices see but not reach each other, this
	// connection is the only path, and the LAN exchange replaces it itself
	// when it succeeds.
	winnerComing := false
	if loser {
		s.handoffMu.Lock()
		now := time.Now()
		s.mu.Lock()
		until, admitted := s.pending[id]
		winnerComing = admitted && now.Before(until)
		s.mu.Unlock()
	}
	// one look at the pool decides, right before the add: adding over a LAN
	// connection would close it
	existing := s.pick(id)
	if existing != nil && !IsIroh(existing) {
		if loser {
			s.handoffMu.Unlock()
		}
		_ = p.Close()
		return gaveWayToLAN, nil
	}
	if loser && (existing != nil || winnerComing) {
		s.handoffMu.Unlock()
		_ = p.Close()
		if existing == nil {
			existing = s.waitIroh(ctx, id, refusedWindow)
		}
		if existing != nil {
			s.addLive(existing, false)
		}
		return gaveWayToWinner, nil
	}
	// from here on whoever finds p in the pool knows that this device
	// dialed it (addLive)
	s.mu.Lock()
	s.dialedPeer = p
	s.mu.Unlock()
	if s.beforePoolAdd != nil {
		s.beforePoolAdd(p)
	}
	err := s.pool.AddPeer(ctx, p)
	if loser {
		s.handoffMu.Unlock()
	}
	if err != nil {
		_ = p.Close()
		return notHandedOff, fmt.Errorf("pool own device: %w", err)
	}
	return handedOff, nil
}

var errNotIroh = errors.New("own device dial returned a connection that is not over iroh")

// replacedLocally reports whether a dial that failed, or whose connection
// closed right after the handshake, is no failure of the device:
//   - the device is on the LAN: its LAN entry is active, or a LAN connection
//     to it is pooled (byLAN);
//   - another iroh connection to it is pooled: the winner's, after a
//     simultaneous connect.
//
// A connection that was refused, or closed within refusedWindow, gets the
// rest of that window for its replacement to show up. The device that closed
// it may have done so because its own LAN connection to this device just
// replaced it, and that connection reaches this device's pool a moment
// later. The pool also closes the old connection before it holds the new
// one, so a single look can fall into the gap between the two.
func (s *Service) replacedLocally(ctx context.Context, id string, err error) (replaced, byLAN bool) {
	// Every answer of the device gets the window (dialWasAnswered): a close
	// after the handshake, and a refusal before it (a close of the device
	// with an application error), which is what a device answers that
	// already holds a LAN connection to this one. A dial that got no answer
	// gets none: the connector dials one device at a time, and the next one
	// must not wait two seconds behind a sibling that is offline.
	wait := time.Duration(0)
	if ctx.Err() == nil && dialWasAnswered(err) {
		wait = refusedWindow
	}
	deadline := time.Now().Add(wait)
	for {
		if s.book.HasLAN(id) {
			return true, true
		}
		if p := s.pick(id); p != nil {
			if !IsIroh(p) {
				return true, true
			}
			s.addLive(p, false)
			return true, false
		}
		if !time.Now().Before(deadline) {
			return false, false
		}
		select {
		case <-ctx.Done():
			return false, false
		case <-time.After(pickTimeout):
		}
	}
}

// dialWasAnswered reports whether a failed dial got an answer of the device:
// a close after the handshake, or a close of the connection by the device,
// which go-iroh reports as an application error of the remote side. That is
// how the stock iroh transport refuses a connection (code 2, "refused"). The
// error unwraps to net.ErrClosed, as an idle timeout and a local close do, so
// its side is checked first. A dial that timed out (its own deadline, or the
// transport's idle timeout, which surfaces as a closed connection), whose
// connection this device closed, or that never left this device was not
// answered.
func dialWasAnswered(err error) bool {
	if errors.Is(err, errRefusedAfterHandshake) {
		return true
	}
	if appErr, ok := goiroh.AsApplicationError(err); ok && appErr.Remote {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, gonet.ErrClosed) {
		return false
	}
	var netErr gonet.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	if errors.Is(err, iroh.ErrNotRunning) || errors.Is(err, peerservice.ErrAddrsNotFound) || errors.Is(err, errUnconfiguredRelay) {
		return false
	}
	return true
}

func (s *Service) dialDone(id string) {
	s.mu.Lock()
	if s.dialing == id {
		s.dialing = ""
		s.dialedPeer = nil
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
func (s *Service) dialFailed(ctx context.Context, id, ticket string, generation uint64, started time.Time, err error) {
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
	// the home relay was away at some point of the dial, even if it is back
	if !s.relayDownAt.Before(started) {
		ownSide = true
	}
	// Read under the lock the address book's callback takes: a ticket that
	// was replaced before this point is seen here, and one replaced after
	// it clears the backoff set below (peerAddrChanged).
	current := s.book.Ticket(id)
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
