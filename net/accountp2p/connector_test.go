package accountp2p

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/stretchr/testify/require"
)

type livePeer struct{ peer.Peer }

func (*livePeer) IsClosed() bool { return false }

func TestConnectorDemandBudgets(t *testing.T) {
	_, s := New()
	for i := range 12 {
		id := fmt.Sprint(i)
		s.tickets[id] = "ticket"
	}
	connect := func(expectExtra bool) string {
		t.Helper()
		id, extra, _ := s.nextDial()
		require.NotEmpty(t, id)
		require.Equal(t, expectExtra, extra)
		s.live[id], s.outbound[id] = &livePeer{}, true
		if extra {
			s.extra[id] = true
		}
		return id
	}
	blocked := func() {
		t.Helper()
		id, _, delay := s.nextDial()
		require.Empty(t, id)
		require.Positive(t, delay)
	}
	for range 4 {
		connect(false)
	}
	blocked()
	d := &demand{skip: map[string]bool{"8": true}}
	s.demands[d] = struct{}{}
	connect(true)
	connect(true)
	blocked() // six attempts in the shared minute
	s.attempts = nil
	connect(true)
	blocked() // three on-demand attempts in the same minute
	for i := range s.demandAttempts {
		s.demandAttempts[i] = time.Now().Add(-time.Minute)
	}
	require.NotEqual(t, "8", connect(true))
	blocked() // eight live routes
}

func TestDemandCancellationAndUnresolvedRelays(t *testing.T) {
	_, s := New()
	s.layer = &accountLayer{}
	s.discoveryComplete = true
	_, err := s.Demand(t.Context(), nil)
	require.ErrorIs(t, err, ErrNoSibling)
	s.discoveryComplete = false
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.Demand(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, s.demands)
}

func TestConnectivityRecoveryClearsOldBackoff(t *testing.T) {
	_, s := New()
	s.tickets["sibling"] = "ticket"
	s.retry["sibling"] = retry{next: time.Now().Add(20 * time.Minute), delay: 20 * time.Minute}
	now := time.Now()
	s.attempts = []time.Time{now}
	s.connectivityChanged(false)
	require.NotEmpty(t, s.retry)
	s.connectivityChanged(true)
	require.Empty(t, s.retry)
	require.Equal(t, []time.Time{now}, s.attempts)
	id, _, _ := s.nextDial()
	require.Equal(t, "sibling", id)
}

type heldDial struct {
	irohDialer
	entered, release chan struct{}
}

func (d heldDial) DialIroh(context.Context, string) (peer.Peer, error) {
	close(d.entered)
	<-d.release
	return nil, fmt.Errorf("previous path closed")
}

type addressSink struct{ peerservice.PeerService }

func (addressSink) SetPeerAddrs(string, []string) {}
func TestLateDialCannotBackOffCurrentRoute(t *testing.T) {
	for _, event := range []string{"network", "ticket"} {
		t.Run(event, func(t *testing.T) {
			_, s := New()
			s.peerService = addressSink{}
			s.tickets["peer"] = "old"
			d := heldDial{entered: make(chan struct{}), release: make(chan struct{})}
			s.dialer = d
			id, demand, _ := s.nextDial()
			done := make(chan struct{})
			go func() { defer close(done); s.dial(t.Context(), id, demand) }()
			<-d.entered
			if event == "ticket" {
				s.setTickets(map[string]string{"peer": "new"}, true)
			} else {
				s.connectivityChanged(true)
			}
			close(d.release)
			<-done
			id, _, _ = s.nextDial()
			require.Equal(t, "peer", id)
			require.Len(t, s.attempts, 2)
		})
	}
}

type retryDevice struct {
	rpctest.MockPeer
	done chan struct{}
}

func (*retryDevice) Id() string                   { return "fifth" }
func (p *retryDevice) CloseChan() <-chan struct{} { return p.done }
func (p *retryDevice) Close() error {
	select {
	case <-p.done:
	default:
		close(p.done)
	}
	return nil
}
func (*retryDevice) IsClosed() bool { return false }

type retryDial struct {
	irohDialer
	p     peer.Peer
	calls []time.Time
}

func (d *retryDial) DialIroh(context.Context, string) (peer.Peer, error) {
	d.calls = append(d.calls, time.Now())
	if len(d.calls) == 1 {
		return nil, errors.New("route briefly unavailable")
	}
	return d.p, nil
}

func TestPendingFifthDeviceRetriesAtBackoffExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, s := New()
		s.layer = &accountLayer{self: "self"}
		s.discoveryComplete = true
		s.tickets["fifth"] = "ticket"
		skip := map[string]bool{}
		for i := range 4 {
			id := fmt.Sprint(i)
			s.live[id] = &livePeer{}
			s.outbound[id] = true
			skip[id] = true
		}
		d := &retryDial{p: &retryDevice{done: make(chan struct{})}}
		s.dialer = d
		ctx, cancel := context.WithCancel(t.Context())
		s.wg.Go(func() { s.connectLoop(ctx) })
		start := time.Now()
		p, err := s.Demand(WithPendingRead(ctx), skip)
		cancel()
		s.wg.Wait()
		require.NoError(t, err)
		require.Equal(t, d.p, p)
		require.Len(t, d.calls, 2)
		require.Equal(t, 30*time.Second, d.calls[1].Sub(start))
		require.Len(t, s.demandAttempts, 2)
	})
}

func TestKnownOfflineSiblingIsUncertain(t *testing.T) {
	_, s := New()
	s.layer = &accountLayer{}
	s.discoveryComplete = true
	s.tickets["unreachable"] = "ticket"
	s.retry["unreachable"] = retry{next: time.Now().Add(time.Minute)}
	_, err := s.Demand(t.Context(), nil)
	require.ErrorIs(t, err, ErrSiblingUnavailable)
	_, err = s.Demand(t.Context(), map[string]bool{"unreachable": true})
	require.ErrorIs(t, err, ErrNoSibling)
}
