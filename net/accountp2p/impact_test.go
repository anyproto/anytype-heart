package accountp2p

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// loadingPool is a pool whose entry for every peer is still loading: a Pick
// waits for its context. It counts the picks, and those that had to wait.
type loadingPool struct {
	*fakePool
	picks, waited atomic.Int32
}

func (p *loadingPool) Pick(ctx context.Context, _ string) (peer.Peer, error) {
	p.picks.Add(1)
	if ctx.Err() == nil {
		p.waited.Add(1)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAFailedDialOfADeviceOnTheLANWaitsForNoPoolEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		rec       p2pobs.Recorder
		wantPicks bool
	}{
		"analytics off": {rec: p2pobs.Nop{}},
		"analytics on":  {rec: newRecorded(), wantPicks: true},
	} {
		t.Run(name, func(t *testing.T) {
			// given: the dial fails as discovery marks the device as on the
			// LAN, and the device's pool entry is still loading
			fx := newFixture(t, "a-self")
			fx.rec = tc.rec
			fx.markOpen()
			fx.know("z-device")
			fx.dialer.dial = func(context.Context, string) (peer.Peer, error) {
				fx.book.SetLANActive("z-device", true)
				return nil, errors.New("unreachable")
			}
			id, ticket, _ := fx.nextDial(time.Now())
			require.Equal(t, "z-device", id)
			pool := &loadingPool{fakePool: fx.pool}
			fx.Service.pool = pool

			// when
			fx.dial(fx.ctx, id, ticket)

			// then: the statistics look at the pool only while they count,
			// and never wait for an entry that loads
			assert.Equal(t, tc.wantPicks, pool.picks.Load() > 0, "picks: %d", pool.picks.Load())
			assert.Zero(t, pool.waited.Load(), "a pick waited for a loading entry")
		})
	}
}

func TestLookupsCountNoSiblingsWhileNobodyCounts(t *testing.T) {
	for name, tc := range map[string]struct {
		rec        p2pobs.Recorder
		wantCounts bool
	}{
		"analytics off": {rec: p2pobs.Nop{}},
		"analytics on":  {rec: newRecorded(), wantCounts: true},
	} {
		t.Run(name, func(t *testing.T) {
			// given: a sibling is published, and this device read it once,
			// so its cache is warm
			ctx := context.Background()
			identity, _, err := crypto.GenerateRandomEd25519KeyPair()
			require.NoError(t, err)
			relay := httptest.NewServer(dnsserver.New())
			defer relay.Close()
			sibling, _ := lookupDevice(t, identity, true, relay.URL)
			sibling.online(t)
			require.NoError(t, sibling.cycle(ctx))
			d := testLayer(t, identity, t.TempDir(), relay.URL)
			d.observe(tc.rec, true)
			require.NoError(t, d.cycle(ctx))
			var counted atomic.Int32
			d.isNode = func(string) bool {
				counted.Add(1)
				return false
			}

			// when: the next lookup
			require.NoError(t, d.cycle(ctx))

			// then: the siblings are counted for the statistics only while
			// they count; the device still gets them
			assert.Equal(t, tc.wantCounts, counted.Load() > 0, "sibling counts: %d", counted.Load())
			assert.True(t, d.knows(sibling.id))
		})
	}
}
