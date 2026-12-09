package accountp2p

import (
	"context"
	"errors"
	gonet "net"
	"strings"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// zeroRTTRejectedText is the text of the error a dial ends with when the
// remote endpoint turns down the early data of a resumed session: a sibling
// that reopened its endpoint does that to every device that still holds a
// session of the old one (see Transport.Dial).
//
// go-iroh keeps the sentinel in an internal package (internal/qng,
// Err0RTTRejected, as of v0.6.1), so it cannot be matched with errors.Is and
// is told by its text. TestZeroRTTRejectionIsToldByItsText reproduces the
// rejection between two real endpoints: a go-iroh version that words the
// error differently fails that test.
const zeroRTTRejectedText = "0-RTT rejected"

// isZeroRTTRejected reports whether a dial failed because the remote
// endpoint rejected the early data of a resumed session.
func isZeroRTTRejected(err error) bool {
	return err != nil && strings.Contains(err.Error(), zeroRTTRejectedText)
}

// classifyDialFailure names the failure of a dial that was neither given up
// for another connection nor superseded. The order is the precedence.
func classifyDialFailure(ctx context.Context, err error) p2pobs.DialOutcome {
	switch {
	case ctx.Err() != nil:
		return p2pobs.DialCanceled
	case errors.Is(err, errAccountKeyMismatch):
		// only a key that was seen and is another account's: an endpoint
		// that closed under the dial ends in errDifferentAccount as well
		return p2pobs.DialFailedAccount
	case isZeroRTTRejected(err):
		return p2pobs.DialFailedZeroRTT
	case isDialTimeout(err):
		return p2pobs.DialFailedTimeout
	case dialWasAnswered(err), isRemoteRefusal(err):
		return p2pobs.DialFailedRefused
	}
	return p2pobs.DialFailedOther
}

// remoteRefusalText is how a refusal of the remote device reads when it
// reaches the dial as the close of its connection: any-sync's iroh transport
// closes a connection its filters refuse with the reason "refused", and
// go-iroh reports the close of the remote side as an application error that
// names the side and the reason. The error type is internal to go-iroh and
// unwraps to net.ErrClosed, which by itself is a dial that got no answer.
const remoteRefusalText = "(remote): refused"

// isRemoteRefusal reports whether the remote device closed the connection
// to refuse it.
func isRemoteRefusal(err error) bool {
	return err != nil && strings.Contains(err.Error(), remoteRefusalText)
}

// isDialTimeout reports whether the dial ran out of time: its own deadline,
// or a timeout of the transport.
func isDialTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr gonet.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
