package device

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// recordedDevice writes down what the network state reports.
type recordedDevice struct {
	p2pobs.Nop
	mu       sync.Mutex
	networks []p2pobs.Network
	gaps     []time.Duration
}

func (r *recordedDevice) NetworkType(n p2pobs.Network) {
	r.mu.Lock()
	r.networks = append(r.networks, n)
	r.mu.Unlock()
}

func (r *recordedDevice) WakeGap(counted time.Duration) {
	r.mu.Lock()
	r.gaps = append(r.gaps, counted)
	r.mu.Unlock()
}

func TestNetworkTypeIsReportedToTheStatistics(t *testing.T) {
	before := lastReportedNetworkType.Load()
	t.Cleanup(func() { lastReportedNetworkType.Store(before) })
	mobile := func(rec *recordedDevice) *networkState {
		n := New().(*networkState)
		n.mobile = true
		n.rec = rec
		return n
	}

	t.Run("the first report is Wi-Fi: it changes nothing for the hooks, and it is no longer unknown", func(t *testing.T) {
		// given: nothing was reported in this process
		lastReportedNetworkType.Store(0)
		rec := &recordedDevice{}
		n := mobile(rec)
		want := []p2pobs.Network{p2pobs.NetworkUnknown, p2pobs.NetworkWifi}

		// when
		n.reportNetworkType()
		n.SetNetworkState(model.DeviceNetworkType_WIFI, "")

		// then
		assert.Equal(t, want, rec.networks)
	})
	t.Run("a value carried over from the app before this one, then not connected, then cellular", func(t *testing.T) {
		// given: the client reported cellular to the app before this one
		lastReportedNetworkType.Store(int32(model.DeviceNetworkType_CELLULAR) + 1)
		rec := &recordedDevice{}
		n := mobile(rec)
		want := []p2pobs.Network{p2pobs.NetworkCellular, p2pobs.NetworkOffline, p2pobs.NetworkCellular}

		// when
		n.reportNetworkType()
		n.SetNetworkState(model.DeviceNetworkType_NOT_CONNECTED, "")
		n.SetNetworkState(model.DeviceNetworkType_CELLULAR, "")

		// then
		assert.Equal(t, want, rec.networks)
	})
	t.Run("a desktop is always unknown, whatever is reported to it", func(t *testing.T) {
		// given
		lastReportedNetworkType.Store(0)
		rec := &recordedDevice{}
		n := mobile(rec)
		n.mobile = false
		want := []p2pobs.Network{p2pobs.NetworkUnknown, p2pobs.NetworkUnknown}

		// when
		n.reportNetworkType()
		n.SetNetworkState(model.DeviceNetworkType_CELLULAR, "")

		// then
		assert.Equal(t, want, rec.networks)
	})
}

func TestWakeGapIsReportedToTheStatistics(t *testing.T) {
	// clocked is a network state on clocks the test moves.
	clocked := func(rec *recordedDevice, monoCountsSleep bool) (n *networkState, sleep func(wall, mono time.Duration)) {
		wall, mono := time.Unix(1_800_000_000, 0), time.Duration(0)
		n = New().(*networkState)
		n.rec = rec
		n.monoCountsSleep = monoCountsSleep
		n.now = func() time.Time { return wall }
		n.elapsed = func() time.Duration { return mono }
		n.recoveryMu.Lock()
		n.observeGapLocked(observeSourceStart)
		n.recoveryMu.Unlock()
		return n, func(w, m time.Duration) {
			wall, mono = wall.Add(w), mono+m
			n.recoveryMu.Lock()
			n.observeGapLocked(observeSourceSampler)
			n.recoveryMu.Unlock()
		}
	}
	t.Run("where the monotonic clock stands still in sleep, nothing has to be given back", func(t *testing.T) {
		// given
		rec := &recordedDevice{}
		_, sleep := clocked(rec, false)
		want := []time.Duration{0}

		// when: awake for a moment, then an hour of sleep
		sleep(time.Second, time.Second)
		sleep(time.Hour, time.Second)

		// then: one gap, for the sleep
		assert.Equal(t, want, rec.gaps)
	})
	t.Run("where it runs through the sleep, the sleep is given back", func(t *testing.T) {
		// given
		rec := &recordedDevice{}
		n, sleep := clocked(rec, true)
		want := []time.Duration{time.Hour - n.heartbeatPeriod()}

		// when
		sleep(time.Second, time.Second)
		sleep(time.Hour, time.Hour)

		// then
		assert.Equal(t, want, rec.gaps)
	})
}
