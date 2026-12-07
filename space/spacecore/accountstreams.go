package spacecore

import (
	"context"

	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/streampool"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

type accountStreamPool struct {
	device  peer.Peer
	streams streampool.StreamPool
}

func (s *service) openAccountStreams(p peer.Peer) {
	id := accountp2p.ConnectionID(p.Context())
	if id == 0 {
		return
	}
	handler := &streamOpener{spaceCore: s, accountPeer: p}
	config := s.accountStreamConfig
	config.DialQueueWorkers = 1 // This pool serves exactly one authenticated connection.
	pool := streampool.NewStreamPool(handler, config)
	handler.streamPool = pool
	if err := pool.Run(s.componentCtx); err != nil {
		return
	}
	s.accountStreams.Store(id, &accountStreamPool{device: p, streams: pool})
}

func (s *service) closeAccountStreams(p peer.Peer) {
	id := accountp2p.ConnectionID(p.Context())
	if v, ok := s.accountStreams.LoadAndDelete(id); ok {
		_ = v.(*accountStreamPool).streams.Close(context.Background())
	}
}

func (s *service) readAccountStream(stream drpc.Stream) error {
	v, ok := s.accountStreams.Load(accountp2p.ConnectionID(stream.Context()))
	if !ok {
		return net.ErrUnableToConnect
	}
	return v.(*accountStreamPool).streams.ReadStream(stream, 300)
}

func (s *service) SendAccountUpdate(ctx context.Context, space string, p peer.Peer, msg drpc.Message) error {
	v, ok := s.accountStreams.Load(accountp2p.ConnectionID(p.Context()))
	if !ok {
		return net.ErrUnableToConnect
	}
	return v.(*accountStreamPool).send(ctx, space, p, msg, s.accountRoutes)
}

func (scoped *accountStreamPool) send(ctx context.Context, space string, p peer.Peer, msg drpc.Message, routes *peerstore.AccountRoutes) error {
	if scoped.device != p || !routes.Has(space, p) {
		return net.ErrUnableToConnect
	}
	return scoped.streams.Send(ctx, msg, func(context.Context) ([]peer.Peer, error) {
		if !routes.Has(space, p) {
			return nil, net.ErrUnableToConnect
		}
		return []peer.Peer{p}, nil
	})
}
