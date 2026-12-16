//go:build gomobile || ios || android

package builtinobjects

import (
	"github.com/anyproto/anytype-heart/pb"
)

// Mobile builds do not embed the four desktop onboarding archives, which keeps
// several megabytes out of the library. A GET_STARTED_TEAM, _FRIENDS,
// _COMMUNITY or _PRIVATE request is answered with BAD_INPUT.
var platformArchives = map[pb.RpcObjectImportUseCaseRequestUseCase][]byte{}
