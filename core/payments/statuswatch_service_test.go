package payments

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	ppclient2 "github.com/anyproto/any-sync/paymentservice/paymentserviceclient2"
	psp "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
)

// newWatchedFixture is a V2 fixture whose payment node has the status stream
// and answers every poll with the same status. Both resources are fetched
// before it returns, so a forced poll finds no change and its window stays.
func newWatchedFixture(t *testing.T) (*fixture, *fakeOpener) {
	opener := &fakeOpener{}
	fx := newFixture(t, withV2(), withRealCache(t.TempDir()), withWatchOpen(opener.open))
	fx.ppclient2.EXPECT().GetProducts(gomock.Any(), gomock.Any()).Return(productsResponse("p1"), nil).AnyTimes()
	fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).AnyTimes()
	_, err := fx.getStatus(t, true)
	require.NoError(t, err)
	_, err = fx.getProducts(t, true)
	require.NoError(t, err)
	return fx, opener
}

// forceAndWait opens a 30 min forced window and waits for its first forced
// poll to end: the next one is 10s away, so what a test does next doesn't
// race the controller
func (fx *fixture) forceAndWait(t *testing.T) {
	t.Helper()
	fx.forceRefreshV2(30 * time.Minute)
	require.Eventually(t, func() bool { return fx.refreshCtrlV2.forcedState().hasLastForcedFetch }, watchTestTimeout, time.Millisecond, "the first forced poll did not end")
}

func (fx *fixture) watchStat(t *testing.T) *watchStat {
	st := fx.ProvideStat().(paymentsStat)
	require.NotNil(t, st.Watch)
	return st.Watch
}

// openedStream waits for the i-th stream the service opened
func openedStream(t *testing.T, opener *fakeOpener, i int) *fakeStream {
	t.Helper()
	require.Eventually(t, func() bool { return len(opener.all()) > i }, watchTestTimeout, time.Millisecond, "the stream was not opened")
	return opener.all()[i]
}

func TestStatusWatchService(t *testing.T) {
	t.Run("a forced window opens the stream; its events fetch the status; Close closes it", func(t *testing.T) {
		// given
		fx, opener := newWatchedFixture(t)
		assert.Equal(t, "closed", fx.watchStat(t).State)

		// when: a forced window, its first poll, then the Snapshot
		fx.forceAndWait(t)
		st := openedStream(t, opener, 0)
		st.events <- snapshotEvent()

		// then: one status fetch for the hint: the poll before it doesn't count
		require.Eventually(t, func() bool {
			stat := fx.watchStat(t)
			return stat.State == "open" && stat.Events["Snapshot"] == 1 && stat.HintFetches["ok"] == 1
		}, watchTestTimeout, time.Millisecond)
		stat := fx.watchStat(t)
		assert.Equal(t, int64(1), fx.hintAttempts())
		assert.Zero(t, stat.HintFetches["satisfiedByOther"])
		assert.Equal(t, "pp1", stat.Peer)
		assert.InDelta(t, 1800, stat.WindowLeftSec, 5)

		// when: the account is closed (an account switch) while the stream waits
		start := time.Now()
		fx.finish(t)

		// then
		assert.Less(t, time.Since(start), 2*time.Second)
		assert.Equal(t, int32(1), st.closes.Load())
		assert.Equal(t, 1, opener.opens())
	})

	t.Run("a grant hint asks for the receipt once per grant revision", func(t *testing.T) {
		// given
		fx, opener := newWatchedFixture(t)
		defer fx.finish(t)
		fx.forceAndWait(t)
		st := openedStream(t, opener, 0)
		grant := func(kind psp.MembershipV2_WatchStatusEvent_Kind, revision uint64) *psp.MembershipV2_WatchStatusEvent {
			ev := watchEvent(kind)
			ev.GrantRevision, ev.GrantUntil = revision, uint64(time.Now().Add(time.Hour).Unix())
			return ev
		}
		handled := func(kind string, n int64) {
			require.Eventually(t, func() bool { return fx.watchStat(t).Events[kind] == n }, watchTestTimeout, time.Millisecond)
		}

		// when: the grant the node has delivered
		st.events <- grant(psp.MembershipV2_WatchStatusEvent_Snapshot, 4)
		handled("Snapshot", 1)

		// then
		assert.Equal(t, int32(1), fx.grants.expected.Load())

		// when: the node says the same again
		st.events <- grant(psp.MembershipV2_WatchStatusEvent_Update, 4)
		handled("Update", 1)

		// then: no second wait, which would take the grant that arrived as its baseline
		assert.Equal(t, int32(1), fx.grants.expected.Load())

		// when: a newer grant
		st.events <- grant(psp.MembershipV2_WatchStatusEvent_Update, 5)
		handled("Update", 2)

		// then
		assert.Equal(t, int32(2), fx.grants.expected.Load())
	})

	t.Run("a return to the foreground reconnects, a move to the background doesn't", func(t *testing.T) {
		// given
		fx, opener := newWatchedFixture(t)
		defer fx.finish(t)
		fx.forceAndWait(t)
		first := openedStream(t, opener, 0)
		first.events <- snapshotEvent()
		require.Eventually(t, func() bool { return fx.watchStat(t).Events["Snapshot"] == 1 }, watchTestTimeout, time.Millisecond)

		// when
		fx.StateChange(int(domain.CompStateAppWentBackground))

		// then: the stream still serves events
		first.events <- updateEvent()
		require.Eventually(t, func() bool { return fx.watchStat(t).Events["Update"] == 1 }, watchTestTimeout, time.Millisecond)
		assert.False(t, first.isClosed())

		// when
		fx.StateChange(int(domain.CompStateAppWentForeground))

		// then
		second := openedStream(t, opener, 1)
		require.Eventually(t, first.isClosed, watchTestTimeout, time.Millisecond)
		second.events <- snapshotEvent()
		require.Eventually(t, func() bool { return fx.watchStat(t).Events["Snapshot"] == 2 }, watchTestTimeout, time.Millisecond)
	})

	t.Run("an Update that changes the status: published, forced polling ends, and the stream goes on to the grant", func(t *testing.T) {
		// given: a node whose status the test changes
		opener := &fakeOpener{}
		fx := newFixture(t, withV2(), withRealCache(t.TempDir()), withWatchOpen(opener.open))
		defer fx.finish(t)
		var mu sync.Mutex
		ids := []string{"p1"}
		fx.ppclient2.EXPECT().GetProducts(gomock.Any(), gomock.Any()).Return(productsResponse("p1"), nil).AnyTimes()
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
				mu.Lock()
				defer mu.Unlock()
				return statusResponse(ids...), nil
			}).AnyTimes()
		_, err := fx.getStatus(t, true)
		require.NoError(t, err)
		_, err = fx.getProducts(t, true)
		require.NoError(t, err)
		fx.forceAndWait(t)
		st := openedStream(t, opener, 0)
		st.events <- snapshotEvent()
		require.Eventually(t, func() bool { return fx.watchStat(t).HintFetches["ok"] == 1 }, watchTestTimeout, time.Millisecond)
		published := len(fx.events.all())
		require.True(t, fx.refreshCtrlV2.intent(forceOriginPurchase).active)

		// when: the node has the new membership and says so
		mu.Lock()
		ids = []string{"p1", "p2"}
		mu.Unlock()
		st.events <- updateEvent()

		// then: the hint fetch publishes it, long before the next forced poll, and ends forced polling
		require.Eventually(t, func() bool { return !fx.refreshCtrlV2.intent(forceOriginPurchase).active }, watchTestTimeout, time.Millisecond)
		require.Eventually(t, func() bool { return fx.watchStat(t).HintFetches["ok"] == 2 }, watchTestTimeout, time.Millisecond)
		events := fx.events.all()[published:]
		require.Len(t, events, 1)
		assert.Len(t, events[0].GetMembershipV2Update().Data.Products, 2)
		assert.False(t, fx.refreshCtrlV2.intent(forceOriginPurchase).active)
		assert.Equal(t, int64(1), fx.refreshCtrlV2.stats.stoppedOnChange.Load())
		assert.Equal(t, int32(1), fx.grants.expected.Load(), "the membership change asks for the grant")

		// when: the grant follows on the same stream
		grant := updateEvent()
		grant.GrantRevision, grant.GrantUntil = 7, uint64(time.Now().Add(time.Hour).Unix())
		st.events <- grant

		// then: the window, and so the stream, outlived the change
		require.Eventually(t, func() bool { return fx.grants.expected.Load() == 2 }, watchTestTimeout, time.Millisecond)
		stat := fx.watchStat(t)
		assert.Equal(t, "open", stat.State)
		assert.Equal(t, int64(1), stat.Opens)
		assert.False(t, st.isClosed())
		assert.InDelta(t, 1800, stat.WindowLeftSec, 5)
	})

	t.Run("V1 mode has no watch", func(t *testing.T) {
		// given
		fx := newFixture(t)
		defer fx.finish(t)

		// when
		fx.StateChange(int(domain.CompStateAppWentForeground))

		// then
		assert.Nil(t, fx.watch.Load())
		assert.Nil(t, fx.hints)
		assert.Nil(t, fx.ProvideStat().(paymentsStat).Watch)
	})

	t.Run("local-only: a forced window opens no stream", func(t *testing.T) {
		// given
		opener := &fakeOpener{}
		fx := newFixture(t, withV2(), withRealCache(t.TempDir()), withWatchOpen(opener.open), withLocalOnly())
		defer fx.finish(t)

		// when
		fx.forceRefreshV2(30 * time.Minute)
		time.Sleep(20 * time.Millisecond)

		// then
		assert.Equal(t, int64(1), fx.refreshCtrlV2.stats.admissions[forceOriginPurchase].Load())
		assert.Zero(t, opener.opens())
		assert.Zero(t, fx.watchStat(t).WindowLeftSec)
	})
}

// TestStatusWatchTriggers: every RPC that starts a wait opens the window of
// the length of its forced polling
func TestStatusWatchTriggers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		call   func(t *testing.T, fx *fixture)
		origin forceOrigin
		window time.Duration
	}{
		{name: "CodeRedeem", origin: forceOriginPurchase, window: 30 * time.Minute, call: func(t *testing.T, fx *fixture) {
			fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress)
			fx.ppclient.EXPECT().CodeRedeem(gomock.Any(), gomock.Any()).Return(&psp.CodeRedeemResponse{Success: true}, nil)
			_, err := fx.CodeRedeem(ctx, &pb.RpcMembershipCodeRedeemRequest{Code: "CODE"})
			require.NoError(t, err)
		}},
		{name: "V2GetPortalLink", origin: forceOriginPurchase, window: 30 * time.Minute, call: func(t *testing.T, fx *fixture) {
			fx.ppclient2.EXPECT().WebAuth(gomock.Any(), gomock.Any()).Return(&psp.MembershipV2_WebAuthResponse{Url: "https://example.com"}, nil)
			_, err := fx.V2GetPortalLink(ctx, &pb.RpcMembershipV2GetPortalLinkRequest{})
			require.NoError(t, err)
		}},
		{name: "V2AnyNameAllocate", origin: forceOriginPurchase, window: 30 * time.Minute, call: func(t *testing.T, fx *fixture) {
			fx.wallet.EXPECT().GetAccountEthAddress().Return(testEthAddress).Maybe()
			fx.ppclient2.EXPECT().AnyNameAllocate(gomock.Any(), gomock.Any()).Return(&psp.MembershipV2_AnyNameAllocateResponse{}, nil)
			_, err := fx.V2AnyNameAllocate(ctx, &pb.RpcMembershipV2AnyNameAllocateRequest{NsName: "alice"})
			require.NoError(t, err)
		}},
		{name: "VerifyAppStoreReceipt", origin: forceOriginPurchase, window: 15 * time.Minute, call: func(t *testing.T, fx *fixture) {
			fx.ppclient.EXPECT().VerifyAppStoreReceipt(gomock.Any(), gomock.Any()).Return(&psp.VerifyAppStoreReceiptResponse{}, nil)
			_, err := fx.VerifyAppStoreReceipt(ctx, &pb.RpcMembershipVerifyAppStoreReceiptRequest{Receipt: "receipt"})
			require.NoError(t, err)
		}},
		{name: "V2GetStatus with forceRefreshSec", origin: forceOriginManual, window: 3 * time.Minute, call: func(t *testing.T, fx *fixture) {
			_, err := fx.V2GetStatus(ctx, &pb.RpcMembershipV2GetStatusRequest{ForceRefreshSec: 600})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx, opener := newWatchedFixture(t)
			defer fx.finish(t)

			// when
			tc.call(t, fx)

			// then
			assert.Equal(t, int64(1), fx.refreshCtrlV2.stats.admissions[tc.origin].Load())
			deadline := fx.refreshCtrlV2.intent(tc.origin).deadline
			assert.InDelta(t, tc.window.Seconds(), systemClock().until(deadline).Seconds(), 5)
			assert.InDelta(t, tc.window.Seconds(), fx.watchStat(t).WindowLeftSec, 5)
			openedStream(t, opener, 0)
		})
	}

	t.Run("a rate-limited manual refresh doesn't extend the window", func(t *testing.T) {
		// given
		fx, opener := newWatchedFixture(t)
		defer fx.finish(t)
		_, err := fx.V2GetStatus(ctx, &pb.RpcMembershipV2GetStatusRequest{ForceRefreshSec: 60})
		require.NoError(t, err)
		openedStream(t, opener, 0)
		left := fx.watchStat(t).WindowLeftSec
		require.InDelta(t, 60, left, 5)

		// when: again within 30s, asking for longer
		_, err = fx.V2GetStatus(ctx, &pb.RpcMembershipV2GetStatusRequest{ForceRefreshSec: 180})
		require.NoError(t, err)

		// then
		assert.Equal(t, int64(1), fx.refreshCtrlV2.stats.manualRejected.Load())
		assert.LessOrEqual(t, fx.watchStat(t).WindowLeftSec, left)
	})
}

// oldPaymentNode is a payment node built before the status stream: it
// answers the V2 status and products calls
type oldPaymentNode struct {
	psp.DRPCAnyPaymentProcessingV2UnimplementedServer
	mu  sync.Mutex
	ids []string
	// served counts the status answers
	served int
}

func (n *oldPaymentNode) statusServed() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.served
}

func (n *oldPaymentNode) setProducts(ids ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ids = ids
}

func (n *oldPaymentNode) GetStatus(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.served++
	return statusResponse(n.ids...), nil
}

func (n *oldPaymentNode) GetProducts(context.Context, *psp.MembershipV2_GetProductsRequest) (*psp.MembershipV2_GetProductsResponse, error) {
	return productsResponse("p1"), nil
}

const watchStatusRPC = "/AnyPaymentProcessingV2/WatchStatus"

// withoutWatchStatus is the service description of a node built before the
// call existed: every method but WatchStatus
type withoutWatchStatus struct {
	psp.DRPCAnyPaymentProcessingV2Description
}

func (d withoutWatchStatus) NumMethods() int {
	return d.DRPCAnyPaymentProcessingV2Description.NumMethods() - 1
}

func (d withoutWatchStatus) Method(n int) (string, drpc.Encoding, drpc.Receiver, interface{}, bool) {
	for i, kept := 0, 0; ; i++ {
		rpc, enc, receiver, method, ok := d.DRPCAnyPaymentProcessingV2Description.Method(i)
		if !ok {
			return "", nil, nil, nil, false
		}
		if rpc == watchStatusRPC {
			continue
		}
		if kept == n {
			return rpc, enc, receiver, method, true
		}
		kept++
	}
}

// TestStatusWatchUnsupportedNode runs the real payment client over DRPC
// against a node without the stream
func TestStatusWatchUnsupportedNode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		register func(server *rpctest.TestServer, node *oldPaymentNode) error
	}{
		{name: "a node built without the call", register: func(server *rpctest.TestServer, node *oldPaymentNode) error {
			return server.Register(node, withoutWatchStatus{})
		}},
		{name: "a node built with the call and no handler", register: func(server *rpctest.TestServer, node *oldPaymentNode) error {
			return psp.DRPCRegisterAnyPaymentProcessingV2(server, node)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: forced polls 50ms apart, and one connection to the node
			prev := forceRefreshInterval
			forceRefreshInterval = 50 * time.Millisecond
			t.Cleanup(func() { forceRefreshInterval = prev })

			node := &oldPaymentNode{ids: []string{"p1"}}
			server := rpctest.NewTestServer()
			require.NoError(t, tc.register(server, node))
			nc := mock_nodeconf.NewMockService(gomock.NewController(t))
			nc.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
			nc.EXPECT().Init(gomock.Any()).Return(nil).AnyTimes()
			nc.EXPECT().Run(gomock.Any()).Return(nil).AnyTimes()
			nc.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()
			nc.EXPECT().PaymentProcessingNodePeers().Return([]string{"pp1"}).AnyTimes()
			nodePeer, err := server.Dial("pp1")
			require.NoError(t, err)
			t.Cleanup(func() { _ = nodePeer.Close() })
			testPool := rpctest.NewTestPool().WithServer(server)
			require.NoError(t, testPool.AddPeer(ctx, nodePeer))
			require.Equal(t, pool.CName, testPool.Name())
			fx := newFixture(t, withV2(), withRealCache(t.TempDir()), withPPClient2(ppclient2.New(), testPool, nc))
			defer fx.finish(t)
			// both resources are known, so only the node's next answer is a change
			_, err = fx.getStatus(t, true)
			require.NoError(t, err)
			_, err = fx.getProducts(t, true)
			require.NoError(t, err)
			published := len(fx.events.all())

			// when: a forced window
			fx.forceRefreshV2(30 * time.Minute)

			// then: the node refuses on the first Recv, and the client has no other node to offer
			require.Eventually(t, func() bool { return fx.watchStat(t).Fails["unsupported"] == 2 }, watchTestTimeout, time.Millisecond)
			stat := fx.watchStat(t)
			assert.Equal(t, "backoff", stat.State)
			assert.Equal(t, int64(1), stat.Opens, "an old node refuses on the first Recv, not on the open")
			assert.InDelta(t, 1800, stat.WindowLeftSec, 5)
			// and the first forced poll has found nothing new
			require.Eventually(t, func() bool { return fx.refreshCtrlV2.forcedState().hasLastForcedFetch }, watchTestTimeout, time.Millisecond)
			served := node.statusServed()
			require.Empty(t, fx.events.all()[published:])
			require.True(t, fx.refreshCtrlV2.intent(forceOriginPurchase).active)

			// when: the node's status changes
			node.setProducts("p1", "p2")

			// then: forced polling alone publishes it and stops on it, as before
			require.Eventually(t, func() bool {
				for _, m := range fx.events.all()[published:] {
					if up := m.GetMembershipV2Update(); up != nil && len(up.Data.Products) == 2 {
						return true
					}
				}
				return false
			}, watchTestTimeout, 5*time.Millisecond)
			require.Eventually(t, func() bool { return fx.refreshCtrlV2.stats.stoppedOnChange.Load() == 1 }, watchTestTimeout, time.Millisecond)
			assert.Greater(t, node.statusServed(), served, "a forced poll after the first one found it")
			stat = fx.watchStat(t)
			assert.Equal(t, int64(2), stat.Fails["unsupported"], "no retry within 5 min")
			assert.Equal(t, int64(1), stat.Opens)
			assert.Zero(t, stat.Events["Snapshot"])
			assert.Zero(t, fx.hintAttempts(), "no hint without a stream")
		})
	}
}
