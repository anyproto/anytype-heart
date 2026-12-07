package api

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/api/core/mock_apicore"
	"github.com/anyproto/anytype-heart/core/api/keyusage"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// recordingSaver records which keys were saved. With block set, the first
// save signals entered and waits for release.
type recordingSaver struct {
	mu    sync.Mutex
	saved []string

	block   bool
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *recordingSaver) UpdateAppLinkLastUsed(appHash string, lastUsedAt int64) error {
	if s.block {
		first := false
		s.once.Do(func() { first = true })
		if first {
			close(s.entered)
			<-s.release
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if lastUsedAt > 0 {
		s.saved = append(s.saved, appHash)
	}
	return nil
}

func (s *recordingSaver) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	saved := s.saved
	s.saved = nil
	return saved
}

type keyUsageFixture struct {
	*apiService
	saver *recordingSaver
}

// newKeyUsageFixture wires an apiService with a real tracker over a recording
// saver. "grantedKey" mints a session for app hash "hashA" carrying a grant,
// so /v1 authenticates it and then refuses it (ensureUngrantedKey): the
// request reaches the key-use hook without running any handler.
func newKeyUsageFixture(t *testing.T) *keyUsageFixture {
	t.Helper()
	mw := mock_apicore.NewMockClientCommands(t)
	mw.EXPECT().WalletCreateSession(mock.Anything, &pb.RpcWalletCreateSessionRequest{
		Auth: &pb.RpcWalletCreateSessionRequestAuthOfAppKey{AppKey: "grantedKey"},
	}).Return(&pb.RpcWalletCreateSessionResponse{
		Token:        "token-a",
		AccountScope: model.AccountAuth_JsonAPI,
		AppHash:      "hashA",
		Grant:        &model.AccountAuthAppGrant{AllSpaces: true, Perm: model.AccountAuthAppGrant_Read},
		Error:        &pb.RpcWalletCreateSessionResponseError{Code: pb.RpcWalletCreateSessionResponseError_NULL},
	}).Maybe()
	accounts := mock_apicore.NewMockAccountService(t)
	accounts.EXPECT().GetInfo(mock.Anything).Return(&model.AccountInfo{TechSpaceId: "techSpace1"}, nil).Maybe()
	events := mock_apicore.NewMockEventService(t)
	events.EXPECT().Broadcast(mock.Anything).Return().Maybe()
	crossSpace := mock_apicore.NewMockCrossSpaceSubscriptionService(t)
	crossSpace.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{}, nil).Maybe()
	crossSpace.EXPECT().Unsubscribe(mock.Anything).Return(nil).Maybe()

	saver := &recordingSaver{}
	return &keyUsageFixture{
		apiService: &apiService{
			mw:                   mw,
			accountService:       accounts,
			eventService:         events,
			crossSpaceSubService: crossSpace,
			keyUsage:             keyusage.New(saver),
			listenAddr:           "127.0.0.1:0",
		},
		saver: saver,
	}
}

// get sends one request with the key to the bound server.
func (fx *keyUsageFixture) get(t *testing.T, key, path string) int {
	t.Helper()
	fx.lock.Lock()
	addr := fx.listener.Addr().String()
	fx.lock.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

func TestKeyUsageLifecycle(t *testing.T) {
	t.Run("the closing signal saves a request's key, and close saves a later use", func(t *testing.T) {
		// given: a request through the server Run bound, so the hook the
		// server was given is the one under test
		fx := newKeyUsageFixture(t)
		require.NoError(t, fx.Run(context.Background()))
		status := fx.get(t, "grantedKey", "/v1/spaces")
		require.Equal(t, http.StatusForbidden, status, "the granted key authenticates and is then refused on /v1")

		// when
		fx.StateChange(int(domain.CompStateAppClosingInitiated))

		// then
		assert.Equal(t, []string{"hashA"}, fx.saver.take())

		// given: a use after the closing signal, by another key so the
		// result does not depend on the clock moving to the next second
		fx.KeyUsed("hashB")

		// when
		require.NoError(t, fx.Close(context.Background()))

		// then
		assert.Equal(t, []string{"hashB"}, fx.saver.take())
	})

	t.Run("the closing signal stops waiting for a stuck save, and close saves the rest", func(t *testing.T) {
		// given: the save started by the closing signal blocks
		budget := closingFlushBudget
		closingFlushBudget = 50 * time.Millisecond
		t.Cleanup(func() { closingFlushBudget = budget })
		fx := newKeyUsageFixture(t)
		fx.saver.block = true
		fx.saver.entered = make(chan struct{})
		fx.saver.release = make(chan struct{})
		fx.KeyUsed("hashA")

		// when
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			fx.StateChange(int(domain.CompStateAppClosingInitiated))
		}()

		// then: the signal returns while the save is still blocked
		<-fx.saver.entered
		select {
		case <-returned:
		case <-time.After(2 * time.Second):
			t.Fatal("the closing signal kept waiting for a stuck save")
		}

		// given: another key is used, then the disk recovers
		fx.KeyUsed("hashB")
		close(fx.saver.release)

		// when
		require.NoError(t, fx.Close(context.Background()))

		// then: the stuck save finished, and Close saved the later use
		assert.ElementsMatch(t, []string{"hashA", "hashB"}, fx.saver.take())
	})

	t.Run("other state changes save nothing", func(t *testing.T) {
		// given
		fx := newKeyUsageFixture(t)
		fx.KeyUsed("hashA")

		// when
		fx.StateChange(int(domain.CompStateAppWentBackground))

		// then
		assert.Empty(t, fx.saver.take())
	})

	t.Run("the in-memory time is served until it is saved", func(t *testing.T) {
		// given
		fx := newKeyUsageFixture(t)

		// when
		fx.KeyUsed("hashA")

		// then
		assert.NotZero(t, fx.KeyLastUsed("hashA"))
		assert.Zero(t, fx.KeyLastUsed("hashB"))
	})
}
