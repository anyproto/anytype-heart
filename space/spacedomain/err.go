package spacedomain

import "errors"

var ErrUnexpectedSpaceType = errors.New("unexpected space type")

// ErrAccountSpaceNodesMissing means every responsible node reported a missing
// derived Space before supplemental sibling discovery timed out.
var ErrAccountSpaceNodesMissing = errors.New("account Space explicitly missing on all responsible nodes")
