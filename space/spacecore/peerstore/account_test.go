package peerstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

type devicePeer struct {
	peer.Peer
	id     string
	closed bool
}

func (p *devicePeer) Id() string     { return p.id }
func (p *devicePeer) IsClosed() bool { return p.closed }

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
