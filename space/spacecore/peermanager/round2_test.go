package peermanager

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// inactiveStats is a collector that analytics consent keeps from counting.
type inactiveStats struct{ recordedStats }

func (*inactiveStats) Recording() bool { return false }

func TestNothingIsKeptForTheStatisticsWhileNobodyCounts(t *testing.T) {
	for name, rec := range map[string]p2pobs.Recorder{"no collector": nil, "the no-op": p2pobs.Nop{}, "a collector that is inactive": &inactiveStats{}} {
		t.Run(name+": the route of an opened Space", func(t *testing.T) {
			// given
			f := newDeviceFixture(t)
			f.cm.p.rec = rec
			f.cm.covered = true

			// when: a node and a LAN peer are served
			f.cm.setNodePeer(newTestPeer("node"))
			f.cm.setLocalPeers([]peer.Peer{newTestPeer("lan")})

			// then: no connection is kept for the route
			f.cm.Lock()
			defer f.cm.Unlock()
			assert.Empty(t, f.cm.watchedConn)
			assert.Empty(t, f.cm.routeWatched)
		})
		t.Run(name+": a head-sync round", func(t *testing.T) {
			// given
			device := &connPeer{testPeer: newTestPeer("device"), conn: headSyncConn{}}
			counted := &countedPeer{Peer: device, spaceId: deviceSpace, stats: accountp2p.NewHeadSyncStats(), rec: rec}
			request := &spacesyncproto.HeadSyncRequest{SpaceId: deviceSpace}
			response := &spacesyncproto.HeadSyncResponse{}

			// when
			conn, err := counted.AcquireDrpcConn(context.Background())
			require.NoError(t, err)
			require.NoError(t, conn.Invoke(context.Background(), headSyncRPC, nil, request, response))
			counted.ObserveTreesSynced(2)
			got := *conn.(*countedConn)
			counted.ReleaseDrpcConn(context.Background(), conn)

			// then: the request is counted for the debug statistics, and
			// nothing that only the round's result needs
			assert.Equal(t, 1, got.rpcs)
			assert.Zero(t, got.okBytes)
			assert.Zero(t, got.answered)
			assert.False(t, counted.acquired)
			assert.False(t, counted.compared)
			assert.Zero(t, counted.trees)
		})
	}
}
