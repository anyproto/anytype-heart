package v2service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateObjectKindIsJudgedByWhatTheEndpointTakes: callers sent
// `kind: "object"` to create_object (4 failures in the eval) because the
// schema lookup is named get_schema kind: object. The format refused it
// against its thirty-odd internal kinds, and a similarity tip over that
// list would say "object_type", which create_object refuses too. The
// refusal now speaks the endpoint's own vocabulary — page and template —
// and says to omit kind.
func TestCreateObjectKindIsJudgedByWhatTheEndpointTakes(t *testing.T) {
	ctx := context.Background()

	t.Run("kind object is told to omit kind, never pointed at object_type", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"kind":"object","type":"page","properties":{"name":"Decision"},"blocks":[],"layout_width_percent":150}`), true, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1, "the width verdict that only followed from the unknown kind is dropped")
		issue := apiErr.Issues[0]
		assert.Equal(t, "/kind", issue.Path)
		assert.Equal(t, `kind "object" is not accepted here — omit kind for an ordinary object, or use "page"`, issue.Message)
		assert.Equal(t, "allowed: page, template", issue.Hint)
		assert.NotContains(t, issue.Message+issue.Hint, "object_type")
		assert.NotContains(t, issue.Message+issue.Hint, "tech_space")
	})

	t.Run("a near miss of an accepted kind gets the did-you-mean", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"kind":"templte","type":"template","template_for":"page","properties":{"name":"T"}}`), true, false)

		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/kind", apiErr.Issues[0].Path)
		assert.Equal(t, `kind "templte" is not accepted here — did you mean "template"?`, apiErr.Issues[0].Message)
	})

	t.Run("other verdicts in the same document stay", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"kind":"object","type":"page","properties":{"name":"N"},"blocks":[{"type":"bulleted","text":"b"}]}`), true, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 2)
		byPath := map[string]string{}
		for _, issue := range apiErr.Issues {
			byPath[issue.Path] = issue.Message
		}
		assert.Contains(t, byPath["/kind"], "omit kind for an ordinary object")
		assert.Contains(t, byPath["/blocks/0/type"], `did you mean "bulleted_list_item"?`)
	})

	t.Run("the served object schema says what kind is", func(t *testing.T) {
		entry, err := newV2FixtureBare(t).SchemaKind("object")
		require.NoError(t, err)
		var schema struct {
			Properties struct {
				Kind struct {
					Enum        []string `json:"enum"`
					Description string   `json:"description"`
				} `json:"kind"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(entry.Schema, &schema))
		assert.Equal(t, []string{"page", "template"}, schema.Properties.Kind.Enum)
		assert.Contains(t, schema.Properties.Kind.Description, "omit it for an ordinary object")
	})

	t.Run("create_object's body skeleton carries the description", func(t *testing.T) {
		bodies, err := ComposeOpenAPIBodies()
		require.NoError(t, err)
		var body struct {
			AnyOf []struct {
				Properties map[string]struct {
					Enum        []string `json:"enum"`
					Description string   `json:"description"`
				} `json:"properties"`
			} `json:"anyOf"`
		}
		raw, ok := bodies.Bodies["create_object"]
		require.True(t, ok)
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Len(t, body.AnyOf, 2)
		kind := body.AnyOf[1].Properties["kind"]
		assert.Equal(t, []string{"page", "template"}, kind.Enum)
		assert.Equal(t, apiV2ObjectKindDescription, kind.Description)
	})
}
