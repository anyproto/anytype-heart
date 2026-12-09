package spacecore

import (
	"context"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

// An own device connected over iroh proved the account in the handshake, so
// it may be asked for any space of the account. Which spaces it holds is only
// a routing hint: it decides whom to ask, never what is served. The hint comes
// from the same token exchange the LAN uses, run over the device's connection
// without a LocalServer, so the device records nothing about us.
//
// The published list is what the device confirmed plus every space we know of
// but do not hold. A space on disk is head-synced only with a device that
// confirmed it: HeadSync loads the space on the remote, and a device without
// it would pull it on our behalf. A space we lack may be pulled from any
// connected device: SpacePull answers from disk.

// deviceLayer is the part of accountp2p.Service this package needs.
type deviceLayer interface {
	ConnectedDevices() []peer.Peer
	ConnectedDevice(peerId string) (peer.Peer, bool)
}

// deviceProbeRetryMin / deviceProbeRetryMax bound the backoff of a probe
// that failed.
const (
	deviceProbeRetryMin = time.Second
	deviceProbeRetryMax = time.Minute
)

// probeRetryBounds returns the bounds of the backoff: the service's own
// when a test set them, the defaults otherwise.
func (s *service) probeRetryBounds() (lo, hi time.Duration) {
	lo, hi = s.accountPeers.probeRetryMin, s.accountPeers.probeRetryMax
	if lo <= 0 {
		lo = deviceProbeRetryMin
	}
	if hi <= 0 {
		hi = deviceProbeRetryMax
	}
	return lo, hi
}

// deviceProbeState is the probing of one device connection. At most one
// probe of a connection runs at a time: two that overlap can finish in
// either order, and the older answer would overwrite the newer one.
type deviceProbeState struct {
	conn peer.Peer
	// again: something changed while the probe ran; one more is due
	again bool
}

// DeviceConnected implements accountp2p.DeviceObserver.
func (s *service) DeviceConnected(p peer.Peer) {
	s.accountPeers.devicesMu.Lock()
	if old, replaced := s.accountPeers.deviceConn[p.Id()]; replaced && old != p {
		// The hints belong to the connection they came over. What the old
		// one confirmed says nothing about this one: the device may have
		// come back from a repository that lacks a Space it held, and a
		// head sync for that Space would make it pull it. The new
		// connection is hinted for nothing until its own probe answered.
		delete(s.accountPeers.deviceAsked, p.Id())
		s.accountPeers.mu.Lock()
		delete(s.accountPeers.devices, p.Id())
		s.accountPeers.mu.Unlock()
		s.peerStore.RemoveDevicePeer(p.Id())
	}
	s.accountPeers.deviceConn[p.Id()] = p
	s.accountPeers.devicesMu.Unlock()
	s.requestDeviceProbe(p)
}

// deviceReprobeInterval is the pace of the periodic probe of the connected
// devices; each round waits up to a quarter of it more, so that two devices
// do not probe each other in step.
const deviceReprobeInterval = 3 * time.Minute

// reprobeDevicesLoop probes the connected devices again from time to time.
// Every other probe follows an event: a connection, a change of the space
// list, a changed request of the device. A hint that went stale without one
// (a device that restored a Space it had asked about before, a key this
// device could not read when it built its request) would otherwise stay
// stale for as long as the connection lives.
func (s *service) reprobeDevicesLoop(tick <-chan time.Time) {
	for {
		select {
		case <-s.componentCtx.Done():
			return
		case <-tick:
			s.probeConnectedDevices()
		}
	}
}

// runDeviceReprobe starts the periodic probe with its own jittered ticks.
func (s *service) runDeviceReprobe() {
	tick := make(chan time.Time)
	go func() {
		for {
			// nolint:gosec
			wait := deviceReprobeInterval + time.Duration(rand.Int63n(int64(deviceReprobeInterval/4)))
			timer := time.NewTimer(wait)
			select {
			case <-s.componentCtx.Done():
				timer.Stop()
				return
			case now := <-timer.C:
				select {
				case tick <- now:
				case <-s.componentCtx.Done():
					return
				}
			}
		}
	}()
	go s.reprobeDevicesLoop(tick)
}

// DeviceDisconnected implements accountp2p.DeviceObserver. The device's hints
// go only if p is still the connection they belong to.
func (s *service) DeviceDisconnected(p peer.Peer) {
	s.accountPeers.devicesMu.Lock()
	defer s.accountPeers.devicesMu.Unlock()
	if s.accountPeers.deviceConn[p.Id()] != p {
		return
	}
	delete(s.accountPeers.deviceConn, p.Id())
	delete(s.accountPeers.deviceAsked, p.Id())
	s.accountPeers.mu.Lock()
	delete(s.accountPeers.devices, p.Id())
	s.accountPeers.mu.Unlock()
	s.peerStore.RemoveDevicePeer(p.Id())
}

// requestDeviceProbe asks for a probe of the device's connection: now, or
// right after the one that is running. Any number of requests during a probe
// make one more probe. A probe that fails is repeated with a backoff until
// the device answers or the connection is gone: at a cold start the
// connection can be up before the remote's space service answers, and a
// probe that is dropped is not asked for again by anybody while the space
// lists stay as they are.
func (s *service) requestDeviceProbe(p peer.Peer) {
	s.accountPeers.devicesMu.Lock()
	if state, running := s.accountPeers.deviceProbes[p.Id()]; running && state.conn == p {
		state.again = true
		s.accountPeers.devicesMu.Unlock()
		return
	}
	// a probe of an older connection of this device ends on its own: its
	// connection is closed, and its state is not this one
	state := &deviceProbeState{conn: p}
	s.accountPeers.deviceProbes[p.Id()] = state
	s.accountPeers.probeWg.Add(1)
	s.accountPeers.devicesMu.Unlock()
	go func() {
		defer s.accountPeers.probeWg.Done()
		s.runDeviceProbes(state)
	}()
}

// runDeviceProbes probes one connection until an answer is in and nothing
// asked for another probe meanwhile.
func (s *service) runDeviceProbes(state *deviceProbeState) {
	p := state.conn
	retryMin, retryMax := s.probeRetryBounds()
	delay := retryMin
	for {
		answered := s.probeDevice(s.componentCtx, p)
		s.accountPeers.devicesMu.Lock()
		again := state.again
		state.again = false
		done := p.IsClosed() || s.componentCtx.Err() != nil || (answered && !again)
		if done {
			if s.accountPeers.deviceProbes[p.Id()] == state {
				delete(s.accountPeers.deviceProbes, p.Id())
			}
			s.accountPeers.devicesMu.Unlock()
			return
		}
		s.accountPeers.devicesMu.Unlock()
		if answered {
			// asked for again while it ran
			delay = retryMin
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-s.componentCtx.Done():
			timer.Stop()
		case <-p.CloseChan():
			timer.Stop()
		case <-timer.C:
		}
		delay = min(2*delay, retryMax)
	}
}

// probeDevice asks one connected device which of our spaces it holds and
// publishes the answer. It reports whether the device answered.
func (s *service) probeDevice(ctx context.Context, p peer.Peer) bool {
	if p.IsClosed() {
		// nothing to retry on this connection
		return true
	}
	ids, err := s.exchangeRequestIds()
	if err != nil {
		log.Debug("device probe: request ids", zap.Error(err))
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, reexchangePeerTimeout)
	defer cancel()
	shared, err := s.deviceProbeFn(ctx, p, ids)
	if err != nil {
		log.Debug("device probe failed", zap.String("peerId", p.Id()), zap.Error(err))
		return false
	}
	s.publishDevicePeer(p, shared)
	return true
}

// deviceProbeFn is the exchange a probe runs; tests replace it.
func (s *service) deviceProbeFn(ctx context.Context, p peer.Peer, ids []string) ([]string, error) {
	if s.probeDeviceExchange != nil {
		return s.probeDeviceExchange(ctx, p, ids)
	}
	return s.spaceExchangeV2(ctx, p, p.Id(), ids, nil)
}

// publishDevicePeer publishes what a device confirmed over connection p. A
// result for a connection that is no longer the device's is dropped.
//
// The spaces this device lacks are part of what is published, and they are
// read outside the lock. A space that was pulled meanwhile is no longer one
// of them: publishing the list as it was would hint the device for a space
// it never confirmed, and head sync would then make it pull that space. So
// the list is read again whenever a refresh ran since (pendingGen).
func (s *service) publishDevicePeer(p peer.Peer, confirmed []string) {
	for {
		gen := s.accountPeers.pendingGen.Load()
		pending := s.pendingSpaceIds()
		if s.beforeDevicePublish != nil {
			s.beforeDevicePublish()
		}
		s.accountPeers.devicesMu.Lock()
		if gen != s.accountPeers.pendingGen.Load() {
			s.accountPeers.devicesMu.Unlock()
			continue
		}
		if s.accountPeers.deviceConn[p.Id()] != p || p.IsClosed() {
			s.accountPeers.devicesMu.Unlock()
			return
		}
		s.accountPeers.mu.Lock()
		s.accountPeers.devices[p.Id()] = slices.Clone(confirmed)
		s.accountPeers.mu.Unlock()
		s.peerStore.UpdateDevicePeer(p.Id(), union(confirmed, pending))
		s.accountPeers.devicesMu.Unlock()
		return
	}
}

// republishDevicePeer publishes a connected device's list again after the
// spaces this device lacks changed.
func (s *service) republishDevicePeer(peerId string, pending []string, gen uint64) {
	s.accountPeers.devicesMu.Lock()
	defer s.accountPeers.devicesMu.Unlock()
	if gen != s.accountPeers.pendingGen.Load() {
		// a later refresh read a newer list, and publishes it
		return
	}
	if _, connected := s.accountPeers.deviceConn[peerId]; !connected {
		return
	}
	s.accountPeers.mu.Lock()
	confirmed, ok := s.accountPeers.devices[peerId]
	s.accountPeers.mu.Unlock()
	if !ok {
		return
	}
	s.peerStore.UpdateDevicePeer(peerId, union(confirmed, pending))
}

// deviceAsked is called when an own device probed us over iroh. Its probe
// tells it what we hold and tells us nothing: the request carries no
// LocalServer and is not recorded. But a device asks about the spaces it
// holds, so a change in what it asked about (and we hold) means it got or
// lost a space, and it is probed back. Without this a device that receives a
// space after the first probe would stay unknown for that space here. An
// unchanged request starts nothing, so two devices do not probe each other in
// a loop.
func (s *service) deviceAsked(peerId string, shared []string) {
	if s.devices == nil {
		return
	}
	asked := slices.Clone(shared)
	slices.Sort(asked)
	s.accountPeers.devicesMu.Lock()
	p, connected := s.accountPeers.deviceConn[peerId]
	before, known := s.accountPeers.deviceAsked[peerId]
	changed := !known || !slices.Equal(before, asked)
	if connected && changed {
		s.accountPeers.deviceAsked[peerId] = asked
	}
	s.accountPeers.devicesMu.Unlock()
	if !connected || !changed {
		return
	}
	s.requestDeviceProbe(p)
}

// probeConnectedDevices is the device part of a re-exchange round: our space
// list changed, so the answers may have too.
func (s *service) probeConnectedDevices() {
	if s.devices == nil {
		return
	}
	for _, p := range s.devices.ConnectedDevices() {
		if s.componentCtx.Err() != nil {
			return
		}
		s.requestDeviceProbe(p)
	}
}

// isOwnDeviceOverIroh reports whether a stream message came from an own
// device over iroh. The context of the stream says which transport it runs
// on, and that decides: during a handover a device can have a LAN stream
// and an iroh connection at once, and its LAN subscription is no lease.
// Only a context that names no transport is told by the connector's live
// set, which holds iroh connections only.
func (s *service) isOwnDeviceOverIroh(peerCtx context.Context, peerId string) bool {
	if s.devices == nil {
		return false
	}
	if addr := peer.CtxPeerAddr(peerCtx); addr != "" {
		return strings.HasPrefix(addr, accountp2p.IrohPrefix)
	}
	_, connected := s.devices.ConnectedDevice(peerId)
	return connected
}

// heldSpacesTTL is how long the list of spaces on disk is reused for the
// asks of own devices: every space of every asking device sends one per
// refresh, and each would list the storage directory.
const heldSpacesTTL = 10 * time.Second

// heldSpaces caches the ids of the spaces on disk.
type heldSpaces struct {
	mu  sync.Mutex
	ids map[string]struct{}
	at  time.Time
}

// invalidate makes the next read list the storage again: a space was just
// stored.
func (h *heldSpaces) invalidate() {
	h.mu.Lock()
	h.ids = nil
	h.mu.Unlock()
}

// heldOf keeps the space ids this device holds: on disk, open or not.
func (s *service) heldOf(spaceIds []string) []string {
	if len(spaceIds) == 0 {
		return nil
	}
	s.held.mu.Lock()
	defer s.held.mu.Unlock()
	if s.held.ids == nil || time.Since(s.held.at) > heldSpacesTTL {
		all, err := s.spaceStorageProvider.AllSpaceIds()
		if err != nil {
			log.Debug("list held spaces", zap.Error(err))
			return nil
		}
		s.held.ids = make(map[string]struct{}, len(all))
		for _, id := range all {
			s.held.ids[id] = struct{}{}
		}
		s.held.at = time.Now()
	}
	out := make([]string, 0, len(spaceIds))
	for _, id := range spaceIds {
		if _, ok := s.held.ids[id]; ok {
			out = append(out, id)
		}
	}
	return out
}
