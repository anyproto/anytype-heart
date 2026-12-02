package domain

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObjectDeepLink(t *testing.T) {
	t.Run("an ordinary id reads as the desktop writes it", func(t *testing.T) {
		assert.Equal(t, "anytype://object?objectId=bafyobj&spaceId=bafyspace.key", ObjectDeepLink("bafyspace.key", "bafyobj"))
	})

	t.Run("parsing the link recovers ids that hold query or fragment delimiters", func(t *testing.T) {
		for _, id := range []string{"a&b", "A#B", "a b", "x=y?z", "界"} {
			// when
			u, err := url.Parse(ObjectDeepLink("space&1", id))

			// then
			require.NoError(t, err, id)
			assert.Empty(t, u.Fragment, id)
			assert.Equal(t, id, u.Query().Get("objectId"), id)
			assert.Equal(t, "space&1", u.Query().Get("spaceId"), id)
			assert.Len(t, u.Query(), 2, id)
		}
	})
}
