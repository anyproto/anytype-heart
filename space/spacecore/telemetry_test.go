package spacecore

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool/mock_pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// recordedLAN writes down what the space core reports about the LAN.
type recordedLAN struct {
	p2pobs.Nop
	mu    sync.Mutex
	lines []string
	heard chan struct{}
}

func newRecordedLAN() *recordedLAN { return &recordedLAN{heard: make(chan struct{}, 64)} }

func (r *recordedLAN) add(format string, args ...any) {
	r.mu.Lock()
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
	r.mu.Unlock()
	r.heard <- struct{}{}
}

func (r *recordedLAN) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.lines...)
}

// await waits for the line; the timeout only bounds a test that fails.
func (r *recordedLAN) await(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		for _, line := range r.got() {
			if line == want {
				return
			}
		}
		select {
		case <-r.heard:
		case <-deadline:
			t.Fatalf("never heard %q, heard %v", want, r.got())
		}
	}
}

func (r *recordedLAN) LANProof(peerId string, proved bool) { r.add("proof:%s:%v", peerId, proved) }
func (r *recordedLAN) LANConn(peerId string, gen uint64, live bool) {
	r.add("conn:%s:%d:%v", peerId, gen, live)
}
func (r *recordedLAN) LANTakeover() { r.add("takeover") }

// pooledConn is a pooled connection that can be closed.
type pooledConn struct {
	peer.Peer
	id     string
	addr   string
	closed chan struct{}
	once   sync.Once
}

func newPooledConn(id, addr string) *pooledConn {
	return &pooledConn{id: id, addr: addr, closed: make(chan struct{})}
}

func (p *pooledConn) Id() string { return p.id }
func (p *pooledConn) Context() context.Context {
	return peer.CtxWithPeerAddr(context.Background(), p.addr)
}
func (p *pooledConn) CloseChan() <-chan struct{} { return p.closed }
func (p *pooledConn) Close() error               { p.once.Do(func() { close(p.closed) }); return nil }
func (p *pooledConn) IsClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

// exchanges stands for the outbound exchanges of a test: the connection each
// one ran on, which is what the service is told when it publishes.
type exchanges struct {
	s     *service
	conns map[string]peer.Peer
}

func (e *exchanges) put(conn peer.Peer) { e.conns[conn.Id()] = conn }

// publish ends an outbound exchange with peerId, on the connection put last.
func (e *exchanges) publish(peerId string, shared []string, proof bool) {
	e.s.publishLocalPeerVia(peerId, shared, proof, directionOutbound, e.conns[peerId])
}

// lanStatsService is a service with no pool at all: what it reports about a
// LAN connection it has from the exchange, and it looks nothing up.
func lanStatsService(t *testing.T) (*service, *recordedLAN, *exchanges, string) {
	t.Helper()
	s, _, _ := newAccountPeersService(t, nil, nil)
	rec := newRecordedLAN()
	s.rec = rec
	return s, rec, &exchanges{s: s, conns: map[string]peer.Peer{}}, s.techSpaceExchangeInfo().id
}

func TestLANProofAndConnectionAreReported(t *testing.T) {
	const lanAddr, irohAddr = "yamux://192.168.1.63:4006", accountp2p.IrohPrefix + "ticket"

	t.Run("the proof once, the connection once, and its close", func(t *testing.T) {
		// given: an own device on the LAN
		s, rec, pooled, tech := lanStatsService(t)
		conn := newPooledConn("dev", lanAddr)
		pooled.put(conn)
		want := []string{"proof:dev:true", "conn:dev:1:true", "conn:dev:1:false"}

		// when: it proves the account, is exchanged with again, and its
		// connection closes
		pooled.publish("dev", []string{tech}, true)
		pooled.put(conn)
		pooled.publish("dev", []string{tech}, true)
		s.publishLocalPeer("dev", nil, true, directionInbound)
		require.NoError(t, conn.Close())
		rec.await(t, "conn:dev:1:false")

		// then
		assert.Equal(t, want, rec.got())
	})
	for _, closesFirst := range []string{"the older", "the newer"} {
		t.Run("two proved connections of the device: the LAN is gone with the last, when "+closesFirst+" closes first", func(t *testing.T) {
			// given: an outbound and an inbound connection of one device are
			// both pooled, and an exchange proved the account on each
			s, rec, pooled, tech := lanStatsService(t)
			older, newer := newPooledConn("dev", lanAddr), newPooledConn("dev", lanAddr)
			pooled.put(older)
			pooled.publish("dev", []string{tech}, true)
			pooled.put(newer)
			pooled.publish("dev", []string{tech}, true)
			first, last := older, newer
			if closesFirst == "the newer" {
				first, last = newer, older
			}
			tracked := func(p peer.Peer) bool {
				s.accountPeers.mu.Lock()
				defer s.accountPeers.mu.Unlock()
				_, ok := s.accountPeers.lanConns["dev"][p]
				return ok
			}
			goneReported := func() bool {
				return slices.Contains(rec.got(), "conn:dev:2:false") || slices.Contains(rec.got(), "conn:dev:1:false")
			}
			want := []string{"proof:dev:true", "conn:dev:1:true", "conn:dev:2:true", "conn:dev:2:false"}

			// when: one closes
			require.NoError(t, first.Close())
			require.Eventually(t, func() bool { return !tracked(first) }, 10*time.Second, time.Millisecond)

			// then: the other one is still the LAN of the device
			assert.Never(t, goneReported, 100*time.Millisecond, 5*time.Millisecond, "the LAN was reported gone while a proved connection is open")

			// when: the other one closes too
			require.NoError(t, last.Close())
			rec.await(t, "conn:dev:2:false")

			// then: gone, under the generation the recorder heard last
			assert.Equal(t, want, rec.got())
		})
	}
	t.Run("a peer that proved nothing is not reported", func(t *testing.T) {
		// given: a LAN peer of another account, and one whose exchange is
		// the plaintext one
		_, rec, pooled, tech := lanStatsService(t)
		pooled.put(newPooledConn("foreign", lanAddr))
		pooled.put(newPooledConn("old", lanAddr))

		// when
		pooled.publish("foreign", []string{"shared-space"}, true)
		pooled.publish("old", []string{tech}, false)

		// then
		assert.Empty(t, rec.got())
	})
	t.Run("a device whose pooled connection runs over iroh has no LAN connection", func(t *testing.T) {
		// given
		_, rec, pooled, tech := lanStatsService(t)
		pooled.put(newPooledConn("dev", irohAddr))
		want := []string{"proof:dev:true"}

		// when
		pooled.publish("dev", []string{tech}, true)

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("a peer that is dropped loses its proof", func(t *testing.T) {
		// given
		s, rec, _, tech := lanStatsService(t)
		s.publishLocalPeer("dev", []string{tech}, true, directionOutbound)
		want := []string{"proof:dev:true", "proof:dev:false"}

		// when: dropped, and dropped again
		s.forgetLocalPeer("dev")
		s.forgetLocalPeer("dev")

		// then
		assert.Equal(t, want, rec.got())
	})
}

func TestLANTakeoverIsCounted(t *testing.T) {
	const lanAddr, irohAddr = "yamux://192.168.1.63:4006", accountp2p.IrohPrefix + "ticket"
	newService := func(t *testing.T, pooledAddr string, dialErr error) (*service, *recordedLAN) {
		var addErr error
		ctrl := gomock.NewController(t)
		unary := mock_pool.NewMockPool(ctrl)
		pooled := connectedPeer(ctrl, pooledAddr)
		pooled.EXPECT().IsClosed().Return(false).AnyTimes()
		unary.EXPECT().Get(gomock.Any(), "mac").Return(pooled, nil)
		lan := connectedPeer(ctrl, lanAddr)
		if pooledAddr == irohAddr && dialErr == nil {
			unary.EXPECT().AddPeer(gomock.Any(), lan).Return(addErr)
		}
		ps := &dialingPeerService{dial: func(context.Context, string) (peer.Peer, error) { return lan, dialErr }}
		rec := newRecordedLAN()
		return &service{peerService: ps, poolManager: fakePools{unary: unary}, rec: rec}, rec
	}
	t.Run("a LAN connection that replaced the pooled iroh one", func(t *testing.T) {
		// given
		s, rec := newService(t, irohAddr, nil)
		want := []string{"takeover"}

		// when
		_, err := s.lanPeer(context.Background(), "mac")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, rec.got())
	})
	t.Run("a pooled LAN connection that is used as it is replaces nothing", func(t *testing.T) {
		// given
		s, rec := newService(t, lanAddr, nil)

		// when
		_, err := s.lanPeer(context.Background(), "mac")

		// then
		require.NoError(t, err)
		assert.Empty(t, rec.got())
	})
	t.Run("a LAN that cannot connect replaces nothing", func(t *testing.T) {
		// given
		s, rec := newService(t, irohAddr, fmt.Errorf("no route to host"))

		// when
		_, err := s.lanPeer(context.Background(), "mac")

		// then
		require.Error(t, err)
		assert.Empty(t, rec.got())
	})
}

func TestLANTakeoverCountsADisplacedConnectionOnce(t *testing.T) {
	const lanAddr, irohAddr = "yamux://192.168.1.63:4006", accountp2p.IrohPrefix + "ticket"
	// takeovers runs the LAN dial over the pooled connection that many times.
	takeovers := func(t *testing.T, pooled *pooledConn, rec p2pobs.Recorder, times int) {
		ctrl := gomock.NewController(t)
		unary := mock_pool.NewMockPool(ctrl)
		unary.EXPECT().Get(gomock.Any(), "mac").Return(pooled, nil).Times(times)
		unary.EXPECT().AddPeer(gomock.Any(), gomock.Any()).Return(nil).Times(times)
		ps := &dialingPeerService{dial: func(context.Context, string) (peer.Peer, error) { return newPooledConn("mac", lanAddr), nil }}
		s := &service{peerService: ps, poolManager: fakePools{unary: unary}, rec: rec}
		for i := 0; i < times; i++ {
			_, err := s.lanPeer(context.Background(), "mac")
			require.NoError(t, err)
		}
	}
	t.Run("two exchanges that both dialed over one iroh connection: one takeover", func(t *testing.T) {
		// given
		rec := newRecordedLAN()
		want := []string{"takeover"}

		// when
		takeovers(t, newPooledConn("mac", irohAddr), rec, 2)

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("an iroh connection that closed during the LAN dial was not displaced", func(t *testing.T) {
		// given
		rec := newRecordedLAN()
		gone := newPooledConn("mac", irohAddr)
		require.NoError(t, gone.Close())

		// when
		takeovers(t, gone, rec, 1)

		// then
		assert.Empty(t, rec.got())
	})
}

func TestLANStatisticsCostNothingWhileNobodyCounts(t *testing.T) {
	for name, rec := range map[string]p2pobs.Recorder{"no collector": nil, "the no-op": p2pobs.Nop{}, "a collector that is inactive": inactiveRecorder{}} {
		t.Run(name, func(t *testing.T) {
			// given
			s, _, _ := newAccountPeersService(t, nil, nil)
			s.rec = rec
			tech := s.techSpaceExchangeInfo().id

			// when: an exchange proves the account
			ctx, held := s.withExchangeConn(context.Background())
			noteExchangeConn(ctx, newPooledConn("dev", "yamux://192.168.1.63:4006"))
			s.publishLocalPeerVia("dev", []string{tech}, true, directionOutbound, exchangeConnOf(held))

			// then: no connection is kept, and none is watched
			assert.Nil(t, held)
			s.accountPeers.mu.Lock()
			defer s.accountPeers.mu.Unlock()
			assert.Empty(t, s.accountPeers.lanConns)
		})
	}
}

// inactiveRecorder is a collector that analytics consent keeps from counting.
type inactiveRecorder struct{ p2pobs.Nop }

func (inactiveRecorder) Recording() bool { return false }

func TestExchangeConnectionIsTheOneTheLANPeerCallReturned(t *testing.T) {
	const lanAddr, irohAddr = "yamux://192.168.1.63:4006", accountp2p.IrohPrefix + "ticket"
	for name, pooledAddr := range map[string]string{"the pooled LAN connection": lanAddr, "the LAN connection that replaced iroh": irohAddr} {
		t.Run(name, func(t *testing.T) {
			// given
			ctrl := gomock.NewController(t)
			unary := mock_pool.NewMockPool(ctrl)
			unary.EXPECT().Get(gomock.Any(), "mac").Return(newPooledConn("mac", pooledAddr), nil)
			unary.EXPECT().AddPeer(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			ps := &dialingPeerService{dial: func(context.Context, string) (peer.Peer, error) { return newPooledConn("mac", lanAddr), nil }}
			s := &service{peerService: ps, poolManager: fakePools{unary: unary}, rec: newRecordedLAN(), accountPeers: newAccountPeers()}

			// when
			ctx, held := s.withExchangeConn(context.Background())
			conn, err := s.lanPeer(ctx, "mac")

			// then: what the exchange runs on is what a proof will report
			require.NoError(t, err)
			assert.Same(t, conn, exchangeConnOf(held))
		})
	}
}
