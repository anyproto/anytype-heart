package spacecore

import (
	"fmt"
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

func TestADisplacedConnectionIsNotKeptAlive(t *testing.T) {
	const irohAddr = accountp2p.IrohPrefix + "ticket"
	t.Run("the connection a takeover was counted for is not reachable once it is dropped", func(t *testing.T) {
		// given: a LAN connection took over from an iroh connection, which
		// the pool then closed
		s := &service{}
		displaced := newPooledConn("mac", irohAddr)
		gone := weak.Make(displaced)
		require.True(t, s.firstToDisplace("mac", displaced))
		require.NoError(t, displaced.Close())

		// when: nothing else holds it
		displaced = nil

		// then
		assert.Eventually(t, func() bool {
			runtime.GC()
			return gone.Value() == nil
		}, 5*time.Second, 10*time.Millisecond, "the displaced connection is still reachable")
		// the service, and what it keeps, lives on
		runtime.KeepAlive(s)
	})
	t.Run("the takeovers of devices that are gone are forgotten", func(t *testing.T) {
		// given: a hundred devices were taken over from, one after the other
		s := &service{}
		for i := range 100 {
			conn := newPooledConn(fmt.Sprintf("device-%d", i), irohAddr)
			require.True(t, s.firstToDisplace(conn.Id(), conn))
			require.NoError(t, conn.Close())
		}

		// when: another takeover, after their connections were collected
		last := newPooledConn("last", irohAddr)
		assert.Eventually(t, func() bool {
			runtime.GC()
			s.firstToDisplace("last", last)
			s.displacedMu.Lock()
			defer s.displacedMu.Unlock()
			return len(s.lastDisplaced) == 1
		}, 5*time.Second, 10*time.Millisecond, "the map keeps the devices that are gone")
	})
	t.Run("a connection that another exchange still holds is counted once, whatever came between", func(t *testing.T) {
		// given: a takeover from a connection that the second exchange over
		// it still holds, and a takeover of another device in between
		s := &service{}
		shared := newPooledConn("mac", irohAddr)
		require.True(t, s.firstToDisplace("mac", shared))
		require.NoError(t, shared.Close())
		runtime.GC()
		require.True(t, s.firstToDisplace("other", newPooledConn("other", irohAddr)))

		// when / then
		assert.False(t, s.firstToDisplace("mac", shared))
	})
}
