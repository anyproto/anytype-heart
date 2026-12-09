package metrics

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

// waitingInsertIds returns the insert ids of the events waiting for an identity.
func (fx *fixture) waitingInsertIds() []string {
	fx.client.pending.lock.Lock()
	defer fx.client.pending.lock.Unlock()
	var ids []string
	for _, ev := range fx.client.pending.waiting {
		ids = append(ids, ev.InsertId)
	}
	return ids
}

func TestPendingIdentity(t *testing.T) {
	t.Run("events queued before any identity adopt the next identity set", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.SetPlatform("mac")
		fx.SetStartVersion("0.50.0-start")
		fx.Send(&namedEvent{name: "before account 1"})
		fx.Send(&namedEvent{name: "before account 2"})
		waitingIds := fx.waitingInsertIds()
		adopted := anymetry.Envelope{StartVersion: "0.50.0-start", Platform: "mac", DeviceId: "deviceA", UserId: "userA"}
		want := [][]sentEvent{{
			{EventType: "before account 1", Properties: "{}", Envelope: adopted},
			{EventType: "before account 2", Properties: "{}", Envelope: adopted},
		}}

		// when
		errBefore := fx.flush() // nothing is in the batch yet
		fx.SetDeviceId("deviceA")
		errPartial := fx.flush() // only the device is set: the events still wait
		fx.SetUserId("userA")
		errAfter := fx.flush()

		// then
		require.NoError(t, errBefore)
		require.NoError(t, errPartial)
		require.NoError(t, errAfter)
		assert.Equal(t, want, fx.server.received())
		require.Len(t, waitingIds, 2)
		assert.Equal(t, [][]string{waitingIds}, fx.server.receivedInsertIds(), "adopted events keep their insert ids")
	})

	t.Run("an event queued after a switch keeps its own frozen identity, not the pending adoption", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Send(&namedEvent{name: "before account"})
		fx.SendSampled(&ChangeEvent{ChangeName: "blockCreate", SbType: "Page", Count: 1})
		fx.switchTo(envelopeA) // the adoption: the waiting event takes A
		fx.switchTo(envelopeB)
		fx.Send(&namedEvent{name: "after switch"})
		// a released event that captured no app version gets the one current at
		// its release; the test changes it between accounts only to tell them apart
		adoptedA := anymetry.Envelope{AppVersion: envelopeA.AppVersion, UserId: "userA", DeviceId: "deviceA"}
		recordedAfterSwitch := anymetry.Envelope{AppVersion: envelopeB.AppVersion, UserId: "userA", DeviceId: "deviceA"}
		want := [][]sentEvent{{
			{EventType: "before account", Properties: "{}", Envelope: adoptedA},
			{EventType: "after switch", Properties: "{}", Envelope: envelopeB},
			// captured before the adoption, recorded after the switch: it still takes A's identity
			{EventType: "ChangeEvent", Properties: `{"changeName":"blockCreate","sbType":"Page","count":1}`, Envelope: recordedAfterSwitch},
		}}

		// when
		fx.recordSampled()
		err := fx.flush()

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.server.received())
	})

	t.Run("a released event fills an empty app_version and keeps a captured one", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.Send(&namedEvent{name: "no app version"})
		fx.SetAppVersion("0.50.0")
		fx.Send(&namedEvent{name: "captured app version"})
		fx.SetAppVersion("0.50.1")
		want := [][]sentEvent{{
			{EventType: "no app version", Properties: "{}", Envelope: anymetry.Envelope{AppVersion: "0.50.1", DeviceId: "deviceA", UserId: "userA"}},
			{EventType: "captured app version", Properties: "{}", Envelope: anymetry.Envelope{AppVersion: "0.50.0", DeviceId: "deviceA", UserId: "userA"}},
		}}

		// when
		fx.SetDeviceId("deviceA")
		fx.SetUserId("userA")
		err := fx.flush()

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.server.received())
	})

	t.Run("the timeout drops or releases the waiting events", func(t *testing.T) {
		event := func(envelope anymetry.Envelope) [][]sentEvent {
			return [][]sentEvent{{{EventType: "before account", Properties: "{}", Envelope: envelope}}}
		}
		for _, tc := range []struct {
			name     string
			deviceId string // set before the timeout check, "" for none
			wait     time.Duration
			want     [][]sentEvent // everything sent, after the full identity is set later
		}{
			{
				name: "neither ID set at the timeout: dropped",
				wait: pendingTimeout + time.Second,
				want: nil,
			},
			{
				name:     "only the device set at the timeout: released with it",
				deviceId: "deviceA",
				wait:     pendingTimeout + time.Second,
				want:     event(anymetry.Envelope{DeviceId: "deviceA"}),
			},
			{
				name: "before the timeout: still waiting for the identity",
				wait: pendingTimeout - time.Second,
				want: event(anymetry.Envelope{DeviceId: "deviceA", UserId: "userA"}),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				fx := newFixture(t)
				fx.Send(&namedEvent{name: "before account"})
				if tc.deviceId != "" {
					fx.SetDeviceId(tc.deviceId)
				}

				// when
				fx.clock.advance(tc.wait)
				fx.client.releaseExpired()
				errAtTimeout := fx.flush()
				fx.SetDeviceId("deviceA")
				fx.SetUserId("userA")
				errAfterIdentity := fx.flush()

				// then
				require.NoError(t, errAtTimeout)
				require.NoError(t, errAfterIdentity)
				assert.Equal(t, tc.want, fx.server.received())
			})
		}
	})

	t.Run("the buffer is bounded and drops the oldest events", func(t *testing.T) {
		// given
		fx := newFixture(t)
		const extra = 4
		for i := 0; i < pendingLimit+extra; i++ {
			fx.Send(&namedEvent{name: fmt.Sprintf("event %d", i)})
		}
		var want []string
		for i := extra; i < pendingLimit+extra; i++ {
			want = append(want, fmt.Sprintf("event %d", i))
		}

		// when
		fx.switchTo(envelopeA)
		err := fx.flush()

		// then
		require.NoError(t, err)
		batches := fx.server.received()
		require.Len(t, batches, 1)
		var got []string
		for _, ev := range batches[0] {
			got = append(got, ev.EventType)
		}
		assert.Equal(t, want, got)
	})
}
