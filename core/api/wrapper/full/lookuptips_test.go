package full

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	v2service "github.com/anyproto/anytype-heart/core/api/v2/service"
	"github.com/anyproto/anytype-heart/core/api/wrapper"
)

// TestExecutorRendersLookupTips: the service's own 404s for a guessed kind
// or op, served through this executor, name the lookups as tool calls — the
// refusal a model actually reads.
func TestExecutorRendersLookupTips(t *testing.T) {
	served := func(t *testing.T, err error) string {
		t.Helper()
		var apiErr *v2model.Error
		require.ErrorAs(t, err, &apiErr)
		raw, merr := json.Marshal(apiErr)
		require.NoError(t, merr)
		return string(raw)
	}
	_, blockErr := v2service.ServedKindEntry("block")
	_, dataviewErr := v2service.ServedKindEntry("dataview")
	_, opErr := (&v2service.Service{}).SchemaOp("set_property")

	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
		body string
		want []string
	}{
		{"a concept looked up as a kind", "get_schema", map[string]any{"kind": "block"}, served(t, blockErr), []string{
			"kind: \"block\"",
			"`get_schema` with kind: object",
			"`get_op_schema` with op: insert_blocks",
		}},
		{"a dataview, block and views", "get_schema", map[string]any{"kind": "dataview"}, served(t, dataviewErr), []string{
			"`get_schema` with kind: object",
			"`get_op_schema` with op: insert_blocks",
			"`patch_object`",
			"`get_op_schema` with op: insert_view",
			"`get_op_schema` with op: update_view",
		}},
		{"an op in the singular", "get_op_schema", map[string]any{"op": "set_property"}, served(t, opErr), []string{
			"op: \"set_property\"",
			"\"set_properties\"",
			"`get_op_schema` with op: set_properties",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex, _ := newExecutorFixture(t, stubResponse{http.StatusNotFound, tc.body})

			_, err := ex.Run(context.Background(), tc.tool, tc.args)

			var te *wrapper.ToolError
			require.ErrorAs(t, err, &te)
			assert.Equal(t, http.StatusNotFound, te.Status)
			assert.Equal(t, v2model.CodeNotFound, te.Code)
			for _, want := range tc.want {
				assert.Contains(t, te.Text, want)
			}
			assert.NotRegexp(t, restRouteShape, te.Text, "nothing route-shaped survives")
		})
	}
}
