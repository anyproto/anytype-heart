package objectcreator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

// The creator asks no space for its write gate: the handler of a request asks, once, and
// the creator is also a step of operations that have begun (the items of an installation
// after the first, the objects a conversion of blocks makes, the collections of a drop,
// the object of a bookmark whose fetch runs). The space mocks of this package's tests take
// no question about the gate, so every one of them fails if the creator asks.
func TestService_CreationAsksNobody(t *testing.T) {
	// given: a space that would fail the test if it were asked for its gate
	f := newFixture(t)
	spc := mock_clientspace.NewMockSpace(t)
	spc.EXPECT().Id().Return(spaceId)
	spc.EXPECT().CreateTreeObject(mock.Anything, mock.Anything).Return(smarttest.New("object1"), nil).Twice()

	// when: two objects of one operation
	first, _, err := f.service.(*service).CreateSmartBlockFromStateInSpaceWithOptions(context.Background(), spc, []domain.TypeKey{bundle.TypeKeyPage}, nil)
	require.NoError(t, err)
	second, _, err := f.service.(*service).CreateSmartBlockFromStateInSpaceWithOptions(context.Background(), spc, []domain.TypeKey{bundle.TypeKeyPage}, nil)

	// then
	require.NoError(t, err)
	assert.Equal(t, "object1", first)
	assert.Equal(t, "object1", second)
}
