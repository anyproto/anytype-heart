package space

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller/mock_spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/mode"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

// IsSpaceReadOnly is the role lookup of the space sync status: it starts no space and
// waits for none.
func TestService_IsSpaceReadOnly(t *testing.T) {
	t.Run("the tech space is writable, with no lookup", func(t *testing.T) {
		// given: the tech space has no controller
		s := newLazyServiceForStatus(t)
		s.techSpaceId = "tech"

		// when
		readOnly, removed, err := s.IsSpaceReadOnly("tech")

		// then
		require.NoError(t, err)
		assert.False(t, readOnly)
		assert.False(t, removed)
	})

	for _, want := range []bool{true, false} {
		t.Run("a loaded space answers by its role alone", func(t *testing.T) {
			// given: the mock fails on IsReadOnly, which is also true while grant-locked
			s := newLazyServiceForStatus(t)
			sp := mock_clientspace.NewMockSpace(t)
			sp.EXPECT().IsReadOnlyByAcl().Return(want).Once()
			ctrl := mock_spacecontroller.NewMockSpaceController(t)
			ctrl.EXPECT().Current().Return(loadedNow{sp}).Once()
			s.spaceControllers["space1"] = ctrl

			// when
			readOnly, removed, err := s.IsSpaceReadOnly("space1")

			// then
			require.NoError(t, err)
			assert.Equal(t, want, readOnly)
			assert.False(t, removed)
		})
	}

	t.Run("a deferred space stays deferred, and a space nobody knows is gone", func(t *testing.T) {
		// given: the lazy start, which Get would end
		s := newLazyServiceForStatus(t)
		s.lazyMode = true
		s.deferredStatuses["deferred"] = statusFor("deferred", spaceinfo.LocalStatusOk, spaceinfo.AccountStatusActive)
		s.applySpaceStatusHook = func(spaceViewStatus) { t.Error("the space was started") }
		s.startStatusHook = func(spaceinfo.SpacePersistentInfo) { t.Error("the space was started") }

		// when
		_, deferredRemoved, deferredErr := s.IsSpaceReadOnly("deferred")
		_, unknownRemoved, unknownErr := s.IsSpaceReadOnly("unknown")

		// then
		require.ErrorIs(t, deferredErr, ErrSpaceNotExists)
		require.ErrorIs(t, unknownErr, ErrSpaceNotExists)
		assert.True(t, deferredRemoved)
		assert.True(t, unknownRemoved)
		assert.Contains(t, s.deferredStatuses, "deferred")
	})

	t.Run("a space whose load has not ended is not waited for, and is not gone", func(t *testing.T) {
		// given
		s := newLazyServiceForStatus(t)
		ctrl := mock_spacecontroller.NewMockSpaceController(t)
		ctrl.EXPECT().Current().Return(loadingWaiter{}).Once()
		ctrl.EXPECT().Mode().Return(mode.ModeLoading).Once()
		s.spaceControllers["loading"] = ctrl
		type answer struct {
			removed bool
			err     error
		}
		done := make(chan answer, 1)

		// when
		go func() {
			_, removed, err := s.IsSpaceReadOnly("loading")
			done <- answer{removed, err}
		}()

		// then
		select {
		case got := <-done:
			require.ErrorIs(t, got.err, ErrFailedToLoad)
			assert.False(t, got.removed)
		case <-time.After(10 * time.Second):
			t.Fatal("the lookup waits for the load")
		}
	})

	t.Run("a space that is being offloaded is gone", func(t *testing.T) {
		// given
		s := newLazyServiceForStatus(t)
		ctrl := mock_spacecontroller.NewMockSpaceController(t)
		ctrl.EXPECT().Current().Return(struct{}{}).Once()
		ctrl.EXPECT().Mode().Return(mode.ModeOffloading).Once()
		s.spaceControllers["leaving"] = ctrl

		// when
		_, removed, err := s.IsSpaceReadOnly("leaving")

		// then
		require.Error(t, err)
		assert.True(t, removed)
	})
}
