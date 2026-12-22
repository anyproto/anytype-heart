package api

import (
	"errors"
	"testing"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

type fakeSpaceLocks map[string]bool

func (f fakeSpaceLocks) WriteGrantRequired(spaceId string) bool { return f[spaceId] }

type countingResolver struct {
	spaces   map[string]string
	resolved int
}

func (r *countingResolver) ResolveSpaceID(objectId string) (string, error) {
	r.resolved++
	if spaceId, ok := r.spaces[objectId]; ok {
		return spaceId, nil
	}
	return "", errors.New("not found")
}

func TestWriteLocksAdapter_ObjectWriteGrantRequired(t *testing.T) {
	newAdapter := func(t *testing.T) (*writeLocksAdapter, *countingResolver, *syncgrantstest.Fixture) {
		resolver := &countingResolver{spaces: map[string]string{"listB": "spaceB", "listA": "spaceA"}}
		grants := syncgrantstest.New(t)
		adapter := newWriteLocksAdapter(fakeSpaceLocks{"spaceB": true}, resolver, grants).(*writeLocksAdapter)
		return adapter, resolver, grants
	}

	t.Run("the account is refused nothing: it says so, and an id that is asked all the same is looked up", func(t *testing.T) {
		// given: a receipt that only ended. Whether ids are looked up is the decision of
		// the route, made once per request: the adapter does not make it a second time,
		// so a receipt that changes in the middle of a request hides no target
		adapter, resolver, grants := newAdapter(t)
		grants.SetWritable(authproto.Permission_SyncWrite, "", false)

		// when
		refused := adapter.WritesRefused()
		spaceId, _ := adapter.ObjectWriteGrantRequired("listA")

		// then
		assert.False(t, refused)
		assert.Equal(t, "spaceA", spaceId)
		assert.Equal(t, 1, resolver.resolved)
	})

	t.Run("refused: an object answers for the space it is in", func(t *testing.T) {
		// given
		adapter, _, grants := newAdapter(t)
		grants.SetRefused(authproto.Permission_SyncWrite, "spaceB", true)

		// when
		lockedSpace, lockedRequired := adapter.ObjectWriteGrantRequired("listB")
		openSpace, openRequired := adapter.ObjectWriteGrantRequired("listA")
		unknownSpace, unknownRequired := adapter.ObjectWriteGrantRequired("message1")
		emptySpace, emptyRequired := adapter.ObjectWriteGrantRequired("")

		// then: the space of an object is told also when it takes changes, so that the
		// route can let the request into it as a whole
		assert.True(t, lockedRequired)
		assert.Equal(t, "spaceB", lockedSpace)
		assert.False(t, openRequired)
		assert.Equal(t, "spaceA", openSpace)
		assert.False(t, unknownRequired)
		assert.Empty(t, unknownSpace)
		assert.False(t, emptyRequired)
		assert.Empty(t, emptySpace)
		assert.True(t, adapter.WritesRefused())
		assert.True(t, adapter.WriteGrantRequired("spaceB"))
		assert.False(t, adapter.WriteGrantRequired("spaceA"))
	})
}
