package device

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestNetworkTypeIsCarriedAcrossAnInProcessRestart(t *testing.T) {
	before := lastReportedNetworkType.Load()
	t.Cleanup(func() { lastReportedNetworkType.Store(before) })

	t.Run("a process in which nothing was reported reads as Wi-Fi, as before", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(0)

		// when / then
		assert.Equal(t, model.DeviceNetworkType_WIFI, New().GetNetworkState())
	})
	t.Run("a restarted account keeps the type the client reported", func(t *testing.T) {
		// given: the client reported cellular to the account's first app
		lastReportedNetworkType.Store(0)
		first := New().(*networkState)
		first.SetNetworkState(model.DeviceNetworkType_CELLULAR, "")

		// when: the account restarts in the process and nothing is reported
		restarted := New()

		// then: a Wi-Fi-only setting does not see Wi-Fi
		assert.Equal(t, model.DeviceNetworkType_CELLULAR, restarted.GetNetworkState())
	})
	t.Run("a report to the new app is what it returns from then on", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(int32(model.DeviceNetworkType_CELLULAR) + 1)
		restarted := New().(*networkState)

		// when
		restarted.SetNetworkState(model.DeviceNetworkType_WIFI, "")

		// then
		assert.Equal(t, model.DeviceNetworkType_WIFI, restarted.GetNetworkState())
	})
	t.Run("the first report to the new app is compared with the carried type", func(t *testing.T) {
		// given: the app before this one was last told cellular, so a
		// Wi-Fi-only downloader of the new app started paused
		lastReportedNetworkType.Store(int32(model.DeviceNetworkType_CELLULAR) + 1)
		restarted := New().(*networkState)
		var got []model.DeviceNetworkType
		restarted.RegisterHook(func(networkType model.DeviceNetworkType) { got = append(got, networkType) })
		want := []model.DeviceNetworkType{model.DeviceNetworkType_WIFI}

		// when: the first report is Wi-Fi, which is also the zero value
		restarted.SetNetworkState(model.DeviceNetworkType_WIFI, "")

		// then: the hook hears of the change
		assert.Equal(t, want, got)
	})
	t.Run("a first report that repeats the carried type changes nothing", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(int32(model.DeviceNetworkType_CELLULAR) + 1)
		restarted := New().(*networkState)
		var got []model.DeviceNetworkType
		restarted.RegisterHook(func(networkType model.DeviceNetworkType) { got = append(got, networkType) })

		// when
		restarted.SetNetworkState(model.DeviceNetworkType_CELLULAR, "")

		// then
		assert.Empty(t, got)
	})
}
