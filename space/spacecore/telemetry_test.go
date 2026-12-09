package spacecore

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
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

// pickPool answers Pick with the connection it holds for the peer.
type pickPool struct {
	pool.Pool
	mu    sync.Mutex
	conns map[string]peer.Peer
}

func (p *pickPool) put(conn peer.Peer) {
	p.mu.Lock()
	p.conns[conn.Id()] = conn
	p.mu.Unlock()
}

func (p *pickPool) Pick(_ context.Context, id string) (peer.Peer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	conn, ok := p.conns[id]
	if !ok {
		return nil, fmt.Errorf("not pooled")
	}
	return conn, nil
}

func lanStatsService(t *testing.T) (*service, *recordedLAN, *pickPool, string) {
	t.Helper()
	s, _, _ := newAccountPeersService(t, nil, nil)
	rec := newRecordedLAN()
	s.rec = rec
	pooled := &pickPool{conns: map[string]peer.Peer{}}
	s.poolManager = fakePools{unary: pooled}
	return s, rec, pooled, s.techSpaceExchangeInfo().id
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
		s.publishLocalPeer("dev", []string{tech}, true, directionOutbound)
		s.publishLocalPeer("dev", []string{tech}, true, directionOutbound)
		s.publishLocalPeer("dev", nil, true, directionInbound)
		require.NoError(t, conn.Close())
		rec.await(t, "conn:dev:1:false")

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("a new connection of the device is a new one, and the old one's close names the old", func(t *testing.T) {
		// given
		s, rec, pooled, tech := lanStatsService(t)
		first := newPooledConn("dev", lanAddr)
		pooled.put(first)
		s.publishLocalPeer("dev", []string{tech}, true, directionOutbound)
		want := []string{"proof:dev:true", "conn:dev:1:true", "conn:dev:2:true", "conn:dev:1:false"}

		// when: the device reconnects, is exchanged with, and the old
		// connection closes after that
		pooled.put(newPooledConn("dev", lanAddr))
		s.publishLocalPeer("dev", []string{tech}, true, directionOutbound)
		require.NoError(t, first.Close())
		rec.await(t, "conn:dev:1:false")

		// then
		assert.Equal(t, want, rec.got())
	})
	t.Run("a peer that proved nothing is not reported", func(t *testing.T) {
		// given: a LAN peer of another account, and one whose exchange is
		// the plaintext one
		s, rec, pooled, tech := lanStatsService(t)
		pooled.put(newPooledConn("foreign", lanAddr))
		pooled.put(newPooledConn("old", lanAddr))

		// when
		s.publishLocalPeer("foreign", []string{"shared-space"}, true, directionOutbound)
		s.publishLocalPeer("old", []string{tech}, false, directionOutbound)

		// then
		assert.Empty(t, rec.got())
	})
	t.Run("a device whose pooled connection runs over iroh has no LAN connection", func(t *testing.T) {
		// given
		s, rec, pooled, tech := lanStatsService(t)
		pooled.put(newPooledConn("dev", irohAddr))
		want := []string{"proof:dev:true"}

		// when
		s.publishLocalPeer("dev", []string{tech}, true, directionOutbound)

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
		unary.EXPECT().Get(gomock.Any(), "mac").Return(connectedPeer(ctrl, pooledAddr), nil)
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
