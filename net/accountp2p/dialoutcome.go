package accountp2p

import "strings"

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
