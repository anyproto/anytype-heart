package recovery

import (
	"testing"

	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pb"
)

func TestGlobalAccountRoutes(t *testing.T) {
	fx := newFixture(t, pb.EventAccountRecovery_ColdRecovery)
	const id = "device"
	fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: id, Scheme: "iroh", Addr: "private-ticket"})
	fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindConnected, PeerId: id, Scheme: "yamux"})
	fx.ObservePeerEvent(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: id, Scheme: "iroh"})
	peers := fx.Snapshot().Peers
	require.Len(t, peers, 2)
	for _, p := range peers {
		require.Equal(t, id, p.PeerId)
		switch p.Kind {
		case pb.EventAccountRecovery_GlobalPeer:
			require.Zero(t, p.OpenConnections)
		case pb.EventAccountRecovery_LocalPeer:
			require.EqualValues(t, 1, p.OpenConnections)
		default:
			t.Fatal(p.Kind)
		}
	}
	for _, ev := range fx.sender.updates() {
		if pr := ev.GetPeerConnected(); pr != nil && pr.Kind == pb.EventAccountRecovery_GlobalPeer {
			require.Empty(t, pr.Addr)
		}
	}
}
func TestSiblingViewsStayUnconfirmed(t *testing.T) {
	fx := newFixture(t, pb.EventAccountRecovery_ColdRecovery)
	fx.ready(t)
	fx.OnAccountHeadSync(techSpaceId, "a", []string{"v1"})
	fx.OnAccountHeadSync(techSpaceId, "b", nil)
	fx.OnSpaceViewsInitial(nil)
	require.Nil(t, fx.finished(t))
	fx.OnSpaceViewInactive("s", "v1")
	fin := fx.finished(t)
	require.NotNil(t, fin)
	require.False(t, fin.ViewsConfirmed)
}
