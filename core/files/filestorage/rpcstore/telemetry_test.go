package rpcstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/errs"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

var fileResultNames = [p2pobs.NumFileResults]string{
	"lan", "node", "device_not_backed_up", "device_after_node_unreachable",
	"failed_after_node_unreachable", "failed_other", "canceled",
}

var deviceErrorNames = [p2pobs.NumDeviceReadErrors]string{"not_found", "timeout", "cid_mismatch", "other"}

// recordedReads writes down how every block read ended.
type recordedReads struct {
	p2pobs.Nop
	mu    sync.Mutex
	lines []string
}

func (r *recordedReads) FileRead(result p2pobs.FileResult, backup p2pobs.BackupClass, bytes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf("read:%s:backed_up=%v:bytes=%d", fileResultNames[result], backup == p2pobs.BackupBackedUp, bytes))
}

func (r *recordedReads) DeviceReadFailed(e p2pobs.DeviceReadError) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, "device:"+deviceErrorNames[e])
}

func (r *recordedReads) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.lines...)
}

func recordingDeviceFixture(t *testing.T, localIds ...string) (*deviceFixture, *recordedReads) {
	t.Helper()
	fx := &deviceFixture{localFixture: newLocalFixture(t, localIds...), devices: &fakeDevices{}}
	fx.store.devices = fx.devices
	rec := &recordedReads{}
	fx.store.rec = rec
	return fx, rec
}

func TestEveryBlockReadHasOneResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state BackupState
		given func(fx *deviceFixture)
		want  []string
	}{
		{
			name: "a LAN peer serves it", state: BackedUp,
			given: func(fx *deviceFixture) {},
			want:  []string{"read:lan:backed_up=true:bytes=8"},
		},
		{
			name: "the node serves it", state: BackedUp,
			given: func(fx *deviceFixture) { fx.peerStore.local = nil },
			want:  []string{"read:node:backed_up=true:bytes=9"},
		},
		{
			name: "not backed up: a device serves it before the node is asked", state: NotBackedUp,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.device("device", answer(deviceBlock))
			},
			want: []string{"read:device_not_backed_up:backed_up=false:bytes=1"},
		},
		{
			name: "backed up: the node cannot be reached and a device has the block", state: BackedUp,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.pool.node = nil
				fx.device("device", answer(deviceBlock))
			},
			want: []string{"read:device_after_node_unreachable:backed_up=true:bytes=1"},
		},
		{
			name: "unknown state: the node cannot be reached and a device has the block", state: BackupUnknown,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.pool.node = nil
				fx.device("device", answer(deviceBlock))
			},
			want: []string{"read:device_after_node_unreachable:backed_up=false:bytes=1"},
		},
		{
			name: "the node cannot be reached and the device does not have it", state: BackedUp,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.pool.node = nil
				fx.device("device", notFound())
			},
			want: []string{"device:not_found", "read:failed_after_node_unreachable:backed_up=true:bytes=0"},
		},
		{
			name: "the node cannot be reached and no device is connected", state: BackupUnknown,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.pool.node = nil
			},
			want: []string{"read:failed_after_node_unreachable:backed_up=false:bytes=0"},
		},
		{
			name: "the node answers that it does not have it", state: BackedUp,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.setNodeScript(notFound())
				fx.device("device", answer(deviceBlock))
			},
			want: []string{"read:failed_other:backed_up=true:bytes=0"},
		},
		{
			name: "not backed up: neither a device nor the node has it", state: NotBackedUp,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.setNodeScript(notFound())
				fx.device("device", notFound())
			},
			want: []string{"device:not_found", "read:failed_other:backed_up=false:bytes=0"},
		},
		{
			name: "a device answers with a block that is not the one asked for", state: NotBackedUp,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.device("liar", answer([]byte("something else")))
			},
			want: []string{"device:cid_mismatch", "read:node:backed_up=false:bytes=9"},
		},
		{
			name: "a device fails with an error that names an address", state: NotBackedUp,
			given: func(fx *deviceFixture) {
				fx.peerStore.local = nil
				fx.device("broken", fail(errors.New("write tcp 203.0.113.7:443: broken pipe")))
			},
			want: []string{"device:other", "read:node:backed_up=false:bytes=9"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: a LAN peer that answers, unless the case removes it
			fx, rec := recordingDeviceFixture(t, "lan-peer")
			lan := newFakePeer("lan-peer", func(context.Context) (drpc.Conn, error) {
				return newPlainConn(answer([]byte("from-lan"))), nil
			})
			fx.setGet("lan-peer", func(context.Context) (peer.Peer, error) { return lan, nil })
			tc.given(fx)

			// when
			_, _ = fx.read(tc.state)

			// then: one result for the read, after what each device said
			assert.Equal(t, tc.want, rec.got())
		})
	}
	t.Run("a read that its caller ended is canceled, and nothing is held against the device", func(t *testing.T) {
		// given: the node cannot be reached, and the device never answers
		fx, rec := recordingDeviceFixture(t)
		fx.pool.node = nil
		ctx, cancel := context.WithCancel(fx.ctx())
		fx.device("device", func(context.Context) ([]byte, error) {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		})
		want := []string{"read:canceled:backed_up=false:bytes=0"}

		// when
		_, err := fx.getLocalThenNode(ctx, testSpaceId, testCid("a"))

		// then
		require.Error(t, err)
		assert.Equal(t, want, rec.got())
	})
	t.Run("every worker of a bulk read reports its own block", func(t *testing.T) {
		// given
		fx, rec := recordingDeviceFixture(t)
		keys := []cid.Cid{testCid("a"), testCid("b"), testCid("c")}
		want := []string{
			"read:node:backed_up=false:bytes=9",
			"read:node:backed_up=false:bytes=9",
			"read:node:backed_up=false:bytes=9",
		}

		// when
		for range fx.GetMany(fileblockstore.CtxWithSpaceId(fx.baseCtx, testSpaceId), keys) {
		}

		// then
		assert.Equal(t, want, rec.got())
	})
}

func TestDeviceReadErrorIsClassified(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want p2pobs.DeviceReadError
	}{
		{"the device does not have the block", fmt.Errorf("local peer block get: %w", format.ErrNotFound{Cid: testCid("a")}), p2pobs.DeviceReadNotFound},
		{"the transfer stopped moving", fmt.Errorf("local peer block get: %w", errLocalPeerStalled), p2pobs.DeviceReadTimeout},
		{"the sub-connection did not open in time", fmt.Errorf("acquire device conn: %w", context.DeadlineExceeded), p2pobs.DeviceReadTimeout},
		{"the block is not the one asked for", verifyBlock(testCid("a"), []byte("b")), p2pobs.DeviceReadCIDMismatch},
		{"anything else", errors.New("dial tcp 203.0.113.7:443: connection refused"), p2pobs.DeviceReadOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, deviceReadError(tc.err))
		})
	}
}

func TestVerifiedMismatchIsCountedAlsoWhenTheCallerCancels(t *testing.T) {
	// given: the node cannot be reached, and the device answers with another
	// block as the caller gives up
	fx, rec := recordingDeviceFixture(t)
	fx.pool.node = nil
	ctx, cancel := context.WithCancel(fx.ctx())
	fx.device("liar", func(context.Context) ([]byte, error) {
		cancel()
		return []byte("something else"), nil
	})
	want := []string{"device:cid_mismatch", "read:canceled:backed_up=false:bytes=0"}

	// when
	_, err := fx.getLocalThenNode(ctx, testSpaceId, testCid("a"))

	// then: the read is canceled, and the mismatch that was seen is counted
	require.Error(t, err)
	assert.Equal(t, want, rec.got())
}

func TestDeviceReadErrorIsClassifiedWithoutAllocating(t *testing.T) {
	for name, err := range map[string]error{
		"a transport failure": fmt.Errorf("local peer block get: %w", errors.New("broken pipe")),
		"a deadline":          fmt.Errorf("acquire device conn: %w", context.DeadlineExceeded),
		"a deadline that DRPC combined with the close of its stream": fmt.Errorf("local peer block get: %w",
			errs.Combine(context.DeadlineExceeded, errors.New("stream closed"))),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Zero(t, testing.AllocsPerRun(100, func() { _ = deviceReadError(err) }))
		})
	}
}

func TestCombinedDeviceReadErrorIsClassifiedByEveryPart(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want p2pobs.DeviceReadError
	}{
		"a deadline that DRPC combined with the close of its stream": {
			fmt.Errorf("local peer block get: %w", errs.Combine(context.DeadlineExceeded, errors.New("stream closed"))),
			p2pobs.DeviceReadTimeout,
		},
		"a joined timeout, second":        {errors.Join(errors.New("stream closed"), context.DeadlineExceeded), p2pobs.DeviceReadTimeout},
		"a combination without a timeout": {errs.Combine(errors.New("broken pipe"), errors.New("stream closed")), p2pobs.DeviceReadOther},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, deviceReadError(tc.err))
		})
	}
}

// countingClassifier counts the errors that were classified for it.
type inactiveReads struct {
	p2pobs.Nop
	failed int
}

func (r *inactiveReads) Recording() bool                         { return false }
func (r *inactiveReads) DeviceReadFailed(p2pobs.DeviceReadError) { r.failed++ }

func TestDeviceErrorsAreNotClassifiedWhileNobodyCounts(t *testing.T) {
	// given: a collector that analytics consent keeps inactive
	fx, _ := recordingDeviceFixture(t)
	rec := &inactiveReads{}
	fx.store.rec = rec
	fx.pool.node = nil
	fx.device("device", notFound())

	// when
	_, err := fx.read(BackedUp)

	// then
	require.Error(t, err)
	assert.Zero(t, rec.failed)
}
