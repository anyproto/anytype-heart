package space

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/internal/spacecontroller/mock_spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/mode"
)

func TestWaitLoadOfASpaceThatIsNotLoading(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        mode.Mode
		wantRemoved bool
	}{
		{name: "offloading: deleted, left or the member removed", mode: mode.ModeOffloading, wantRemoved: true},
		{name: "joining", mode: mode.ModeJoining},
		{name: "initial, after a failed start", mode: mode.ModeInitial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: the controller's process is not a loader
			ctrl := mock_spacecontroller.NewMockSpaceController(t)
			ctrl.EXPECT().Current().Return(nil)
			ctrl.EXPECT().Mode().Return(tc.mode)
			s := &service{}

			// when
			_, err := s.waitLoad(context.Background(), ctrl)

			// then
			require.ErrorIs(t, err, ErrFailedToLoad)
			assert.Equal(t, tc.wantRemoved, IsRemoved(err))
		})
	}
}
