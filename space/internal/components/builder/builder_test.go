package builder

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/internal/components/spacestatus/mock_spacestatus"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/mock_spacecore"
)

func TestBuildSpaceAllowsTheSpaceToLoad(t *testing.T) {
	// given: a space offloaded earlier in this run, joined or loaded again now
	spaceCore := mock_spacecore.NewMockSpaceCoreService(t)
	status := mock_spacestatus.NewMockSpaceStatus(t)
	status.EXPECT().SpaceId().Return("space1")
	var calls []string
	spaceCore.EXPECT().AllowLoad("space1").Run(func(string) { calls = append(calls, "allow load") })
	loadErr := errors.New("load stopped by the test")
	spaceCore.EXPECT().Get(mock.Anything, "space1").RunAndReturn(func(context.Context, string) (*spacecore.AnySpace, error) {
		calls = append(calls, "get")
		return nil, loadErr
	})
	b := &spaceBuilder{spaceCore: spaceCore, status: status}

	// when
	_, err := b.BuildSpace(context.Background(), false)

	// then: loading is allowed before the space is loaded
	require.ErrorIs(t, err, loadErr)
	assert.Equal(t, []string{"allow load", "get"}, calls)
}
