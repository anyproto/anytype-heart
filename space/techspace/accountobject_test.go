package techspace

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	editorsb "github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache/mock_objectcache"
	"github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
)

// fakeAccountObject is an account Object as the wait reads it.
type fakeAccountObject struct {
	AccountObject
	analyticsId string
}

func (f *fakeAccountObject) Lock()                           {}
func (f *fakeAccountObject) Unlock()                         {}
func (f *fakeAccountObject) Tree() objecttree.ObjectTree     { return nil }
func (f *fakeAccountObject) GetAnalyticsId() (string, error) { return f.analyticsId, nil }

// realAccountObject is an account Object something was written to.
func realAccountObject(_ *testing.T) AccountObject {
	return &fakeAccountObject{analyticsId: "analytics-id"}
}

func accountObjectWith(_ *testing.T, analyticsId string) AccountObject {
	return &fakeAccountObject{analyticsId: analyticsId}
}

// errEmptyRoot makes an open return an account Object nothing was written to.
var errEmptyRoot = errors.New("empty root")

// errHangs makes an attempt to open the account Object hang until its
// context ends.
var errHangs = errors.New("hangs")

type countingTreeSyncer struct {
	treesyncer.TreeSyncer
	started atomic.Int32
}

func (c *countingTreeSyncer) StartSync() { c.started.Add(1) }

// accountObjectFixture is a tech space that has not run yet, over an object
// cache that counts what a run does to the account Object.
type accountObjectFixture struct {
	*techSpace
	techCore    *mock_commonspace.MockSpace
	objectCache *mock_objectcache.MockCache
	treeSyncer  *countingTreeSyncer

	mu sync.Mutex
	// opens is the answers to opening the account Object through the
	// responsible peers, one per attempt; the last one repeats
	opens []error
	// byPeer is the answer of each peer asked by name; a peer not listed
	// answers that it does not have the tree
	byPeer map[string]error
	// attempts is the peer each open asked, in order
	attempts []string
	// created counts the account Objects created
	created atomic.Int32
}

func newAccountObjectFixture(t *testing.T, opens ...error) *accountObjectFixture {
	t.Helper()
	timeout, retryMin, retryMax := accountObjectAttemptTimeout, accountObjectRetryMin, accountObjectRetryMax
	accountObjectAttemptTimeout, accountObjectRetryMin, accountObjectRetryMax = 200*time.Millisecond, time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() {
		accountObjectAttemptTimeout, accountObjectRetryMin, accountObjectRetryMax = timeout, retryMin, retryMax
	})
	fx := &accountObjectFixture{
		techSpace:   New().(*techSpace),
		techCore:    mock_commonspace.NewMockSpace(gomock.NewController(t)),
		objectCache: mock_objectcache.NewMockCache(t),
		treeSyncer:  &countingTreeSyncer{},
		opens:       opens,
		byPeer:      map[string]error{},
	}
	fx.techCore.EXPECT().Id().Return(testTechSpaceId).AnyTimes()
	fx.techCore.EXPECT().TreeSyncer().Return(fx.treeSyncer).AnyTimes()
	fx.objectCache.EXPECT().DeriveTreePayload(mock.Anything, mock.Anything).Return(treestorage.TreeStorageCreatePayload{
		RootRawChange: &treechangeproto.RawTreeChangeWithId{Id: accountObjectId},
	}, nil).Maybe()
	fx.objectCache.EXPECT().GetObject(mock.Anything, accountObjectId).RunAndReturn(func(ctx context.Context, _ string) (editorsb.SmartBlock, error) {
		peerId, _ := peer.CtxPeerId(ctx)
		fx.mu.Lock()
		fx.attempts = append(fx.attempts, peerId)
		var answer error
		if peerId == peer.CtxResponsiblePeers {
			asked := 0
			for _, id := range fx.attempts {
				if id == peer.CtxResponsiblePeers {
					asked++
				}
			}
			answer = fx.opens[min(asked, len(fx.opens))-1]
		} else if peerAnswer, ok := fx.byPeer[peerId]; ok {
			answer = peerAnswer
		} else {
			answer = treechangeproto.ErrGetTree
		}
		fx.mu.Unlock()
		switch {
		case errors.Is(answer, errHangs):
			// a stream nobody answers: only the attempt's own deadline ends it
			<-ctx.Done()
			return nil, ctx.Err()
		case errors.Is(answer, errEmptyRoot):
			return accountObjectWith(t, ""), nil
		case answer != nil:
			return nil, answer
		}
		return realAccountObject(t), nil
	}).Maybe()
	fx.objectCache.EXPECT().DeriveTreeObject(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, params objectcache.TreeDerivationParams) (editorsb.SmartBlock, error) {
		if params.Key.SmartblockType() == smartblock.SmartBlockTypeAccountObject {
			fx.created.Add(1)
		}
		return nil, nil
	}).Maybe()
	t.Cleanup(func() { _ = fx.Close(context.Background()) })
	return fx
}

func (fx *accountObjectFixture) attemptCount() int {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return len(fx.attempts)
}

func (fx *accountObjectFixture) asked() []string {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]string(nil), fx.attempts...)
}

func wait() AccountObjectStart { return AccountObjectStart{} }

func TestAccountObjectOnRun(t *testing.T) {
	t.Run("an existing account opens its account Object through the responsible peers", func(t *testing.T) {
		// given
		fx := newAccountObjectFixture(t, nil)
		want := []string{peer.CtxResponsiblePeers}

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, wait())

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.asked())
		assert.Zero(t, fx.created.Load())
		assert.Zero(t, fx.treeSyncer.started.Load(), "an Object that is there starts nothing early")
	})
	t.Run("an existing account waits past a timed-out open and never creates", func(t *testing.T) {
		// given: two attempts hang until their deadline, the third succeeds
		fx := newAccountObjectFixture(t, errHangs, errHangs, nil)

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, wait())

		// then
		require.NoError(t, err)
		assert.Equal(t, 3, fx.attemptCount())
		assert.Zero(t, fx.created.Load(), "the account Object was created for an existing account")
	})
	t.Run("a transient error is retried", func(t *testing.T) {
		// given
		fx := newAccountObjectFixture(t, errors.New("stream closed"), treechangeproto.ErrGetTree, nil)

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, wait())

		// then
		require.NoError(t, err)
		assert.Equal(t, 3, fx.attemptCount())
		assert.Zero(t, fx.created.Load())
	})
	t.Run("a cancelled start returns and creates nothing", func(t *testing.T) {
		// given: the account Object never arrives
		fx := newAccountObjectFixture(t, errors.New("no peer has it"))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)

		// when
		go func() { done <- fx.Run(ctx, fx.techCore, fx.objectCache, wait()) }()
		require.Eventually(t, func() bool { return fx.attemptCount() >= 3 }, 5*time.Second, time.Millisecond, "the wait gave up instead of retrying")
		cancel()

		// then
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after its context was cancelled")
		}
		assert.Zero(t, fx.created.Load())
	})
	t.Run("closing the tech space ends the wait", func(t *testing.T) {
		// given
		fx := newAccountObjectFixture(t, errors.New("no peer has it"))
		done := make(chan error, 1)

		// when
		go func() { done <- fx.Run(context.Background(), fx.techCore, fx.objectCache, wait()) }()
		require.Eventually(t, func() bool { return fx.attemptCount() >= 1 }, 5*time.Second, time.Millisecond)
		require.NoError(t, fx.Close(context.Background()))

		// then
		select {
		case err := <-done:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after the tech space was closed")
		}
		assert.Zero(t, fx.created.Load())
	})
	t.Run("a start that may create the account Object creates it without waiting", func(t *testing.T) {
		// given
		fx := newAccountObjectFixture(t, errors.New("not asked"))

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, AccountObjectStart{Create: true})

		// then
		require.NoError(t, err)
		assert.EqualValues(t, 1, fx.created.Load())
		assert.Zero(t, fx.attemptCount())
	})
}

func TestAccountObjectIsAskedFromEveryPeer(t *testing.T) {
	peers := func() ([]string, []string) { return []string{"lan", "device", "node"}, []string{"node"} }

	t.Run("a sibling that holds the Object is asked by name when the first peer lacks it", func(t *testing.T) {
		// given: asking "the responsible peers" reaches a node without the
		// Object every time; the device has it
		fx := newAccountObjectFixture(t, treechangeproto.ErrGetTree)
		fx.byPeer["device"] = nil
		want := []string{peer.CtxResponsiblePeers, "lan", "device"}

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, AccountObjectStart{Peers: peers})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.asked())
		assert.Zero(t, fx.created.Load())
	})
	t.Run("tree sync is started once the Object is not simply there", func(t *testing.T) {
		// given: nobody has it in the first pass, the device in the second
		fx := newAccountObjectFixture(t, treechangeproto.ErrGetTree)
		passes := 0
		start := AccountObjectStart{Peers: func() ([]string, []string) {
			passes++
			if passes == 2 {
				fx.mu.Lock()
				fx.byPeer["device"] = nil
				fx.mu.Unlock()
			}
			return peers()
		}}

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, start)
		fx.StartSync()

		// then
		require.NoError(t, err)
		assert.EqualValues(t, 1, fx.treeSyncer.started.Load(), "started early, and once")
	})
}

func TestEmptyAccountRootIsNotTheAccountObject(t *testing.T) {
	// given: a derived root an earlier start left on this device opens
	// locally; its changes arrive with head sync later
	fx := newAccountObjectFixture(t, errEmptyRoot, errEmptyRoot, nil)
	mayCreate := false
	start := AccountObjectStart{
		Peers:            func() ([]string, []string) { return []string{"node"}, []string{"node"} },
		MayCreateMissing: func(context.Context) bool { mayCreate = true; return true },
	}
	want := []string{peer.CtxResponsiblePeers, peer.CtxResponsiblePeers, peer.CtxResponsiblePeers}

	// when
	err := fx.Run(context.Background(), fx.techCore, fx.objectCache, start)

	// then: the wait went on until the real Object was there
	require.NoError(t, err)
	assert.Equal(t, want, fx.asked(), "a root that is here is not asked for again by name")
	assert.Zero(t, fx.created.Load())
	assert.False(t, mayCreate, "an empty local root is no node's answer")
	assert.EqualValues(t, 1, fx.treeSyncer.started.Load(), "head sync has to bring its changes")
}

func TestAccountObjectCreatedOnlyOnANodesAnswer(t *testing.T) {
	stalled := errors.New("stream closed")
	for _, tc := range []struct {
		name        string
		byPeer      map[string]error
		allowed     bool
		wantCreated int32
	}{
		{"a node that holds the tech space says the tree does not exist", map[string]error{"node": treechangeproto.ErrGetTree}, true, 1},
		{"a node says so and the connected device says so too", map[string]error{"node": treechangeproto.ErrGetTree, "device": treechangeproto.ErrGetTree}, true, 1},
		{"a node says so but a device did not answer", map[string]error{"node": treechangeproto.ErrGetTree, "device": stalled}, true, 0},
		{"only a device says the tree does not exist", map[string]error{"node": stalled, "device": treechangeproto.ErrGetTree}, true, 0},
		{"the node could not be reached", map[string]error{"node": context.DeadlineExceeded, "device": treechangeproto.ErrGetTree}, true, 0},
		{"the node does not hold the tech space", map[string]error{"node": spacesyncproto.ErrSpaceMissing}, true, 0},
		{"the decision says no", map[string]error{"node": treechangeproto.ErrGetTree}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newAccountObjectFixture(t, treechangeproto.ErrGetTree)
			fx.byPeer = tc.byPeer
			var peerList []string
			for _, id := range []string{"device", "node"} {
				if _, ok := tc.byPeer[id]; ok {
					peerList = append(peerList, id)
				}
			}
			start := AccountObjectStart{
				Peers:            func() ([]string, []string) { return peerList, []string{"node"} },
				MayCreateMissing: func(context.Context) bool { return tc.allowed },
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)

			// when
			go func() { done <- fx.Run(ctx, fx.techCore, fx.objectCache, start) }()

			// then
			if tc.wantCreated == 1 {
				require.NoError(t, <-done)
				assert.EqualValues(t, 1, fx.created.Load())
				return
			}
			// several passes over the peers, and still no creation
			require.Eventually(t, func() bool { return fx.attemptCount() >= 3*(1+len(peerList)) }, 5*time.Second, time.Millisecond)
			cancel()
			require.Error(t, <-done)
			assert.Zero(t, fx.created.Load())
		})
	}
}
