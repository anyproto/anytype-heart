package anystorage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/spacedomain"
)

// A space pull validates the answer against itself and never against the id
// that was asked for, so the storage service checks it: a peer asked for one
// space must not get another one installed.
func TestCreateSpaceStorageForTheSpaceAskedFor(t *testing.T) {
	t.Run("a payload for another space is refused before anything is created", func(t *testing.T) {
		// given: the pull asked for one space, the answer is a valid payload
		// of another
		s := newTestService(t)
		payload := newCreatePayload(t)
		ctx := CtxWithExpectedSpaceId(context.Background(), "the-space-asked-for")

		// when
		st, err := s.CreateSpaceStorage(ctx, payload)

		// then
		require.ErrorIs(t, err, ErrUnexpectedSpaceId)
		assert.Nil(t, st)
		_, statErr := os.Stat(filepath.Join(s.rootPath, payload.SpaceHeaderWithId.Id))
		assert.True(t, os.IsNotExist(statErr), "nothing of the other space is on disk")
	})
	t.Run("the payload of the space asked for is stored", func(t *testing.T) {
		// given
		s := newTestService(t)
		payload := newCreatePayload(t)
		ctx := CtxWithExpectedSpaceId(context.Background(), payload.SpaceHeaderWithId.Id)

		// when
		st, err := s.CreateSpaceStorage(ctx, payload)

		// then
		require.NoError(t, err)
		require.NoError(t, st.Close(ctx))
	})
	t.Run("a creation that names no space is not checked", func(t *testing.T) {
		// given: a space this device creates itself
		s := newTestService(t)
		payload := newCreatePayload(t)

		// when
		st, err := s.CreateSpaceStorage(context.Background(), payload)

		// then
		require.NoError(t, err)
		require.NoError(t, st.Close(context.Background()))
	})
}

func TestSpaceIdsAreValidatedBeforeTheFilesystem(t *testing.T) {
	for name, id := range map[string]string{
		"empty":              "",
		"a parent directory": "..",
		"a path":             "../outside",
		"a separator":        "a/b",
	} {
		t.Run(name, func(t *testing.T) {
			// given: a directory the id would resolve to
			s := newTestService(t)
			if id != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(s.rootPath, "nested", id), 0700))
			}

			// when
			_, waitErr := s.WaitSpaceStorage(context.Background(), id)
			deleteErr := s.DeleteSpaceStorage(context.Background(), id)
			_, backupErr := s.backupCorruptedSpace(id)

			// then
			require.ErrorIs(t, waitErr, spacedomain.ErrInvalidSpaceId)
			require.ErrorIs(t, deleteErr, spacedomain.ErrInvalidSpaceId)
			require.ErrorIs(t, backupErr, spacedomain.ErrInvalidSpaceId)
			assert.False(t, s.SpaceExists(id))
		})
	}
	t.Run("a load that named an empty id stores nothing", func(t *testing.T) {
		// given
		s := newTestService(t)
		payload := newCreatePayload(t)
		ctx := CtxWithExpectedSpaceId(context.Background(), "")

		// when
		st, err := s.CreateSpaceStorage(ctx, payload)

		// then
		require.ErrorIs(t, err, ErrUnexpectedSpaceId)
		assert.Nil(t, st)
	})
}
