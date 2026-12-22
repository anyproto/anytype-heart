package domain

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEntryDecided(t *testing.T) {
	ctx := context.Background()

	t.Run("a request that no route let in is decided nowhere", func(t *testing.T) {
		assert.False(t, EntryDecided(ctx, "space1"))
		assert.False(t, EntryDecided(ctx, ""))
	})

	t.Run("decided for the spaces the route asked about, and for no other", func(t *testing.T) {
		// given
		letIn := CtxWithEntryDecided(ctx, "space1", "space2")

		// then
		assert.True(t, EntryDecided(letIn, "space1"))
		assert.True(t, EntryDecided(letIn, "space2"))
		assert.False(t, EntryDecided(letIn, "space3"))
		assert.False(t, EntryDecided(letIn, ""))
	})

	t.Run("let in while the account was refused nothing: decided for every space", func(t *testing.T) {
		// given
		letIn := CtxWithEntryDecidedEverywhere(ctx)

		// then
		assert.True(t, EntryDecided(letIn, "space1"))
		assert.True(t, EntryDecided(letIn, "another"))
	})
}
