package accountp2p

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/relayserver"
)

// TestZeroRTTRejectionIsToldByItsText is the guard of isZeroRTTRejected. The
// error is go-iroh's and its sentinel is internal, so the classification goes
// by its text. This reproduces a real rejection: B reopens its endpoint, and
// A, which holds a session of B's old endpoint, dials it. If a go-iroh bump
// changes the error, or makes the dial succeed, this test fails and the
// classification has to follow.
func TestZeroRTTRejectionIsToldByItsText(t *testing.T) {
	// given: A connected to B's first endpoint
	relay := httptest.NewServer(relayserver.New())
	defer relay.Close()
	key, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a, b := startEndpoint(t, key, relay.URL), startEndpoint(t, key, relay.URL)
	first, err := dialEndpoint(a, b)
	require.NoError(t, err)
	accepted := <-b.incoming

	// when: B closes and opens again, and A dials the new endpoint
	b.transport.close()
	require.Eventually(t, accepted.IsClosed, 10*time.Second, 10*time.Millisecond)
	_ = first.Close()
	require.NoError(t, b.transport.open(context.Background()))
	require.Eventually(t, func() bool { return b.transport.ticket() != "" }, 10*time.Second, 10*time.Millisecond)
	mc, err := dialEndpoint(a, b)
	if err == nil {
		_ = mc.Close()
	}

	// then
	require.Error(t, err, "the dial to a reopened endpoint went through: the limit described at Transport.Dial is gone, and so is this classification")
	assert.True(t, isZeroRTTRejected(err), "the rejection is not told by its text any more: %v", err)
}

func TestIsZeroRTTRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"the rejection, wrapped as the transport wraps it", errors.Join(errors.New("iroh dial"), errors.New("iroh: connection closed during handshake: 0-RTT rejected")), true},
		{"a timeout", context.DeadlineExceeded, false},
		{"another refusal", errDifferentAccount, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isZeroRTTRejected(tc.err))
		})
	}
}
