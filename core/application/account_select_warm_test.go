package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/anytype/account"
	"github.com/anyproto/anytype-heart/core/anytype/account/mock_account"
	"github.com/anyproto/anytype-heart/core/application/accountdirlock"
	"github.com/anyproto/anytype-heart/core/configfetcher"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/core/wallet/mock_wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/core"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

type warmConfigFetcher struct{ configfetcher.ConfigFetcher }

func (warmConfigFetcher) Name() string { return configfetcher.CName }
func (warmConfigFetcher) Refetch()     {}

type warmSelectFixture struct {
	*startFixture
	account *mock_account.MockService
	tokens  []string
}

var errColdStartInit = errors.New("cold start reached component initialization")

func newWarmSelectFixture(t *testing.T, tabs int) *warmSelectFixture {
	t.Helper()
	fx := &startFixture{Service: New(), rootPath: t.TempDir()}
	fx.SetClientVersion("platform", "1")
	phrase, err := core.WalletGenerateMnemonic(wordCount)
	require.NoError(t, err)
	require.NoError(t, fx.WalletRecover(&pb.RpcWalletRecoverRequest{RootPath: fx.rootPath, Mnemonic: phrase}))
	fx.accountId = fx.walletAccountId()
	f := &warmSelectFixture{startFixture: fx, account: mock_account.NewMockService(t)}
	for i := 0; i < tabs; i++ {
		session, err := fx.CreateSession(&pb.RpcWalletCreateSessionRequest{
			Auth: &pb.RpcWalletCreateSessionRequestAuthOfMnemonic{Mnemonic: phrase},
		})
		require.NoError(t, err)
		f.tokens = append(f.tokens, session.Token)
	}
	w := mock_wallet.NewMockWallet(t)
	w.EXPECT().Name().Return(wallet.CName).Maybe()
	w.EXPECT().GetAccountPrivkey().Return(f.derivedKeys.Identity).Maybe()
	f.account.EXPECT().Name().Return(account.CName).Maybe()
	f.app = new(app.App)
	f.app.Register(w).Register(f.account).Register(warmConfigFetcher{})
	require.NoError(t, f.acquireAccountLease(context.Background(), fx.rootPath, fx.accountId))
	t.Cleanup(func() { require.NoError(t, f.releaseAccountLease()) })
	sender := mock_event.NewMockSender(t)
	sender.EXPECT().Name().Return("service").Maybe()
	sender.EXPECT().Init(mock.Anything).Return(errColdStartInit).Maybe()
	sender.EXPECT().Broadcast(mock.Anything).Maybe()
	f.SetEventSender(sender)
	return f
}

type selectResult struct {
	account *model.Account
	err     error
}

const selectTestTimeout = 5 * time.Second

// Bound RPCs and join their goroutines before releasing the account lease,
// including when an assertion fails in the middle of an interleaving.
func asyncAccountCall[T any](t *testing.T, parent context.Context, call func(context.Context) T) <-chan T {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, selectTestTimeout)
	done, result := make(chan struct{}), make(chan T, 1)
	t.Cleanup(func() {
		cancel()
		waitAccountCall(t, done)
	})
	go func() {
		defer close(done)
		defer cancel()
		result <- call(ctx)
	}()
	return result
}

func waitAccountCall[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(selectTestTimeout):
		t.Fatal("timed out waiting for account operation")
		var zero T
		return zero
	}
}

func (f *warmSelectFixture) selectAsync(t *testing.T, ctx context.Context, root string) <-chan selectResult {
	return asyncAccountCall(t, ctx, func(ctx context.Context) selectResult {
		acc, err := f.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: f.accountId, RootPath: root})
		return selectResult{acc, err}
	})
}

// Pause the restart when it derives its cancellation context under the lifecycle lock.
type restartTestContext struct {
	context.Context
	pause func()
}

func (c restartTestContext) Done() <-chan struct{} {
	c.pause()
	return c.Context.Done()
}

func TestNetworkRestartPreservesSelectAfterStop(t *testing.T) {
	f := newWarmSelectFixture(t, 1)
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	restarted := asyncAccountCall(t, context.Background(), func(ctx context.Context) error {
		ctx = restartTestContext{ctx, sync.OnceFunc(func() {
			close(entered)
			<-resume
		})}
		return f.AccountChangeNetworkConfigAndRestart(ctx, &pb.RpcAccountChangeNetworkConfigAndRestartRequest{})
	})
	waitAccountCall(t, entered)

	old := f.selectAsync(t, context.Background(), f.rootPath)
	require.Eventually(t, func() bool { return f.inFlight() != nil }, selectTestTimeout, time.Millisecond)
	require.NoError(t, f.stop(t))
	fresh := f.selectAsync(t, context.Background(), f.rootPath)
	require.Eventually(t, func() bool { return f.inFlight() != nil }, selectTestTimeout, time.Millisecond)
	release()

	require.ErrorIs(t, waitAccountCall(t, restarted), ErrApplicationIsNotRunning)
	require.ErrorIs(t, waitAccountCall(t, old).err, context.Canceled)
	require.ErrorIs(t, waitAccountCall(t, fresh).err, errColdStartInit)
	require.Nil(t, f.GetApp())
	require.Nil(t, f.accountLease)
}

func TestAccountSelectRunningAccount(t *testing.T) {
	for _, tabs := range []int{2, 3} {
		t.Run(fmt.Sprintf("%d overlapping selects", tabs), func(t *testing.T) {
			f := newWarmSelectFixture(t, tabs)
			original, lease := f.app, f.accountLease
			alias := f.rootPath + string(os.PathSeparator) + "."
			info := &model.AccountInfo{DeviceId: "existing device"}
			entered, release := make(chan struct{}), make(chan struct{})
			f.account.EXPECT().GetInfo(mock.Anything).RunAndReturn(func(ctx context.Context) (*model.AccountInfo, error) {
				close(entered)
				select {
				case <-release:
					return info, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}).Once()
			f.account.EXPECT().GetInfo(mock.Anything).Return(info, nil).Times(tabs - 1)
			results := []<-chan selectResult{f.selectAsync(t, context.Background(), f.rootPath)}
			waitAccountCall(t, entered)
			for i := 1; i < tabs; i++ {
				previous := f.inFlight()
				results = append(results, f.selectAsync(t, context.Background(), alias))
				require.Eventually(t, func() bool { return f.inFlight() != previous }, 5*time.Second, time.Millisecond)
			}
			close(release)
			for _, done := range results {
				result := waitAccountCall(t, done)
				require.NoError(t, result.err)
				require.Equal(t, &model.Account{Id: f.accountId, Info: info}, result.account)
			}
			require.Same(t, original, f.GetApp())
			require.Same(t, lease, f.accountLease)
			require.True(t, lease.Usable())
			for _, token := range f.tokens {
				_, err := f.ValidateSessionToken(token)
				require.NoError(t, err)
			}
		})
	}

	t.Run("a queued create superseded by a select leaves the running account intact", func(t *testing.T) {
		f := newWarmSelectFixture(t, 1)
		original, lease := f.app, f.accountLease
		f.account.EXPECT().GetInfo(mock.Anything).Return(&model.AccountInfo{}, nil).Once()
		f.lock.Lock()
		unlock := sync.OnceFunc(f.lock.Unlock)
		defer unlock()
		created := asyncAccountCall(t, context.Background(), func(ctx context.Context) error {
			_, err := f.AccountCreate(ctx, &pb.RpcAccountCreateRequest{})
			return err
		})
		require.Eventually(t, func() bool { return f.inFlight() != nil }, 5*time.Second, time.Millisecond)
		create := f.inFlight()
		selected := f.selectAsync(t, context.Background(), f.rootPath)
		require.Eventually(t, func() bool { return create.ctx.Err() != nil }, 5*time.Second, time.Millisecond)
		unlock()
		require.ErrorIs(t, waitAccountCall(t, created), context.Canceled)
		require.NoError(t, waitAccountCall(t, selected).err)
		require.Same(t, original, f.GetApp())
		require.Same(t, lease, f.accountLease)
	})

	t.Run("a select supersedes a cold boot of the same target", func(t *testing.T) {
		f := newStartFixture(t)
		initErr := errors.New("stop before network bootstrap")
		f.release = make(chan error, 2)
		release := sync.OnceFunc(func() {
			f.release <- initErr
			f.release <- initErr
		})
		defer release()
		selectAccount := func(ctx context.Context) error {
			_, err := f.AccountSelect(ctx, f.selectRequest())
			return err
		}
		first := asyncAccountCall(t, context.Background(), selectAccount)
		waitAccountCall(t, f.entered)
		boot := f.inFlight()
		require.NotNil(t, boot)
		second := asyncAccountCall(t, context.Background(), selectAccount)
		waitAccountCall(t, boot.ctx.Done())
		require.ErrorIs(t, boot.ctx.Err(), context.Canceled)
		release()
		require.ErrorIs(t, waitAccountCall(t, first), initErr)
		require.ErrorIs(t, waitAccountCall(t, second), initErr)
	})

	t.Run("a canceled newer cold select supersedes an older pending select", func(t *testing.T) {
		f := newStartFixture(t)
		m, err := f.migrationManager.getOrCreateMigration(f.rootPath, f.accountId, "")
		require.NoError(t, err)
		// Publish the older select and give the newer one the lifecycle lock first.
		older := f.beginStart(context.Background(), m.key)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = f.AccountSelect(ctx, f.selectRequest())
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, older.ctx.Err(), context.Canceled)
		f.lock.Lock()
		f.endStart(older, nil)
		f.lock.Unlock()
		f.assertNeverBooted(t)
	})

	t.Run("a switch to a locked root cancels the attach and retains the current account", func(t *testing.T) {
		f := newWarmSelectFixture(t, 1)
		original, lease := f.app, f.accountLease
		otherRoot := t.TempDir()
		otherLease, err := accountdirlock.Acquire(context.Background(), otherRoot, f.accountId, "another process")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, otherLease.Release()) })

		entered := make(chan struct{})
		f.account.EXPECT().GetInfo(mock.Anything).RunAndReturn(func(ctx context.Context) (*model.AccountInfo, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}).Once()
		attached := f.selectAsync(t, context.Background(), f.rootPath)
		waitAccountCall(t, entered)
		switched := f.selectAsync(t, context.Background(), otherRoot)
		require.ErrorIs(t, waitAccountCall(t, attached).err, context.Canceled)
		require.ErrorIs(t, waitAccountCall(t, switched).err, ErrAnotherProcessIsRunning)
		require.Same(t, original, f.GetApp())
		require.Same(t, lease, f.accountLease)
		require.True(t, lease.Usable())
	})

	for _, stop := range []bool{false, true} {
		name := "caller cancellation preserves the running account"
		if stop {
			name = "explicit stop cancels the select and closes the account"
		}
		t.Run(name, func(t *testing.T) {
			f := newWarmSelectFixture(t, 1)
			original, lease := f.app, f.accountLease
			entered, release := make(chan struct{}), make(chan struct{})
			releaseInfo := sync.OnceFunc(func() { close(release) })
			defer releaseInfo()
			f.account.EXPECT().GetInfo(mock.Anything).RunAndReturn(func(ctx context.Context) (*model.AccountInfo, error) {
				close(entered)
				<-ctx.Done()
				if stop {
					<-release
					return &model.AccountInfo{}, nil
				}
				return nil, ctx.Err()
			}).Once()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := f.selectAsync(t, ctx, f.rootPath)
			waitAccountCall(t, entered)
			if stop {
				stopped := asyncAccountCall(t, context.Background(), func(context.Context) error {
					return f.AccountStop(&pb.RpcAccountStopRequest{})
				})
				require.NoError(t, waitAccountCall(t, stopped))
				releaseInfo()
			} else {
				cancel()
			}
			require.ErrorIs(t, waitAccountCall(t, done).err, context.Canceled)
			if stop {
				require.Nil(t, f.GetApp())
				require.Nil(t, f.accountLease)
			} else {
				require.Same(t, original, f.GetApp())
				require.Same(t, lease, f.accountLease)
				require.True(t, lease.Usable())
			}
		})
	}
}
