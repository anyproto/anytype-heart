package p2pstats

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

func TestFinishedDayIsNotWrittenOverByALaterCheckAtClose(t *testing.T) {
	// given: a callback after midnight closed day one; Close has begun, and
	// the check that was asked for ran before the stop check and stored day
	// one
	fx := newFixture(t)
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.clock.advance(13 * time.Hour)
	fx.DialSettled(p2pobs.DialFailedOther, 0)
	fx.mu.Lock()
	fx.closing = true // as Close does before the stop check
	fx.mu.Unlock()
	fx.check(true)
	require.Equal(t, "2026-12-09", fx.store.stored(t).Day)

	// when: the new day counts some more, and the stop check runs
	fx.clock.advance(5 * time.Second)
	fx.Heartbeat()
	fx.DialSettled(p2pobs.DialOKStable, time.Second)
	fx.check(false)

	// then: nothing is sent, and the complete day is still what is stored
	assert.Empty(t, fx.sender.events())
	stored := fx.store.stored(t)
	assert.Equal(t, "2026-12-09", stored.Day)
	assert.Equal(t, uint32(1), stored.Counters.Dials[p2pobs.DialOKStable])
}
