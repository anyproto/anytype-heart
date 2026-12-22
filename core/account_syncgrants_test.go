package core

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/core/application"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
)

func TestMiddleware_AccountSyncGrantsGet(t *testing.T) {
	newMiddleware := func(t *testing.T, a *app.App) *Middleware {
		mw := &Middleware{applicationService: application.New()}
		if a != nil {
			mw.applicationService.SetAppForTest(a)
		}
		return mw
	}

	t.Run("the account's write state is returned per permission", func(t *testing.T) {
		// given
		grants := syncgrantstest.New(t)
		grants.SetWritable(authproto.Permission_SyncWrite, "", false)
		a := new(app.App)
		grants.Register(a)
		mw := newMiddleware(t, a)
		want := &pb.RpcAccountSyncGrantsGetResponse{
			Error:     &pb.RpcAccountSyncGrantsGetResponseError{Code: pb.RpcAccountSyncGrantsGetResponseError_NULL},
			SyncWrite: false,
			FileWrite: true,
		}

		// when
		got := mw.AccountSyncGrantsGet(context.Background(), &pb.RpcAccountSyncGrantsGetRequest{})

		// then
		assert.Equal(t, want, got)
	})

	t.Run("not enforced: both are true", func(t *testing.T) {
		// given
		a := new(app.App)
		syncgrantstest.New(t).Register(a)
		mw := newMiddleware(t, a)

		// when
		got := mw.AccountSyncGrantsGet(context.Background(), &pb.RpcAccountSyncGrantsGetRequest{})

		// then
		assert.True(t, got.SyncWrite)
		assert.True(t, got.FileWrite)
		assert.Equal(t, pb.RpcAccountSyncGrantsGetResponseError_NULL, got.Error.Code)
	})

	t.Run("no account runs: ACCOUNT_IS_NOT_RUNNING, and nothing is said of the writes", func(t *testing.T) {
		// given
		mw := newMiddleware(t, nil)

		// when
		got := mw.AccountSyncGrantsGet(context.Background(), &pb.RpcAccountSyncGrantsGetRequest{})

		// then
		assert.Equal(t, pb.RpcAccountSyncGrantsGetResponseError_ACCOUNT_IS_NOT_RUNNING, got.Error.Code)
		assert.NotEmpty(t, got.Error.Description)
		assert.False(t, got.SyncWrite)
		assert.False(t, got.FileWrite)
	})
}
