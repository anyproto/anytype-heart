package v2service

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGuidesServedThroughTheSchemaLookup: the building guide is read like a
// skill, on demand — get_schema kind: guide serves its markdown, and
// list_schemas names it with one line — so it costs nothing in tools/list
// or the server instructions until it is read.
func TestGuidesServedThroughTheSchemaLookup(t *testing.T) {
	fx := newV2FixtureBare(t)

	t.Run("get_schema guide serves the embedded markdown and no schema", func(t *testing.T) {
		entry, err := fx.SchemaKind("guide")

		require.NoError(t, err)
		require.NotEmpty(t, buildGuide, "the guide is embedded from guides/build.md")
		assert.Equal(t, "guide", entry.Kind)
		assert.Equal(t, buildGuide, entry.Guide)
		assert.Empty(t, entry.Endpoint)
		assert.Empty(t, entry.Schema)
		assert.Empty(t, entry.Example)

		raw, err := json.Marshal(entry)
		require.NoError(t, err)
		var served map[string]any
		require.NoError(t, json.Unmarshal(raw, &served))
		assert.Equal(t, buildGuide, served["guide"], "the markdown rides the guide member")
		// the published response schema types schema and example as objects
		// and endpoint as a string: a guide omits them rather than serving
		// null or "", which a validating client refuses
		for _, member := range []string{"schema", "example", "endpoint"} {
			assert.NotContains(t, served, member)
		}
	})

	t.Run("a schema kind still serves its endpoint, schema and example", func(t *testing.T) {
		entry, err := fx.SchemaKind("object")
		require.NoError(t, err)

		raw, err := json.Marshal(entry)
		require.NoError(t, err)
		var served map[string]any
		require.NoError(t, json.Unmarshal(raw, &served))
		assert.NotEmpty(t, served["endpoint"])
		assert.IsType(t, map[string]any{}, served["schema"])
		assert.IsType(t, map[string]any{}, served["example"])
		assert.NotContains(t, served, "guide")
	})

	t.Run("list_schemas names every guide with a line on what it is for", func(t *testing.T) {
		index := fx.SchemaIndex()

		require.Len(t, index.Guides, len(v2Guides))
		guide := index.Guides[0]
		assert.Equal(t, "guide", guide.Kind)
		assert.Equal(t, "/v2/schemas/guide", guide.Url)
		assert.NotEmpty(t, guide.Description)
		for _, kind := range index.Kinds {
			assert.NotEqual(t, "guide", kind.Kind, "a guide is not listed as a schema kind")
		}
	})

	t.Run("a guide kind is no schema kind and no op", func(t *testing.T) {
		for kind := range v2Guides {
			_, isSchema := v2SchemaKinds[kind]
			assert.False(t, isSchema, kind)
			_, isOp := v2OpSchemas[kind]
			assert.False(t, isOp, kind)
		}
	})

	t.Run("an unknown kind's refusal names the guides too", func(t *testing.T) {
		_, err := fx.SchemaKind("guides")

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message, "guides: guide")
	})
}

// TestBuildGuideRecommendsOnlyRecipesThatWork: the guide is followed
// literally, so each recipe it names must succeed. A query covers one type
// (the create_query shortcut takes one), a board made by insert_view is a
// view whose id opens nothing as a link, and a space widget is refused to an
// editor and changes every member's sidebar.
func TestBuildGuideRecommendsOnlyRecipesThatWork(t *testing.T) {
	guide := strings.ToLower(buildGuide)

	t.Run("a query is one type; a cross-type group is a collection or a search", func(t *testing.T) {
		assert.NotContains(t, guide, "query for a list across types")
		assert.Contains(t, guide, "one query per type")
		assert.Contains(t, guide, "collection holds a hand-picked group, of any types")
	})

	t.Run("links go to objects, never to a view", func(t *testing.T) {
		assert.NotContains(t, guide, "links the types, boards")
		assert.Contains(t, guide, "a board is a view, not an object")
	})

	t.Run("pinning for everyone is conditional", func(t *testing.T) {
		assert.NotContains(t, guide, "pin it for everyone")
		assert.Contains(t, guide, "otherwise pin for the user (scope personal)")
		assert.Contains(t, guide, "if the space is meant to be shared and you own or admin it, pin for everyone")
	})
}
