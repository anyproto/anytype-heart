package core

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/acl"
	"github.com/anyproto/anytype-heart/pb"
)

// grantRequiredHandlers are the requests that write to a space through its ACL or the
// coordinator: each answers GRANT_REQUIRED while the nodes take no writes of the account.
var grantRequiredHandlers = []string{
	"MakeShareable", "InviteGenerate", "InviteChange", "InviteGetGuest", "InviteRevoke",
	"Join", "JoinCancel", "StopSharing", "RequestApprove", "RequestDecline",
	"ParticipantRemove", "ParticipantPermissionsChange", "ParticipantsAddList",
	"LeaveApprove", "ChangeOwnership",
}

func TestSpaceHandlers_GrantRequired(t *testing.T) {
	t.Run("every handler of a space write maps ErrGrantRequired, before any other error", func(t *testing.T) {
		// given
		source, err := os.ReadFile("space.go")
		require.NoError(t, err)

		for _, name := range grantRequiredHandlers {
			// when: the first mapping of the handler
			first := regexp.MustCompile(`(?s)func \(mw \*Middleware\) Space` + name + `\(.*?mapErrorCode\(err,\s*([^\n]+)\n`).FindSubmatch(source)

			// then
			require.NotNil(t, first, name)
			want := "errToCode(acl.ErrGrantRequired, pb.RpcSpace" + name + "ResponseError_GRANT_REQUIRED),"
			assert.Equal(t, want, string(first[1]), name)
		}
	})
	t.Run("no other handler has the code", func(t *testing.T) {
		source, err := os.ReadFile("space.go")
		require.NoError(t, err)
		assert.Len(t, regexp.MustCompile(`ResponseError_GRANT_REQUIRED`).FindAll(source, -1), len(grantRequiredHandlers))
	})
	t.Run("a wrapped ErrGrantRequired gets the code, also next to a failed request", func(t *testing.T) {
		// given: the error as the ACL service returns it for a denial of the node
		err := fmt.Errorf("acl service error: %w, %w", fmt.Errorf("%w: denied", acl.ErrAclRequestFailed), acl.ErrGrantRequired)

		// when
		code := mapErrorCode(err,
			errToCode(acl.ErrGrantRequired, pb.RpcSpaceJoinResponseError_GRANT_REQUIRED),
			errToCode(acl.ErrAclRequestFailed, pb.RpcSpaceJoinResponseError_REQUEST_FAILED),
		)

		// then
		assert.Equal(t, pb.RpcSpaceJoinResponseError_GRANT_REQUIRED, code)
	})
}
