package accountp2p

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// TestRemoteRefusalIsToldByItsCode is the guard of isRemoteRefusal. A device
// whose filter refuses a connection closes it with any-sync's application
// close (code 2, "refused"); go-iroh's error for that close is internal, and
// isRemoteRefusal reads it through iroh.AsApplicationError. This reproduces
// a real refusal between two real endpoints (realRefusal): if a go-iroh or
// any-sync bump changes the close, or loses it on the way to the dial, this
// test fails and the classification has to follow.
func TestRemoteRefusalIsToldByItsCode(t *testing.T) {
	refusal := realRefusal(t)

	t.Run("a refusal of the device", func(t *testing.T) {
		assert.True(t, isRemoteRefusal(refusal), "%v (%s)", refusal, errorChain(refusal))
		assert.Equal(t, p2pobs.DialFailedRefused.String(), classifyDialFailure(context.Background(), refusal).String())
	})
	t.Run("the same close made by this device", func(t *testing.T) {
		// given
		closed := localClose(t)

		// when / then
		assert.False(t, isRemoteRefusal(closed), "%v (%s)", closed, errorChain(closed))
		assert.NotEqual(t, p2pobs.DialFailedRefused.String(), classifyDialFailure(context.Background(), closed).String())
	})
	t.Run("a closed connection without a close of the device", func(t *testing.T) {
		closed := fmt.Errorf("iroh dial: %w", net.ErrClosed)
		assert.False(t, isRemoteRefusal(closed))
		assert.NotEqual(t, p2pobs.DialFailedRefused.String(), classifyDialFailure(context.Background(), closed).String())
	})
}
