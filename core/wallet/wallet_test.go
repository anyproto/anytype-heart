package wallet

import (
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/metrics"
)

func TestWallet_InitLeavesTheTelemetryIdentity(t *testing.T) {
	// given: the process serves a running account, and a migration app inits
	// a wallet of its own
	userId, deviceId := metrics.Service.GetUserId(), metrics.Service.GetDeviceId()
	t.Cleanup(func() {
		metrics.Service.SetUserId(userId)
		metrics.Service.SetDeviceId(deviceId)
	})
	metrics.Service.SetUserId("running account")
	metrics.Service.SetDeviceId("running device")
	accountKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	deviceKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	w := NewWithRepoPathAndKeys(t.TempDir(), accountKey, deviceKey)
	want := []string{"running account", "running device"}

	// when
	err = w.Init(new(app.App))

	// then
	require.NoError(t, err)
	assert.Equal(t, want, []string{metrics.Service.GetUserId(), metrics.Service.GetDeviceId()})
}
