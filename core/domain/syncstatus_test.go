package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestSyncErrorGrantRequired(t *testing.T) {
	assert.Equal(t, int32(5), int32(model.SyncError_SyncErrorGrantRequired))
	assert.Equal(t, SyncError(5), SyncErrorGrantRequired)
	assert.Equal(t, int32(5), int32(pb.EventSpace_GrantRequired))
	assert.Equal(t, int32(110), int32(pb.RpcSpaceJoinResponseError_GRANT_REQUIRED))
}

func TestSpaceErrorGrantRequired(t *testing.T) {
	for name, got := range map[string]int32{
		"MakeShareable":                int32(pb.RpcSpaceMakeShareableResponseError_GRANT_REQUIRED),
		"InviteGenerate":               int32(pb.RpcSpaceInviteGenerateResponseError_GRANT_REQUIRED),
		"InviteChange":                 int32(pb.RpcSpaceInviteChangeResponseError_GRANT_REQUIRED),
		"InviteRevoke":                 int32(pb.RpcSpaceInviteRevokeResponseError_GRANT_REQUIRED),
		"InviteGetGuest":               int32(pb.RpcSpaceInviteGetGuestResponseError_GRANT_REQUIRED),
		"StopSharing":                  int32(pb.RpcSpaceStopSharingResponseError_GRANT_REQUIRED),
		"Join":                         int32(pb.RpcSpaceJoinResponseError_GRANT_REQUIRED),
		"JoinCancel":                   int32(pb.RpcSpaceJoinCancelResponseError_GRANT_REQUIRED),
		"RequestApprove":               int32(pb.RpcSpaceRequestApproveResponseError_GRANT_REQUIRED),
		"RequestDecline":               int32(pb.RpcSpaceRequestDeclineResponseError_GRANT_REQUIRED),
		"ParticipantRemove":            int32(pb.RpcSpaceParticipantRemoveResponseError_GRANT_REQUIRED),
		"ParticipantPermissionsChange": int32(pb.RpcSpaceParticipantPermissionsChangeResponseError_GRANT_REQUIRED),
		"ParticipantsAddList":          int32(pb.RpcSpaceParticipantsAddListResponseError_GRANT_REQUIRED),
		"LeaveApprove":                 int32(pb.RpcSpaceLeaveApproveResponseError_GRANT_REQUIRED),
		"ChangeOwnership":              int32(pb.RpcSpaceChangeOwnershipResponseError_GRANT_REQUIRED),
	} {
		assert.Equal(t, int32(110), got, name)
	}
}
