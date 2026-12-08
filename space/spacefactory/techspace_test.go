package spacefactory

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/techspace/mock_techspace"
)

func TestRunTechSpace(t *testing.T) {
	t.Run("a cancelled run closes the tech space and leaves none behind", func(t *testing.T) {
		// given
		inner := mock_techspace.NewMockTechSpace(t)
		inner.EXPECT().Run(mock.Anything, mock.Anything, mock.Anything, false).Return(context.Canceled)
		inner.EXPECT().Close(mock.Anything).Return(nil)
		factory := &spaceFactory{}

		// when
		err := factory.runTechSpace(context.Background(), inner, nil, nil, false)

		// then
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, factory.techSpace, "a tech space whose run failed was kept")
	})
	t.Run("a successful run closes nothing", func(t *testing.T) {
		// given: no Close is expected
		inner := mock_techspace.NewMockTechSpace(t)
		inner.EXPECT().Run(mock.Anything, mock.Anything, mock.Anything, true).Return(nil)
		factory := &spaceFactory{}

		// when
		err := factory.runTechSpace(context.Background(), inner, nil, nil, true)

		// then
		require.NoError(t, err)
	})
}
