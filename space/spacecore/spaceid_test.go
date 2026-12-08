package spacecore

import (
	"context"
	"testing"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/spacedomain"
)

// A space id from a peer is validated before anything is looked up by it.
// The service of these tests has no space cache and a storage that expects
// no call: reaching either fails the test.
func TestHandlersValidateSpaceIds(t *testing.T) {
	for name, id := range map[string]string{
		"empty":       "",
		"a path":      "../outside",
		"a separator": "a/b",
	} {
		t.Run(name, func(t *testing.T) {
			// given
			s, _, _ := newAccountPeersService(t, nil, nil)
			handler := &rpcHandler{s: s}
			ctx := context.Background()

			// when
			_, getErr := s.Get(ctx, id)
			_, pickErr := s.Pick(ctx, id)
			_, headSyncErr := handler.HeadSync(ctx, &spacesyncproto.HeadSyncRequest{SpaceId: id})
			_, pullErr := handler.SpacePull(ctx, &spacesyncproto.SpacePullRequest{Id: id})
			_, pushErr := handler.SpacePush(ctx, &spacesyncproto.SpacePushRequest{Payload: &spacesyncproto.SpacePayload{
				SpaceHeader: &spacesyncproto.RawSpaceHeaderWithId{Id: id},
			}})

			// then
			require.ErrorIs(t, getErr, spacedomain.ErrInvalidSpaceId)
			require.ErrorIs(t, pickErr, spacedomain.ErrInvalidSpaceId)
			require.ErrorIs(t, headSyncErr, spacesyncproto.ErrUnexpected)
			require.ErrorIs(t, pullErr, spacesyncproto.ErrUnexpected)
			require.ErrorIs(t, pushErr, spacesyncproto.ErrUnexpected)
		})
	}
}
