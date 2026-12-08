package spacecore

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"go.uber.org/zap"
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

// deviceProbeRetryMax bounds the backoff of the first probe of a connection.
const deviceProbeRetryMax = time.Minute

// DeviceConnected implements accountp2p.DeviceObserver. The first probe of a
// connection is retried: at a cold start the connection can be up before the
// remote's space service answers.
func (s *service) DeviceConnected(p peer.Peer) {
	s.accountPeers.devicesMu.Lock()
	s.accountPeers.deviceConn[p.Id()] = p
	s.accountPeers.devicesMu.Unlock()
	go func() {
		delay := time.Second
		for !s.probeDevice(s.componentCtx, p) {
			timer := time.NewTimer(delay)
			select {
			case <-s.componentCtx.Done():
				timer.Stop()
				return
			case <-p.CloseChan():
				timer.Stop()
				return
			case <-timer.C:
			}
			delay = min(2*delay, deviceProbeRetryMax)
		}
	}()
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
	shared, err := s.spaceExchangeV2(ctx, p, p.Id(), ids, nil)
	if err != nil {
		log.Debug("device probe failed", zap.String("peerId", p.Id()), zap.Error(err))
		return false
	}
	s.publishDevicePeer(p, shared)
	return true
}

// publishDevicePeer publishes what a device confirmed over connection p. A
// result for a connection that is no longer the device's is dropped.
func (s *service) publishDevicePeer(p peer.Peer, confirmed []string) {
	pending := s.pendingSpaceIds()
	s.accountPeers.devicesMu.Lock()
	defer s.accountPeers.devicesMu.Unlock()
	if s.accountPeers.deviceConn[p.Id()] != p || p.IsClosed() {
		return
	}
	s.accountPeers.mu.Lock()
	s.accountPeers.devices[p.Id()] = slices.Clone(confirmed)
	s.accountPeers.mu.Unlock()
	s.peerStore.UpdateDevicePeer(p.Id(), union(confirmed, pending))
}

// republishDevicePeer publishes a connected device's list again after the
// spaces this device lacks changed.
func (s *service) republishDevicePeer(peerId string, pending []string) {
	s.accountPeers.devicesMu.Lock()
	defer s.accountPeers.devicesMu.Unlock()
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
	go s.probeDevice(s.componentCtx, p)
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
		s.probeDevice(s.componentCtx, p)
	}
}

// openedOf keeps the space ids that are open on this device.
func (s *service) openedOf(spaceIds []string) []string {
	if len(spaceIds) == 0 {
		return nil
	}
	opened := s.getOpenedSpaceIds()
	out := make([]string, 0, min(len(spaceIds), len(opened)))
	for _, id := range opened {
		if slices.Contains(spaceIds, id) {
			out = append(out, id)
		}
	}
	return out
}

// isOwnDeviceOverIroh reports whether a stream message came from an own
// device over iroh. The context of an incoming stream names the transport;
// a stream this device opened is told by the connector's live set, which
// holds iroh connections only, one per device.
func (s *service) isOwnDeviceOverIroh(peerCtx context.Context, peerId string) bool {
	if s.devices == nil {
		return false
	}
	if isIrohCaller(peerCtx) {
		return true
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
