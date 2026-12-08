package spacecore

import (
	"context"
	"slices"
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
}

// deviceProbeRetryMax bounds the backoff of the first probe of a connection.
const deviceProbeRetryMax = time.Minute

// DeviceConnected implements accountp2p.DeviceObserver. The first probe of a
// connection is retried: at a cold start the connection can be up before the
// remote's space service answers.
func (s *service) DeviceConnected(p peer.Peer) {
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

// DeviceDisconnected implements accountp2p.DeviceObserver.
func (s *service) DeviceDisconnected(peerId string) {
	s.accountPeers.mu.Lock()
	delete(s.accountPeers.devices, peerId)
	s.accountPeers.mu.Unlock()
	s.peerStore.RemoveDevicePeer(peerId)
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
	if p.IsClosed() {
		return true
	}
	s.publishDevicePeer(p.Id(), shared)
	return true
}

func (s *service) publishDevicePeer(peerId string, confirmed []string) {
	s.accountPeers.mu.Lock()
	s.accountPeers.devices[peerId] = slices.Clone(confirmed)
	s.accountPeers.mu.Unlock()
	s.peerStore.UpdateDevicePeer(peerId, union(confirmed, s.pendingSpaceIds()))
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
