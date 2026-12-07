package full

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestModelTextSpellsHTMLEscapesAsTheirCharacters: a model reads the tool
// text and copies what it sees, so the HTML-safety escapes Go's JSON encoder
// writes are shown as the characters they stand for. Every other escape, and
// an escaped backslash that happens to precede u0026, is kept as written.
func TestModelTextSpellsHTMLEscapesAsTheirCharacters(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"a deep link's ampersand", `{"link":"anytype://object?objectId=a\u0026spaceId=b"}`, `{"link":"anytype://object?objectId=a&spaceId=b"}`},
		{"angle brackets, either hex case", `{"text":"\u003cmention\u003E"}`, `{"text":"<mention>"}`},
		{"an escaped backslash before u0026 stays", `{"text":"a\\u0026b"}`, `{"text":"a\\u0026b"}`},
		{"other escapes stay", `{"text":"\"q\" \n \u00e9 \u2028"}`, `{"text":"\"q\" \n \u00e9 \u2028"}`},
		{"nothing to do", `{"id":"x"}`, `{"id":"x"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// when
			got := modelText([]byte(tc.in))

			// then: the same JSON value, spelled for a reader
			assert.Equal(t, tc.want, got)
			var before, after any
			require.NoError(t, json.Unmarshal([]byte(tc.in), &before))
			require.NoError(t, json.Unmarshal([]byte(got), &after))
			assert.Equal(t, before, after)
		})
	}
}

// TestFullTierTextSpellsEscapesAndStructuredContentKeepsTheBody pins the
// full-wrapper contract amendment (FW §4) on a field that has nothing to do
// with links: the tool text spells the HTML-safety escapes as characters,
// while the machine shape is the REST body byte for byte.
func TestFullTierTextSpellsEscapesAndStructuredContentKeepsTheBody(t *testing.T) {
	// given: a list row whose name the REST encoder escaped
	body := `{"data":[{"id":"o1","name":"R\u0026D \u003cdraft\u003e"}],"total":1}`
	ex, _ := newExecutorFixture(t, stubResponse{200, body})

	// when
	result, err := ex.Run(context.Background(), "list_objects", map[string]any{"space_id": "s"})

	// then
	require.NoError(t, err)
	assert.Equal(t, `{"data":[{"id":"o1","name":"R&D <draft>"}],"total":1}`, result.Text)
	assert.Equal(t, body, string(result.JSON.(json.RawMessage)), "structuredContent carries the REST body unchanged")
}
