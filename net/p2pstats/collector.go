// Package p2pstats counts how well P2P between an account's own devices
// works, per UTC day, and sends each day's counters as one analytics event.
// See docs/P2PQualityTelemetry.md.
//
// The producers report facts through p2pobs.Recorder. Every Recorder method
// here only updates fixed counters under one short mutex, from membership
// snapshots the collector keeps itself: it never calls a producer back and
// never touches the pool, a peer, the database or the sender. The database
// and the sender belong to the writer goroutine (writer.go).
package p2pstats

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

const (
	// sessionDeadline is when a session that did not connect gets its
	// outcome.
	sessionDeadline = 60 * time.Second
	// handoverCensor is how long after a LAN connection closed an iroh
	// connection still counts as its handover.
	handoverCensor = 10 * time.Minute
)

// session is one period in which global P2P is on and the endpoint is meant
// to be open: a foreground period on mobile, an account run between wake
// gaps on desktop.
type session struct {
	open bool
	// settled: the outcome is counted
	settled bool
	// seq tells the deadline of this session from that of an earlier one
	seq       uint64
	startedAt time.Time
	network   p2pobs.Network
	stop      func()

	// eligibility: each holds once it was seen in the session
	liveAtStart, recordUsable, lanProof, inbound bool
	// recordRead: a read of the record completed, from the relays or from
	// the cache
	recordRead bool

	// where a session that did not connect stopped
	endpointOpened bool
	planned        bool
	lastPlan       p2pobs.Plan
	dialing        bool
	attempted      bool
	hasFailure     bool
	lastFailure    p2pobs.DialOutcome
}

type spaceRoute struct {
	manager uint64
	route   p2pobs.Coverage
}

// Collector is the p2pobs.Recorder that counts.
type Collector struct {
	// active is set once, in Run, when analytics are allowed
	active atomic.Bool
	mobile bool
	// relays is the number of relays in the packaged list: each has a slot
	// of its own
	relays int
	now    func() time.Time
	// afterFunc runs f after d and returns what cancels it
	afterFunc func(d time.Duration, f func()) (stop func())
	// kick asks the writer for a check; nil in tests that have no writer
	kick func()

	mu sync.Mutex
	// win is the open window; gen counts its rotations, dirty says that it
	// changed since the last checkpoint
	win   Window
	gen   uint64
	dirty bool

	// the clocks run while the account does; last is when they were read
	running bool
	last    time.Time

	// membership, as the owners reported it
	devices      map[string]uint64
	deadThrough  uint64
	lanProved    map[string]struct{}
	lanConns     map[string]uint64
	lanClosedAt  map[string]time.Time
	usable       int
	recordRead   bool
	network      p2pobs.Network
	spaces       map[string]spaceRoute
	spaceCount   [p2pobs.NumCoverage]int64
	adoption     p2pobs.Adoption
	adoptionSet  bool
	endpointOpen bool
	// the home relay of the open endpoint
	relaySampled, relayUp, relayAttached, relayOutage bool

	sess       session
	sessionSeq uint64
	// resuming: a sleep ended the session, and the next one starts when the
	// connections of before the sleep are flushed
	resuming bool
}

func newCollector(now func() time.Time, afterFunc func(time.Duration, func()) func(), mobile bool, packagedRelays int) *Collector {
	return &Collector{
		mobile:      mobile,
		relays:      min(max(packagedRelays, 0), maxPackagedRelays),
		now:         now,
		afterFunc:   afterFunc,
		devices:     map[string]uint64{},
		lanProved:   map[string]struct{}{},
		lanConns:    map[string]uint64{},
		lanClosedAt: map[string]time.Time{},
		spaces:      map[string]spaceRoute{},
	}
}

// begin takes the lock and brings the clocks up to now. It reports false,
// with no lock held, while the collector is not active.
func (c *Collector) begin() (now time.Time, ok bool) {
	if !c.active.Load() {
		return time.Time{}, false
	}
	c.mu.Lock()
	now = c.now()
	c.advanceLocked(now)
	return now, true
}

func (c *Collector) end() {
	c.dirty = true
	c.mu.Unlock()
}

// advanceLocked adds the time since the clocks were last read to everything
// that is measured in time.
func (c *Collector) advanceLocked(now time.Time) {
	if !c.running {
		c.last = now
		return
	}
	dt := now.Sub(c.last)
	if dt <= 0 {
		return
	}
	c.last = now
	cn := &c.win.Counters
	for route, n := range c.spaceCount {
		cn.CoverageNs[route] += int64(dt) * n
	}
	if c.adoptionSet {
		cn.AdoptionNs[c.adoption] += int64(dt)
	}
	switch {
	case c.endpointOpen && c.relaySampled && c.relayUp:
		cn.RelayUpNs += int64(dt)
	case c.endpointOpen && c.relaySampled:
		cn.RelayDownNs += int64(dt)
	case !c.endpointOpen && c.sess.open:
		// meant to be open, and not open
		cn.UnopenedNs += int64(dt)
	}
	c.dirty = true
}

// --- clocks and sessions

func (c *Collector) AccountActive(active bool) {
	if _, ok := c.begin(); !ok {
		return
	}
	if c.running != active {
		c.running = active
		if !active {
			// what was waiting to be measured is not measured
			c.censorHandoversLocked()
		}
	}
	c.end()
	if !active {
		// a checkpoint before the process may be suspended; the writer does
		// it, nobody waits for it
		c.requestCheck()
	}
}

func (c *Collector) requestCheck() {
	if c.kick != nil {
		c.kick()
	}
}

func (c *Collector) WakeGap(counted time.Duration) {
	if !c.active.Load() {
		return
	}
	c.mu.Lock()
	now := c.now()
	// the sleep is not account time: what the monotonic clock ran through
	// is given back before the clocks are read
	if counted > 0 && c.running {
		c.last = c.last.Add(counted)
		if c.last.After(now) {
			c.last = now
		}
	}
	c.advanceLocked(now)
	c.censorHandoversLocked()
	if !c.mobile {
		// on desktop a session is an account run between wake gaps: this one
		// ends here, and the next starts when the connections of before the
		// sleep are invalidated (SessionStarted)
		if c.sess.open {
			c.resuming = true
		}
		c.endSessionLocked(now, p2pobs.SessionEndBackground)
	}
	c.end()
}

func (c *Collector) SessionStarted(deadThrough uint64) {
	now, ok := c.begin()
	if !ok {
		return
	}
	if c.sess.open {
		c.mu.Unlock()
		return
	}
	c.dropDevicesLocked(deadThrough)
	if c.resuming {
		// after a sleep the pool was flushed before this was reported: the
		// LAN connections of before it are gone as well
		c.resuming = false
		clear(c.lanConns)
	}
	c.sessionSeq++
	seq := c.sessionSeq
	c.sess = session{
		open:           true,
		seq:            seq,
		startedAt:      now,
		network:        c.network,
		liveAtStart:    len(c.devices)+len(c.lanConns) > 0,
		recordUsable:   c.usable > 0,
		lanProof:       len(c.lanProved) > 0,
		recordRead:     c.recordRead,
		endpointOpened: c.endpointOpen,
	}
	if c.sess.liveAtStart {
		c.settleLocked(sessAlready)
	} else {
		c.sess.stop = c.afterFunc(sessionDeadline, func() { c.sessionDeadline(seq) })
	}
	c.end()
	// a window is checked at every session start
	c.requestCheck()
}

func (c *Collector) SessionEnded(reason p2pobs.SessionEnd) {
	now, ok := c.begin()
	if !ok {
		return
	}
	c.endSessionLocked(now, reason)
	c.censorHandoversLocked()
	c.end()
}

// sessionDeadline settles a session that is still open and did not connect.
func (c *Collector) sessionDeadline(seq uint64) {
	if _, ok := c.begin(); !ok {
		return
	}
	if c.sess.open && c.sess.seq == seq {
		c.freezeLocked(false)
	}
	c.end()
}

func (c *Collector) endSessionLocked(now time.Time, reason p2pobs.SessionEnd) {
	if !c.sess.open {
		return
	}
	if reason == p2pobs.SessionEndDisabled {
		// a session that the opt-out ended is not counted
		c.sess.settled = true
	}
	c.freezeLocked(now.Sub(c.sess.startedAt) < sessionDeadline)
	if c.sess.stop != nil {
		c.sess.stop()
	}
	c.sess = session{}
}

// freezeLocked gives a session that did not connect its outcome.
func (c *Collector) freezeLocked(endedEarly bool) {
	s := &c.sess
	if s.settled {
		return
	}
	if !(s.liveAtStart || s.recordUsable || s.lanProof || s.inbound) {
		if s.recordRead {
			c.settleLocked(sessObservedEmpty)
		} else {
			c.settleLocked(sessDiscoveryUnavailable)
		}
		return
	}
	c.settleLocked(noneReason(s, endedEarly))
}

// noneReason says where an eligible session that did not connect stopped.
func noneReason(s *session, endedEarly bool) int {
	switch {
	case s.dialing:
		return sessNonePending
	case s.planned && s.lastPlan.RateLimited && !s.hasFailure:
		// the budget is used up and nothing failed yet. A session with a
		// failed dial behind it says how that dial failed, also while the
		// device is in backoff or the budget is used up
		return sessNonePending
	case !s.endpointOpened:
		return sessNoneNoEndpoint
	case s.planned && s.lastPlan.NoHomeRelay:
		return sessNoneNoHomeRelay
	case s.planned && s.lastPlan.Dialable == 0:
		return sessNoneNoUsableTicket
	case s.hasFailure:
		return sessNoneDialFailedAccount + int(s.lastFailure-p2pobs.DialFailedAccount)
	case endedEarly:
		return sessNoneEndedEarly
	case !s.attempted:
		return sessNoneNeverAttempted
	}
	return sessNoneDialFailedOther
}

// settleLocked counts the one outcome of the open session.
func (c *Collector) settleLocked(outcome int) {
	s := &c.sess
	if s.settled {
		return
	}
	s.settled = true
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	cn := &c.win.Counters
	cn.Sessions[s.network][outcome]++
	// the sessions in which only iroh could have connected the devices
	if !s.lanProof {
		switch {
		case outcome == sessIroh:
			cn.NoLANIroh++
		case outcome >= sessNonePending && outcome <= sessNoneEndedEarly:
			cn.NoLANNone++
		}
	}
}

// firstConnectionLocked settles a session with the first connection to an
// own device that went live in it.
func (c *Collector) firstConnectionLocked(now time.Time, outcome int) {
	if !c.sess.open || c.sess.settled {
		return
	}
	c.win.Counters.FirstConnMs.Observe(now.Sub(c.sess.startedAt))
	c.settleLocked(outcome)
}

func (c *Collector) Adoption(state p2pobs.Adoption) {
	if _, ok := c.begin(); !ok {
		return
	}
	if state < p2pobs.NumAdoption {
		if c.adoptionSet && c.adoption != state {
			c.win.Counters.AdoptionChanges++
		}
		c.adoption, c.adoptionSet = state, true
		c.win.Counters.Adoption = int8(state)
	}
	c.end()
}

func (c *Collector) WithdrawalPending(since time.Time) {
	if _, ok := c.begin(); !ok {
		return
	}
	c.win.Counters.WithdrawalSince = 0
	if !since.IsZero() && since.Unix() > 0 {
		c.win.Counters.WithdrawalSince = since.Unix()
	}
	c.end()
}

func (c *Collector) NetworkType(n p2pobs.Network) {
	if _, ok := c.begin(); !ok {
		return
	}
	if n < p2pobs.NumNetworks {
		c.network = n
	}
	c.end()
}

// --- the endpoint and its home relay

func (c *Collector) EndpointOpenAttempt() {
	if _, ok := c.begin(); !ok {
		return
	}
	c.win.Counters.EndpointOpens++
	c.end()
}

func (c *Collector) EndpointOpenFailed(stage p2pobs.EndpointStage) {
	if _, ok := c.begin(); !ok {
		return
	}
	if stage < p2pobs.NumEndpointStages {
		c.win.Counters.EndpointFails[stage]++
	}
	c.end()
}

func (c *Collector) EndpointOpened() {
	if _, ok := c.begin(); !ok {
		return
	}
	c.endpointOpen = true
	c.relaySampled, c.relayUp, c.relayAttached, c.relayOutage = false, false, false, false
	if c.sess.open {
		c.sess.endpointOpened = true
	}
	c.end()
}

func (c *Collector) EndpointClosed(throughGen uint64) {
	if _, ok := c.begin(); !ok {
		return
	}
	if c.endpointOpen && !c.relaySampled {
		c.win.Counters.HomeRelay[homeNeverSampled]++
	}
	c.endpointOpen = false
	// every connection of the endpoint went with it, whether or not its
	// close was reported yet
	c.dropDevicesLocked(throughGen)
	c.end()
}

// dropDevicesLocked forgets the device connections with a generation up to
// through, and the ones of those that are reported late.
func (c *Collector) dropDevicesLocked(through uint64) {
	if through > c.deadThrough {
		c.deadThrough = through
	}
	for id, gen := range c.devices {
		if gen <= c.deadThrough {
			delete(c.devices, id)
		}
	}
}

func (c *Collector) HomeRelay(up bool) {
	if _, ok := c.begin(); !ok {
		return
	}
	defer c.end()
	if !c.endpointOpen {
		return
	}
	cn := &c.win.Counters
	first := !c.relaySampled
	if !first && up == c.relayUp {
		return
	}
	c.relaySampled, c.relayUp = true, up
	switch {
	case up && !c.relayAttached:
		c.relayAttached = true
		cn.HomeRelay[homeFirstAttach]++
	case up && c.relayOutage:
		c.relayOutage = false
		cn.HomeRelay[homeRecovery]++
	case !up && c.relayAttached && !first:
		c.relayOutage = true
		cn.HomeRelay[homeOutage]++
	}
}

// --- membership

func (c *Collector) DeviceLive(peerId string, gen uint64, inbound bool) {
	now, ok := c.begin()
	if !ok {
		return
	}
	defer c.end()
	if gen <= c.deadThrough || gen <= c.devices[peerId] {
		// a connection of an endpoint that closed, or an older one of this
		// device reported late
		return
	}
	c.devices[peerId] = gen
	if inbound {
		c.win.Counters.InboundLive++
		if c.sess.open {
			c.sess.inbound = true
		}
	}
	if closedAt, waiting := c.lanClosedAt[peerId]; waiting {
		delete(c.lanClosedAt, peerId)
		if d := now.Sub(closedAt); d <= handoverCensor {
			c.win.Counters.LANToIrohMs.Observe(d)
		} else {
			c.win.Counters.LANToIrohCensored++
		}
	}
	c.firstConnectionLocked(now, sessIroh)
}

func (c *Collector) DeviceGone(peerId string, gen uint64) {
	if _, ok := c.begin(); !ok {
		return
	}
	// only the connection that is listed: the close of an older one must
	// not unlist its replacement
	if c.devices[peerId] == gen {
		delete(c.devices, peerId)
	}
	c.end()
}

func (c *Collector) RecordTickets(usable int) {
	if _, ok := c.begin(); !ok {
		return
	}
	c.usable = max(usable, 0)
	c.win.Counters.DevicesKnown = int8(min(c.usable, 2))
	if c.sess.open && c.usable > 0 {
		c.sess.recordUsable = true
	}
	c.end()
}

func (c *Collector) RecordReset() {
	if _, ok := c.begin(); !ok {
		return
	}
	c.usable, c.recordRead = 0, false
	c.end()
}

func (c *Collector) LANProof(peerId string, proved bool) {
	if _, ok := c.begin(); !ok {
		return
	}
	if proved {
		c.lanProved[peerId] = struct{}{}
		if c.sess.open {
			c.sess.lanProof = true
		}
	} else {
		delete(c.lanProved, peerId)
	}
	c.end()
}

func (c *Collector) LANConn(peerId string, gen uint64, live bool) {
	now, ok := c.begin()
	if !ok {
		return
	}
	defer c.end()
	if live {
		if gen <= c.lanConns[peerId] {
			return
		}
		c.lanConns[peerId] = gen
		if _, waiting := c.lanClosedAt[peerId]; waiting {
			// the LAN came back before iroh took over
			delete(c.lanClosedAt, peerId)
			c.win.Counters.LANToIrohCensored++
		}
		c.firstConnectionLocked(now, sessLAN)
		return
	}
	if c.lanConns[peerId] != gen {
		return
	}
	delete(c.lanConns, peerId)
	c.expireHandoversLocked(now)
	if _, onIroh := c.devices[peerId]; !onIroh && c.running {
		// the handover to iroh is timed from the close of this connection
		c.lanClosedAt[peerId] = now
	}
}

// censorHandoversLocked drops every handover that is being timed.
func (c *Collector) censorHandoversLocked() {
	c.win.Counters.LANToIrohCensored += uint32(len(c.lanClosedAt))
	clear(c.lanClosedAt)
}

// expireHandoversLocked drops the handovers that waited too long.
func (c *Collector) expireHandoversLocked(now time.Time) {
	for id, closedAt := range c.lanClosedAt {
		if now.Sub(closedAt) > handoverCensor {
			delete(c.lanClosedAt, id)
			c.win.Counters.LANToIrohCensored++
		}
	}
}

func (c *Collector) LANTakeover() {
	if _, ok := c.begin(); !ok {
		return
	}
	c.win.Counters.LANTakeovers++
	c.end()
}

// --- the connector

func (c *Collector) DialStarted() {
	if _, ok := c.begin(); !ok {
		return
	}
	if c.sess.open {
		c.sess.dialing, c.sess.attempted = true, true
	}
	c.end()
}

func (c *Collector) DialSettled(outcome p2pobs.DialOutcome, handshake time.Duration) {
	if _, ok := c.begin(); !ok {
		return
	}
	defer c.end()
	if outcome >= p2pobs.NumDialOutcomes {
		return
	}
	c.win.Counters.Dials[outcome]++
	if outcome == p2pobs.DialOKStable {
		c.win.Counters.HandshakeMs.Observe(handshake)
	}
	if c.sess.open {
		c.sess.dialing = false
		if outcome.Failed() {
			c.sess.hasFailure, c.sess.lastFailure = true, outcome
		}
	}
}

func (c *Collector) Planned(p p2pobs.Plan) {
	if _, ok := c.begin(); !ok {
		return
	}
	cn := &c.win.Counters
	cn.PlanCalls[planCalls]++
	if p.NoHomeRelay {
		cn.PlanCalls[planNoHomeRelay]++
	}
	if p.RateLimited {
		cn.PlanCalls[planRateLimited]++
	}
	cn.Candidates[candConsidered] += count32(p.Considered)
	cn.Candidates[candBackoff] += count32(p.Backoff)
	cn.Candidates[candPending] += count32(p.Pending)
	cn.Candidates[candCapacity] += count32(p.Capacity)
	cn.Candidates[candLANPooled] += count32(p.LANPooled)
	if c.sess.open {
		c.sess.planned, c.sess.lastPlan = true, p
	}
	c.end()
}

func count32(n int) uint32 {
	if n < 0 {
		return 0
	}
	return uint32(n)
}

func (c *Collector) IncomingFilter(r p2pobs.IncomingResult) {
	if _, ok := c.begin(); !ok {
		return
	}
	if r >= p2pobs.NumIncomingResults {
		r = p2pobs.IncomingOther
	}
	c.win.Counters.Incoming[r]++
	c.end()
}

func (c *Collector) HandshakeFilter(r p2pobs.HandshakeResult) {
	if _, ok := c.begin(); !ok {
		return
	}
	if r >= p2pobs.NumHandshakeResults {
		r = p2pobs.HandshakeOther
	}
	c.win.Counters.Handshake[r]++
	c.end()
}

// --- spaces

func (c *Collector) SpaceRoute(spaceId string, manager uint64, route p2pobs.Coverage) {
	if _, ok := c.begin(); !ok {
		return
	}
	defer c.end()
	if route >= p2pobs.NumCoverage {
		return
	}
	cur, known := c.spaces[spaceId]
	if known && cur.manager > manager {
		// an older manager of the Space reporting late
		return
	}
	if known {
		c.spaceCount[cur.route]--
	}
	c.spaces[spaceId] = spaceRoute{manager: manager, route: route}
	c.spaceCount[route]++
}

func (c *Collector) SpaceClosed(spaceId string, manager uint64) {
	if _, ok := c.begin(); !ok {
		return
	}
	if cur, known := c.spaces[spaceId]; known && cur.manager == manager {
		c.spaceCount[cur.route]--
		delete(c.spaces, spaceId)
	}
	c.end()
}

// --- file reads

func (c *Collector) FileRead(result p2pobs.FileResult, backup p2pobs.BackupClass, bytes int) {
	if _, ok := c.begin(); !ok {
		return
	}
	defer c.end()
	cn := &c.win.Counters
	backedUp := backup == p2pobs.BackupBackedUp
	slot, source := -1, -1
	switch result {
	case p2pobs.FileLAN:
		slot, source = fileLAN, bytesLAN
	case p2pobs.FileNode:
		slot, source = fileNode, bytesNode
	case p2pobs.FileDeviceNotBackedUp:
		slot, source = fileDeviceNotBackedUp, bytesDevice
	case p2pobs.FileDeviceAfterNodeUnreachable:
		slot, source = fileDeviceAfterUnreachableUnknown, bytesDevice
		if backedUp {
			slot = fileDeviceAfterUnreachableBackedUp
		}
	case p2pobs.FileFailedAfterNodeUnreachable:
		slot = fileFailedAfterUnreachableUnknown
		if backedUp {
			slot = fileFailedAfterUnreachableBackedUp
		}
	case p2pobs.FileFailedOther:
		slot = fileFailedOther
	case p2pobs.FileCanceled:
		slot = fileCanceled
	default:
		return
	}
	cn.FileReads[slot]++
	if source >= 0 && bytes > 0 {
		cn.FileBytes[source] += uint64(bytes)
	}
}

func (c *Collector) DeviceReadFailed(e p2pobs.DeviceReadError) {
	if _, ok := c.begin(); !ok {
		return
	}
	if e >= p2pobs.NumDeviceReadErrors {
		e = p2pobs.DeviceReadOther
	}
	c.win.Counters.DeviceReadErrs[e]++
	c.end()
}

// --- head sync

func (c *Collector) HeadSyncRound(result p2pobs.HeadSyncResult, bytes int64) {
	if _, ok := c.begin(); !ok {
		return
	}
	defer c.end()
	if result >= p2pobs.NumHeadSyncResults {
		return
	}
	c.win.Counters.HeadSync[result]++
	if bytes > 0 {
		c.win.Counters.HeadSyncBytes += uint64(bytes)
	}
}

// --- the account record

func (c *Collector) Lookup(outcome p2pobs.LookupOutcome, cache p2pobs.CacheEvidence, firstAnswer time.Duration, answered bool) {
	if _, ok := c.begin(); !ok {
		return
	}
	defer c.end()
	if outcome >= p2pobs.NumLookupOutcomes {
		return
	}
	cn := &c.win.Counters
	cn.Lookups[outcome]++
	switch cache {
	case p2pobs.CacheUsable:
		cn.Cache[cacheUsable]++
	case p2pobs.CacheEmpty:
		cn.Cache[cacheEmpty]++
	}
	if answered {
		cn.FirstAnswerMs.Observe(firstAnswer)
	}
	if cache != p2pobs.CacheNone || outcome == p2pobs.LookupFreshFound || outcome == p2pobs.LookupFreshEmpty {
		c.recordRead = true
		if c.sess.open {
			c.sess.recordRead = true
		}
	}
}

func (c *Collector) WithdrawalLookup() {
	if _, ok := c.begin(); !ok {
		return
	}
	c.win.Counters.WithdrawalLookups++
	c.end()
}

// relaySlot maps a relay's index in the packaged list to its counters: one
// slot per relay of that list, and one for every other relay.
func (c *Collector) relaySlot(relay int) int {
	if relay < 0 || relay >= c.relays {
		return relayCustomSlot
	}
	return relay
}

func (c *Collector) RelayGet(relay int, result p2pobs.RelayGetResult, latency time.Duration) {
	if _, ok := c.begin(); !ok {
		return
	}
	defer c.end()
	if result >= p2pobs.NumRelayGetResults {
		return
	}
	r := &c.win.Counters.Relays[c.relaySlot(relay)]
	r.Get[result]++
	if result == p2pobs.RelayGetOK || result == p2pobs.RelayGetNotFound {
		// the latency of an answer; a timeout has none
		r.GetMs.Observe(latency)
	}
}

func (c *Collector) RelayPut(relay int, result p2pobs.RelayPutResult) {
	if _, ok := c.begin(); !ok {
		return
	}
	if result < p2pobs.NumRelayPutResults {
		c.win.Counters.Relays[c.relaySlot(relay)].Put[result]++
	}
	c.end()
}

var _ p2pobs.Recorder = (*Collector)(nil)
