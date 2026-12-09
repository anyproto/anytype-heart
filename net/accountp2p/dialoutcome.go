package accountp2p

import (
	"context"
	"errors"
	gonet "net"
	"strings"

	goiroh "github.com/tmc/go-iroh/iroh"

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
// for another connection nor superseded. The order is the precedence. A
// close of the device is read from its code and reason before anything
// reads an error's text: the reason is the device's own words. Only a
// refusal of the device, and a close of it right after the handshake, are
// failed_refused; whatever else the device answered is failed_other.
// dialWasAnswered, which gives every answer the refusal window, is no part
// of it.
func classifyDialFailure(ctx context.Context, err error) p2pobs.DialOutcome {
	switch {
	case ctx.Err() != nil:
		return p2pobs.DialCanceled
	case errors.Is(err, errAccountKeyMismatch):
		// only a key that was seen and is another account's: an endpoint
		// that closed under the dial, or a handshake that showed no key,
		// ends in errDifferentAccount, and that is failed_other
		return p2pobs.DialFailedAccount
	case isRemoteRefusal(err):
		return p2pobs.DialFailedRefused
	case isRemoteClose(err):
		// the device closed the connection for another reason: it was
		// shutting down, or the handshake failed on its side
		return p2pobs.DialFailedOther
	case isZeroRTTRejected(err):
		return p2pobs.DialFailedZeroRTT
	case isDialTimeout(err):
		return p2pobs.DialFailedTimeout
	case errors.Is(err, errRefusedAfterHandshake):
		return p2pobs.DialFailedRefused
	}
	return p2pobs.DialFailedOther
}

// refusedCloseCode and refusedCloseReason are the application close any-sync's
// iroh transport refuses a connection with, before or after the handshake
// (closeCodeRefused and "refused" in net/transport/iroh, unexported there).
const (
	refusedCloseCode   = 2
	refusedCloseReason = "refused"
)

// isRemoteRefusal reports whether the remote device closed the connection
// to refuse it. go-iroh's error for the close is internal and unwraps to
// net.ErrClosed; iroh.AsApplicationError reads its side, code and reason.
// TestRemoteRefusalIsToldByItsCode reproduces the refusal between two real
// endpoints.
func isRemoteRefusal(err error) bool {
	appErr, ok := goiroh.AsApplicationError(err)
	return ok && appErr.Remote && appErr.Code == refusedCloseCode && appErr.Reason == refusedCloseReason
}

// isRemoteClose reports whether the remote device closed the connection
// with an application error, whatever its code and reason.
func isRemoteClose(err error) bool {
	appErr, ok := goiroh.AsApplicationError(err)
	return ok && appErr.Remote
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
