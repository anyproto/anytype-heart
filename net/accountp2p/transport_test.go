package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/relayserver"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/pb"
)

type testDialSupport struct{}

func (testDialSupport) SetIrohAccepter(func(peer.Peer) error) {}

func (testDialSupport) Name() string        { return "test.irohdial" }
func (testDialSupport) Init(*app.App) error { return nil }
func (testDialSupport) DialIroh(context.Context, string) (peer.Peer, error) {
	return nil, errors.New("unused")
}

type incoming chan transport.MultiConn

func (c incoming) Accept(mc transport.MultiConn) error { c <- mc; return nil }

type endpointDevice struct {
	adapter  *Transport
	incoming incoming
	wallet   wallet.Wallet
}

func startEndpoint(t *testing.T, identity crypto.PrivKey, relay string, enabled bool, wrap func(iroh.Iroh) iroh.Iroh) *endpointDevice {
	t.Helper()
	tr, _ := New()
	if wrap != nil {
		tr.inner = wrap(tr.inner)
	}
	ch := make(incoming, 8)
	tr.SetAccepter(ch)
	cfg := config.New(config.DisableFileConfig(true), config.WithLoopbackTestRelays())
	cfg.PeferYamuxTransport = true
	cfg.NetworkMode = pb.RpcAccount_CustomConfig
	cfg.NetworkCustomConfigFilePath = filepath.Join(t.TempDir(), "network.yml")
	require.NoError(t, os.WriteFile(cfg.NetworkCustomConfigFilePath, []byte(fmt.Sprintf("networkId: test\np2p: {global: {enabled: %t, relayUrls: [%s], pkarrRelayUrls: [%s]}}", enabled, relay, relay)), 0600))
	dev, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	w := wallet.NewWithRepoPathAndKeys(t.TempDir(), identity, dev)
	n := mock_nodeconf.NewMockService(gomock.NewController(t))
	n.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	n.EXPECT().Init(gomock.Any()).Return(nil)
	n.EXPECT().Run(gomock.Any()).Return(nil)
	n.EXPECT().Close(gomock.Any()).Return(nil)
	n.EXPECT().NodeTypes(gomock.Any()).Return(nil).AnyTimes()
	a := new(app.App).Register(w).Register(cfg).Register(n).Register(testDialSupport{}).Register(secureservice.New()).Register(tr)
	require.NoError(t, a.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, a.Close(context.Background())) })
	if enabled {
		require.Eventually(t, func() bool { return tr.inner.Ticket() != "" }, 10*time.Second, 10*time.Millisecond)
	}
	return &endpointDevice{tr, ch, w}
}

func TestAccountEndpointAuthenticatesBothDirections(t *testing.T) {
	relay := httptest.NewServer(relayserver.New())
	defer relay.Close()
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	other, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a, b, c := startEndpoint(t, key, relay.URL, true, nil), startEndpoint(t, key, relay.URL, true, nil), startEndpoint(t, other, relay.URL, true, nil)
	dial := func(from, to *endpointDevice) (transport.MultiConn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ctx = peer.CtxWithExpectedPeerId(ctx, to.wallet.Account().PeerId)
		return from.adapter.Dial(ctx, to.adapter.inner.Ticket())
	}
	mc, err := dial(a, b)
	require.NoError(t, err)
	defer mc.Close()
	select {
	case conn := <-b.incoming:
		defer conn.Close()
	case <-time.After(3 * time.Second):
		t.Fatal("unpublished sibling did not reach accepter")
	}
	// The foreign caller also refuses our identity. A never dispatches that inbound connection.
	_, err = dial(c, a)
	require.Error(t, err)
	require.Empty(t, a.incoming)
	// Let C accept any account to independently exercise A's outbound check.
	c.adapter.inner.SetHandshakeFilter(func(string, crypto.PubKey) bool { return true })
	_, err = dial(a, c)
	require.ErrorIs(t, err, errDifferentAccount)
	require.Empty(t, a.incoming)
}

type failFirstBind struct {
	iroh.Iroh
	attempts atomic.Int32
}

func (f *failFirstBind) Run(ctx context.Context) error {
	if f.attempts.Add(1) == 1 {
		return errors.New("injected bind failure")
	}
	return f.Iroh.Run(ctx)
}
func TestDisabledAndFailedEndpoint(t *testing.T) {
	relay := httptest.NewServer(relayserver.New())
	defer relay.Close()
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	var inner *failFirstBind
	wrap := func(i iroh.Iroh) iroh.Iroh { inner = &failFirstBind{Iroh: i}; return inner }
	d := startEndpoint(t, key, relay.URL, false, wrap)
	_, err = d.adapter.Dial(context.Background(), "cached")
	require.ErrorIs(t, err, iroh.ErrNotRunning)
	require.Zero(t, inner.attempts.Load())
	startEndpoint(t, key, relay.URL, true, wrap)
	require.EqualValues(t, 2, inner.attempts.Load())
}

func TestUnknownHandshakeBudget(t *testing.T) {
	var b unknownBudget
	now := time.Now()
	require.True(t, b.allow(now, "a"))
	require.True(t, b.allow(now, "b"))
	require.False(t, b.allow(now, "c"))
	require.True(t, b.allow(now.Add(unknownInflightTTL), "c"))
	for i := 3; i < unknownPerMinute; i++ {
		id := fmt.Sprint(i)
		require.True(t, b.allow(now.Add(unknownInflightTTL), id))
		b.settle(now, id, true)
	}
	require.False(t, b.allow(now.Add(unknownInflightTTL), "over"))
}
