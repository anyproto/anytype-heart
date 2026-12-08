package techspace

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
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

// accountObjectFixture is a tech space that has not run yet, over an object
// cache that counts what a run does to the account Object.
type accountObjectFixture struct {
	*techSpace
	techCore    *mock_commonspace.MockSpace
	objectCache *mock_objectcache.MockCache

	mu sync.Mutex
	// opens is the answers the cache gives to opening the account Object,
	// one per attempt; the last one repeats
	opens []error
	// attempts counts the opens, with the peer each one asked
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
		opens:       opens,
	}
	fx.techCore.EXPECT().Id().Return(testTechSpaceId).AnyTimes()
	fx.objectCache.EXPECT().DeriveTreePayload(mock.Anything, mock.Anything).Return(treestorage.TreeStorageCreatePayload{
		RootRawChange: &treechangeproto.RawTreeChangeWithId{Id: accountObjectId},
	}, nil).Maybe()
	fx.objectCache.EXPECT().GetObject(mock.Anything, accountObjectId).RunAndReturn(func(ctx context.Context, _ string) (editorsb.SmartBlock, error) {
		peerId, _ := peer.CtxPeerId(ctx)
		fx.mu.Lock()
		fx.attempts = append(fx.attempts, peerId)
		answer := fx.opens[min(len(fx.attempts), len(fx.opens))-1]
		fx.mu.Unlock()
		if errors.Is(answer, errHangs) {
			// a stream nobody answers: only the attempt's own deadline ends it
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, answer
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

// errHangs makes an attempt to open the account Object hang until its
// context ends.
var errHangs = errors.New("hangs")

func (fx *accountObjectFixture) attemptCount() int {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return len(fx.attempts)
}

func TestAccountObjectOnRun(t *testing.T) {
	t.Run("an existing account opens its account Object through the responsible peers", func(t *testing.T) {
		// given
		fx := newAccountObjectFixture(t, nil)
		want := []string{peer.CtxResponsiblePeers}

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.attempts)
		assert.Zero(t, fx.created.Load())
	})
	t.Run("an existing account waits past a timed-out open and never creates", func(t *testing.T) {
		// given: two attempts hang until their deadline, the third succeeds
		fx := newAccountObjectFixture(t, errHangs, errHangs, nil)

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, 3, fx.attemptCount())
		assert.Zero(t, fx.created.Load(), "the account Object was created for an existing account")
	})
	t.Run("a transient error is retried", func(t *testing.T) {
		// given
		fx := newAccountObjectFixture(t, errors.New("stream closed"), treechangeproto.ErrGetTree, nil)

		// when
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, false)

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
		go func() { done <- fx.Run(ctx, fx.techCore, fx.objectCache, false) }()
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
		go func() { done <- fx.Run(context.Background(), fx.techCore, fx.objectCache, false) }()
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
		err := fx.Run(context.Background(), fx.techCore, fx.objectCache, true)

		// then
		require.NoError(t, err)
		assert.EqualValues(t, 1, fx.created.Load())
		assert.Zero(t, fx.attemptCount())
	})
}
