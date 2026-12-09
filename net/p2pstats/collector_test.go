package p2pstats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

func TestSessionGetsExactlyOneOutcome(t *testing.T) {
	t.Run("a device that is live when the session starts", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.DeviceLive("sibling", 1, false)
		want := map[string]uint32{"already": 1}

		// when: the session starts, the device reconnects, and the session ends
		fx.SessionStarted(0)
		fx.DeviceGone("sibling", 1)
		fx.DeviceLive("sibling", 2, false)
		fx.SessionEnded(p2pobs.SessionEndStopped)

		// then: neither the reconnect nor the end counts it again
		got := fx.counters()
		assert.Equal(t, want, sessionsOf(got))
		assert.Zero(t, got.FirstConnMs.Total(), "a session that was connected already has no time to connect")
	})
	t.Run("the first connection is over iroh, then one over the LAN follows", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		want := map[string]uint32{"iroh": 1}
		wantTime := Hist{0, 0, 1}

		// when
		fx.clock.advance(1500 * time.Millisecond)
		fx.DeviceLive("sibling", 1, false)
		fx.LANProof("sibling", true)
		fx.LANConn("sibling", 1, true)
		fx.timers.fire(0)
		fx.SessionEnded(p2pobs.SessionEndStopped)

		// then: the route of the first one, counted once
		got := fx.counters()
		assert.Equal(t, want, sessionsOf(got))
		assert.Equal(t, wantTime, got.FirstConnMs)
	})
	t.Run("the first connection is over the LAN", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.SessionStarted(0)
		want := map[string]uint32{"lan": 1}

		// when
		fx.LANProof("sibling", true)
		fx.LANConn("sibling", 1, true)
		fx.DeviceLive("sibling", 1, true)
		fx.timers.fire(0)

		// then
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
	t.Run("a connection after the deadline does not change the outcome", func(t *testing.T) {
		// given: a sibling is known and nothing connects
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.EndpointOpened()
		fx.Planned(p2pobs.Plan{Dialable: 1, Considered: 1})
		want := map[string]uint32{"none_never_attempted": 1}

		// when: the deadline passes, then the device connects
		fx.clock.advance(sessionDeadline)
		fx.timers.fire(0)
		fx.DeviceLive("sibling", 1, false)
		fx.SessionEnded(p2pobs.SessionEndBackground)

		// then
		got := fx.counters()
		assert.Equal(t, want, sessionsOf(got))
		assert.Zero(t, got.FirstConnMs.Total())
	})
	t.Run("the deadline of a session that ended is not the next one's", func(t *testing.T) {
		// given: a first session that ended early, and a second one
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		fx.SessionEnded(p2pobs.SessionEndBackground)
		fx.SessionStarted(0)
		want := map[string]uint32{"none_no_endpoint": 1}

		// when: the first session's timer fires late
		fx.timers.fire(0)

		// then: only the first session has an outcome
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
	t.Run("a session the opt-out ended is not counted", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		want := map[string]uint32{}

		// when
		fx.SessionEnded(p2pobs.SessionEndDisabled)
		fx.timers.fire(0)

		// then
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
	t.Run("a second start while a session is open changes nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.DeviceLive("sibling", 1, false)
		fx.SessionStarted(0)
		want := map[string]uint32{"already": 1}

		// when: the start is reported again, with every connection declared dead
		fx.SessionStarted(1)
		fx.SessionEnded(p2pobs.SessionEndStopped)

		// then
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
}

func TestSessionEligibility(t *testing.T) {
	for _, tc := range []struct {
		name  string
		given func(fx *fixture)
		want  map[string]uint32
	}{
		{
			name:  "nothing was read: discovery is unavailable",
			given: func(fx *fixture) {},
			want:  map[string]uint32{"discovery_unavailable": 1},
		},
		{
			name: "a lookup failed and there is no cache: discovery is unavailable",
			given: func(fx *fixture) {
				fx.Lookup(p2pobs.LookupFailed, p2pobs.CacheNone, 0, false)
			},
			want: map[string]uint32{"discovery_unavailable": 1},
		},
		{
			name: "a record was read and names nobody",
			given: func(fx *fixture) {
				fx.Lookup(p2pobs.LookupFreshEmpty, p2pobs.CacheNone, 0, false)
				fx.RecordTickets(0)
			},
			want: map[string]uint32{"observed_empty": 1},
		},
		{
			name: "only the cache was read and names nobody",
			given: func(fx *fixture) {
				fx.Lookup(p2pobs.LookupFailed, p2pobs.CacheEmpty, 0, false)
			},
			want: map[string]uint32{"observed_empty": 1},
		},
		{
			name:  "the record names a sibling with a usable ticket",
			given: func(fx *fixture) { fx.RecordTickets(1) },
			want:  map[string]uint32{"none_no_endpoint": 1},
		},
		{
			name:  "a LAN peer proved the account",
			given: func(fx *fixture) { fx.LANProof("sibling", true) },
			want:  map[string]uint32{"none_no_endpoint": 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t)
			fx.SessionStarted(0)
			tc.given(fx)

			// when: the deadline passes
			fx.timers.fire(0)

			// then
			assert.Equal(t, tc.want, sessionsOf(fx.counters()))
		})
	}
	t.Run("a session that only an inbound connection made eligible is connected", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.SessionStarted(0)
		want := map[string]uint32{"iroh": 1}

		// when
		fx.DeviceLive("sibling", 1, true)
		fx.timers.fire(0)

		// then
		got := fx.counters()
		assert.Equal(t, want, sessionsOf(got))
		assert.Equal(t, uint32(1), got.InboundLive)
	})
}

func TestSessionThatDidNotConnectSaysWhereItStopped(t *testing.T) {
	failed := func(outcome p2pobs.DialOutcome) func(fx *fixture) {
		return func(fx *fixture) {
			fx.EndpointOpened()
			fx.Planned(p2pobs.Plan{Dialable: 1, Considered: 1})
			fx.DialStarted()
			fx.DialSettled(outcome, 0)
		}
	}
	for _, tc := range []struct {
		name       string
		given      func(fx *fixture)
		endedEarly bool
		want       string
	}{
		{"a dial is in flight", func(fx *fixture) {
			fx.EndpointOpened()
			fx.Planned(p2pobs.Plan{Dialable: 1, Considered: 1})
			fx.DialStarted()
		}, false, "none_pending"},
		{"the dial budget is used up before anything failed", func(fx *fixture) {
			fx.EndpointOpened()
			fx.Planned(p2pobs.Plan{Dialable: 1, RateLimited: true})
		}, false, "none_pending"},
		{"a dial failed and the device is in backoff: it says how the dial failed", func(fx *fixture) {
			failed(p2pobs.DialFailedTimeout)(fx)
			fx.Planned(p2pobs.Plan{Dialable: 1, Considered: 1, Backoff: 1})
		}, false, "none_dial_failed_timeout"},
		{"a dial failed and the dial budget is used up: it says how the dial failed", func(fx *fixture) {
			failed(p2pobs.DialFailedRefused)(fx)
			fx.Planned(p2pobs.Plan{Dialable: 1, RateLimited: true})
		}, false, "none_dial_failed_refused"},
		{"a dial failed and the next one is in flight", func(fx *fixture) {
			failed(p2pobs.DialFailedRefused)(fx)
			fx.DialStarted()
		}, false, "none_pending"},
		{"the endpoint never opened", func(fx *fixture) {}, false, "none_no_endpoint"},
		{"the home relay is away", func(fx *fixture) {
			fx.EndpointOpened()
			fx.Planned(p2pobs.Plan{Dialable: 1, NoHomeRelay: true})
		}, false, "none_no_home_relay"},
		{"every sibling is marked as on the LAN", func(fx *fixture) {
			fx.EndpointOpened()
			fx.Planned(p2pobs.Plan{Dialable: 0})
		}, false, "none_no_usable_ticket"},
		{"the last dial showed another account", failed(p2pobs.DialFailedAccount), false, "none_dial_failed_account"},
		{"the last dial was rejected for its early data", failed(p2pobs.DialFailedZeroRTT), false, "none_dial_failed_zero_rtt"},
		{"the last dial timed out", failed(p2pobs.DialFailedTimeout), false, "none_dial_failed_timeout"},
		{"the last dial was refused", failed(p2pobs.DialFailedRefused), false, "none_dial_failed_refused"},
		{"the last dial failed otherwise", failed(p2pobs.DialFailedOther), false, "none_dial_failed_other"},
		{"a later failure replaces an earlier one", func(fx *fixture) {
			failed(p2pobs.DialFailedTimeout)(fx)
			fx.DialStarted()
			fx.DialSettled(p2pobs.DialFailedRefused, 0)
		}, false, "none_dial_failed_refused"},
		{"nothing was dialed although a device could be", func(fx *fixture) {
			fx.EndpointOpened()
			fx.Planned(p2pobs.Plan{Dialable: 1, Considered: 1, Capacity: 1})
		}, false, "none_never_attempted"},
		{"the session ended before anything could be tried", func(fx *fixture) {
			fx.EndpointOpened()
			fx.Planned(p2pobs.Plan{Dialable: 1, Considered: 1})
		}, true, "none_ended_early"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: an eligible session
			fx := newFixture(t)
			fx.RecordTickets(1)
			fx.SessionStarted(0)
			tc.given(fx)
			want := map[string]uint32{tc.want: 1}

			// when
			if tc.endedEarly {
				fx.clock.advance(5 * time.Second)
				fx.SessionEnded(p2pobs.SessionEndBackground)
			} else {
				fx.clock.advance(sessionDeadline)
				fx.timers.fire(0)
			}

			// then
			got := fx.counters()
			assert.Equal(t, want, sessionsOf(got))
			assert.Equal(t, uint32(1), got.NoLANNone, "no LAN peer proved the account: only iroh could have connected it")
		})
	}
}

func TestSessionIsCountedUnderTheNetworkOfItsStart(t *testing.T) {
	// given: on cellular when the session starts
	fx := newFixture(t, onMobile)
	fx.AccountActive(true)
	fx.NetworkType(p2pobs.NetworkCellular)
	fx.RecordTickets(1)
	fx.SessionStarted(0)
	var want [p2pobs.NumNetworks][numSessionOutcomes]uint32
	want[p2pobs.NetworkCellular][sessIroh] = 1

	// when: the phone moves to Wi-Fi before the device connects
	fx.NetworkType(p2pobs.NetworkWifi)
	fx.DeviceLive("sibling", 1, false)
	fx.timers.fire(0)

	// then
	assert.Equal(t, want, fx.counters().Sessions)
}

func TestIrohNeededSessions(t *testing.T) {
	t.Run("a session in which a LAN peer proved the account is left out", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.LANProof("sibling", true)
		fx.RecordTickets(1)
		fx.SessionStarted(0)

		// when
		fx.DeviceLive("sibling", 1, false)
		fx.timers.fire(0)

		// then
		got := fx.counters()
		assert.Zero(t, got.NoLANIroh)
		assert.Zero(t, got.NoLANNone)
	})
	t.Run("a session without one counts its iroh connection", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.SessionStarted(0)

		// when
		fx.DeviceLive("sibling", 1, false)
		fx.timers.fire(0)

		// then
		got := fx.counters()
		assert.Equal(t, uint32(1), got.NoLANIroh)
		assert.Zero(t, got.NoLANNone)
	})
}

func TestStaleConnectionsAreNotLive(t *testing.T) {
	t.Run("the connections of an endpoint that closed, whose close was not reported", func(t *testing.T) {
		// given: a device is live, and the endpoint closes under it
		fx := newFixture(t)
		fx.RecordTickets(1)
		fx.EndpointOpened()
		fx.DeviceLive("sibling", 7, false)
		fx.EndpointClosed(7)
		want := map[string]uint32{"none_no_endpoint": 1}

		// when: the next session starts, and the old connection is reported
		// once more, late
		fx.RecordTickets(1)
		fx.SessionStarted(7)
		fx.DeviceLive("sibling", 7, false)
		fx.timers.fire(0)

		// then: the device was not "already connected"
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
	t.Run("the close of an old connection does not unlist its replacement", func(t *testing.T) {
		// given: a reconnect whose old connection's close comes last
		fx := newFixture(t)
		fx.DeviceLive("sibling", 1, false)
		fx.DeviceLive("sibling", 2, true)
		fx.DeviceGone("sibling", 1)
		want := map[string]uint32{"already": 1}

		// when
		fx.SessionStarted(0)
		fx.SessionEnded(p2pobs.SessionEndStopped)

		// then
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
}

func TestCoverage(t *testing.T) {
	const second = int64(time.Second)
	t.Run("a Space goes through unknown, device, LAN, node and none", func(t *testing.T) {
		// given
		fx := newFixture(t)
		want := [p2pobs.NumCoverage]int64{
			p2pobs.CoverageUnknown: 1 * second,
			p2pobs.CoverageDevice:  2 * second,
			p2pobs.CoverageLAN:     3 * second,
			p2pobs.CoverageNode:    4 * second,
			p2pobs.CoverageNone:    5 * second,
		}

		// when
		fx.SpaceRoute("space", 1, p2pobs.CoverageUnknown)
		fx.clock.advance(1 * time.Second)
		fx.SpaceRoute("space", 1, p2pobs.CoverageDevice)
		fx.clock.advance(2 * time.Second)
		fx.SpaceRoute("space", 1, p2pobs.CoverageLAN)
		fx.clock.advance(3 * time.Second)
		fx.SpaceRoute("space", 1, p2pobs.CoverageNode)
		fx.clock.advance(4 * time.Second)
		fx.SpaceRoute("space", 1, p2pobs.CoverageNone)
		fx.clock.advance(5 * time.Second)
		fx.SpaceClosed("space", 1)
		fx.clock.advance(time.Hour)
		fx.check(false)

		// then: nothing after the Space closed
		assert.Equal(t, want, fx.counters().CoverageNs)
	})
	t.Run("every Space counts, each once", func(t *testing.T) {
		// given: two Spaces on their node, one of them reported twice
		fx := newFixture(t)
		want := [p2pobs.NumCoverage]int64{p2pobs.CoverageNode: 20 * second}

		// when
		fx.SpaceRoute("a", 1, p2pobs.CoverageNode)
		fx.SpaceRoute("a", 1, p2pobs.CoverageNode)
		fx.SpaceRoute("b", 2, p2pobs.CoverageNode)
		fx.clock.advance(10 * time.Second)
		fx.check(false)

		// then
		assert.Equal(t, want, fx.counters().CoverageNs)
	})
	t.Run("a manager that closes late does not take the Space of its successor", func(t *testing.T) {
		// given: the Space was reopened with a new manager
		fx := newFixture(t)
		fx.SpaceRoute("space", 1, p2pobs.CoverageNode)
		fx.SpaceRoute("space", 2, p2pobs.CoverageDevice)
		want := [p2pobs.NumCoverage]int64{p2pobs.CoverageDevice: 10 * second}

		// when: the old manager reports and closes after that
		fx.SpaceRoute("space", 1, p2pobs.CoverageNone)
		fx.SpaceClosed("space", 1)
		fx.clock.advance(10 * time.Second)
		fx.check(false)

		// then
		assert.Equal(t, want, fx.counters().CoverageNs)
	})
}

func TestClocksRunOnlyWhileTheAccountDoes(t *testing.T) {
	const second = int64(time.Second)
	t.Run("a mobile account in the background", func(t *testing.T) {
		// given: a mobile account starts with its clocks stopped
		fx := newFixture(t, onMobile)
		fx.SpaceRoute("space", 1, p2pobs.CoverageNode)
		fx.Adoption(p2pobs.AdoptionOn)
		fx.clock.advance(time.Hour)
		wantCoverage := [p2pobs.NumCoverage]int64{p2pobs.CoverageNode: 30 * second}
		wantAdoption := [p2pobs.NumAdoption]int64{p2pobs.AdoptionOn: 30 * second}

		// when: 10 s in the foreground, an hour in the background, 20 s again
		fx.AccountActive(true)
		fx.clock.advance(10 * time.Second)
		fx.AccountActive(false)
		fx.clock.advance(time.Hour)
		fx.AccountActive(true)
		fx.clock.advance(20 * time.Second)
		fx.check(false)

		// then
		got := fx.counters()
		assert.Equal(t, wantCoverage, got.CoverageNs)
		assert.Equal(t, wantAdoption, got.AdoptionNs)
	})
	t.Run("a desktop that slept, with a monotonic clock that ran through the sleep", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.SpaceRoute("space", 1, p2pobs.CoverageNode)
		want := [p2pobs.NumCoverage]int64{p2pobs.CoverageNode: 15 * second}

		// when: 10 s awake, an hour asleep, 5 s awake
		fx.clock.advance(10 * time.Second)
		fx.clock.advance(time.Hour)
		fx.WakeGap(time.Hour)
		fx.clock.advance(5 * time.Second)
		fx.check(false)

		// then
		assert.Equal(t, want, fx.counters().CoverageNs)
	})
	t.Run("a wake gap ends the desktop session, and the next starts on the flush", func(t *testing.T) {
		// given: a session that is connected over the LAN and over iroh
		fx := newFixture(t)
		fx.LANProof("lan-sibling", true)
		fx.LANConn("lan-sibling", 1, true)
		fx.DeviceLive("sibling", 3, false)
		fx.SessionStarted(0)
		want := map[string]uint32{"already": 1, "none_no_endpoint": 1}

		// when: the device sleeps; the pool is flushed after it, before the
		// closes of the old connections are reported
		fx.WakeGap(0)
		fx.SessionStarted(3)
		fx.timers.fire(1)

		// then: the session after the sleep did not find them "already" live
		assert.Equal(t, want, sessionsOf(fx.counters()))
	})
	t.Run("a wake gap does not end a mobile session", func(t *testing.T) {
		// given
		fx := newFixture(t, onMobile)
		fx.AccountActive(true)
		fx.RecordTickets(1)
		fx.SessionStarted(0)
		want := map[string]uint32{"iroh": 1}

		// when
		fx.WakeGap(0)
		fx.DeviceLive("sibling", 1, false)
		fx.timers.fire(0)

		// then: still the same session
		assert.Equal(t, want, sessionsOf(fx.counters()))
		assert.Equal(t, 1, fx.timers.count())
	})
}

func TestLANToIrohHandover(t *testing.T) {
	proved := func(fx *fixture) {
		fx.SessionStarted(0)
		fx.LANProof("sibling", true)
		fx.LANConn("sibling", 1, true)
	}
	t.Run("timed from the close of the LAN connection to the iroh one", func(t *testing.T) {
		// given
		fx := newFixture(t)
		proved(fx)
		want := Hist{0, 0, 0, 1}

		// when
		fx.LANConn("sibling", 1, false)
		fx.clock.advance(4 * time.Second)
		fx.DeviceLive("sibling", 1, false)
		fx.DeviceLive("sibling", 2, true)

		// then: once for the sibling
		got := fx.counters()
		assert.Equal(t, want, got.LANToIrohMs)
		assert.Zero(t, got.LANToIrohCensored)
	})
	t.Run("the close of an older LAN connection starts nothing", func(t *testing.T) {
		// given: the LAN connection was replaced by a newer one
		fx := newFixture(t)
		proved(fx)
		fx.LANConn("sibling", 2, true)

		// when: the old one's close is reported, then iroh comes up
		fx.LANConn("sibling", 1, false)
		fx.DeviceLive("sibling", 1, false)

		// then
		got := fx.counters()
		assert.Zero(t, got.LANToIrohMs.Total())
		assert.Zero(t, got.LANToIrohCensored)
	})
	for _, tc := range []struct {
		name   string
		censor func(fx *fixture)
	}{
		{"the LAN came back", func(fx *fixture) { fx.LANConn("sibling", 2, true) }},
		{"the account went to the background", func(fx *fixture) { fx.AccountActive(false); fx.AccountActive(true) }},
		{"the session ended", func(fx *fixture) { fx.SessionEnded(p2pobs.SessionEndDisabled) }},
		{"the device slept", func(fx *fixture) { fx.WakeGap(0) }},
		{"ten minutes passed", func(fx *fixture) { fx.clock.advance(handoverCensor + time.Second) }},
	} {
		t.Run("not measured when "+tc.name, func(t *testing.T) {
			// given: a handover that is being timed
			fx := newFixture(t)
			proved(fx)
			fx.LANConn("sibling", 1, false)

			// when
			tc.censor(fx)
			fx.DeviceLive("sibling", 1, false)

			// then
			got := fx.counters()
			assert.Zero(t, got.LANToIrohMs.Total())
			assert.Equal(t, uint32(1), got.LANToIrohCensored)
		})
	}
}

func TestHomeRelay(t *testing.T) {
	const second = int64(time.Second)
	type want struct {
		Events  [numHomeRelay]uint32
		Up      int64
		Down    int64
		NotOpen int64
	}
	t.Run("an attach, an outage and its recovery", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.SessionStarted(0)
		w := want{
			Events:  [numHomeRelay]uint32{homeFirstAttach: 1, homeOutage: 1, homeRecovery: 1},
			Up:      (10 + 5) * second,
			Down:    (2 + 3) * second,
			NotOpen: 7 * second,
		}

		// when: 7 s until the endpoint opens, 1 s until the first sample
		fx.clock.advance(7 * time.Second)
		fx.EndpointOpened()
		fx.clock.advance(time.Second)
		fx.HomeRelay(false)
		fx.clock.advance(2 * time.Second)
		fx.HomeRelay(true)
		fx.HomeRelay(true)
		fx.clock.advance(10 * time.Second)
		fx.HomeRelay(false)
		fx.clock.advance(3 * time.Second)
		fx.HomeRelay(true)
		fx.clock.advance(5 * time.Second)
		fx.EndpointClosed(0)
		fx.SessionEnded(p2pobs.SessionEndStopped)

		// then
		c := fx.counters()
		assert.Equal(t, w, want{c.HomeRelay, c.RelayUpNs, c.RelayDownNs, c.UnopenedNs})
	})
	t.Run("an endpoint that closed before its relay was sampled", func(t *testing.T) {
		// given
		fx := newFixture(t)
		w := [numHomeRelay]uint32{homeNeverSampled: 1}

		// when
		fx.EndpointOpened()
		fx.EndpointClosed(0)
		fx.HomeRelay(true)

		// then: a sample without an endpoint counts nothing
		assert.Equal(t, w, fx.counters().HomeRelay)
	})
	t.Run("each endpoint attaches for itself", func(t *testing.T) {
		// given
		fx := newFixture(t)
		w := [numHomeRelay]uint32{homeFirstAttach: 2}

		// when
		fx.EndpointOpened()
		fx.HomeRelay(true)
		fx.EndpointClosed(0)
		fx.EndpointOpened()
		fx.HomeRelay(true)

		// then: the second attach is no recovery
		assert.Equal(t, w, fx.counters().HomeRelay)
	})
}

func TestAdoption(t *testing.T) {
	// given
	fx := newFixture(t)
	fx.Adoption(p2pobs.AdoptionOn)
	fx.Adoption(p2pobs.AdoptionOn)

	// when
	fx.Adoption(p2pobs.AdoptionUserOptOut)

	// then: the first report and the repeat are no change
	got := fx.counters()
	assert.Equal(t, uint32(1), got.AdoptionChanges)
	assert.Equal(t, int8(p2pobs.AdoptionUserOptOut), got.Adoption)
}

func TestFileReads(t *testing.T) {
	// given
	fx := newFixture(t)
	wantReads := [numFileSlots]uint32{
		fileLAN:                            1,
		fileNode:                           1,
		fileDeviceNotBackedUp:              1,
		fileDeviceAfterUnreachableBackedUp: 1,
		fileDeviceAfterUnreachableUnknown:  1,
		fileFailedAfterUnreachableBackedUp: 1,
		fileFailedAfterUnreachableUnknown:  1,
		fileFailedOther:                    1,
		fileCanceled:                       1,
	}
	wantBytes := [numByteSources]uint64{bytesLAN: 10, bytesNode: 20, bytesDevice: 30 + 40 + 50}

	// when
	fx.FileRead(p2pobs.FileLAN, p2pobs.BackupUnknown, 10)
	fx.FileRead(p2pobs.FileNode, p2pobs.BackupBackedUp, 20)
	fx.FileRead(p2pobs.FileDeviceNotBackedUp, p2pobs.BackupUnknown, 30)
	fx.FileRead(p2pobs.FileDeviceAfterNodeUnreachable, p2pobs.BackupBackedUp, 40)
	fx.FileRead(p2pobs.FileDeviceAfterNodeUnreachable, p2pobs.BackupUnknown, 50)
	fx.FileRead(p2pobs.FileFailedAfterNodeUnreachable, p2pobs.BackupBackedUp, 0)
	fx.FileRead(p2pobs.FileFailedAfterNodeUnreachable, p2pobs.BackupUnknown, 0)
	fx.FileRead(p2pobs.FileFailedOther, p2pobs.BackupUnknown, 0)
	fx.FileRead(p2pobs.FileCanceled, p2pobs.BackupUnknown, 0)

	// then
	got := fx.counters()
	assert.Equal(t, wantReads, got.FileReads)
	assert.Equal(t, wantBytes, got.FileBytes)
}

func TestHistBucketBoundaries(t *testing.T) {
	ms := time.Millisecond
	for _, tc := range []struct {
		d    time.Duration
		want int
	}{
		{0, 0}, {500 * ms, 0}, {500*ms + 1, 1},
		{1000 * ms, 1}, {1000*ms + 1, 2},
		{2000 * ms, 2}, {2000*ms + 1, 3},
		{6000 * ms, 3}, {6000*ms + 1, 4},
		{20000 * ms, 4}, {20000*ms + 1, 5},
		{60000 * ms, 5}, {60000*ms + 1, 6},
		{300000 * ms, 6}, {300000*ms + 1, 7},
		{24 * time.Hour, 7},
	} {
		t.Run(tc.d.String(), func(t *testing.T) {
			// given
			var got, want Hist
			want[tc.want] = 1

			// when
			got.Observe(tc.d)

			// then
			assert.Equal(t, want, got)
			assert.Equal(t, uint64(1), got.Total())
		})
	}
}

func TestHeadSyncRoundsAreCounted(t *testing.T) {
	// given
	fx := newFixture(t)
	want := [p2pobs.NumHeadSyncResults]uint32{p2pobs.HeadSyncEqual: 2, p2pobs.HeadSyncDiffer: 1, p2pobs.HeadSyncFailed: 1}

	// when
	fx.HeadSyncRound(p2pobs.HeadSyncEqual, 100)
	fx.HeadSyncRound(p2pobs.HeadSyncEqual, 100)
	fx.HeadSyncRound(p2pobs.HeadSyncDiffer, 1000)
	fx.HeadSyncRound(p2pobs.HeadSyncFailed, 0)

	// then
	got := fx.counters()
	assert.Equal(t, want, got.HeadSync)
	assert.Equal(t, uint64(1200), got.HeadSyncBytes)
}

func TestEachPackagedRelayHasItsOwnSlot(t *testing.T) {
	// given: a packaged list of two relays
	fx := newFixture(t)
	require.Equal(t, 2, fx.relays)
	type slots struct{ First, Second, Third, Custom uint32 }
	want := slots{First: 1, Second: 2, Third: 0, Custom: 3}

	// when: both answer, and so do a relay past the end of the list, a
	// relay of another network and one with an index that is none
	fx.RelayGet(0, p2pobs.RelayGetOK, time.Second)
	fx.RelayGet(1, p2pobs.RelayGetOK, time.Second)
	fx.RelayGet(1, p2pobs.RelayGetOK, time.Second)
	fx.RelayGet(2, p2pobs.RelayGetOK, time.Second)
	fx.RelayGet(p2pobs.RelayCustom, p2pobs.RelayGetOK, time.Second)
	fx.RelayGet(1<<30, p2pobs.RelayGetOK, time.Second)

	// then: what is not in the list is counted together
	c := fx.counters()
	got := slots{
		c.Relays[0].Get[p2pobs.RelayGetOK], c.Relays[1].Get[p2pobs.RelayGetOK],
		c.Relays[2].Get[p2pobs.RelayGetOK], c.Relays[relayCustomSlot].Get[p2pobs.RelayGetOK],
	}
	assert.Equal(t, want, got)
}
