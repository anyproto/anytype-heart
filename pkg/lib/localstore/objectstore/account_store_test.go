package objectstore

import (
	"testing"
	"time"

	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAccountStatus(t *testing.T) {
	t.Run("no saved account status", func(t *testing.T) {
		s := NewStoreFixture(t)

		_, err := s.GetAccountStatus()
		require.Error(t, err)
	})

	t.Run("save and load", func(t *testing.T) {
		s := NewStoreFixture(t)

		want := &coordinatorproto.SpaceStatusPayload{
			Status:            coordinatorproto.SpaceStatus_SpaceStatusDeleted,
			DeletionTimestamp: time.Now().Unix(),
		}
		err := s.SaveAccountStatus(want)
		require.NoError(t, err)

		got, err := s.GetAccountStatus()
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

// The mark of the grant flags is the list of the spaces whose own participant record may
// carry the flag. An account that never had a flag has none.
func TestParticipantGrantFlagSpaces(t *testing.T) {
	t.Run("no mark: no spaces and no error", func(t *testing.T) {
		// given
		s := NewStoreFixture(t)

		// when
		spaceIds, err := s.ParticipantGrantFlagSpaces()

		// then
		require.NoError(t, err)
		assert.Empty(t, spaceIds)
	})

	t.Run("the spaces are kept, replaced, and emptied", func(t *testing.T) {
		// given
		s := NewStoreFixture(t)

		// when
		require.NoError(t, s.SetParticipantGrantFlagSpaces([]string{"space1", "space2"}))

		// then
		spaceIds, err := s.ParticipantGrantFlagSpaces()
		require.NoError(t, err)
		assert.Equal(t, []string{"space1", "space2"}, spaceIds)

		// when
		require.NoError(t, s.SetParticipantGrantFlagSpaces([]string{"space2"}))

		// then
		spaceIds, err = s.ParticipantGrantFlagSpaces()
		require.NoError(t, err)
		assert.Equal(t, []string{"space2"}, spaceIds)

		// when
		require.NoError(t, s.SetParticipantGrantFlagSpaces(nil))

		// then
		spaceIds, err = s.ParticipantGrantFlagSpaces()
		require.NoError(t, err)
		assert.Empty(t, spaceIds)
	})
}
