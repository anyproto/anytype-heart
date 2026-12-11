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
	"math"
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

	// route is the outcome of the first connection to an own device in the
	// session (sessAlready, sessLAN, sessIroh), -1 while there is none, and
	// firstAfter is how long it took. The session is counted with it at its
	// deadline or its end, not when it connects: until then an opt-out can
	// still take the session out, and a LAN proof can still say that iroh
	// was not the only way.
	route      int
	firstAfter time.Duration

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
	// version is the app version new windows are collected with
	version string
	// heartbeat is how often the clocks are read while the process runs
	// (Heartbeat). Time that passed without one is time the process did not
	// run, asleep or suspended, and is not counted. Zero: every interval
	// counts, for tests that move the clock themselves.
	heartbeat time.Duration
	// hot holds what the busiest producers count, block reads and head-sync
	// rounds: plain atomic adds, never the mutex. They are folded into the
	// window when it is read (foldHotLocked).
	hot hotCounters
	now func() time.Time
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
	// dayEnd is the first moment after the window's day: the first callback
	// at or after it rotates the window. closed holds the windows that were
	// rotated out and wait for the writer to send them. closing: the
	// collector closes, and rotates nothing any more. wantCheck: the writer
	// is asked for a check when the lock is released.
	dayEnd    time.Time
	closed    []Window
	closing   bool
	wantCheck bool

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
	// connections of before the sleep are flushed. Those are the ones that
	// existed when the sleep was noticed: up to resumeDevices and resumeLAN.
	// A connection made after that is a new one, also when it was admitted
	// before the flush was reported.
	resuming      bool
	resumeDevices uint64
	resumeLAN     uint64
	maxDeviceGen  uint64
	maxLANGen     uint64
}

// hotCounters are the counters of the producers on the busiest paths.
type hotCounters struct {
	dirty     atomic.Bool
	fileReads [numFileSlots]atomic.Uint32
	fileBytes [numByteSources]atomic.Uint64
	deviceErr [p2pobs.NumDeviceReadErrors]atomic.Uint32
	headSync  [p2pobs.NumHeadSyncResults]atomic.Uint32
	headBytes atomic.Uint64
}

// foldHotLocked moves the hot counters into the open window.
func (c *Collector) foldHotLocked() {
	if !c.hot.dirty.Swap(false) {
		return
	}
	cn := &c.win.Counters
	for i := range c.hot.fileReads {
		cn.FileReads[i] += c.hot.fileReads[i].Swap(0)
	}
	for i := range c.hot.fileBytes {
		cn.FileBytes[i] += c.hot.fileBytes[i].Swap(0)
	}
	for i := range c.hot.deviceErr {
		cn.DeviceReadErrs[i] += c.hot.deviceErr[i].Swap(0)
	}
	for i := range c.hot.headSync {
		cn.HeadSync[i] += c.hot.headSync[i].Swap(0)
	}
	cn.HeadSyncBytes += c.hot.headBytes.Swap(0)
	c.dirty = true
}

// Recording reports whether the collector counts. A producer that would
// have to do work only to report, a watcher or a classification, asks first.
func (c *Collector) Recording() bool { return c.active.Load() }

// setWindowLocked makes w the open window.
func (c *Collector) setWindowLocked(w Window) {
	c.win = w
	end, err := endOfDay(w.Day)
	if err != nil {
		end = time.Time{}
	}
	c.dayEnd = end
}

// rotateLocked closes the open window and opens the one of now. Time is
// split at the end of the window's day: what ran before midnight, up to
// midnight itself, stays in the window that closes. An interval that is a
// gap as a whole (gapLocked) is not split: neither day gets any of it. A
// handover that ran out is counted in the day it ran out in.
func (c *Collector) rotateLocked(now time.Time) {
	if !c.dayEnd.IsZero() && !c.dayEnd.After(now) && c.dayEnd.After(c.last) && !c.gapLocked(now) {
		c.accrueLocked(c.dayEnd)
	}
	c.foldHotLocked()
	if !c.dayEnd.IsZero() {
		c.expireHandoversLocked(c.dayEnd)
	}
	old := c.win
	next := newWindow(dayOf(now), c.version, c.relays)
	// what is known and still holds goes on into the next window
	if c.adoptionSet {
		next.Counters.Adoption = old.Counters.Adoption
	}
	next.Counters.DevicesKnown = old.Counters.DevicesKnown
	next.Counters.WithdrawalPending = old.Counters.WithdrawalPending
	next.Counters.WithdrawalPendingSets = old.Counters.WithdrawalPendingSets
	c.closed = append(c.closed, old)
	c.setWindowLocked(next)
	c.expireHandoversLocked(now)
	c.gen++
	c.dirty = true
	c.wantCheck = true
}

// Heartbeat reads the clocks. It is called every heartbeat interval while
// the process runs, so that an interval without one is known as a gap.
func (c *Collector) Heartbeat() {
	if _, ok := c.begin(); !ok {
		return
	}
	c.unlock()
}

// unlock releases the lock without marking the window as changed.
func (c *Collector) unlock() {
	check := c.wantCheck
	c.wantCheck = false
	c.mu.Unlock()
	if check {
		c.requestCheck()
	}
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
	c.unlock()
}

// advanceLocked brings the clocks up to now: the window of a day that is
// over is closed first, so nothing that happens after midnight is counted
// in the day before. A session whose deadline has passed is settled before
// anything later can change it, also when its timer runs late, in the day
// of its deadline.
func (c *Collector) advanceLocked(now time.Time) {
	if !c.closing && !c.dayEnd.IsZero() && !now.Before(c.dayEnd) {
		if deadline, due := c.sessionDueLocked(now); due && deadline.Before(c.dayEnd) {
			c.freezeLocked(false)
		}
		c.rotateLocked(now)
	}
	c.accrueLocked(now)
	if _, due := c.sessionDueLocked(now); due {
		c.freezeLocked(false)
	}
}

// sessionDueLocked is the deadline of the open session that is not settled
// yet, and whether now is at or past it.
func (c *Collector) sessionDueLocked(now time.Time) (deadline time.Time, due bool) {
	if !c.sess.open || c.sess.settled {
		return time.Time{}, false
	}
	deadline = c.sess.startedAt.Add(sessionDeadline)
	return deadline, !now.Before(deadline)
}

// accrueLocked adds the time since the clocks were last read to everything
// that is measured in time.
func (c *Collector) accrueLocked(now time.Time) {
	if !c.running {
		c.last = now
		return
	}
	dt := now.Sub(c.last)
	if dt <= 0 {
		return
	}
	c.last = now
	if c.heartbeat > 0 && dt > 3*c.heartbeat {
		// no heartbeat for that long: the process did not run. The device
		// slept, or the app was suspended; whoever notices that reports it
		// later, or never, and the time is not account time either way.
		c.censorHandoversLocked()
		return
	}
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

// gapLocked reports whether the time from the last reading of the clocks to
// now went without a heartbeat for so long that the process did not run.
func (c *Collector) gapLocked(now time.Time) bool {
	return c.running && c.heartbeat > 0 && now.Sub(c.last) > 3*c.heartbeat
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
			c.resumeDevices, c.resumeLAN = c.maxDeviceGen, c.maxLANGen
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
		c.unlock()
		return
	}
	if c.resuming {
		// After a sleep the pool was flushed before this was reported: the
		// connections that existed when the sleep was noticed are gone, over
		// iroh and over the LAN. One that was made since is a new one, and
		// stays, whatever generation the reporter has reached by now.
		c.resuming = false
		c.dropDevicesLocked(c.resumeDevices)
		for id, gen := range c.lanConns {
			if gen <= c.resumeLAN {
				delete(c.lanConns, id)
			}
		}
	} else {
		c.dropDevicesLocked(deadThrough)
	}
	c.sessionSeq++
	seq := c.sessionSeq
	c.sess = session{
		open:           true,
		seq:            seq,
		startedAt:      now,
		network:        c.network,
		route:          -1,
		liveAtStart:    len(c.devices)+len(c.lanConns) > 0,
		recordUsable:   c.usable > 0,
		lanProof:       len(c.lanProved) > 0,
		recordRead:     c.recordRead,
		endpointOpened: c.endpointOpen,
	}
	if c.sess.liveAtStart {
		c.sess.route = sessAlready
	}
	c.sess.stop = c.afterFunc(sessionDeadline, func() { c.sessionDeadline(seq) })
	// a window is checked at every session start
	c.wantCheck = true
	c.end()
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
	if s.route >= 0 {
		if s.route != sessAlready {
			c.win.Counters.FirstConnMs.Observe(s.firstAfter)
		}
		c.settleLocked(s.route)
		return
	}
	if !s.liveAtStart && !s.recordUsable && !s.lanProof && !s.inbound {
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
	// dialed, and no dial failed: the dial gave way to a connection that was
	// expected from the other side or over the LAN, and has not come
	return sessNonePending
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
	if !c.sess.open || c.sess.settled || c.sess.route >= 0 {
		return
	}
	c.sess.route, c.sess.firstAfter = outcome, now.Sub(c.sess.startedAt)
}

func (c *Collector) Adoption(state p2pobs.Adoption) {
	if _, ok := c.begin(); !ok {
		return
	}
	if state < p2pobs.NumAdoption {
		if c.adoptionSet && c.adoption != state {
			c.win.Counters.AdoptionChanges++
		}
		if state != p2pobs.AdoptionOn && c.sess.open {
			// The opt-out ends the session, and a session that the opt-out
			// ends is not counted (endSessionLocked). The lifecycle reports
			// that end later; the deadline may pass before it does.
			c.sess.settled = true
		}
		c.adoption, c.adoptionSet = state, true
		c.win.Counters.Adoption = int8(state)
	}
	c.end()
}

// maxWithdrawalPendingSets bounds the relay sets a withdrawal is counted as
// owed on; a device publishes on the few its networks list.
const maxWithdrawalPendingSets = 1 << 16

func (c *Collector) WithdrawalPending(owed bool, relaySets int) {
	if _, ok := c.begin(); !ok {
		return
	}
	c.win.Counters.WithdrawalPending = owed
	c.win.Counters.WithdrawalPendingSets = 0
	if owed && relaySets > 0 {
		c.win.Counters.WithdrawalPendingSets = uint32(min(relaySets, maxWithdrawalPendingSets))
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
	c.maxDeviceGen = max(c.maxDeviceGen, gen)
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
	switch {
	case c.usable >= 2:
		c.win.Counters.DevicesKnown = 2
	case c.usable == 1:
		c.win.Counters.DevicesKnown = 1
	default:
		c.win.Counters.DevicesKnown = 0
	}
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
		c.maxLANGen = max(c.maxLANGen, gen)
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
	// only while global P2P is on: a device that opted out is not on its way
	// to iroh, and the time it stays off is no handover
	if _, onIroh := c.devices[peerId]; !onIroh && c.running && c.sess.open {
		// the handover to iroh is timed from the close of this connection
		c.lanClosedAt[peerId] = now
	}
}

// censorHandoversLocked drops every handover that is being timed.
func (c *Collector) censorHandoversLocked() {
	c.win.Counters.LANToIrohCensored += count32(len(c.lanClosedAt))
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
	if int64(n) > math.MaxUint32 {
		return math.MaxUint32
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
	if !c.active.Load() {
		return
	}
	backedUp := backup == p2pobs.BackupBackedUp
	var slot int
	source := -1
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
	// every block read ends here: atomics, and never the collector's lock
	c.hot.fileReads[slot].Add(1)
	if source >= 0 && bytes > 0 {
		c.hot.fileBytes[source].Add(uint64(bytes))
	}
	c.hot.dirty.Store(true)
}

func (c *Collector) DeviceReadFailed(e p2pobs.DeviceReadError) {
	if !c.active.Load() {
		return
	}
	if e >= p2pobs.NumDeviceReadErrors {
		e = p2pobs.DeviceReadOther
	}
	c.hot.deviceErr[e].Add(1)
	c.hot.dirty.Store(true)
}

// --- head sync

func (c *Collector) HeadSyncRound(result p2pobs.HeadSyncResult, bytes int64) {
	if !c.active.Load() || result >= p2pobs.NumHeadSyncResults {
		return
	}
	c.hot.headSync[result].Add(1)
	if bytes > 0 {
		c.hot.headBytes.Add(uint64(bytes))
	}
	c.hot.dirty.Store(true)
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
	// also of an error and of a timeout: a relay that answers slowly with
	// errors is slow
	r.GetMs.Observe(latency)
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
