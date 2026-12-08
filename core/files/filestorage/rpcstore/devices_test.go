package rpcstore

import (
	"context"
	"errors"
	"io"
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
	// extra is answered as held although nobody asked
	extra  []cid.Cid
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
	for _, c := range c.extra {
		resp.BlocksAvailability = append(resp.BlocksAvailability, &fileproto.BlockAvailability{Cid: c.Bytes(), Status: fileproto.AvailabilityStatus_Exists})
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
			proven:    provenSet{"lan": true, "away": true},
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

// overIroh is a pooled connection that runs over iroh.
type overIroh struct{ *fakePeer }

func (p overIroh) Context() context.Context {
	return peer.CtxWithPeerAddr(context.Background(), irohPrefix+"ticket")
}

func TestStaleLANEntryOverIrohIsNotReadAsLAN(t *testing.T) {
	// A device's LAN connection closed and it came back over iroh before the
	// peer store dropped its LAN entry. The read must not take its bytes
	// through the LAN step, which comes before the node and checks nothing.
	wrong := []byte("not the block")

	t.Run("a backed-up file is read from the node", func(t *testing.T) {
		// given
		fx := newDeviceFixture(t)
		fx.peerStore.local = []string{"device"}
		device := newFakePeer("device", func(context.Context) (drpc.Conn, error) { return newPlainConn(answer(wrong)), nil })
		fx.pool.gets["device"] = func(context.Context) (peer.Peer, error) { return overIroh{device}, nil }
		want := fx.nodeData

		// when
		got, err := fx.read(BackedUp)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Zero(t, acquiresOf(device), "the device was read through the LAN step")
		fx.requireNotStruck(t, "device")
	})
	t.Run("bytes that do not match the cid never come back, on Get or GetMany", func(t *testing.T) {
		// given: no node; the device is connected over iroh and lies
		fx := newDeviceFixture(t)
		fx.pool.node = nil
		fx.peerStore.local = []string{"device"}
		device := newFakePeer("device", func(context.Context) (drpc.Conn, error) { return newPlainConn(answer(wrong)), nil })
		fx.pool.gets["device"] = func(context.Context) (peer.Peer, error) { return overIroh{device}, nil }
		fx.devices.live = []peer.Peer{overIroh{device}}

		// when
		_, getErr := fx.Get(fx.ctx(), testCid("a"))
		var many [][]byte
		for b := range fx.GetMany(fx.ctx(), []cid.Cid{testCid("a")}) {
			many = append(many, b.RawData())
		}

		// then
		require.Error(t, getErr)
		assert.Empty(t, many)
	})
}

func TestNodeUnreachable(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"no node could be connected":                            {nodeUnreachableError{errors.New("dial")}, true},
		"the connection closed during the sub-connection setup": {io.EOF, true},
		"the node answered not found":                           {format.ErrNotFound{Cid: testCid("a")}, false},
		"the node answered another error":                       {errors.New("limit exceeded"), false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, isNodeUnreachable(tc.err))
		})
	}
}

// provenSet is the LAN peers that proved the account.
type provenSet map[string]bool

func (p provenSet) IsProvenAccountPeer(peerId string) bool { return p[peerId] }

func TestBlocksCheckGoesToOwnDevicesOnly(t *testing.T) {
	a, b := testCid("a"), testCid("b")

	t.Run("a LAN peer that did not prove the account is not asked", func(t *testing.T) {
		// given: a member of a shared space on the LAN holds the file
		pool := newFakePool(nil)
		foreignConn := &checkConn{holds: []cid.Cid{a}}
		foreign := checkPeer("foreign", foreignConn)
		pool.picks["foreign"] = func(context.Context) (peer.Peer, error) { return foreign, nil }
		own := checkPeer("own", &checkConn{holds: []cid.Cid{b}})
		pool.picks["own"] = func(context.Context) (peer.Peer, error) { return own, nil }
		s := &service{
			pool:      pool,
			peerStore: &fakePeerStore{local: []string{"foreign", "own"}},
			proven:    provenSet{"own": true},
		}
		want := []cid.Cid{b}

		// when
		got, asked, err := s.DevicesHaveBlocks(context.Background(), testSpaceId, []cid.Cid{a, b})

		// then: its answer makes nothing eligible, and it never saw the roots
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, 1, asked)
		assert.Zero(t, acquiresOf(foreign))
	})
	t.Run("an answer about blocks that were not asked about is not kept", func(t *testing.T) {
		// given
		s := &service{
			pool:      newFakePool(nil),
			peerStore: &fakePeerStore{},
			devices:   &fakeDevices{live: []peer.Peer{checkPeer("device", &checkConn{holds: []cid.Cid{a}, extra: []cid.Cid{b}})}},
		}

		// when
		got, _, err := s.DevicesHaveBlocks(context.Background(), testSpaceId, []cid.Cid{a})

		// then
		require.Error(t, err, "more answers than questions")
		assert.Empty(t, got)
	})
}
