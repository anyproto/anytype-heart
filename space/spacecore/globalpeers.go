package spacecore

import (
	"context"
	"strings"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/transport"
)

func isIrohContext(ctx context.Context) bool {
	return strings.HasPrefix(peer.CtxPeerAddr(ctx), transport.Iroh+"://")
}

func (s *service) AccountPeerAdmitted(p peer.Peer) {
	if s.accountRoutes != nil {
		s.accountRoutes.Track(p)
		s.openAccountStreams(p)
	}
}

func (s *service) AccountNetworkRestored() {
	if s.reexchange != nil {
		s.reexchange.trigger()
	}
}

func (s *service) AccountPeerConnected(ctx context.Context, p peer.Peer) {
	if s.accountRoutes == nil || ctx.Err() != nil {
		return
	}
	// A newly admitted transport can precede the remote Space service during
	// cold start. Keep its first proof retryable even if no local Space changes.
	delay := time.Second
	for !s.probeAccountPeer(ctx, p) {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.CloseChan():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(2*delay, time.Minute)
	}
}
func (s *service) probeAccountPeer(ctx context.Context, p peer.Peer) bool {
	defer s.accountRoutes.ProbeFinished(p)
	ids, err := s.exchangeRequestIds()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, reexchangePeerTimeout)
	defer cancel()
	shared, err := s.spaceExchangeV2(ctx, p, p.Id(), ids, nil)
	if err == nil && ctx.Err() == nil {
		s.accountRoutes.Proof(p, shared, s.techSpaceExchangeInfo().id)
		return true
	}
	return false
}
func (s *service) AccountPeerDisconnected(p peer.Peer) {
	if s.accountRoutes != nil {
		s.accountRoutes.Remove(p)
		s.closeAccountStreams(p)
	}
}
