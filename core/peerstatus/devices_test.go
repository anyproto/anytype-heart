package peerstatus

import (
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
)

// fakeDevices is the own devices with a live iroh connection.
type fakeDevices struct {
	mu        sync.Mutex
	connected map[string]bool
}

func (f *fakeDevices) ConnectedDevice(peerId string) (peer.Peer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, f.connected[peerId]
}

// sentUpdates collects the status events of one space.
type sentUpdates struct {
	mu      sync.Mutex
	updates []*pb.EventP2PStatusUpdate
}

func (s *sentUpdates) last() *pb.EventP2PStatusUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.updates) == 0 {
		return nil
	}
	return s.updates[len(s.updates)-1]
}

func newDeviceFixture(t *testing.T, connected ...string) (*fixture, *sentUpdates) {
	t.Helper()
	f := newFixture(t, "spaceId", pb.EventP2PStatus_NotConnected, 0)
	devices := &fakeDevices{connected: map[string]bool{}}
	for _, id := range connected {
		devices.connected[id] = true
	}
	f.devices = devices
	f.peerStore.AddDeviceObserver(f.onPeerUpdated)
	sent := &sentUpdates{}
	f.sender.ExpectedCalls = nil
	f.sender.EXPECT().Broadcast(mock.Anything).Run(func(ev *pb.Event) {
		sent.mu.Lock()
		defer sent.mu.Unlock()
		for _, msg := range ev.Messages {
			if update := msg.GetP2PStatusUpdate(); update != nil {
				sent.updates = append(sent.updates, update)
			}
		}
	}).Maybe()
	t.Cleanup(func() { _ = f.Close(nil) })
	return f, sent
}

func waitForUpdate(t *testing.T, sent *sentUpdates, want *pb.EventP2PStatusUpdate) {
	t.Helper()
	require.Eventually(t, func() bool {
		got := sent.last()
		return got != nil && got.String() == want.String()
	}, 5*time.Second, 10*time.Millisecond, "last update: %v", sent.last())
}

func TestP2pStatus_OwnDevicesOverIroh(t *testing.T) {
	t.Run("a device over iroh alone makes the space Connected", func(t *testing.T) {
		// given: LAN discovery is not possible at all
		f, sent := newDeviceFixture(t, "device")
		f.setNotPossibleStatus(localdiscovery.DiscoveryNoInterfaces)
		want := &pb.EventP2PStatusUpdate{
			SpaceId:        "spaceId",
			Status:         pb.EventP2PStatus_Connected,
			DevicesCounter: 1,
			IrohPeerIds:    []string{"device"},
		}

		// when
		f.store.UpdateDevicePeer("device", []string{"spaceId"})

		// then
		waitForUpdate(t, sent, want)
	})
	t.Run("the counter is the LAN peers plus the devices over iroh", func(t *testing.T) {
		// given
		f, sent := newDeviceFixture(t, "device")
		want := &pb.EventP2PStatusUpdate{
			SpaceId:               "spaceId",
			Status:                pb.EventP2PStatus_Connected,
			DevicesCounter:        2,
			LocalDiscoveryPeerIds: []string{"lan"},
			IrohPeerIds:           []string{"device"},
		}

		// when
		f.store.UpdateLocalPeer("lan", []string{"spaceId"})
		f.store.UpdateDevicePeer("device", []string{"spaceId"})

		// then
		waitForUpdate(t, sent, want)
	})
	t.Run("a device named by both lists is counted once, as a LAN peer", func(t *testing.T) {
		// given
		f, sent := newDeviceFixture(t, "device")
		want := &pb.EventP2PStatusUpdate{
			SpaceId:               "spaceId",
			Status:                pb.EventP2PStatus_Connected,
			DevicesCounter:        1,
			LocalDiscoveryPeerIds: []string{"device"},
		}

		// when
		f.store.UpdateDevicePeer("device", []string{"spaceId"})
		f.store.UpdateLocalPeer("device", []string{"spaceId"})

		// then
		waitForUpdate(t, sent, want)
	})
	t.Run("a hinted device without a connection is not counted, and leaves when removed", func(t *testing.T) {
		// given
		f, sent := newDeviceFixture(t, "device")
		f.store.UpdateDevicePeer("away", []string{"spaceId"})
		f.store.UpdateDevicePeer("device", []string{"spaceId"})
		waitForUpdate(t, sent, &pb.EventP2PStatusUpdate{
			SpaceId:        "spaceId",
			Status:         pb.EventP2PStatus_Connected,
			DevicesCounter: 1,
			IrohPeerIds:    []string{"device"},
		})
		want := &pb.EventP2PStatusUpdate{SpaceId: "spaceId", Status: pb.EventP2PStatus_NotConnected}

		// when
		f.store.RemoveDevicePeer("device")

		// then
		waitForUpdate(t, sent, want)
	})
}
