//go:build gomobile || ios || android

package builtinobjects

import (
	_ "embed"

	"github.com/anyproto/anytype-heart/pb"
)

// Mobile builds carry only the mobile onboarding. The four desktop onboarding
// archives stay out, which keeps several megabytes out of the library, so a
// GET_STARTED_TEAM, _FRIENDS, _COMMUNITY or _PRIVATE request is answered with
// BAD_INPUT.
//
//go:embed data/get_started_mobile.zip
var getStartedMobileZip []byte

var platformArchives = map[pb.RpcObjectImportUseCaseRequestUseCase][]byte{
	pb.RpcObjectImportUseCaseRequest_GET_STARTED_MOBILE: getStartedMobileZip,
}
