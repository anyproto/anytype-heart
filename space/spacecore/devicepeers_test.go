package spacecore

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/clientspaceproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peer/mock_peer"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/pool/mock_pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/mock_storage"
)

// connectedDevice is a device's iroh connection as the device layer reports
// it: only its id and whether it is closed matter here.
type connectedDevice struct {
	peer.Peer
	id     string
	closed bool
}

func (c *connectedDevice) Id() string     { return c.id }
func (c *connectedDevice) IsClosed() bool { return c.closed }
func (c *connectedDevice) Context() context.Context {
	return peer.CtxWithPeerAddr(context.Background(), accountp2p.IrohPrefix+"ticket")
}

// connectDevice registers a device connection as DeviceConnected does,
// without starting a probe.
func connectDevice(s *service, id string) *connectedDevice {
	p := &connectedDevice{id: id}
	s.accountPeers.devicesMu.Lock()
	s.accountPeers.deviceConn[id] = p
	s.accountPeers.devicesMu.Unlock()
	return p
}

func TestDevicePeers(t *testing.T) {
	t.Run("a device is hinted for what it confirmed and for every space we lack", func(t *testing.T) {
		// given: s1 is on disk, s2 is known from a view only
		s, _, _ := newAccountPeersService(t, []string{"s1", "s2", "s3"}, []string{"s1", "s3"})
		dev := connectDevice(s, "dev")

		// when: the device confirmed s1, not s3
		s.publishDevicePeer(dev, []string{"s1"})

		// then
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s1"))
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s2"), "not held here: any device may be asked")
		assert.Empty(t, s.peerStore.DevicePeerIds("s3"), "held here, not confirmed there: no head sync against it")
		assert.Empty(t, s.peerStore.LocalPeerIds("s1"), "a device over iroh is no LAN peer")
	})
	t.Run("a space that becomes known is added to every connected device", func(t *testing.T) {
		// given
		s, views, _ := newAccountPeersService(t, nil, nil)
		s.publishDevicePeer(connectDevice(s, "dev"), nil)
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
		dev := connectDevice(s, "dev")
		s.publishDevicePeer(dev, nil)

		// when
		s.DeviceDisconnected(dev)
		views.ids = []string{"s1", "s2"}
		s.refreshProvenPeers()

		// then
		assert.Empty(t, s.peerStore.AllDevicePeers())
		assert.Empty(t, s.peerStore.DevicePeerIds("s2"))
	})
	t.Run("an old connection's disconnect keeps the hints of its replacement", func(t *testing.T) {
		// given: the device reconnected, and the replacement was probed
		// before the old connection's disconnect was delivered
		s, _, _ := newAccountPeersService(t, []string{"s1"}, []string{"s1"})
		old := connectDevice(s, "dev")
		s.publishDevicePeer(old, []string{"s1"})
		replacement := connectDevice(s, "dev")
		s.publishDevicePeer(replacement, []string{"s1"})

		// when
		s.DeviceDisconnected(old)

		// then
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s1"))

		// and the replacement's own disconnect does remove them
		s.DeviceDisconnected(replacement)
		assert.Empty(t, s.peerStore.DevicePeerIds("s1"))
	})
	t.Run("a probe that finishes after the disconnect restores nothing", func(t *testing.T) {
		// given
		s, _, _ := newAccountPeersService(t, []string{"s1"}, []string{"s1"})
		dev := connectDevice(s, "dev")
		s.DeviceDisconnected(dev)

		// when: the probe of the closed connection publishes late
		s.publishDevicePeer(dev, []string{"s1"})

		// then
		assert.Empty(t, s.peerStore.AllDevicePeers())
	})
	t.Run("a probe of a replaced connection does not overwrite the replacement", func(t *testing.T) {
		// given
		s, _, _ := newAccountPeersService(t, []string{"s1", "s2"}, []string{"s1", "s2"})
		old := connectDevice(s, "dev")
		replacement := connectDevice(s, "dev")
		s.publishDevicePeer(replacement, []string{"s1", "s2"})

		// when
		s.publishDevicePeer(old, []string{"s1"})

		// then
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s2"))
	})
}

func TestExchangeOverIroh(t *testing.T) {
	irohCtx := peer.CtxWithPeerAddr(peer.CtxWithPeerId(context.Background(), "dev"), accountp2p.IrohPrefix+"ticket")

	t.Run("addresses advertised over iroh are not installed", func(t *testing.T) {
		// given
		f := newLocalAddrsFixture(t)
		book := accountp2p.NewAddrBookWith(f.peers)
		f.addrBook = book
		store := f.spaceStorageProvider.(*mock_storage.MockClientStorage)
		store.EXPECT().AllSpaceIds().Return(nil, nil).Maybe()
		handler := &rpcHandler{f.service}

		// when: a device asks over iroh and names an arbitrary host
		_, err := handler.SpaceExchange(irohCtx, &clientspaceproto.SpaceExchangeRequest{
			LocalServer: &clientspaceproto.LocalServer{Ips: []string{"203.0.113.7"}, Port: 4006},
		})

		// then
		require.NoError(t, err)
		assert.Empty(t, f.installed("dev"))
		assert.False(t, book.HasLAN("dev"))
		assert.Empty(t, f.peerStore.AllLocalPeers())
	})
	t.Run("a device asking about a changed space list is probed back, an unchanged one is not", func(t *testing.T) {
		// given
		s, _, _ := newAccountPeersService(t, nil, nil)
		s.devices = noDevices{}
		s.componentCtx = context.Background()
		// closed, so the probe that is started returns at once
		connectDevice(s, "dev").closed = true
		asked := func() []string {
			s.accountPeers.devicesMu.Lock()
			defer s.accountPeers.devicesMu.Unlock()
			return s.accountPeers.deviceAsked["dev"]
		}

		// when / then
		s.deviceAsked("dev", []string{"s1"})
		assert.Equal(t, []string{"s1"}, asked())
		s.deviceAsked("dev", []string{"s2", "s1"})
		assert.Equal(t, []string{"s1", "s2"}, asked())
		s.deviceAsked("stranger", []string{"s1"})
		s.accountPeers.devicesMu.Lock()
		_, recorded := s.accountPeers.deviceAsked["stranger"]
		s.accountPeers.devicesMu.Unlock()
		assert.False(t, recorded, "nothing is kept for a peer that is not a connected device")
	})
}

type noDevices struct{}

func (noDevices) ConnectedDevices() []peer.Peer            { return nil }
func (noDevices) ConnectedDevice(string) (peer.Peer, bool) { return nil, false }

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

// closablePeer is a device connection a test can close.
type closablePeer struct {
	peer.Peer
	id     string
	closed chan struct{}
}

func newClosablePeer(id string) *closablePeer {
	return &closablePeer{id: id, closed: make(chan struct{})}
}

func (c *closablePeer) Id() string                 { return c.id }
func (c *closablePeer) CloseChan() <-chan struct{} { return c.closed }
func (c *closablePeer) IsClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func TestDeviceProbes(t *testing.T) {
	shortRetry := func(t *testing.T) {
		retryMin, retryMax := deviceProbeRetryMin, deviceProbeRetryMax
		deviceProbeRetryMin, deviceProbeRetryMax = time.Millisecond, 2*time.Millisecond
		t.Cleanup(func() { deviceProbeRetryMin, deviceProbeRetryMax = retryMin, retryMax })
	}

	t.Run("a probe that failed is repeated until the device answers", func(t *testing.T) {
		// given: the device's reply times out once
		shortRetry(t)
		s, _, _ := newAccountPeersService(t, []string{"s1"}, []string{"s1"})
		s.devices = noDevices{}
		s.componentCtx = context.Background()
		dev := newClosablePeer("dev")
		t.Cleanup(func() { close(dev.closed) })
		answered := make(chan struct{})
		calls := 0
		s.probeDeviceExchange = func(context.Context, peer.Peer, []string) ([]string, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("timed out")
			}
			defer close(answered)
			return []string{"s1"}, nil
		}

		// when: the device asked about a changed list, and is probed back
		s.DeviceConnected(dev)

		// then
		select {
		case <-answered:
		case <-time.After(5 * time.Second):
			t.Fatal("the failed probe was not repeated")
		}
		require.Eventually(t, func() bool { return len(s.peerStore.DevicePeerIds("s1")) == 1 }, 5*time.Second, time.Millisecond)
	})
	t.Run("probes of one connection never overlap, and requests during one make one more", func(t *testing.T) {
		// given: the first probe is in flight
		s, _, _ := newAccountPeersService(t, []string{"s1"}, []string{"s1"})
		s.devices = noDevices{}
		s.componentCtx = context.Background()
		dev := newClosablePeer("dev")
		t.Cleanup(func() { close(dev.closed) })
		started := make(chan int, 8)
		release := make(chan struct{})
		var mu sync.Mutex
		running, maxRunning, calls := 0, 0, 0
		s.probeDeviceExchange = func(context.Context, peer.Peer, []string) ([]string, error) {
			mu.Lock()
			calls++
			call := calls
			running++
			maxRunning = max(maxRunning, running)
			mu.Unlock()
			started <- call
			<-release
			mu.Lock()
			running--
			mu.Unlock()
			// the older answer names less than the newer one
			if call == 1 {
				return nil, nil
			}
			return []string{"s1"}, nil
		}
		s.DeviceConnected(dev)
		require.Equal(t, 1, <-started)

		// when: the device asks three more times while it runs
		s.deviceAsked("dev", []string{"s1"})
		s.deviceAsked("dev", []string{"s1", "s2"})
		s.deviceAsked("dev", []string{"s2"})
		release <- struct{}{}

		// then: one more probe, after the first, and its answer stands
		require.Equal(t, 2, <-started)
		release <- struct{}{}
		require.Eventually(t, func() bool {
			s.accountPeers.devicesMu.Lock()
			defer s.accountPeers.devicesMu.Unlock()
			return len(s.accountPeers.deviceProbes) == 0
		}, 5*time.Second, time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 2, calls)
		assert.Equal(t, 1, maxRunning)
		assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s1"))
	})
}

func TestDeviceIsNotHintedForASpacePulledDuringItsProbe(t *testing.T) {
	// given: this device lacks s2 when the probe's answer comes in, so the
	// device is a candidate to pull it from
	s, views, _ := newAccountPeersService(t, []string{"s1", "s2"}, []string{"s1"})
	dev := connectDevice(s, "dev")
	once := false
	s.beforeDevicePublish = func() {
		if once {
			return
		}
		once = true
		// s2 arrives from another source before the answer is published
		views.ids = []string{"s1"}
		s.refreshProvenPeers()
	}

	// when: the device confirmed s1 only
	s.publishDevicePeer(dev, []string{"s1"})

	// then
	assert.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s1"))
	assert.Empty(t, s.peerStore.DevicePeerIds("s2"), "it never confirmed s2: head sync must not make it pull the space")
}

// recordingDevices is the device layer with a fixed set of connections.
type recordingDevices struct{ live []peer.Peer }

func (r recordingDevices) ConnectedDevices() []peer.Peer { return r.live }
func (r recordingDevices) ConnectedDevice(id string) (peer.Peer, bool) {
	for _, p := range r.live {
		if p.Id() == id {
			return p, true
		}
	}
	return nil, false
}

func TestHintsBelongToTheirConnection(t *testing.T) {
	// given: the device confirmed s1 over its first connection
	s, _, _ := newAccountPeersService(t, []string{"s1"}, []string{"s1"})
	s.devices = noDevices{}
	s.componentCtx = context.Background()
	first := connectDevice(s, "dev")
	s.publishDevicePeer(first, []string{"s1"})
	require.Equal(t, []string{"dev"}, s.peerStore.DevicePeerIds("s1"))
	// the probe of the replacement has not answered yet
	probing := make(chan struct{})
	release := make(chan struct{})
	s.probeDeviceExchange = func(context.Context, peer.Peer, []string) ([]string, error) {
		close(probing)
		<-release
		return nil, nil
	}
	replacement := newClosablePeer("dev")
	t.Cleanup(func() { close(release); close(replacement.closed) })

	// when: the replacement is reported before the old connection's close,
	// as the connector reports them
	s.DeviceConnected(replacement)
	<-probing

	// then: the new connection is hinted for nothing it did not confirm
	assert.Empty(t, s.peerStore.DevicePeerIds("s1"), "the old connection's hints were kept for the new one")

	// and the late close of the old connection changes nothing
	s.DeviceDisconnected(first)
	s.accountPeers.devicesMu.Lock()
	current := s.accountPeers.deviceConn["dev"]
	s.accountPeers.devicesMu.Unlock()
	assert.Same(t, peer.Peer(replacement), current)
}

func TestConnectedDevicesAreProbedAgainPeriodically(t *testing.T) {
	// given: a connected device whose first probe answered without s1, and
	// nothing that would ask for another probe: no connection event, no
	// change of the space list
	s, _, _ := newAccountPeersService(t, []string{"s1"}, []string{"s1"})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.componentCtx = ctx
	dev := newClosablePeer("dev")
	t.Cleanup(func() { close(dev.closed) })
	s.devices = recordingDevices{live: []peer.Peer{dev}}
	s.accountPeers.devicesMu.Lock()
	s.accountPeers.deviceConn["dev"] = dev
	s.accountPeers.devicesMu.Unlock()
	probed := make(chan struct{}, 4)
	s.probeDeviceExchange = func(context.Context, peer.Peer, []string) ([]string, error) {
		probed <- struct{}{}
		// the device has restored the Space meanwhile
		return []string{"s1"}, nil
	}
	tick := make(chan time.Time)
	go s.reprobeDevicesLoop(tick)

	// when: the period is over
	tick <- time.Now()

	// then
	select {
	case <-probed:
	case <-time.After(5 * time.Second):
		t.Fatal("the device was not probed again")
	}
	require.Eventually(t, func() bool { return len(s.peerStore.DevicePeerIds("s1")) == 1 }, 5*time.Second, time.Millisecond)
}
