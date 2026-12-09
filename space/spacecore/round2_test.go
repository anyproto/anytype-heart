package spacecore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/pool/mock_pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
)

func TestEachExchangeTracksItsOwnConnection(t *testing.T) {
	// given: an own device on the LAN; two exchanges with it overlap. The
	// first runs on connection A and proves the account; the second starts
	// on connection B while the first is still waiting for its answer, and
	// fails
	const lanAddr = "yamux://192.168.1.63:4006"
	own := localdiscovery.OwnAddresses{Port: 4006}
	discovered := localdiscovery.DiscoveredPeer{PeerId: "mac", Addrs: []string{"192.168.1.63:4006"}}
	f := newLocalAddrsFixture(t)
	rec := newRecordedLAN()
	f.rec = rec
	tech := f.techSpaceExchangeInfo().id
	connA, connB := newPooledConn("mac", lanAddr), newPooledConn("mac", lanAddr)
	unary := mock_pool.NewMockPool(gomock.NewController(t))
	gomock.InOrder(
		unary.EXPECT().Get(gomock.Any(), "mac").Return(connA, nil),
		unary.EXPECT().Get(gomock.Any(), "mac").Return(connB, nil),
	)
	f.poolManager = fakePools{unary: unary}
	onA, releaseA := make(chan struct{}), make(chan struct{})
	first := true
	f.exchangeFn = func(ctx context.Context, peerId string, _ *localdiscovery.OwnAddresses) ([]string, bool, error) {
		isA := first
		first = false
		if _, err := f.lanPeer(ctx, peerId); err != nil {
			return nil, false, err
		}
		if !isA {
			return nil, false, errors.New("timeout")
		}
		close(onA)
		<-releaseA
		return []string{tech}, true, nil
	}
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		f.PeerDiscovered(context.Background(), discovered, own)
	}()
	<-onA

	// when: the second fails, then the first proves the account
	f.PeerDiscovered(context.Background(), discovered, own)
	close(releaseA)
	select {
	case <-doneA:
	case <-time.After(5 * time.Second):
		t.Fatal("the first exchange did not end")
	}

	// then: A is the connection that is tracked, so its close is reported
	// while B is still open
	require.Equal(t, []string{"proof:mac:true", "conn:mac:1:true"}, rec.got())
	require.NoError(t, connA.Close())
	rec.await(t, "conn:mac:1:false")
	assert.Equal(t, []string{"proof:mac:true", "conn:mac:1:true", "conn:mac:1:false"}, rec.got())
	_ = connB.Close()
}
