package spacecore

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peer/mock_peer"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/pool/mock_pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
)

func TestDevicePeers(t *testing.T) {
	t.Run("a device is hinted for what it confirmed and for every space we lack", func(t *testing.T) {
		// given: s1 is on disk, s2 is known from a view only
		s, _, _ := newAccountPeersService(t, []string{"s1", "s2", "s3"}, []string{"s1", "s3"})

		// when: the device confirmed s1, not s3
		s.publishDevicePeer("dev", []string{"s1"})

		// then
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s1"))
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s2"), "not held here: any device may be asked")
		assert.Empty(t, s.peerStore.DevicePeerIds("s3"), "held here, not confirmed there: no head sync against it")
		assert.Empty(t, s.peerStore.LocalPeerIds("s1"), "a device over iroh is no LAN peer")
	})
	t.Run("a space that becomes known is added to every connected device", func(t *testing.T) {
		// given
		s, views, _ := newAccountPeersService(t, nil, nil)
		s.publishDevicePeer("dev", nil)
		require.Empty(t, s.peerStore.DevicePeerIds("s1"))

		// when
		views.ids = []string{"s1"}
		s.refreshProvenPeers()

		// then
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s1"))
	})
	t.Run("a disconnected device leaves the list and is not refreshed back", func(t *testing.T) {
		// given
		s, views, _ := newAccountPeersService(t, []string{"s1"}, nil)
		s.publishDevicePeer("dev", nil)

		// when
		s.DeviceDisconnected("dev")
		views.ids = []string{"s1", "s2"}
		s.refreshProvenPeers()

		// then
		assert.Empty(t, s.peerStore.AllDevicePeers())
		assert.Empty(t, s.peerStore.DevicePeerIds("s2"))
	})
}

// dialingPeerService records LAN addresses and serves direct dials.
type dialingPeerService struct {
	recordingPeerService
	dial   func(ctx context.Context, peerId string) (peer.Peer, error)
	dialed []string
}

func (d *dialingPeerService) Dial(ctx context.Context, peerId string) (peer.Peer, error) {
	d.dialed = append(d.dialed, peerId)
	return d.dial(ctx, peerId)
}

var _ peerservice.PeerService = (*dialingPeerService)(nil)

func connectedPeer(ctrl *gomock.Controller, addr string) *mock_peer.MockPeer {
	pr := mock_peer.NewMockPeer(ctrl)
	pr.EXPECT().Context().Return(peer.CtxWithPeerAddr(context.Background(), addr)).AnyTimes()
	return pr
}

func TestLanPeer(t *testing.T) {
	const lanAddr, irohAddr = "yamux://192.168.1.63:4006", accountp2p.IrohPrefix + "ticket"

	t.Run("a pooled LAN connection is used as it is", func(t *testing.T) {
		// given
		ctrl := gomock.NewController(t)
		unary := mock_pool.NewMockPool(ctrl)
		pooled := connectedPeer(ctrl, lanAddr)
		unary.EXPECT().Get(gomock.Any(), "mac").Return(pooled, nil)
		ps := &dialingPeerService{}
		s := &service{peerService: ps, poolManager: fakePools{unary: unary}}

		// when
		got, err := s.lanPeer(context.Background(), "mac")

		// then
		require.NoError(t, err)
		assert.Same(t, peer.Peer(pooled), got)
		assert.Empty(t, ps.dialed)
	})
	t.Run("a pooled iroh connection is replaced only by a LAN connection that came up", func(t *testing.T) {
		// given
		ctrl := gomock.NewController(t)
		unary := mock_pool.NewMockPool(ctrl)
		unary.EXPECT().Get(gomock.Any(), "mac").Return(connectedPeer(ctrl, irohAddr), nil)
		lan := connectedPeer(ctrl, lanAddr)
		unary.EXPECT().AddPeer(gomock.Any(), lan).Return(nil)
		ps := &dialingPeerService{dial: func(context.Context, string) (peer.Peer, error) { return lan, nil }}
		s := &service{peerService: ps, poolManager: fakePools{unary: unary}}

		// when
		got, err := s.lanPeer(context.Background(), "mac")

		// then
		require.NoError(t, err)
		assert.Same(t, peer.Peer(lan), got)
		assert.Equal(t, []string{"mac"}, ps.dialed)
	})
	t.Run("a LAN that cannot connect leaves the iroh connection in the pool", func(t *testing.T) {
		// given: no AddPeer is expected, so nothing replaces the connection
		ctrl := gomock.NewController(t)
		unary := mock_pool.NewMockPool(ctrl)
		unary.EXPECT().Get(gomock.Any(), "mac").Return(connectedPeer(ctrl, irohAddr), nil)
		unreachable := errors.New("no route to host")
		ps := &dialingPeerService{dial: func(context.Context, string) (peer.Peer, error) { return nil, unreachable }}
		s := &service{peerService: ps, poolManager: fakePools{unary: unary}}

		// when
		_, err := s.lanPeer(context.Background(), "mac")

		// then
		require.ErrorIs(t, err, unreachable)
	})
}

func TestLANPresenceInAddrBook(t *testing.T) {
	own := localdiscovery.OwnAddresses{Port: 4006}
	discovered := localdiscovery.DiscoveredPeer{PeerId: "mac", Addrs: []string{"192.168.1.63:4006"}}
	want := []string{"yamux://192.168.1.63:4006"}

	newBookFixture := func(t *testing.T) (*localAddrsFixture, *accountp2p.AddrBook) {
		f := newLocalAddrsFixture(t)
		book := accountp2p.NewAddrBookWith(f.peers)
		f.addrBook = book
		f.peerStore.AddObserver(func(peerId string, _, _ []string, removed bool) {
			if removed {
				f.setLANActive(peerId, false)
			}
		})
		return f, book
	}

	t.Run("the LAN list is installed and active before the exchange dials", func(t *testing.T) {
		// given
		f, book := newBookFixture(t)
		var activeAtExchange bool
		var installedAtExchange []string
		f.exchangeFn = func(context.Context, string, *localdiscovery.OwnAddresses) ([]string, bool, error) {
			activeAtExchange = book.HasLAN("mac")
			installedAtExchange = f.installed("mac")
			return []string{"s1"}, true, nil
		}

		// when
		f.PeerDiscovered(context.Background(), discovered, own)

		// then
		assert.True(t, activeAtExchange)
		assert.Equal(t, want, installedAtExchange)
		assert.True(t, book.HasLAN("mac"))
	})
	t.Run("a peer never reached over the LAN is not kept on it", func(t *testing.T) {
		// given
		f, book := newBookFixture(t)
		f.exchangeFn = func(context.Context, string, *localdiscovery.OwnAddresses) ([]string, bool, error) {
			return nil, false, errors.New("unreachable")
		}

		// when
		f.PeerDiscovered(context.Background(), discovered, own)

		// then
		assert.False(t, book.HasLAN("mac"))
		assert.Equal(t, want, f.installed("mac"), "without a ticket the list stays installed, as before")
	})
	t.Run("a failed exchange with a peer already in the store changes nothing", func(t *testing.T) {
		// given
		f, book := newBookFixture(t)
		f.exchangeFn = func(context.Context, string, *localdiscovery.OwnAddresses) ([]string, bool, error) {
			return []string{"s1"}, true, nil
		}
		f.PeerDiscovered(context.Background(), discovered, own)
		f.exchangeFn = func(context.Context, string, *localdiscovery.OwnAddresses) ([]string, bool, error) {
			return nil, false, errors.New("timeout")
		}

		// when
		f.PeerDiscovered(context.Background(), discovered, own)

		// then
		assert.True(t, book.HasLAN("mac"))
	})
	t.Run("the peer store dropping the peer ends its LAN presence", func(t *testing.T) {
		// given
		f, book := newBookFixture(t)
		f.exchangeFn = func(context.Context, string, *localdiscovery.OwnAddresses) ([]string, bool, error) {
			return []string{"s1"}, true, nil
		}
		f.PeerDiscovered(context.Background(), discovered, own)
		require.True(t, book.HasLAN("mac"))

		// when
		f.peerStore.RemoveLocalPeer("mac")

		// then
		assert.False(t, book.HasLAN("mac"))
	})
	t.Run("an inbound exchange makes the peer present", func(t *testing.T) {
		// given
		f, book := newBookFixture(t)

		// when
		f.inbound("mac", "yamux://192.168.1.63:51234", "192.168.1.63")

		// then
		assert.True(t, book.HasLAN("mac"))
		assert.Equal(t, want, f.installed("mac"))
	})
}
