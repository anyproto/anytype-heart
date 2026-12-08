package spacecore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
)

// pullTracker remembers, per space, what the last node asked for it
// answered. A pull returns only the error of the last peer it tried, and that
// peer can be a LAN peer or an own device: "this space is missing" is
// authoritative only from a node responsible for the space, and the tracker
// is how the caller can tell.
type pullTracker struct {
	next    commonspace.PullObserver
	nodeIds func(spaceId string) []string

	mu          sync.Mutex
	nodeMissing map[string]bool
}

func newPullTracker(next commonspace.PullObserver, nodeIds func(spaceId string) []string) *pullTracker {
	return &pullTracker{next: next, nodeIds: nodeIds, nodeMissing: map[string]bool{}}
}

func (t *pullTracker) ObservePullEvent(ev commonspace.PullEvent) {
	if ev.Kind == commonspace.PullEventResult {
		t.record(ev)
	}
	if t.next != nil {
		t.next.ObservePullEvent(ev)
	}
}

func (t *pullTracker) record(ev commonspace.PullEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ev.Err == nil {
		// the space was pulled: it exists
		delete(t.nodeMissing, ev.SpaceId)
		return
	}
	if !slices.Contains(t.nodeIds(ev.SpaceId), ev.PeerId) {
		// a LAN peer or a device: its answer says what it holds, no more
		return
	}
	t.nodeMissing[ev.SpaceId] = errors.Is(rpcerr.Unwrap(ev.Err), spacesyncproto.ErrSpaceMissing)
}

// nodeAnsweredMissing reports whether the last answer of a node responsible
// for the space was that the space does not exist.
func (t *pullTracker) nodeAnsweredMissing(spaceId string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.nodeMissing[spaceId]
}

// NodeAnsweredSpaceMissing implements SpaceCoreService.
func (s *service) NodeAnsweredSpaceMissing(spaceId string) bool {
	return s.pullTracker != nil && s.pullTracker.nodeAnsweredMissing(spaceId)
}

// AccountObjectPeers lists the peers that may hold an object of the space,
// to be asked one by one: LAN peers, connected own devices, then the nodes
// responsible for the space.
func (s *service) AccountObjectPeers(spaceId string) []string {
	peers := slices.Clone(s.peerStore.LocalPeerIds(spaceId))
	for _, id := range s.peerStore.DevicePeerIds(spaceId) {
		if !slices.Contains(peers, id) {
			peers = append(peers, id)
		}
	}
	for _, id := range s.nodeConf.NodeIds(spaceId) {
		if !slices.Contains(peers, id) {
			peers = append(peers, id)
		}
	}
	return peers
}

// AccountObjectPeer returns the connection to one of AccountObjectPeers.
func (s *service) AccountObjectPeer(ctx context.Context, peerId string) (peer.Peer, error) {
	p, err := s.poolManager.UnaryPeerPool().Get(ctx, peerId)
	if err != nil {
		return nil, fmt.Errorf("get peer: %w", err)
	}
	return p, nil
}
