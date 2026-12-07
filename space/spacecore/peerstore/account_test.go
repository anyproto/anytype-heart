package peerstore

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

type devicePeer struct {
	peer.Peer
	id     string
	closed atomic.Bool
}

func (p *devicePeer) Id() string     { return p.id }
func (p *devicePeer) IsClosed() bool { return p.closed.Load() }

func TestAccountRouteProofAndReplacement(t *testing.T) {
	r := NewAccountRoutes()
	a := &devicePeer{id: "a"}
	stop := r.Pending("joined")
	defer stop()
	_, change := r.Peers("tech", true)
	r.Track(a)
	<-change
	check := func(space string, pull bool, want ...peer.Peer) {
		p, _ := r.Peers(space, pull)
		require.ElementsMatch(t, want, p)
	}
	check("tech", true)
	r.Proof(a, []string{"tech"}, "tech")
	check("tech", false, a)
	check("joined", true, a)
	check("joined", false)
	r.Pulled(a, "joined")
	check("joined", false, a)
	b := &devicePeer{id: "a"}
	r.Track(b)
	r.Proof(b, []string{"other"}, "tech")
	r.Remove(a)
	check("other", false, b)
	check("joined", true)
	r.Remove(b)
	check("other", false)
}

type failedProofConnector struct {
	p         peer.Peer
	exhausted chan struct{}
	err       error
}

func (*failedProofConnector) Enabled() bool { return true }
func (c *failedProofConnector) Demand(ctx context.Context, skip map[string]bool) (peer.Peer, error) {
	if !skip[c.p.Id()] {
		return c.p, nil
	}
	select {
	case c.exhausted <- struct{}{}:
	default:
	}
	if c.err != nil {
		return nil, c.err
	}
	return nil, accountp2p.ErrNoSibling
}

func TestReadWaitsForFailedProofRetry(t *testing.T) {
	r := NewAccountRoutes()
	p := &devicePeer{id: "recovering"}
	r.Track(p)
	r.ProbeFinished(p)
	c := &failedProofConnector{p: p, exhausted: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	type result struct {
		peers []peer.Peer
		err   error
	}
	next := make(chan result, 1)
	go func() { p, err := r.More(ctx, "space", nil, false, c); next <- result{p, err} }()
	select {
	case <-c.exhausted:
	case <-ctx.Done():
		t.Fatal("did not exhaust initial candidate")
	}
	r.Proof(p, []string{"space"}, "")
	res := <-next
	require.NoError(t, res.err)
	require.Equal(t, []peer.Peer{p}, res.peers)
}

func TestUnknownHoldingsRemainUncertainAfterDiscoveryTimeout(t *testing.T) {
	r := NewAccountRoutes()
	p := &devicePeer{id: "unknown"}
	r.Track(p)
	r.ProbeFinished(p)
	c := &failedProofConnector{p: p, err: errors.Join(context.DeadlineExceeded, accountp2p.ErrDiscoveryIncomplete)}
	_, err := r.More(t.Context(), "tech", nil, true, c)
	require.ErrorIs(t, err, accountp2p.ErrSiblingUnavailable)
	require.NotErrorIs(t, err, accountp2p.ErrDiscoveryIncomplete)
}

type blockedProofDiscovery struct {
	p       peer.Peer
	waiting chan struct{}
	dialing bool
}

func (*blockedProofDiscovery) Enabled() bool { return true }
func (c *blockedProofDiscovery) Demand(ctx context.Context, skip map[string]bool) (peer.Peer, error) {
	if c.p != nil && !skip[c.p.Id()] {
		return c.p, nil
	}
	close(c.waiting)
	<-ctx.Done()
	if c.dialing {
		return nil, ctx.Err()
	}
	return nil, errors.Join(ctx.Err(), accountp2p.ErrDiscoveryIncomplete)
}

func TestProofCompletedDuringSupplementalDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		initial, later                 string
		replace, dialing, otherPending bool
		caller                         error
		wantDonor                      bool
		wantErr                        error
	}{
		{name: "late positive proof", initial: "failed", later: "positive", wantDonor: true},
		{name: "late definitive empty proof", initial: "failed", later: "empty", wantErr: accountp2p.ErrDiscoveryIncomplete},
		{name: "previously empty now pending on replacement", initial: "empty", replace: true, later: "pending", wantErr: accountp2p.ErrSiblingUnavailable},
		{name: "previously failed now definitively empty on replacement", initial: "failed", replace: true, later: "empty", wantErr: accountp2p.ErrDiscoveryIncomplete},
		{name: "replacement holds Space while another ticket dials", initial: "empty", replace: true, later: "positive", dialing: true, wantDonor: true},
		{name: "separate dial remains inconclusive after empty proof", initial: "failed", later: "empty", dialing: true, wantErr: context.DeadlineExceeded},
		{name: "another current untried device still awaiting proof", initial: "empty", later: "empty", otherPending: true, wantErr: accountp2p.ErrSiblingUnavailable},
		{name: "assessed device removed", initial: "empty", later: "removed", wantErr: accountp2p.ErrSiblingUnavailable},
		{name: "assessed device closed", initial: "empty", later: "closed", wantErr: accountp2p.ErrSiblingUnavailable},
		{name: "no devices discovered", wantErr: accountp2p.ErrDiscoveryIncomplete},
		{name: "caller canceled after replacement proof", initial: "empty", replace: true, later: "positive", caller: context.Canceled, wantErr: context.Canceled},
		{name: "caller deadline after positive proof", initial: "failed", later: "positive", caller: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				routes := NewAccountRoutes()
				original := &devicePeer{id: "first"}
				current := original
				c := &blockedProofDiscovery{waiting: make(chan struct{}), dialing: tc.dialing}
				if tc.initial != "" {
					routes.Track(original)
					c.p = original
					if tc.initial == "failed" {
						routes.ProbeFinished(original)
					} else {
						routes.Proof(original, nil, "")
					}
				}
				if tc.replace {
					current = &devicePeer{id: original.Id()}
				}
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.caller == context.DeadlineExceeded {
					var stop context.CancelFunc
					parent, stop = context.WithTimeout(parent, time.Second)
					defer stop()
				}
				ctx, stop := context.WithTimeoutCause(parent, 3*time.Second, accountp2p.ErrDiscoveryIncomplete)
				defer stop()
				go func() {
					<-c.waiting
					if tc.replace {
						original.closed.Store(true)
						routes.Track(current)
					}
					switch tc.later {
					case "positive":
						routes.Proof(current, []string{"space"}, "")
					case "empty":
						routes.Proof(current, nil, "")
					case "removed":
						routes.Remove(current)
					case "closed":
						current.closed.Store(true)
					}
					if tc.otherPending {
						routes.Track(&devicePeer{id: "other"})
					}
					if tc.caller == context.Canceled {
						cancel()
					}
				}()
				peers, err := routes.More(ctx, "space", nil, true, c)
				if tc.wantDonor {
					require.NoError(t, err)
					require.Len(t, peers, 1)
					require.Same(t, current, peers[0])
				} else {
					require.Empty(t, peers)
					require.ErrorIs(t, err, tc.wantErr)
					if tc.wantErr != accountp2p.ErrDiscoveryIncomplete {
						require.NotErrorIs(t, err, accountp2p.ErrDiscoveryIncomplete)
					}
				}
			})
		})
	}
}
