package filestorage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/net/rpc/server"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
	blocks "github.com/ipfs/go-block-format"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/relayserver"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"
)

type fileDialSupport struct{}

func (fileDialSupport) SetIrohAccepter(func(peer.Peer) error) {}

func (fileDialSupport) Name() string        { return "test.irohdial" }
func (fileDialSupport) Init(*app.App) error { return nil }
func (fileDialSupport) DialIroh(context.Context, string) (peer.Peer, error) {
	return nil, errors.New("unused")
}

type fileSpaceList struct{ storage.ClientStorage }

func (fileSpaceList) AllSpaceIds() ([]string, error) { return []string{"space"}, nil }

type fileAccepter chan transport.MultiConn

func (a fileAccepter) Accept(c transport.MultiConn) error { a <- c; return nil }

type fileDevice struct {
	id       string
	adapter  *accountp2p.Transport
	server   server.DRPCServer
	incoming fileAccepter
	block    blocks.Block
}

func makeFileDevice(t *testing.T, relay string, account crypto.PrivKey, label string) *fileDevice {
	t.Helper()
	ctx := context.Background()
	cfg := config.New(config.DisableFileConfig(true), config.WithLoopbackTestRelays())
	cfg.PeferYamuxTransport = true
	cfg.NetworkMode = pb.RpcAccount_CustomConfig
	cfg.NetworkCustomConfigFilePath = filepath.Join(t.TempDir(), "network.yml")
	require.NoError(t, os.WriteFile(cfg.NetworkCustomConfigFilePath, []byte(fmt.Sprintf("networkId: test\np2p: {global: {enabled: true, relayUrls: [%s], pkarrRelayUrls: [%s]}}", relay, relay)), 0600))
	dev, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	w := wallet.NewWithRepoPathAndKeys(t.TempDir(), account, dev)
	tr, _ := accountp2p.New()
	d := &fileDevice{id: dev.GetPublic().PeerId(), adapter: tr, server: server.New(), incoming: make(fileAccepter, 4), block: blocks.NewBlock(bytes.Repeat([]byte(label), 4096))}
	nodes := mock_nodeconf.NewMockService(gomock.NewController(t))
	nodes.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	nodes.EXPECT().Init(gomock.Any()).Return(nil)
	nodes.EXPECT().Run(gomock.Any()).Return(nil)
	nodes.EXPECT().Close(gomock.Any()).Return(nil)
	nodes.EXPECT().NodeTypes(gomock.Any()).Return(nil).AnyTimes()
	sender := mock_event.NewMockSender(t)
	sender.EXPECT().Broadcast(mock.Anything).Return().Maybe()
	flat, err := newFlatStore(t.TempDir(), sender, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = flat.Close() })
	require.NoError(t, flat.Add(ctx, []blocks.Block{d.block}))
	a := new(app.App).Register(w).Register(cfg).Register(nodes).Register(fileDialSupport{}).Register(secureservice.New()).Register(d.server).Register(tr)
	tr.SetAccepter(d.incoming)
	require.NoError(t, a.Start(ctx))
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	require.NoError(t, fileproto.DRPCRegisterFile(d.server, &rpcHandler{store: flat, spaceStorage: fileSpaceList{}}))
	return d
}
func TestAccountFileProtocolOverIroh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	relay := httptest.NewServer(relayserver.New())
	defer relay.Close()
	account, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a, b := makeFileDevice(t, relay.URL, account, "a"), makeFileDevice(t, relay.URL, account, "b")
	ticket, err := iroh.TicketForPeer(a.id, relay.URL, true)
	require.NoError(t, err)
	var mc transport.MultiConn
	require.Eventually(t, func() bool {
		mc, err = b.adapter.Dial(peer.CtxWithExpectedPeerId(ctx, a.id), ticket)
		return err == nil
	}, 12*time.Second, 30*time.Millisecond)
	pk, err := peer.CtxPubKey(mc.Context())
	require.NoError(t, err)
	require.Equal(t, account.GetPublic().Account(), pk.Account())
	require.True(t, strings.HasPrefix(mc.Addr(), "iroh://"))
	var incoming transport.MultiConn
	select {
	case incoming = <-a.incoming:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	aPeer, err := peer.NewPeer(incoming, a.server)
	require.NoError(t, err)
	t.Cleanup(func() { _ = aPeer.Close() })
	bPeer, err := peer.NewPeer(mc, b.server)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bPeer.Close() })
	read := func(p peer.Peer, want blocks.Block) {
		t.Helper()
		require.NoError(t, p.DoDrpc(ctx, func(c drpc.Conn) error {
			got, err := fileproto.NewDRPCFileClient(c).BlockGet(ctx, &fileproto.BlockGetRequest{SpaceId: "spec-proof", Cid: want.Cid().Bytes()})
			if err != nil {
				return err
			}
			require.Equal(t, want.Cid().Bytes(), got.Cid)
			require.Equal(t, want.RawData(), got.Data)
			return nil
		}))
	}
	read(bPeer, a.block)
	read(aPeer, b.block)

	require.NoError(t, bPeer.DoDrpc(ctx, func(c drpc.Conn) error {
		cl := fileproto.NewDRPCFileClient(c)
		check, err := cl.Check(ctx, &fileproto.CheckRequest{})
		require.NoError(t, err)
		require.False(t, check.AllowWrite)
		_, err = cl.BlockPush(ctx, &fileproto.BlockPushRequest{})
		require.ErrorIs(t, rpcerr.Unwrap(err), fileprotoerr.ErrForbidden)
		_, err = cl.BlockGet(ctx, &fileproto.BlockGetRequest{Cid: blocks.NewBlock([]byte("absent")).Cid().Bytes()})
		require.ErrorIs(t, rpcerr.Unwrap(err), fileprotoerr.ErrCIDNotFound)
		return nil
	}))
}
