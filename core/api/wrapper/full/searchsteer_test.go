package full

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSearchSpaceWithoutSpaceIdNamesGlobalSearch: the first space-scoped
// call of a later turn often comes without space_id, mostly search_space (8
// failures in the eval, each costing a list_spaces round trip). search_space
// is the one tool with a space-less twin, so its refusal also names
// search_global; every other tool keeps the plain pointer. The text is the
// argument's own description, so the repair is in the tool list too.
func TestSearchSpaceWithoutSpaceIdNamesGlobalSearch(t *testing.T) {
	ex, api := newExecutorFixture(t)

	_, err := ex.Run(context.Background(), "search_space", map[string]any{"query": "eggs"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "search_space needs \"space_id\" — Space id, from `list_spaces` (every space: `search_global`)")
	assert.Empty(t, api.requests)

	_, err = ex.Run(context.Background(), "list_properties", map[string]any{})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "search_global", "only search_space has a space-less twin")
}
