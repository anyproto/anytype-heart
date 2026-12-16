//go:build !gomobile && !ios && !android

package builtinobjects

import (
	_ "embed"

	"github.com/anyproto/anytype-heart/pb"
)

// The desktop onboarding comes in one archive per first channel choice.
// Desktop builds leave the mobile onboarding out, so a GET_STARTED_MOBILE
// request is answered with BAD_INPUT (see archives_mobile.go).

//go:embed data/get_started_team.zip
var getStartedTeamZip []byte

//go:embed data/get_started_friends.zip
var getStartedFriendsZip []byte

//go:embed data/get_started_community.zip
var getStartedCommunityZip []byte

//go:embed data/get_started_private.zip
var getStartedPrivateZip []byte

var platformArchives = map[pb.RpcObjectImportUseCaseRequestUseCase][]byte{
	pb.RpcObjectImportUseCaseRequest_GET_STARTED_TEAM:      getStartedTeamZip,
	pb.RpcObjectImportUseCaseRequest_GET_STARTED_FRIENDS:   getStartedFriendsZip,
	pb.RpcObjectImportUseCaseRequest_GET_STARTED_COMMUNITY: getStartedCommunityZip,
	pb.RpcObjectImportUseCaseRequest_GET_STARTED_PRIVATE:   getStartedPrivateZip,
}
