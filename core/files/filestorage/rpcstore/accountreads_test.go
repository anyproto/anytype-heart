package rpcstore

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

type noFurtherDevices struct{}

func (noFurtherDevices) Enabled() bool { return true }
func (noFurtherDevices) Demand(context.Context, map[string]bool) (peer.Peer, error) {
	return nil, accountp2p.ErrNoSibling
}

func TestProgressingSiblingBlockSurvivesThirtySeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := newLocalFixture(t)
		fx.accounts = peerstore.NewAccountRoutes()
		fx.connector = noFurtherDevices{}
		fx.setNodeScript(silent())
		stalled := peerWithConn("a", newPlainConn(silent()))
		conn := newProgressConn(0)
		want := []byte("slow authenticated data")
		conn.script = func(ctx context.Context) ([]byte, error) {
			for range 40 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Second):
					conn.bytes.Add(100)
				}
			}
			return want, nil
		}
		holder := peerWithConn("b", conn)
		for _, p := range []peer.Peer{stalled, holder} {
			fx.accounts.Track(p)
			fx.accounts.Proof(p, []string{testSpaceId}, "")
		}
		got, err := fx.Get(WithAccountReads(fx.ctx()), testCid(string(want)))
		require.NoError(t, err)
		require.Equal(t, want, got.RawData())
	})
}

func TestVerifiedSplitBlocksAndCancelledNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fx := newLocalFixture(t)
		fx.accounts = peerstore.NewAccountRoutes()
		fx.connector = noFurtherDevices{}
		nodeWaiting := make(chan struct{}, 8)
		fx.setNodeScript(func(ctx context.Context) ([]byte, error) {
			nodeWaiting <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		root, leaf := testCid("metadata"), testCid("encrypted leaf")
		for i, id := range []string{"a", "b"} {
			p := newFakePeer(id, func(ctx context.Context) (drpc.Conn, error) {
				return newPlainConn(func(ctx context.Context) ([]byte, error) {
					k := ctx.Value(requestedTestBlock{}).(cid.Cid)
					if i == 0 && k == root || i == 1 && k == leaf {
						return serveRequestedBlock(ctx)
					}
					return []byte("wrong content"), nil
				}), nil
			})
			fx.accounts.Track(p)
			fx.accounts.Proof(p, []string{testSpaceId}, "")
		}
		ctx := WithAccountReads(fx.ctx())
		want, err := fx.Get(ctx, root)
		require.NoError(t, err)
		require.Equal(t, root, want.Cid())
		var got []cid.Cid
		for block := range fx.GetMany(ctx, []cid.Cid{root, leaf}) {
			got = append(got, block.Cid())
		}
		require.ElementsMatch(t, []cid.Cid{root, leaf}, got)
		synctest.Wait()
		for len(nodeWaiting) > 0 {
			<-nodeWaiting
		}

		missing, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() { _, err := fx.Get(missing, testCid("every device lacks this block")); result <- err }()
		<-nodeWaiting
		cancel()
		select {
		case err := <-result:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("block read did not return on caller cancellation")
		}
	})
}
