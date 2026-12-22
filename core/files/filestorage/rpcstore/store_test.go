package rpcstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/accountservice/mock_accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/consensus/consensusproto/consensuserr"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

var ctx = context.Background()

func TestStore_Put(t *testing.T) {
	fx := newFixture(t)
	defer fx.Finish(t)

	bs := []blocks.Block{
		blocks.NewBlock([]byte{'1'}),
		blocks.NewBlock([]byte{'2'}),
		blocks.NewBlock([]byte{'3'}),
	}
	err := fx.AddToFile(ctx, "", "", bs)
	assert.NoError(t, err)
	for _, b := range bs {
		assert.NotNil(t, fx.serv.data[string(b.Cid().Bytes())])
	}
}

func TestStore_DeleteFiles(t *testing.T) {
	fx := newFixture(t)
	defer fx.Finish(t)
	bs := []blocks.Block{
		blocks.NewBlock([]byte{'1'}),
	}
	require.NoError(t, fx.AddToFile(ctx, "spaceId", "fileId", bs))
	assert.Len(t, fx.serv.data, 1)
	assert.Len(t, fx.serv.files, 1)
	require.NoError(t, fx.DeleteFiles(ctx, "spaceId", "fileId"))
	assert.Len(t, fx.serv.files, 0)
}

func TestStore_Get(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.Finish(t)
		bs := []blocks.Block{
			blocks.NewBlock([]byte{'1'}),
		}
		err := fx.AddToFile(ctx, "", "", bs)
		require.NoError(t, err)
		b, err := fx.Get(ctx, bs[0].Cid())
		require.NoError(t, err)
		assert.Equal(t, []byte{'1'}, b.RawData())
	})
	t.Run("not found", func(t *testing.T) {
		fx := newFixture(t)
		defer fx.Finish(t)
		bs := []blocks.Block{
			blocks.NewBlock([]byte{'1'}),
		}
		b, err := fx.Get(ctx, bs[0].Cid())
		assert.Nil(t, b)
		assert.ErrorIs(t, err, format.ErrNotFound{})
	})
}

func TestStore_GetMany(t *testing.T) {
	fx := newFixture(t)
	defer fx.Finish(t)

	bs := []blocks.Block{
		blocks.NewBlock([]byte{'1'}),
		blocks.NewBlock([]byte{'2'}),
		blocks.NewBlock([]byte{'3'}),
	}
	err := fx.AddToFile(ctx, "", "", bs)
	assert.NoError(t, err)

	res := fx.GetMany(ctx, []cid.Cid{
		bs[0].Cid(),
		bs[1].Cid(),
		bs[2].Cid(),
	})
	var resBlocks []blocks.Block
	for b := range res {
		resBlocks = append(resBlocks, b)
	}
	require.Len(t, resBlocks, 3)
	sort.Slice(resBlocks, func(i, j int) bool {
		return string(resBlocks[i].RawData()) < string(resBlocks[j].RawData())
	})
	assert.Equal(t, bs, resBlocks)
}

func TestStore_doNodeReserved_TimeoutUnblocksMutex(t *testing.T) {
	// Regression test for GO-7267: a stuck reserved RPC would hold s.mu
	// indefinitely, wedging every other metadata caller. doNodeReserved must
	// bound the inner call by reservedCallTimeout, return a deadline error,
	// and reset the reserved conn so subsequent callers can proceed.
	prev := reservedCallTimeout
	reservedCallTimeout = 100 * time.Millisecond
	t.Cleanup(func() { reservedCallTimeout = prev })

	fx := newFixture(t)
	defer fx.Finish(t)

	// Make every SpaceInfo handler block until release is signalled
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	fx.serv.setSpaceInfoHook(func(ctx context.Context) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	// 1) The first call must return within ~timeout with a deadline error, not hang.
	start := time.Now()
	_, err := fx.SpaceInfo(ctx, "spaceA")
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded),
		"expected context.DeadlineExceeded, got %v", err)
	assert.Less(t, elapsed, 2*time.Second, "first call must respect reservedCallTimeout")

	// 2) reservedConn must be reset after a deadline-induced failure so the next caller
	// starts from a fresh sub-conn rather than reusing one whose stream we abandoned.
	fx.store.mu.Lock()
	resetOk := fx.store.reservedConn == nil
	fx.store.mu.Unlock()
	assert.True(t, resetOk, "reservedConn must be reset after deadline timeout")

	// 3) The mutex must be released so other callers aren't wedged.
	// Fire two concurrent SpaceInfo calls and verify both unblock within ~2 windows.
	results := make(chan time.Duration, 2)
	for i := 0; i < 2; i++ {
		go func() {
			t0 := time.Now()
			_, _ = fx.SpaceInfo(ctx, "spaceB")
			results <- time.Since(t0)
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case d := <-results:
			assert.Less(t, d, 2*time.Second, "follow-up calls must not wedge")
		case <-time.After(3 * time.Second):
			t.Fatal("doNodeReserved still wedged after timeout fix")
		}
	}
}

// countingPeer counts the reserved connections taken from a peer and given back.
type countingPeer struct {
	peer.Peer
	acquired, released atomic.Int32
}

func (p *countingPeer) AcquireDrpcConn(ctx context.Context) (drpc.Conn, error) {
	p.acquired.Add(1)
	return p.Peer.AcquireDrpcConn(ctx)
}

func (p *countingPeer) ReleaseDrpcConn(ctx context.Context, conn drpc.Conn) {
	p.released.Add(1)
	p.Peer.ReleaseDrpcConn(ctx, conn)
}

func TestStore_doNodeReserved_NodeErrorGivesConnBack(t *testing.T) {
	// given: the node answers every space info with an error of its own
	fx := newFixture(t)
	defer fx.Finish(t)
	fx.serv.setSpaceInfoHook(func(ctx context.Context) error { return consensuserr.ErrLogNotFound })
	addPeer := func(id string) *countingPeer {
		p, err := fx.rserv.Dial(id)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		counting := &countingPeer{Peer: p}
		require.NoError(t, fx.store.pool.AddPeer(ctx, counting))
		return counting
	}
	nodeA := addPeer(fx.filePeers[5])

	// when
	_, err := fx.SpaceInfo(ctx, "spaceA")

	// then: the working connection is back in its peer, not left active there
	require.ErrorIs(t, err, consensuserr.ErrLogNotFound)
	assert.Equal(t, int32(1), nodeA.released.Load())

	// when: another file node comes first now (GetOneOf takes the first one known)
	nodeB := addPeer(fx.filePeers[0])
	_, err = fx.SpaceInfo(ctx, "spaceA")

	// then: the next call picked the file node again
	require.ErrorIs(t, err, consensuserr.ErrLogNotFound)
	assert.Equal(t, int32(1), nodeB.acquired.Load())
	assert.Equal(t, int32(1), nodeA.acquired.Load())
}

// TestStore_LocalPeerStallOverRealDrpc runs the local peer path over a real
// drpc connection (rpctest, yamux over net.Pipe): it proves that the conn
// any-sync hands out exposes BytesRead (so the watchdog is armed in
// production, not the fallback cap), that a well-formed request is served by
// the local peer, that a silent handler is cut by the stall window, that the
// peer is struck and that Get then falls back to the node.
func TestStore_LocalPeerStallOverRealDrpc(t *testing.T) {
	prevStall, prevTick := localPeerStallTimeout, localPeerStallCheckInterval
	localPeerStallTimeout, localPeerStallCheckInterval = 200*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { localPeerStallTimeout, localPeerStallCheckInterval = prevStall, prevTick })

	fx := newFixture(t)
	defer fx.Finish(t)
	const localPeerId = "local-peer"
	// rpctest's pool dials a fresh, untracked peer on every Get of an unknown
	// id and never closes it: register real peers so every call below goes
	// through them, and close them at the end
	addPeer := func(id string) peer.Peer {
		p, err := fx.rserv.Dial(id)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		require.NoError(t, fx.store.pool.AddPeer(ctx, p))
		return p
	}
	localPeer := addPeer(localPeerId)
	addPeer(fx.filePeers[0]) // GetOneOf returns the first registered id
	fx.store.peerStore.UpdateLocalPeer(localPeerId, []string{"spaceA"})
	b := blocks.NewBlock([]byte("payload"))
	require.NoError(t, fx.AddToFile(ctx, "spaceA", "fileA", []blocks.Block{b}))

	// the conn of the peer the fetch will use must carry the counter
	p, err := fx.store.pool.Get(ctx, localPeerId)
	require.NoError(t, err)
	require.Same(t, localPeer, p, "the fetch must use the registered peer")
	conn, err := p.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	_, hasCounter := conn.(bytesReader)
	p.ReleaseDrpcConn(ctx, conn)
	require.True(t, hasCounter, "any-sync sub-conn must expose BytesRead")

	spaceCtx := fileblockstore.CtxWithSpaceId(ctx, "spaceA")
	type result struct {
		data []byte
		err  error
	}

	// a healthy local fetch: the request reaches the handler intact
	var seen []*fileproto.BlockGetRequest
	var seenMu sync.Mutex
	fx.serv.setBlockGetHook(func(_ context.Context, req *fileproto.BlockGetRequest) error {
		seenMu.Lock()
		defer seenMu.Unlock()
		seen = append(seen, req)
		return nil
	})
	data, err := fx.store.getFromLocalPeers(spaceCtx, "spaceA", b.Cid())
	require.NoError(t, err)
	assert.Equal(t, b.RawData(), data)
	seenMu.Lock()
	require.Len(t, seen, 1)
	assert.Equal(t, "spaceA", seen[0].SpaceId)
	assert.Equal(t, b.Cid().Bytes(), seen[0].Cid)
	assert.False(t, seen[0].Wait)
	seenMu.Unlock()
	fx.store.bannedMu.Lock()
	_, struck := fx.store.bannedLocalMap[localPeerId]
	fx.store.bannedMu.Unlock()
	require.False(t, struck)

	// the next BlockGet (the local peer's) never answers; later ones do
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var calls atomic.Int32
	fx.serv.setBlockGetHook(func(ctx context.Context, _ *fileproto.BlockGetRequest) error {
		if calls.Add(1) > 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	})

	res := make(chan result, 1)
	start := time.Now()
	go func() {
		data, err := fx.store.getFromLocalPeers(spaceCtx, "spaceA", b.Cid())
		res <- result{data, err}
	}()
	select {
	case r := <-res:
		require.ErrorIs(t, r.err, errLocalPeerStalled)
		assert.Less(t, time.Since(start), 3*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("silent local fetch was not cancelled")
	}
	fx.store.bannedMu.Lock()
	ban, struck := fx.store.bannedLocalMap[localPeerId]
	fx.store.bannedMu.Unlock()
	require.True(t, struck)
	assert.Equal(t, 1, ban.strikes)
	// the stall cuts one sub-conn, not the peer
	assert.False(t, localPeer.IsClosed(), "a stalled fetch must not close the local peer")

	getCtx, cancel := context.WithTimeout(spaceCtx, 5*time.Second)
	defer cancel()
	got, err := fx.Get(getCtx, b.Cid())
	require.NoError(t, err)
	assert.Equal(t, b.RawData(), got.RawData())

	// once the ban is lifted the same peer serves the next local fetch
	fx.store.resetLocalPeer(localPeerId)
	data, err = fx.store.getFromLocalPeers(getCtx, "spaceA", b.Cid())
	require.NoError(t, err)
	assert.Equal(t, b.RawData(), data)
	p, err = fx.store.pool.Get(ctx, localPeerId)
	require.NoError(t, err)
	assert.Same(t, localPeer, p, "the local peer must not have been replaced")
	assert.False(t, localPeer.IsClosed())
}

func TestStore_AddAsync(t *testing.T) {
	fx := newFixture(t)
	defer fx.Finish(t)

	bs := []blocks.Block{
		blocks.NewBlock([]byte{'1'}),
		blocks.NewBlock([]byte{'2'}),
		blocks.NewBlock([]byte{'3'}),
	}
	err := fx.AddToFile(ctx, "", "", bs[:1])
	assert.NoError(t, err)

	require.NoError(t, fx.AddToFile(ctx, "", "", bs))
}

// withGrants registers the grants fixture, so that the service finds it at its Init.
func withGrants(grants *syncgrantstest.Fixture) func(fx *fixture) {
	return func(fx *fixture) { grants.Register(fx.a) }
}

func newFixture(t *testing.T, opts ...func(fx *fixture)) *fixture {
	ctrl := gomock.NewController(t)
	fx := &fixture{
		a: new(app.App),
		s: New().(*service),
		serv: &testServer{
			data:  make(map[string][]byte),
			files: make(map[string][][]byte),
		},
		ctrl:     ctrl,
		nodeConf: mock_nodeconf.NewMockService(ctrl),
	}

	var filePeers []string
	for i := 0; i < 11; i++ {
		filePeers = append(filePeers, fmt.Sprint(i))
	}
	fx.filePeers = filePeers
	rserv := rpctest.NewTestServer()
	fx.rserv = rserv
	require.NoError(t, fileproto.DRPCRegisterFile(rserv.Mux, fx.serv))

	fx.nodeConf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	fx.nodeConf.EXPECT().Init(fx.a).AnyTimes()
	fx.nodeConf.EXPECT().Run(ctx).AnyTimes()
	fx.nodeConf.EXPECT().Close(ctx).AnyTimes()
	fx.nodeConf.EXPECT().FilePeers().Return(filePeers).AnyTimes()

	for _, opt := range opts {
		opt(fx)
	}
	fx.a.Register(fx.s).
		Register(mock_accountservice.NewAccountServiceWithAccount(fx.ctrl, &accountdata.AccountKeys{})).
		Register(rpctest.NewTestPool().WithServer(rserv)).
		Register(fx.nodeConf).
		Register(peerstore.New())
	require.NoError(t, fx.a.Start(ctx))
	fx.store = fx.s.NewStore().(*store)
	return fx
}

type fixture struct {
	*store
	s        *service
	a        *app.App
	serv     *testServer
	ctrl     *gomock.Controller
	nodeConf *mock_nodeconf.MockService
	// rserv dials peers served by serv
	rserv     *rpctest.TestServer
	filePeers []string
}

func (fx *fixture) Finish(t *testing.T) {
	assert.NoError(t, fx.store.Close())
	assert.NoError(t, fx.a.Close(ctx))
	fx.ctrl.Finish()
}

type testServer struct {
	mu    sync.Mutex
	data  map[string][]byte
	files map[string][][]byte
	// spaceInfoHook, if set, runs at the start of SpaceInfo. Tests use it
	// to simulate a hung server (block until ctx is canceled).
	// Always read/write under mu — races trip -race otherwise.
	spaceInfoHook func(ctx context.Context) error
	// blockGetHook, if set, runs at the start of BlockGet (outside mu).
	blockGetHook func(ctx context.Context, req *fileproto.BlockGetRequest) error
	// writeErr, if set, answers BlockPush, BlockPushMany and BlocksBind; checkErr BlocksCheck.
	writeErr, checkErr error
	// deleteErr, if set, answers FilesDelete.
	deleteErr error
}

func (t *testServer) answerWith(writeErr, checkErr error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeErr, t.checkErr = writeErr, checkErr
}

func (t *testServer) setSpaceInfoHook(f func(ctx context.Context) error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spaceInfoHook = f
}

func (t *testServer) setBlockGetHook(f func(ctx context.Context, req *fileproto.BlockGetRequest) error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.blockGetHook = f
}

func (t *testServer) BlockPushMany(ctx2 context.Context, request *fileproto.BlockPushManyRequest) (*fileproto.Ok, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.writeErr != nil {
		return nil, t.writeErr
	}
	return nil, fileprotoerr.ErrForbidden
}

func (t *testServer) FilesGet(request *fileproto.FilesGetRequest, stream fileproto.DRPCFile_FilesGetStream) error {
	return fileprotoerr.ErrForbidden
}

func (t *testServer) AccountLimitSet(ctx context.Context, request *fileproto.AccountLimitSetRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (t *testServer) SpaceLimitSet(ctx context.Context, request *fileproto.SpaceLimitSetRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (t *testServer) BlockGet(ctx context.Context, req *fileproto.BlockGetRequest) (resp *fileproto.BlockGetResponse, err error) {
	t.mu.Lock()
	hook := t.blockGetHook
	t.mu.Unlock()
	if hook != nil {
		if err = hook(ctx, req); err != nil {
			return nil, err
		}
	}
	// like the peer-side handler (filestorage rpcHandler.BlockGet)
	if _, err = cid.Cast(req.Cid); err != nil {
		return nil, fmt.Errorf("cast cid: %w", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if data, ok := t.data[string(req.Cid)]; ok {
		return &fileproto.BlockGetResponse{
			Cid:  req.Cid,
			Data: data,
		}, nil
	} else {
		return nil, fileprotoerr.ErrCIDNotFound
	}
}

func (t *testServer) BlockPush(ctx context.Context, req *fileproto.BlockPushRequest) (*fileproto.Ok, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.writeErr != nil {
		return nil, t.writeErr
	}
	t.data[string(req.Cid)] = req.Data
	fcids := t.files[req.FileId]
	t.files[req.FileId] = append(fcids, req.Cid)
	return &fileproto.Ok{}, nil
}

func (t *testServer) BlocksCheck(ctx context.Context, req *fileproto.BlocksCheckRequest) (resp *fileproto.BlocksCheckResponse, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.checkErr != nil {
		return nil, t.checkErr
	}
	resp = &fileproto.BlocksCheckResponse{}
	for _, c := range req.Cids {
		status := fileproto.AvailabilityStatus_NotExists
		if _, ok := t.data[string(c)]; ok {
			status = fileproto.AvailabilityStatus_Exists
		}
		resp.BlocksAvailability = append(resp.BlocksAvailability, &fileproto.BlockAvailability{
			Cid:    c,
			Status: status,
		})
	}
	return
}

func (t *testServer) BlocksBind(ctx context.Context, req *fileproto.BlocksBindRequest) (*fileproto.Ok, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.writeErr != nil {
		return nil, t.writeErr
	}
	t.files[req.FileId] = append(t.files[req.FileId], req.Cids...)
	return &fileproto.Ok{}, nil
}

func (t *testServer) FilesDelete(ctx context.Context, req *fileproto.FilesDeleteRequest) (*fileproto.FilesDeleteResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.deleteErr != nil {
		return nil, t.deleteErr
	}
	for _, fileId := range req.FileIds {
		delete(t.files, fileId)
	}
	return &fileproto.FilesDeleteResponse{}, nil
}

func (t *testServer) BlockDeleteUnbound(ctx context.Context, req *fileproto.BlockDeleteUnboundRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (t *testServer) FilesInfo(ctx context.Context, req *fileproto.FilesInfoRequest) (*fileproto.FilesInfoResponse, error) {
	resp := &fileproto.FilesInfoResponse{}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, fileId := range req.FileIds {
		resp.FilesInfo = append(resp.FilesInfo, &fileproto.FileInfo{
			FileId:     fileId,
			UsageBytes: uint64(len(t.files[fileId])),
			CidsCount:  uint32(len(t.files[fileId])),
		})
	}
	return resp, nil
}

func (t *testServer) SpaceInfo(ctx context.Context, req *fileproto.SpaceInfoRequest) (*fileproto.SpaceInfoResponse, error) {
	t.mu.Lock()
	hook := t.spaceInfoHook
	t.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	resp := &fileproto.SpaceInfoResponse{
		LimitBytes: 99999999,
	}
	for _, b := range t.data {
		resp.TotalUsageBytes += uint64(len(b))
		resp.CidsCount++
	}
	resp.FilesCount = uint64(len(t.files))
	return resp, nil
}

func (t *testServer) AccountInfo(ctx context.Context, req *fileproto.AccountInfoRequest) (*fileproto.AccountInfoResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	resp := &fileproto.AccountInfoResponse{
		LimitBytes: 99999999,
	}
	for _, b := range t.data {
		resp.TotalUsageBytes += uint64(len(b))
		resp.TotalCidsCount++
	}
	return resp, nil
}

func (t *testServer) Check(ctx context.Context, req *fileproto.CheckRequest) (*fileproto.CheckResponse, error) {
	return &fileproto.CheckResponse{AllowWrite: true}, nil
}
