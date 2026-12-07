package spacecore

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/space/spacecore/keyvalueobserver"
)

func newAnySpace(cc commonspace.Space, kvObserver keyvalueobserver.Observer) (*AnySpace, error) {
	return &AnySpace{Space: cc, keyValueObserver: kvObserver}, nil
}

type AnySpace struct {
	commonspace.Space

	keyValueObserver keyvalueobserver.Observer
	profilePool      *spacePeerPool
	accountSupplier  peer.Peer
}

func (s *AnySpace) KeyValueObserver() keyvalueobserver.Observer {
	return s.keyValueObserver
}

func (s *AnySpace) Init(ctx context.Context) (err error) {
	err = s.Space.Init(ctx)
	if err != nil {
		return
	}
	return
}

func (s *AnySpace) TryClose(objectTTL time.Duration) (close bool, err error) {
	return false, nil
}

func (s *AnySpace) Close() (err error) {
	return s.Space.Close()
}

type profileAttemptKey struct{}
type profileAttempt struct {
	space             string
	device            peer.Peer
	preRequestFailure atomic.Bool
}
type profileReadPeer struct {
	peer.Peer
	attempt *profileAttempt
}

func (p profileReadPeer) DoDrpc(ctx context.Context, do func(drpc.Conn) error) error {
	acquire, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := p.Peer.AcquireDrpcConn(acquire)
	cancel()
	if err != nil {
		p.attempt.preRequestFailure.Store(true)
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return net.ErrUnableToConnect
		}
		return err
	}
	defer p.Peer.ReleaseDrpcConn(ctx, conn)
	return do(conn)
}

func (s *AnySpace) OpenAccountProfile(ctx context.Context, id string, open func(context.Context) error) error {
	if s.profilePool == nil {
		return open(ctx)
	}
	_, err := s.Storage().TreeStorage(ctx, id)
	if err == nil {
		return open(ctx)
	}
	if !errors.Is(err, treestorage.ErrUnknownTreeId) {
		return err
	}
	return s.fetchAccountProfile(ctx, open)
}

// Only the mandatory profile uses this fallback. A holder can be missing the
// Object, or a connection can fail before the request. An in-flight error or
// invalid response may have touched storage and must be returned to the caller.
func (s *AnySpace) fetchAccountProfile(ctx context.Context, open func(context.Context) error) error {
	seen := map[peer.Peer]bool{}
	var last error
	var attempted bool
	try := func(candidates []peer.Peer) bool {
		for _, candidate := range candidates {
			if ctx.Err() != nil {
				last = ctx.Err()
				return true
			}
			if candidate != nil && reflect.ValueOf(candidate).Comparable() {
				if seen[candidate] {
					continue
				}
				seen[candidate] = true
			}
			id := peer.CtxResponsiblePeers
			if candidate != nil {
				id = candidate.Id()
			}
			attempted = true
			attempt := &profileAttempt{space: s.Id(), device: candidate}
			call := context.WithValue(peer.CtxWithPeerId(ctx, id), profileAttemptKey{}, attempt)
			last = open(call)
			if ctx.Err() != nil {
				last = ctx.Err()
				return true
			}
			if last == nil || !attempt.preRequestFailure.Load() && !errors.Is(last, treechangeproto.ErrGetTree) {
				return true
			}
		}
		return false
	}
	if s.accountSupplier != nil && try([]peer.Peer{s.accountSupplier}) {
		return last
	}
	tryReady := func() bool {
		if s.profilePool.ready != nil && try(s.profilePool.ready()) {
			return true
		}
		if s.profilePool.routes != nil {
			devices, _ := s.profilePool.routes.Peers(s.Id(), false)
			if try(devices) {
				return true
			}
		}
		if s.profilePool.knownIDs != nil {
			// Stock Pick returns cached peers immediately and can otherwise wait for
			// an in-flight dial. Look only at the ready cache for the profile.
			lookup, cancel := context.WithCancel(ctx)
			cancel()
			for _, id := range s.profilePool.knownIDs(s.Id()) {
				p, err := s.profilePool.Service.Pick(lookup, id)
				if err == nil && !p.IsClosed() && !isIrohContext(p.Context()) && try([]peer.Peer{p}) {
					return true
				}
			}
		}
		return false
	}
	if tryReady() {
		return last
	}
	if !attempted {
		// With no known peer, wait for the first through stock selection.
		if try([]peer.Peer{nil}) || tryReady() {
			return last
		}
	}
	return errors.Join(net.ErrUnableToConnect, last)
}
