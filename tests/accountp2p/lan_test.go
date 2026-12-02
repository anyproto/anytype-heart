//go:build integration

package accountp2p_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
)

// testLAN reports the two ephemeral TCP listeners through Heart's native
// discovery bridge. All subsequent exchange, proof and sync use real yamux.
type testLAN struct {
	dir, role string
	mu        sync.Mutex
	stop      context.CancelFunc
}
type serviceAddress struct {
	ID   string
	Port int
}

func (l *testLAN) Provide(n localdiscovery.ProviderNotifier, port int, id, _ string) {
	l.Remove()
	ctx, cancel := context.WithCancel(context.Background())
	l.mu.Lock()
	l.stop = cancel
	l.mu.Unlock()
	data, _ := json.Marshal(serviceAddress{id, port})
	tmp := filepath.Join(l.dir, l.role+".lan.tmp")
	addr := filepath.Join(l.dir, l.role+".lan")
	if os.WriteFile(tmp, data, 0600) != nil || os.Rename(tmp, addr) != nil {
		return
	}
	other := "donor"
	if l.role == "donor" {
		other = "receiver"
	}
	go func() {
		timer := time.NewTicker(150 * time.Millisecond)
		defer timer.Stop()
		var last serviceAddress
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				b, e := os.ReadFile(filepath.Join(l.dir, other+".lan"))
				if e != nil {
					continue
				}
				var service serviceAddress
				if json.Unmarshal(b, &service) != nil || service == last {
					continue
				}
				last = service
				n.PeerDiscovered(ctx, localdiscovery.DiscoveredPeer{PeerId: service.ID, Addrs: []string{fmt.Sprintf("127.0.0.1:%d", service.Port)}}, localdiscovery.OwnAddresses{})
			}
		}
	}()
}
func (l *testLAN) Remove() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stop != nil {
		l.stop()
		l.stop = nil
		_ = os.Remove(filepath.Join(l.dir, l.role+".lan"))
	}
}
