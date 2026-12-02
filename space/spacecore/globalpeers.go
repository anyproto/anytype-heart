package spacecore

import (
	"context"
	"strings"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/transport"
)

func isIrohContext(ctx context.Context) bool {
	return strings.HasPrefix(peer.CtxPeerAddr(ctx), transport.Iroh+"://")
}

func (s *service) AccountPeerAdmitted(p peer.Peer) {
	if s.accountRoutes != nil {
		s.accountRoutes.Track(p)
	}
}

func (s *service) AccountPeerConnected(ctx context.Context, p peer.Peer) {
	if s.accountRoutes == nil || ctx.Err() != nil {
		return
	}
	s.probeAccountPeer(ctx, p)
}
func (s *service) probeAccountPeer(ctx context.Context, p peer.Peer) {
	defer s.accountRoutes.ProbeFinished(p)
	ids, err := s.exchangeRequestIds()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, reexchangePeerTimeout)
	defer cancel()
	shared, err := s.spaceExchangeV2(ctx, p, p.Id(), ids, nil)
	if err == nil && ctx.Err() == nil {
		s.accountRoutes.Proof(p, shared, s.techSpaceExchangeInfo().id)
	}
}
func (s *service) AccountPeerDisconnected(p peer.Peer) {
	if s.accountRoutes != nil {
		s.accountRoutes.Remove(p)
	}
}
