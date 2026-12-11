package device

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestNetworkSnapshot(t *testing.T) {
	before := lastReportedNetworkType.Load()
	t.Cleanup(func() { lastReportedNetworkType.Store(before) })

	t.Run("nothing reported in the process", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(0)
		n := New().(*networkState)
		want := NetworkSnapshot{}

		// when
		got := n.NetworkSnapshot()

		// then
		assert.Equal(t, want, got)
	})
	t.Run("the first report is Wi-Fi, which changes nothing and calls no hook", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(0)
		n := New().(*networkState)
		hooks := 0
		n.RegisterHook(func(model.DeviceNetworkType) { hooks++ })
		want := NetworkSnapshot{Type: model.DeviceNetworkType_WIFI, Reported: true}

		// when
		n.SetNetworkState(model.DeviceNetworkType_WIFI, "")

		// then: the snapshot knows of the report although no hook ran
		assert.Equal(t, want, n.NetworkSnapshot())
		assert.Zero(t, hooks)
	})
	t.Run("a value carried over from the app before this one", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(0)
		New().(*networkState).SetNetworkState(model.DeviceNetworkType_CELLULAR, "")
		restarted := New().(*networkState)
		want := NetworkSnapshot{Type: model.DeviceNetworkType_CELLULAR, Carried: true}

		// when
		got := restarted.NetworkSnapshot()

		// then
		assert.Equal(t, want, got)
	})
	t.Run("a report to the new app replaces the carried value", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(int32(model.DeviceNetworkType_CELLULAR) + 1)
		restarted := New().(*networkState)
		want := NetworkSnapshot{Type: model.DeviceNetworkType_WIFI, Reported: true}

		// when
		restarted.SetNetworkState(model.DeviceNetworkType_WIFI, "")

		// then
		assert.Equal(t, want, restarted.NetworkSnapshot())
	})
	t.Run("not connected is a reported value of its own", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(0)
		n := New().(*networkState)
		want := NetworkSnapshot{Type: model.DeviceNetworkType_NOT_CONNECTED, Reported: true}

		// when
		n.SetNetworkState(model.DeviceNetworkType_NOT_CONNECTED, "")

		// then
		assert.Equal(t, want, n.NetworkSnapshot())
	})
}
