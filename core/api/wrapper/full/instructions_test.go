package full

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInstructionsSteerWithoutRecipesThatFail: the full tier's initialize
// text, as served. It points at the building guide, asks first on a short
// request and says the app calls a space a channel; it never invites
// repeating a write whose reply was lost (the full tier mints a fresh retry
// key per call, so a repeated create makes a second object or space), and
// it pins for everyone only when the user wants that and may (a space
// widget is refused to an editor and changes every member's sidebar).
func TestInstructionsSteerWithoutRecipesThatFail(t *testing.T) {
	text := NewExecutor(nil, &Table{}).Instructions()

	t.Run("the steering the guide relies on", func(t *testing.T) {
		assert.Contains(t, text, "get_schema with kind guide")
		assert.Contains(t, text, "ask two or three short questions first")
		assert.Contains(t, text, "calls a space a channel")
	})

	t.Run("a write with no reply is checked before it is repeated", func(t *testing.T) {
		assert.Contains(t, text, "may still have happened: check (list or get) before repeating it")
	})

	t.Run("pinning for everyone is conditional", func(t *testing.T) {
		assert.Contains(t, text, "scope personal")
		assert.Contains(t, text, "owns or admins the space")
		assert.NotContains(t, text, "for everyone (create_widget scope space)")
	})
}

// TestCreateSpaceStatesTheKeyedRetryRule: create_space's description is the
// REST operation's. A retry with the same idempotency key and body replays
// the first reply, as the header's own description promises; any other call
// creates another space, which is the full tier's case (it mints a fresh key
// per call), so a lost reply is checked before the create is repeated.
func TestCreateSpaceStatesTheKeyedRetryRule(t *testing.T) {
	tool, ok := deriveReal(t).Tool("create_space")
	require.True(t, ok)

	assert.Contains(t, tool.Description, "replays the first reply only with the same idempotency key and body")
	assert.Contains(t, tool.Description, "after a lost reply check list_spaces first")
	assert.NotContains(t, tool.Description, "Every call creates a new space")
}
