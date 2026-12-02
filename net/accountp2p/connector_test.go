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
	s.layer = &accountLayer{fullyResolved: true}
	_, err := s.Demand(t.Context(), nil)
	require.ErrorIs(t, err, ErrNoSibling)
	s.layer.fullyResolved = false
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.Demand(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, s.demands)
}
