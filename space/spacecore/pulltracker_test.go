package spacecore

import (
	"errors"
	"testing"

	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/stretchr/testify/assert"
)

type recordedPulls struct{ events []commonspace.PullEvent }

func (r *recordedPulls) ObservePullEvent(ev commonspace.PullEvent) { r.events = append(r.events, ev) }

func TestPullTracker(t *testing.T) {
	result := func(peerId string, err error) commonspace.PullEvent {
		return commonspace.PullEvent{Kind: commonspace.PullEventResult, SpaceId: "tech", PeerId: peerId, Err: err}
	}
	newTracker := func() (*pullTracker, *recordedPulls) {
		next := &recordedPulls{}
		return newPullTracker(next, func(string) []string { return []string{"node"} }, func() string { return "tech" }), next
	}

	t.Run("a device or a LAN peer saying the space is missing is no node's answer", func(t *testing.T) {
		// given
		tracker, next := newTracker()

		// when
		tracker.ObservePullEvent(result("device", spacesyncproto.ErrSpaceMissing))
		tracker.ObservePullEvent(result("lan", spacesyncproto.ErrSpaceMissing))

		// then
		assert.False(t, tracker.nodeAnsweredMissing("tech"))
		assert.Len(t, next.events, 2, "the events still reach the next observer")
	})
	t.Run("a node saying the space is missing is", func(t *testing.T) {
		// given
		tracker, _ := newTracker()

		// when
		tracker.ObservePullEvent(result("node", spacesyncproto.ErrSpaceMissing))
		tracker.ObservePullEvent(result("device", spacesyncproto.ErrSpaceMissing))

		// then
		assert.True(t, tracker.nodeAnsweredMissing("tech"))
		assert.False(t, tracker.nodeAnsweredMissing("other"))
	})
	t.Run("a node that could not be reached takes the answer back", func(t *testing.T) {
		// given
		tracker, _ := newTracker()
		tracker.ObservePullEvent(result("node", spacesyncproto.ErrSpaceMissing))

		// when
		tracker.ObservePullEvent(result("node", errors.New("unable to connect")))

		// then
		assert.False(t, tracker.nodeAnsweredMissing("tech"))
	})
	t.Run("a pull that succeeded takes the answer back", func(t *testing.T) {
		// given
		tracker, _ := newTracker()
		tracker.ObservePullEvent(result("node", spacesyncproto.ErrSpaceMissing))

		// when
		tracker.ObservePullEvent(result("device", nil))

		// then
		assert.False(t, tracker.nodeAnsweredMissing("tech"))
	})
	t.Run("nothing is kept for the failed pulls of other spaces", func(t *testing.T) {
		// given: a sibling's head sync named spaces this device lacks, and
		// a node answered for each of them
		tracker, next := newTracker()

		// when
		for _, spaceId := range []string{"s1", "s2", "s3"} {
			tracker.ObservePullEvent(commonspace.PullEvent{Kind: commonspace.PullEventResult, SpaceId: spaceId, PeerId: "node", Err: spacesyncproto.ErrSpaceMissing})
		}

		// then
		assert.False(t, tracker.nodeAnsweredMissing("s1"))
		assert.False(t, tracker.nodeAnsweredMissing("tech"))
		assert.Len(t, next.events, 3)
	})
}
