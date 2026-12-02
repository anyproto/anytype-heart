package peerstore

import (
	"testing"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/require"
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
