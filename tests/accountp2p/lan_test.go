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

// testLAN reports the devices' ephemeral TCP listeners through Heart's native
// discovery bridge. All subsequent exchange, proof and sync use real yamux.
type testLAN struct {
	dir, role string
	mu        sync.Mutex
	stop      context.CancelFunc
	// what the bridge was started with, for a device that comes back to
	// the LAN (announce, discover)
	notifier localdiscovery.ProviderNotifier
	port     int
	id       string
}
type serviceAddress struct {
	ID   string
	Port int
}

func (l *testLAN) Provide(n localdiscovery.ProviderNotifier, port int, id, _ string) {
	l.Remove()
	l.mu.Lock()
	l.notifier, l.port, l.id = n, port, id
	l.mu.Unlock()
	if !l.announce() {
		return
	}
	l.discover()
}

// announce puts this device's listener on the test LAN, without looking for
// the other device: the other one can find it, and it finds nobody.
func (l *testLAN) announce() bool {
	l.mu.Lock()
	data, _ := json.Marshal(serviceAddress{l.id, l.port})
	l.mu.Unlock()
	tmp := filepath.Join(l.dir, l.role+".lan.tmp")
	addr := filepath.Join(l.dir, l.role+".lan")
	return os.WriteFile(tmp, data, 0600) == nil && os.Rename(tmp, addr) == nil
}

// discover looks for the other devices on the test LAN and reports each to
// Heart once, and again whenever its address changes. Whoever announced
// itself is found: the scenarios have two devices or three.
func (l *testLAN) discover() {
	ctx, cancel := context.WithCancel(context.Background())
	l.mu.Lock()
	if l.stop != nil {
		l.stop()
	}
	l.stop = cancel
	n := l.notifier
	l.mu.Unlock()
	own := l.role + ".lan"
	go func() {
		timer := time.NewTicker(150 * time.Millisecond)
		defer timer.Stop()
		last := map[string]serviceAddress{}
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				announced, _ := filepath.Glob(filepath.Join(l.dir, "*.lan"))
				for _, path := range announced {
					name := filepath.Base(path)
					if name == own {
						continue
					}
					b, e := os.ReadFile(path)
					if e != nil {
						continue
					}
					var service serviceAddress
					if json.Unmarshal(b, &service) != nil || service == last[name] {
						continue
					}
					last[name] = service
					n.PeerDiscovered(ctx, localdiscovery.DiscoveredPeer{PeerId: service.ID, Addrs: []string{fmt.Sprintf("127.0.0.1:%d", service.Port)}}, localdiscovery.OwnAddresses{})
				}
			}
		}
	}()
}

// Remove takes the device off the test LAN: it stops looking for the other
// device and is not announced any more.
func (l *testLAN) Remove() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stop != nil {
		l.stop()
		l.stop = nil
	}
	_ = os.Remove(filepath.Join(l.dir, l.role+".lan"))
}
