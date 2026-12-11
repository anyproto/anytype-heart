package peermanager

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lightManagers are n managers of opened Spaces under one provider that
// counts, with just what serving a LAN peer needs.
func lightManagers(t *testing.T, n int) (*provider, []*clientPeerManager) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	prov := &provider{rec: &recordedStats{}}
	prov.ctx, prov.ctxCancel = context.WithCancel(context.Background())
	t.Cleanup(prov.ctxCancel)
	managers := make([]*clientPeerManager, n)
	for i := range managers {
		managers[i] = &clientPeerManager{
			p:                       prov,
			spaceId:                 fmt.Sprintf("space-%d", i),
			watchingPeers:           map[string]struct{}{},
			rebuildResponsiblePeers: make(chan struct{}, 1),
			ctx:                     ctx,
			ctxCancel:               cancel,
			covered:                 true,
			managerId:               uint64(i + 1),
		}
	}
	return prov, managers
}

func TestOneRouteWatcherPerConnectionWhateverTheSpaceCount(t *testing.T) {
	// given: 2,000 opened Spaces served by one LAN connection of a device
	const spaces = 2000
	_, managers := lightManagers(t, spaces)
	first := newTestPeer("lan")
	for _, m := range managers {
		m.serveLocalPeer(first)
	}
	before := runtime.NumGoroutine()

	// when: a second connection of the device replaces it in every Space,
	// while the watchers of the first still wait
	second := newTestPeer("lan")
	for _, m := range managers {
		m.serveLocalPeer(second)
	}

	// then: the statistics watch it once, not once per Space
	added := runtime.NumGoroutine() - before
	assert.LessOrEqual(t, added, 10, "goroutines added by one LAN replacement over %d Spaces", spaces)

	// and every Space still hears its close
	require.NoError(t, second.Close())
	require.Eventually(t, func() bool {
		for _, m := range managers {
			m.Lock()
			watched := len(m.routeWatched)
			m.Unlock()
			if watched > 0 {
				return false
			}
		}
		return true
	}, 10*time.Second, 5*time.Millisecond)
}

func TestAClosedSpaceStopsWaitingForTheRoute(t *testing.T) {
	// given: a Space whose route waits for the close of a replacement LAN
	// connection
	f, _ := routeFixture(t)
	f.cm.ctx, f.cm.ctxCancel = context.WithCancel(context.Background())
	f.peerToPeerStatus.EXPECT().UnregisterSpace(deviceSpace)
	first, second := newTestPeer("lan"), newTestPeer("lan")
	f.cm.serveLocalPeer(first)
	f.cm.serveLocalPeer(second)
	f.cm.p.routeWatchMu.Lock()
	require.Len(t, f.cm.p.routeWatch, 1)
	f.cm.p.routeWatchMu.Unlock()

	// when
	require.NoError(t, f.cm.Close(context.Background()))

	// then: the watcher of the connection is gone with the last Space
	f.cm.p.routeWatchMu.Lock()
	defer f.cm.p.routeWatchMu.Unlock()
	assert.Empty(t, f.cm.p.routeWatch)
}
