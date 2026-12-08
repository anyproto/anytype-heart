package rpcstore

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"storj.io/drpc"
)

// fakeDevices is the own-device layer: the live iroh connections.
type fakeDevices struct{ live []peer.Peer }

func (f *fakeDevices) ConnectedDevices() []peer.Peer { return f.live }

type deviceFixture struct {
	*localFixture
	devices *fakeDevices
}

// newDeviceFixture is a store with a reachable node that answers "from-node"
// and no LAN peer. The block asked for is testCid("a"), whose content is "a".
func newDeviceFixture(t *testing.T) *deviceFixture {
	t.Helper()
	fx := &deviceFixture{localFixture: newLocalFixture(t), devices: &fakeDevices{}}
	fx.store.devices = fx.devices
	return fx
}

// device connects an own device that answers every block read with script.
func (fx *deviceFixture) device(id string, script blockScript) *fakePeer {
	p := newFakePeer(id, func(context.Context) (drpc.Conn, error) { return newPlainConn(script), nil })
	fx.devices.live = append(fx.devices.live, p)
	return p
}

func (fx *deviceFixture) read(state BackupState) ([]byte, error) {
	ctx := ContextWithBackupState(fx.ctx(), state)
	return fx.getLocalThenNode(ctx, testSpaceId, testCid("a"))
}

func acquiresOf(p *fakePeer) int {
	acquires, _ := p.stats()
	return acquires
}

var deviceBlock = []byte("a")

func notFound() blockScript { return fail(fileprotoerr.ErrCIDNotFound) }

func TestReadOrderWithDevices(t *testing.T) {
	for _, state := range []BackupState{BackedUp, BackupUnknown} {
		name := map[BackupState]string{BackedUp: "backed up", BackupUnknown: "unknown state"}[state]
		t.Run(name+": the node answers and no device is asked", func(t *testing.T) {
			// given
			fx := newDeviceFixture(t)
			device := fx.device("device", answer(deviceBlock))
			want := fx.nodeData

			// when
			got, err := fx.read(state)

			// then
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Zero(t, acquiresOf(device))
			assert.Equal(t, 1, fx.pool.nodeCalls())
		})
		t.Run(name+": a node that says not found is final", func(t *testing.T) {
			// given
			fx := newDeviceFixture(t)
			device := fx.device("device", answer(deviceBlock))
			fx.setNodeScript(notFound())

			// when
			_, err := fx.read(state)

			// then
			require.True(t, format.IsNotFound(err))
			assert.Zero(t, acquiresOf(device))
		})
		t.Run(name+": the devices are asked when no node can be reached", func(t *testing.T) {
			// given
			fx := newDeviceFixture(t)
			fx.pool.node = nil
			device := fx.device("device", answer(deviceBlock))
			want := deviceBlock

			// when
			got, err := fx.read(state)

			// then
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, 1, acquiresOf(device))
		})
		t.Run(name+": an unreachable node stays the answer when no device has the block", func(t *testing.T) {
			// given
			fx := newDeviceFixture(t)
			fx.pool.node = nil
			fx.device("device", notFound())

			// when
			_, err := fx.read(state)

			// then: the error of the read before devices existed
			require.ErrorContains(t, err, "get node peer")
			assert.True(t, isNodeUnreachable(err))
		})
	}
	t.Run("not backed up: a device is asked before the node", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		device := fx.device("device", answer(deviceBlock))
		want := deviceBlock

		// when
		got, err := fx.read(NotBackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, 1, acquiresOf(device))
		assert.Zero(t, fx.pool.nodeCalls())
	})
	t.Run("not backed up: the node is still asked last", func(t *testing.T) {
		// given: the status lags, the upload has finished
		fx := newDeviceFixture(t)
		first := fx.device("first", notFound())
		second := fx.device("second", notFound())
		want := fx.nodeData

		// when
		got, err := fx.read(NotBackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, 1, acquiresOf(first))
		assert.Equal(t, 1, acquiresOf(second))
		assert.Equal(t, 1, fx.pool.nodeCalls())
		fx.requireNotStruck(t, "first")
		fx.requireNotStruck(t, "second")
	})
	t.Run("not backed up: without a connected device the read is LAN, then node", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		want := fx.nodeData

		// when
		got, err := fx.read(NotBackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("a block that does not match its cid is refused and the device struck", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		fx.device("liar", answer([]byte("something else")))
		honest := fx.device("honest", answer(deviceBlock))
		want := deviceBlock

		// when
		got, err := fx.read(NotBackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, 1, acquiresOf(honest))
		fx.requireStruck(t, "liar", 1)
	})
	t.Run("a struck device is left out", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		liar := fx.device("liar", answer([]byte("something else")))
		_, err := fx.read(NotBackedUp)
		require.NoError(t, err, "the node answers")
		require.Equal(t, 1, acquiresOf(liar))

		// when
		_, err = fx.read(NotBackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, 1, acquiresOf(liar))
	})
	t.Run("the devices hinted for the space are asked first", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		other := fx.device("other", answer(deviceBlock))
		hinted := fx.device("hinted", answer(deviceBlock))
		fx.peerStore.devices = []string{"hinted"}

		// when
		_, err := fx.read(NotBackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, 1, acquiresOf(hinted))
		assert.Zero(t, acquiresOf(other))
	})
	t.Run("a device connection that fails moves on to the next", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		broken := newFakePeer("broken", func(context.Context) (drpc.Conn, error) { return nil, errors.New("stream refused") })
		fx.devices.live = append(fx.devices.live, broken)
		fx.device("working", answer(deviceBlock))
		want := deviceBlock

		// when
		got, err := fx.read(NotBackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		fx.requireStruck(t, "broken", 1)
	})
	t.Run("GetMany reads through the same order", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		fx.pool.node = nil
		fx.device("device", answer(deviceBlock))
		ctx := ContextWithBackupState(fx.ctx(), NotBackedUp)

		// when
		var got [][]byte
		for b := range fx.GetMany(ctx, []cid.Cid{testCid("a")}) {
			got = append(got, b.RawData())
		}

		// then
		assert.Equal(t, [][]byte{deviceBlock}, got)
	})
}

func TestBackupStateContext(t *testing.T) {
	for _, state := range []BackupState{BackupUnknown, BackedUp, NotBackedUp} {
		ctx := ContextWithBackupState(fileblockstore.CtxWithSpaceId(context.Background(), testSpaceId), state)
		assert.Equal(t, state, BackupStateFromContext(ctx))
	}
	assert.Equal(t, BackupUnknown, BackupStateFromContext(context.Background()))
}

// checkConn answers BlocksCheck with the cids it holds.
type checkConn struct {
	drpc.Conn
	holds  []cid.Cid
	fail   error
	closed chan struct{}
}

func (c *checkConn) Closed() <-chan struct{} { return c.closed }
func (c *checkConn) Close() error            { return nil }

func (c *checkConn) Invoke(_ context.Context, _ string, _ drpc.Encoding, in, out drpc.Message) error {
	if c.fail != nil {
		return c.fail
	}
	req := in.(*fileproto.BlocksCheckRequest)
	resp := out.(*fileproto.BlocksCheckResponse)
	for _, raw := range req.Cids {
		status := fileproto.AvailabilityStatus_NotExists
		for _, held := range c.holds {
			if string(held.Bytes()) == string(raw) {
				status = fileproto.AvailabilityStatus_Exists
			}
		}
		resp.BlocksAvailability = append(resp.BlocksAvailability, &fileproto.BlockAvailability{Cid: raw, Status: status})
	}
	return nil
}

func checkPeer(id string, conn *checkConn) *fakePeer {
	conn.closed = make(chan struct{})
	return newFakePeer(id, func(context.Context) (drpc.Conn, error) { return conn, nil })
}

func TestDevicesHaveBlocks(t *testing.T) {
	a, b, c := testCid("a"), testCid("b"), testCid("c")

	t.Run("the union of what the connected devices hold", func(t *testing.T) {
		// given: one device over iroh, one connected LAN peer, one LAN peer
		// that is not connected and must not be dialed
		pool := newFakePool(nil)
		lan := checkPeer("lan", &checkConn{holds: []cid.Cid{b}})
		pool.picks["lan"] = func(context.Context) (peer.Peer, error) { return lan, nil }
		s := &service{
			pool:      pool,
			peerStore: &fakePeerStore{local: []string{"lan", "away"}},
			devices:   &fakeDevices{live: []peer.Peer{checkPeer("device", &checkConn{holds: []cid.Cid{a}})}},
		}
		want := []cid.Cid{a, b}

		// when
		got, asked, err := s.DevicesHaveBlocks(context.Background(), testSpaceId, []cid.Cid{a, b, c})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, 2, asked)
		assert.Empty(t, pool.getCallsFor("away"), "nothing is dialed")
		assert.Empty(t, pool.getCallsFor("lan"))
	})
	t.Run("no connected device", func(t *testing.T) {
		// given
		s := &service{pool: newFakePool(nil), peerStore: &fakePeerStore{}, devices: &fakeDevices{}}

		// when
		got, asked, err := s.DevicesHaveBlocks(context.Background(), testSpaceId, []cid.Cid{a})

		// then
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Zero(t, asked)
	})
	t.Run("a device that fails is skipped", func(t *testing.T) {
		// given
		s := &service{
			pool:      newFakePool(nil),
			peerStore: &fakePeerStore{},
			devices: &fakeDevices{live: []peer.Peer{
				checkPeer("broken", &checkConn{fail: errors.New("closed")}),
				checkPeer("device", &checkConn{holds: []cid.Cid{a}}),
			}},
		}
		want := []cid.Cid{a}

		// when
		got, asked, err := s.DevicesHaveBlocks(context.Background(), testSpaceId, []cid.Cid{a})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, 1, asked)
	})
}
