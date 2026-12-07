package spacecore

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool/mock_pool"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/mock_storage"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

func TestStockPoolResolvesSpaceProofOnExactConnection(t *testing.T) {
	ctrl := gomock.NewController(t)
	base := mock_pool.NewMockService(ctrl)
	routes := peerstore.NewAccountRoutes()
	p := &spacePeerPool{Service: base, space: "space", routes: routes}
	lan := &rpctest.MockPeer{Ctx: t.Context()}
	first := &rpctest.MockPeer{Ctx: peer.CtxWithPeerAddr(t.Context(), transport.Iroh+"://remote")}
	ids := []string{first.Id()}
	base.EXPECT().GetOneOf(gomock.Any(), ids).Return(lan, nil).Times(2)
	routes.Track(first)
	routes.Proof(first, []string{"other"}, "")
	got, err := p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, lan, got)
	routes.Proof(first, []string{"space"}, "")
	got, err = p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, first, got)
	held := context.WithValue(t.Context(), profileAttemptKey{}, &profileAttempt{space: p.space, device: first})
	next := &rpctest.MockPeer{Ctx: context.Background()}
	routes.Track(next)
	got, err = p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, lan, got)
	routes.Proof(next, []string{"space"}, "")
	_, err = p.GetOneOf(held, ids)
	require.ErrorIs(t, err, net.ErrUnableToConnect)
	got, err = p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, next, got)
}

type testTechSpace struct { // Only Id is used by account profile recovery.
	AnySpace
}

func (*testTechSpace) Id() string { return "tech" }

type profileTestPeer struct {
	rpctest.MockPeer
	id      string
	offline bool
}

func (p *profileTestPeer) Id() string { return p.id }
func (p *profileTestPeer) AcquireDrpcConn(context.Context) (drpc.Conn, error) {
	if p.offline {
		return nil, net.ErrUnableToConnect
	}
	return nil, nil
}

func TestStockAccountProfileTriesSupplierThenReadyDonors(t *testing.T) {
	supplier := &profileTestPeer{id: "supplier"}
	offline := &profileTestPeer{id: "offline", offline: true}
	lan := &profileTestPeer{id: "lan"}
	pool := &spacePeerPool{space: "tech", ready: func() []peer.Peer { return []peer.Peer{offline, lan} }}
	s := &AnySpace{Space: &testTechSpace{}, accountSupplier: supplier, profilePool: pool}
	var looked, opened []string
	var lanResult error
	open := func(ctx context.Context) error {
		id, err := peer.CtxPeerId(ctx)
		require.NoError(t, err)
		looked = append(looked, id)
		p, err := pool.GetOneOf(ctx, []string{id})
		require.NoError(t, err)
		return p.DoDrpc(ctx, func(drpc.Conn) error {
			opened = append(opened, id)
			if id == lan.Id() {
				return lanResult
			}
			return treechangeproto.ErrGetTree
		})
	}
	require.NoError(t, s.fetchAccountProfile(t.Context(), open))
	require.Equal(t, []string{"supplier", "offline", "lan"}, looked)
	require.Equal(t, []string{"supplier", "lan"}, opened)
	lanResult = treechangeproto.ErrGetTree
	err := s.fetchAccountProfile(t.Context(), open)
	require.ErrorIs(t, err, net.ErrUnableToConnect)
	require.ErrorIs(t, err, treechangeproto.ErrGetTree)
	validation := errors.New("invalid change")
	s.accountSupplier = lan
	looked = nil
	lanResult = validation
	require.ErrorIs(t, s.fetchAccountProfile(t.Context(), open), validation)
	require.Equal(t, []string{"lan"}, looked)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.fetchAccountProfile(ctx, open), context.Canceled)
}

func TestStockObjectLookupPreservesReadyLANWithSameID(t *testing.T) {
	lan := &rpctest.MockPeer{Ctx: peer.CtxWithPeerAddr(t.Context(), transport.Yamux+"://local")}
	device := &rpctest.MockPeer{Ctx: peer.CtxWithPeerAddr(t.Context(), transport.Iroh+"://remote")}
	routes := peerstore.NewAccountRoutes()
	routes.Track(device)
	routes.Proof(device, []string{"space"}, "")
	p := &spacePeerPool{space: "space", routes: routes}
	p.SetReadySpacePeers("space", func() []peer.Peer { return []peer.Peer{lan} })
	got, err := p.GetOneOf(t.Context(), []string{device.Id()})
	require.NoError(t, err)
	require.Same(t, lan, got)
	p.SetReadySpacePeers("space", func() []peer.Peer { return nil })
	got, err = p.GetOneOf(t.Context(), []string{device.Id()})
	require.NoError(t, err)
	require.Same(t, device, got)
}

func TestStockSpaceGrantRequiresValidRootMembershipAndExpectedHead(t *testing.T) {
	store := mock_storage.NewMockClientStorage(t)
	s := newKeyedService(t, 1, store)
	payload, err := s.deriveStoragePayload(spacedomain.SpaceTypeTech)
	require.NoError(t, err)
	id := payload.SpaceHeaderWithId.Id
	resp := &spacesyncproto.SpacePullResponse{Payload: &spacesyncproto.SpacePayload{
		SpaceHeader: payload.SpaceHeaderWithId, AclPayloadId: payload.AclWithId.Id, AclPayload: payload.AclWithId.Payload,
		SpaceSettingsPayloadId: payload.SpaceSettingsWithId.Id, SpaceSettingsPayload: payload.SpaceSettingsWithId.RawChange,
	}}
	verify := recordverifier.NewValidateFull()
	_, records, err := validateSpaceGrant(t.Context(), id, resp, s.accountKeys, verify, payload.AclWithId.Id)
	require.NoError(t, err)
	require.Empty(t, records)
	_, _, err = validateSpaceGrant(t.Context(), "wrong", resp, s.accountKeys, verify, "")
	require.ErrorIs(t, err, spacestorage.ErrIncorrectSpaceHeader)
	_, _, err = validateSpaceGrant(t.Context(), id, resp, s.accountKeys, verify, "missing-grant")
	require.ErrorIs(t, err, errMissingGrant)
	other := newKeyedService(t, 99, store)
	_, _, err = validateSpaceGrant(t.Context(), id, resp, other.accountKeys, verify, "")
	require.ErrorIs(t, err, list.ErrNoReadKey)
	resp.AclRecords = []*spacesyncproto.AclRecord{{Id: "bad", AclPayload: []byte("malformed")}}
	_, _, err = validateSpaceGrant(t.Context(), id, resp, s.accountKeys, verify, "")
	require.Error(t, err)
}

func TestAccountStreamSubscriptionRequiresCurrentConnectionProof(t *testing.T) {
	routes := peerstore.NewAccountRoutes()
	s := &service{accountRoutes: routes}
	first := &rpctest.MockPeer{Ctx: t.Context()}
	routes.Track(first)
	routes.Proof(first, []string{"A"}, "")
	handler := &streamOpener{spaceCore: s, accountPeer: first}
	require.Equal(t, []string{"A"}, handler.sharedSpaces([]string{"A", "B"}))
	next := &rpctest.MockPeer{}
	routes.Track(next)
	routes.Proof(next, []string{"B"}, "")
	require.Empty(t, handler.sharedSpaces([]string{"A", "B"}))
	handler.accountPeer = next
	require.Equal(t, []string{"B"}, handler.sharedSpaces([]string{"A", "B"}))
}

type countedBootstrapConn struct {
	drpc.Conn
	bytes atomic.Int64
}

func (c *countedBootstrapConn) BytesRead() int64 { return c.bytes.Load() }

type bootstrapTestPeer struct {
	rpctest.MockPeer
	conn drpc.Conn
}

func (p *bootstrapTestPeer) AcquireDrpcConn(context.Context) (drpc.Conn, error) { return p.conn, nil }

func TestBootstrapRPCBoundsIdleTimeAndPreservesProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &countedBootstrapConn{}
		p := &bootstrapTestPeer{conn: counter}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		err := bootstrapRPC(ctx, p, func(call context.Context, _ drpc.Conn) error {
			for range 15 {
				time.Sleep(time.Second)
				counter.bytes.Add(100)
				if call.Err() != nil {
					return call.Err()
				}
			}
			return nil
		})
		require.NoError(t, err)
		began := time.Now()
		err = bootstrapRPC(ctx, p, func(call context.Context, _ drpc.Conn) error { <-call.Done(); return call.Err() })
		require.ErrorIs(t, err, net.ErrUnableToConnect)
		require.Less(t, time.Since(began), 14*time.Second)
		require.NoError(t, ctx.Err())
	})
}

type queuedStreamPool struct {
	streampool.StreamPool
	queued streampool.PeerGetter
}

func (p *queuedStreamPool) Send(_ context.Context, _ drpc.Message, get streampool.PeerGetter) error {
	p.queued = get
	return nil
}
func TestQueuedAccountUpdateCannotMoveToReauthenticatedDevice(t *testing.T) {
	routes := peerstore.NewAccountRoutes()
	first, next := &rpctest.MockPeer{Ctx: t.Context()}, &rpctest.MockPeer{}
	routes.Track(first)
	routes.Proof(first, []string{"A"}, "")
	queue := &queuedStreamPool{}
	old := &accountStreamPool{device: first, streams: queue}
	require.NoError(t, old.send(t.Context(), "A", first, nil, routes))
	require.ErrorIs(t, old.send(t.Context(), "B", first, nil, routes), net.ErrUnableToConnect)
	require.ErrorIs(t, old.send(t.Context(), "A", next, nil, routes), net.ErrUnableToConnect)
	routes.Track(next)
	routes.Proof(next, []string{"A"}, "")
	_, err := queue.queued(t.Context())
	require.ErrorIs(t, err, net.ErrUnableToConnect)
	fresh := &accountStreamPool{device: next, streams: queue}
	require.NoError(t, fresh.send(t.Context(), "A", next, nil, routes))
	peers, err := queue.queued(t.Context())
	require.NoError(t, err)
	require.Same(t, next, peers[0])
}
