package application

import (
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	walletComp "github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/metrics"
)

// keepMetricsIdentity restores the process telemetry identity after the test.
func keepMetricsIdentity(t *testing.T) {
	t.Helper()
	userId, deviceId := metrics.Service.GetUserId(), metrics.Service.GetDeviceId()
	t.Cleanup(func() {
		metrics.Service.SetIdentity(userId, deviceId)
	})
}

func metricsIdentity() []string {
	return []string{metrics.Service.GetUserId(), metrics.Service.GetDeviceId()}
}

func TestMetricsIdentity(t *testing.T) {
	t.Run("a started account becomes the process telemetry identity", func(t *testing.T) {
		// given
		keepMetricsIdentity(t)
		accountKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		deviceKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		a := new(app.App)
		w := walletComp.NewWithRepoPathAndKeys(t.TempDir(), accountKey, deviceKey)
		require.NoError(t, w.Init(a)) // the app has started: its wallet is initialised
		a.Register(w)
		want := []string{accountKey.GetPublic().Account(), deviceKey.GetPublic().PeerId()}

		// when
		setMetricsIdentity(a)

		// then
		assert.Equal(t, want, metricsIdentity())
	})

	t.Run("closing the account app clears the process telemetry identity", func(t *testing.T) {
		// given: the close path itself, below AccountStop, whose mobile
		// branch needs the push notification component an empty app lacks
		keepMetricsIdentity(t)
		fx := newStartFixture(t)
		fx.app = new(app.App)
		metrics.Service.SetIdentity("stopped account", "stopped device")
		want := []string{"", ""}

		// when
		fx.lock.Lock()
		err := fx.Service.stop()
		fx.lock.Unlock()

		// then
		require.NoError(t, err)
		assert.Equal(t, want, metricsIdentity())
	})
}
