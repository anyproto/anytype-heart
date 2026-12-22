package syncgrants

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
)

var ctx = context.Background()

type storeFixture struct {
	authclient.Store
	a *app.App
}

// newStoreFixture opens the receipt store over the account store in dir.
func newStoreFixture(t *testing.T, dir string) *storeFixture {
	provider, err := anystoreprovider.NewInPath(dir)
	require.NoError(t, err)
	fx := &storeFixture{Store: NewReceiptStore(), a: new(app.App)}
	fx.a.Register(provider).Register(fx.Store)
	require.NoError(t, fx.a.Start(ctx))
	return fx
}

func (fx *storeFixture) finish(t *testing.T) {
	require.NoError(t, fx.a.Close(ctx))
}

func TestReceiptStore(t *testing.T) {
	t.Run("registers under the name the receipt client looks up", func(t *testing.T) {
		assert.Equal(t, authclient.CNameStore, NewReceiptStore().Name())
	})
	t.Run("nothing saved reads as zero", func(t *testing.T) {
		// given
		fx := newStoreFixture(t, t.TempDir())
		defer fx.finish(t)
		want := authclient.Saved{}

		// when
		got, err := fx.LoadReceipt(ctx, "net1", "acc1")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("save replaces, per network and account", func(t *testing.T) {
		// given
		fx := newStoreFixture(t, t.TempDir())
		defer fx.finish(t)
		want := authclient.Saved{Receipt: []byte{1, 2, 3}, Enforced: true}

		// when
		require.NoError(t, fx.SaveReceipt(ctx, "net1", "acc1", authclient.Saved{Receipt: []byte{9}}))
		require.NoError(t, fx.SaveReceipt(ctx, "net1", "acc1", want))

		// then
		got, err := fx.LoadReceipt(ctx, "net1", "acc1")
		require.NoError(t, err)
		assert.Equal(t, want, got)
		otherNetwork, err := fx.LoadReceipt(ctx, "net2", "acc1")
		require.NoError(t, err)
		assert.Equal(t, authclient.Saved{}, otherNetwork)
		otherAccount, err := fx.LoadReceipt(ctx, "net1", "acc2")
		require.NoError(t, err)
		assert.Equal(t, authclient.Saved{}, otherAccount)
	})
	t.Run("an enforced state without a receipt is kept", func(t *testing.T) {
		// given
		fx := newStoreFixture(t, t.TempDir())
		defer fx.finish(t)
		want := authclient.Saved{Enforced: true}

		// when
		require.NoError(t, fx.SaveReceipt(ctx, "net1", "acc1", authclient.Saved{Receipt: []byte{9}, Enforced: true}))
		require.NoError(t, fx.SaveReceipt(ctx, "net1", "acc1", want))

		// then
		got, err := fx.LoadReceipt(ctx, "net1", "acc1")
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("saving not enforced clears a saved enforced", func(t *testing.T) {
		// given
		fx := newStoreFixture(t, t.TempDir())
		defer fx.finish(t)
		want := authclient.Saved{Receipt: []byte{9}}
		require.NoError(t, fx.SaveReceipt(ctx, "net1", "acc1", authclient.Saved{Receipt: []byte{9}, Enforced: true}))

		// when
		require.NoError(t, fx.SaveReceipt(ctx, "net1", "acc1", want))

		// then
		got, err := fx.LoadReceipt(ctx, "net1", "acc1")
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("survives reopening the store", func(t *testing.T) {
		// given
		dir := t.TempDir()
		want := authclient.Saved{Receipt: []byte{1, 2, 3}, Enforced: true}
		fx := newStoreFixture(t, dir)
		require.NoError(t, fx.SaveReceipt(ctx, "net1", "acc1", want))
		fx.finish(t)

		// when
		fx = newStoreFixture(t, dir)
		defer fx.finish(t)
		got, err := fx.LoadReceipt(ctx, "net1", "acc1")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("the key is sync_receipt/<network>/<account>", func(t *testing.T) {
		assert.Equal(t, "sync_receipt/net1/acc1", anystoreprovider.SystemKeys.SyncReceipt("net1", "acc1"))
	})
}
