package personalspace

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/loader"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/mode"
)

// lockedLoader is a loader whose lock is held: WaitLoad never answers.
type lockedLoader struct{}

func (lockedLoader) Start(context.Context) error  { return nil }
func (lockedLoader) Close(context.Context) error  { return nil }
func (lockedLoader) CanTransition(mode.Mode) bool { return true }

func (lockedLoader) WaitLoad(context.Context) (clientspace.Space, error) {
	select {}
}

// readyLoader also says whether it has loaded without its lock.
type readyLoader struct {
	lockedLoader
	sp     clientspace.Space
	loaded bool
}

func (l readyLoader) LoadedNow() (clientspace.Space, bool) { return l.sp, l.loaded }

// The loader of the personal space wraps the loader of every space. Who asks whether the
// personal space is loaded now must get the answer that does not wait through the wrapper.
func TestPersonalLoader_LoadedNow(t *testing.T) {
	started := func(t *testing.T, inner loader.Loader) loader.NowLoaded {
		p := &personalLoader{newLoader: func() loader.Loader { return inner }}
		require.NoError(t, p.Start(context.Background()))
		var process mode.Process = p
		now, ok := process.(loader.NowLoaded)
		require.True(t, ok, "the loader of the personal space does not say whether it has loaded")
		return now
	}

	t.Run("a loaded space is answered without waiting for the loader", func(t *testing.T) {
		// given
		sp := mock_clientspace.NewMockSpace(t)
		now := started(t, readyLoader{sp: sp, loaded: true})

		// when
		got, loaded := now.LoadedNow()

		// then
		assert.True(t, loaded)
		assert.Same(t, sp, got)
	})

	t.Run("a space whose load has not ended is not loaded", func(t *testing.T) {
		// given
		now := started(t, readyLoader{})

		// when
		_, loaded := now.LoadedNow()

		// then
		assert.False(t, loaded)
	})

	t.Run("a loader that cannot say is not waited for", func(t *testing.T) {
		// given
		now := started(t, lockedLoader{})

		// when
		_, loaded := now.LoadedNow()

		// then
		assert.False(t, loaded)
	})
}
