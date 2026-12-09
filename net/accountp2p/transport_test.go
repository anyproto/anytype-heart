package accountp2p

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/netaddr"
	"github.com/tmc/go-iroh/relayserver"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/pb"
)

type incoming chan transport.MultiConn

func (c incoming) Accept(mc transport.MultiConn) error { c <- mc; return nil }

type endpointDevice struct {
	transport *Transport
	incoming  incoming
	wallet    wallet.Wallet
}

// startEndpoint runs the real transport, with a real stock endpoint under it,
// against a local relay. The filters admit whoever proved the account.
func startEndpoint(t *testing.T, identity crypto.PrivKey, relay string) *endpointDevice {
	t.Helper()
	tr := newTransport()
	tr.allowIncoming = func(string) bool { return true }
	tr.allowHandshake = func(_ string, sameAccount bool) bool { return sameAccount }
	ch := make(incoming, 8)
	tr.SetAccepter(ch)
	cfg := config.New(config.DisableFileConfig(true), config.WithLoopbackTestRelays())
	cfg.PeferYamuxTransport = true
	cfg.NetworkMode = pb.RpcAccount_CustomConfig
	cfg.NetworkCustomConfigFilePath = filepath.Join(t.TempDir(), "network.yml")
	network := fmt.Sprintf("networkId: test\np2p: {global: {enabled: true, relayUrls: [%s], pkarrRelayUrls: [%s]}}", relay, relay)
	require.NoError(t, os.WriteFile(cfg.NetworkCustomConfigFilePath, []byte(network), 0600))
	dev, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	w := wallet.NewWithRepoPathAndKeys(t.TempDir(), identity, dev)
	n := mock_nodeconf.NewMockService(gomock.NewController(t))
	n.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	n.EXPECT().Init(gomock.Any()).Return(nil)
	n.EXPECT().Run(gomock.Any()).Return(nil)
	n.EXPECT().Close(gomock.Any()).Return(nil)
	n.EXPECT().NodeTypes(gomock.Any()).Return(nil).AnyTimes()
	a := new(app.App).Register(w).Register(cfg).Register(n).Register(secureservice.New()).Register(tr)
	require.NoError(t, a.Start(context.Background()))
	t.Cleanup(func() {
		tr.close()
		require.NoError(t, a.Close(context.Background()))
	})
	require.NoError(t, tr.open(context.Background()))
	require.Eventually(t, func() bool { return tr.ticket() != "" }, 10*time.Second, 10*time.Millisecond)
	return &endpointDevice{tr, ch, w}
}

func dialEndpoint(from, to *endpointDevice) (transport.MultiConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = peer.CtxWithExpectedPeerId(ctx, to.wallet.Account().PeerId)
	return from.transport.Dial(ctx, to.transport.ticket())
}

func TestTransportAdmitsOnlyTheAccount(t *testing.T) {
	relay := httptest.NewServer(relayserver.New())
	defer relay.Close()
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	other, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a, b, c := startEndpoint(t, key, relay.URL), startEndpoint(t, key, relay.URL), startEndpoint(t, other, relay.URL)

	t.Run("own device, both sides", func(t *testing.T) {
		mc, err := dialEndpoint(a, b)
		require.NoError(t, err)
		defer mc.Close()
		select {
		case conn := <-b.incoming:
			defer conn.Close()
		case <-time.After(5 * time.Second):
			t.Fatal("the sibling's connection did not reach the accepter")
		}
	})
	t.Run("a foreign account is refused inbound", func(t *testing.T) {
		_, err := dialEndpoint(c, a)
		require.Error(t, err)
		require.Empty(t, a.incoming)
	})
	t.Run("a foreign account is refused outbound", func(t *testing.T) {
		// C admits anyone, so only A's own check can refuse
		c.transport.allowHandshake = func(string, bool) bool { return true }
		_, err := dialEndpoint(a, c)
		require.ErrorIs(t, err, errDifferentAccount)
	})
}

func TestTransportReopens(t *testing.T) {
	relay := httptest.NewServer(relayserver.New())
	defer relay.Close()
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a, b, c := startEndpoint(t, key, relay.URL), startEndpoint(t, key, relay.URL), startEndpoint(t, key, relay.URL)

	// given: a connection on the first endpoint
	first, err := dialEndpoint(a, b)
	require.NoError(t, err)
	accepted := <-b.incoming

	// when: B closes and opens again, as on a toggle or a mobile foreground
	b.transport.close()
	require.Empty(t, b.transport.ticket())
	_, err = dialEndpoint(b, a)
	require.Error(t, err, "a closed endpoint does not dial")
	require.Eventually(t, accepted.IsClosed, 10*time.Second, 10*time.Millisecond, "the connection goes with the endpoint")
	_ = first.Close()
	require.NoError(t, b.transport.open(context.Background()))
	require.Eventually(t, func() bool { return b.transport.ticket() != "" }, 10*time.Second, 10*time.Millisecond)

	// then: the new endpoint dials, and accepts a device that holds no
	// session of the old one (see the limit described at Transport.Dial)
	out, err := dialEndpoint(b, a)
	require.NoError(t, err)
	defer out.Close()
	in, err := dialEndpoint(c, b)
	require.NoError(t, err)
	defer in.Close()
	select {
	case conn := <-b.incoming:
		defer conn.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("the reopened endpoint did not accept")
	}
}

// negotiatedVersions records the relay protocol every relay connection
// settled on: the subprotocol of the server's switching response.
type negotiatedVersions struct {
	mu   sync.Mutex
	wire []string
}

func (n *negotiatedVersions) got() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.wire)
}

type recordingWriter struct {
	http.ResponseWriter
	versions *negotiatedVersions
}

func (w recordingWriter) WriteHeader(code int) {
	if code == http.StatusSwitchingProtocols {
		w.versions.mu.Lock()
		w.versions.wire = append(w.versions.wire, w.Header().Get("Sec-WebSocket-Protocol"))
		w.versions.mu.Unlock()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w recordingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.ResponseWriter.(http.Hijacker).Hijack()
}

// relayOfVersion runs a local relay. With a pinned version the client's
// offer is cut down to it, so the relay answers as one of an earlier release
// that speaks only that version would; without one it offers every version
// it has, v3 included (v3 binds the handshake to the relay's own URL, so the
// relay is told its URL).
func relayOfVersion(t *testing.T, pinned string) (string, *negotiatedVersions) {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	url := "http://" + srv.Listener.Addr().String()
	var relay http.Handler = relayserver.New()
	if pinned == "" {
		own, err := netaddr.ParseRelayURL(url)
		require.NoError(t, err)
		relay = relayserver.NewWithOptions(relayserver.WithRelayURLs(own))
	}
	versions := &negotiatedVersions{}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pinned != "" && r.Header.Get("Sec-WebSocket-Protocol") != "" {
			r.Header.Set("Sec-WebSocket-Protocol", pinned)
		}
		relay.ServeHTTP(recordingWriter{ResponseWriter: w, versions: versions}, r)
	})
	srv.Start()
	t.Cleanup(srv.Close)
	return url, versions
}

// The transport offers every relay protocol version it knows, so a relay of
// an earlier release, which speaks v1 or v2 only, still serves it.
func TestTransportConnectsThroughRelaysOfEveryProtocolVersion(t *testing.T) {
	for _, tc := range []struct {
		name, pinned, want string
	}{
		{name: "a relay that speaks v1 only", pinned: "iroh-relay-v1", want: "iroh-relay-v1"},
		{name: "a relay that speaks v2 only", pinned: "iroh-relay-v2", want: "iroh-relay-v2"},
		{name: "a relay that speaks v3", want: "iroh-relay-v3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: two devices of one account homed at the relay
			relay, versions := relayOfVersion(t, tc.pinned)
			key, _, err := crypto.GenerateRandomEd25519KeyPair()
			require.NoError(t, err)
			a, b := startEndpoint(t, key, relay), startEndpoint(t, key, relay)

			// when
			mc, err := dialEndpoint(a, b)

			// then: they connect through it, on the version it speaks
			require.NoError(t, err)
			defer mc.Close()
			select {
			case conn := <-b.incoming:
				defer conn.Close()
			case <-time.After(5 * time.Second):
				t.Fatal("the sibling's connection did not reach the accepter")
			}
			got := versions.got()
			require.NotEmpty(t, got)
			for _, v := range got {
				assert.Equal(t, tc.want, v)
			}
		})
	}
}
