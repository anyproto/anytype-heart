package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/api/core/mock_apicore"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

var v1CacheKinds = []string{"participants", "properties", "tags", "types"}

// subscriptionLog records the subscribe and unsubscribe calls of the v1
// caches.
type subscriptionLog struct {
	mu           sync.Mutex
	subscribed   []string
	unsubscribed []string
	// beforeUnsubscribe, when set, runs at the start of every Unsubscribe.
	beforeUnsubscribe func()
}

// take returns the ids subscribed and unsubscribed since the last take,
// sorted.
func (l *subscriptionLog) take() (subscribed, unsubscribed []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	subscribed, unsubscribed = l.subscribed, l.unsubscribed
	l.subscribed, l.unsubscribed = nil, nil
	sort.Strings(subscribed)
	sort.Strings(unsubscribed)
	return subscribed, unsubscribed
}

type rebindFixture struct {
	*apiService
	subs *subscriptionLog
}

func newRebindFixture(t *testing.T) *rebindFixture {
	t.Helper()
	accounts := mock_apicore.NewMockAccountService(t)
	accounts.EXPECT().GetInfo(mock.Anything).Return(&model.AccountInfo{TechSpaceId: "techSpace1"}, nil).Maybe()
	events := mock_apicore.NewMockEventService(t)
	events.EXPECT().Broadcast(mock.Anything).Return().Maybe()
	subs := &subscriptionLog{}
	crossSpace := mock_apicore.NewMockCrossSpaceSubscriptionService(t)
	crossSpace.EXPECT().Subscribe(mock.Anything, mock.Anything).
		RunAndReturn(func(req subscription.SubscribeRequest, _ crossspacesub.Predicate) (*subscription.SubscribeResponse, error) {
			subs.mu.Lock()
			defer subs.mu.Unlock()
			subs.subscribed = append(subs.subscribed, req.SubId)
			return &subscription.SubscribeResponse{SubId: req.SubId}, nil
		}).Maybe()
	crossSpace.EXPECT().Unsubscribe(mock.Anything).
		RunAndReturn(func(subId string) error {
			subs.mu.Lock()
			hook := subs.beforeUnsubscribe
			subs.mu.Unlock()
			if hook != nil {
				hook()
			}
			subs.mu.Lock()
			defer subs.mu.Unlock()
			subs.unsubscribed = append(subs.unsubscribed, subId)
			return nil
		}).Maybe()
	fx := &rebindFixture{
		apiService: &apiService{
			mw:                   mock_apicore.NewMockClientCommands(t),
			accountService:       accounts,
			eventService:         events,
			crossSpaceSubService: crossSpace,
		},
		subs: subs,
	}
	t.Cleanup(func() { _ = fx.Close(context.Background()) })
	return fx
}

// warm binds a server and sends it one unauthenticated /v1 request: the v1
// group initializes the caches before it checks the key, so the request
// subscribes and then gets a 401. Returns the ids it subscribed.
func (fx *rebindFixture) warm(t *testing.T) []string {
	t.Helper()
	status := fx.startServer("127.0.0.1:0")
	require.True(t, status.Success, status.Error)
	touchV1(t, status.ListenAddr)
	subscribed, unsubscribed := fx.subs.take()
	require.Len(t, subscribed, len(v1CacheKinds))
	for i, kind := range v1CacheKinds {
		require.True(t, strings.HasPrefix(subscribed[i], "api."+kind+".crossspace."), subscribed[i])
	}
	require.Empty(t, unsubscribed)
	return subscribed
}

func touchV1(t *testing.T, addr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/spaces", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func (fx *rebindFixture) engine() *gin.Engine {
	fx.lock.Lock()
	defer fx.lock.Unlock()
	return fx.srv.Engine()
}

func TestRebindStopsTheOldServer(t *testing.T) {
	t.Run("a rebind removes the old server's subscriptions, and the new server has its own", func(t *testing.T) {
		// given
		fx := newRebindFixture(t)
		oldIds := fx.warm(t)

		// when
		status, err := fx.ReassignAddress(context.Background(), "127.0.0.1:0")

		// then: the old server unsubscribed everything during the rebind
		require.NoError(t, err)
		require.True(t, status.Success, status.Error)
		subscribed, unsubscribed := fx.subs.take()
		assert.Empty(t, subscribed)
		assert.Equal(t, oldIds, unsubscribed)

		// and the new server subscribes under ids of its own
		touchV1(t, status.ListenAddr)
		newIds, unsubscribed := fx.subs.take()
		assert.Len(t, newIds, len(v1CacheKinds))
		assert.Empty(t, unsubscribed)
		for _, id := range newIds {
			assert.NotContains(t, oldIds, id)
		}

		// and closing removes the new server's subscriptions
		require.NoError(t, fx.Close(context.Background()))
		_, unsubscribed = fx.subs.take()
		assert.Equal(t, newIds, unsubscribed)
	})

	t.Run("disabling the api removes the old server's subscriptions", func(t *testing.T) {
		// given
		fx := newRebindFixture(t)
		oldIds := fx.warm(t)

		// when
		status, err := fx.ReassignAddress(context.Background(), "")

		// then
		require.NoError(t, err)
		assert.Nil(t, status)
		_, unsubscribed := fx.subs.take()
		assert.Equal(t, oldIds, unsubscribed)
		assert.Nil(t, fx.srv, "no stopped server stays referenced")
	})

	t.Run("a failed bind still removes the old server's subscriptions", func(t *testing.T) {
		// given: the new address is taken
		fx := newRebindFixture(t)
		oldIds := fx.warm(t)
		taken, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer taken.Close()

		// when
		status, err := fx.ReassignAddress(context.Background(), taken.Addr().String())

		// then
		require.NoError(t, err)
		require.False(t, status.Success)
		_, unsubscribed := fx.subs.take()
		assert.Equal(t, oldIds, unsubscribed)
		assert.Nil(t, fx.srv, "no stopped server stays referenced")
	})

	t.Run("the old server is cleaned up under the lock, after its port is closed", func(t *testing.T) {
		// given: the old server's first unsubscribe is held
		fx := newRebindFixture(t)
		fx.warm(t)
		fx.lock.Lock()
		oldAddr := fx.listener.Addr().String()
		fx.lock.Unlock()
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		fx.subs.mu.Lock()
		fx.subs.beforeUnsubscribe = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		fx.subs.mu.Unlock()

		// when
		rebound := make(chan error, 1)
		go func() {
			_, err := fx.ReassignAddress(context.Background(), "127.0.0.1:0")
			rebound <- err
		}()

		// then: while the cleanup runs, the rebind holds the lock (no
		// overlapping rebind or revoke interleaves) and the old port is
		// already closed
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("the rebind never removed the old server's subscriptions")
		}
		locked := fx.lock.TryLock()
		if locked {
			fx.lock.Unlock()
		}
		_, dialErr := net.DialTimeout("tcp", oldAddr, time.Second)
		close(release)
		require.NoError(t, <-rebound)
		assert.False(t, locked, "the cleanup must run under the api service lock")
		assert.Error(t, dialErr, "the old port must be closed before the cleanup")
	})

	t.Run("a request reaching the replaced server late subscribes nothing", func(t *testing.T) {
		// given: a server whose caches never started, and a request that
		// was accepted by it but reaches the cache middleware only after the
		// rebind
		fx := newRebindFixture(t)
		status := fx.startServer("127.0.0.1:0")
		require.True(t, status.Success, status.Error)
		oldEngine := fx.engine()
		_, err := fx.ReassignAddress(context.Background(), "127.0.0.1:0")
		require.NoError(t, err)

		// when
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/spaces", nil)
		req.Host = status.ListenAddr // passes the trusted-origin check
		oldEngine.ServeHTTP(rec, req)

		// then: the 401 shows the request went through the cache middleware,
		// which runs before the key check, and it subscribed nothing
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		subscribed, unsubscribed := fx.subs.take()
		assert.Empty(t, subscribed)
		assert.Empty(t, unsubscribed)
	})
}
