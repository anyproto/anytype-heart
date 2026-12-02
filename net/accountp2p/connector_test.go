package accountp2p

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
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
