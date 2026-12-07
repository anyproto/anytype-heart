package v2service

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

// TestV2SchemaKindLookupTips: an unknown get_schema kind names where the
// shape the caller is after is served — a concept by the redirect table, a
// block type by the format's vocabulary, an op by the op lookup, a near
// spelling by the did-you-mean — and stays a 404 listing every kind.
// Nothing resolves. (The tool-surface rendering of these references is
// wrapper/full's TestExecutorRendersLookupTips.)
func TestV2SchemaKindLookupTips(t *testing.T) {
	fx := newV2FixtureBare(t)
	blocksRefs := []v2model.Ref{v2model.RefGetSchema("object"), v2model.RefGetOpSchema("insert_blocks")}
	viewsRefs := []v2model.Ref{v2model.RefGetOpSchema("insert_view"), v2model.RefGetOpSchema("update_view"), v2model.RefGetSchema("query")}

	for _, tc := range []struct {
		kind    string
		message string // the part of the message that names the repair
		refs    []v2model.Ref
	}{
		{"block", "blocks are members of the object document", blocksRefs},
		{"blocks", "blocks are members of the object document", blocksRefs},
		{"Blocks", "blocks are members of the object document", blocksRefs},
		{"link", "blocks are members of the object document", blocksRefs},
		{"paragraph", "blocks are members of the object document", blocksRefs},
		{"table", "blocks are members of the object document", blocksRefs},
		{"images", "blocks are members of the object document", blocksRefs},
		{"markdown", "needs no schema", []v2model.Ref{v2model.NewRef(v2model.OpCreateObject), v2model.RefGetOpSchema("insert_blocks")}},
		{"view", "views are edited with ops", viewsRefs},
		{"views", "views are edited with ops", viewsRefs},
		{"kanban", "views are edited with ops", viewsRefs},
		{"dataview", "a dataview is a block of the object document", []v2model.Ref{
			v2model.RefGetSchema("object"), v2model.RefGetOpSchema("insert_blocks"), v2model.NewRef(v2model.OpPatchObject),
			v2model.RefGetOpSchema("insert_view"), v2model.RefGetOpSchema("update_view")}},
		{"insert_view", `"insert_view" is an op, not a schema kind`, []v2model.Ref{v2model.RefGetOpSchema("insert_view")}},
		{"widgets", `did you mean "widget"?`, []v2model.Ref{v2model.RefGetSchema("widget")}},
		{"files", `did you mean "file"?`, []v2model.Ref{v2model.RefGetSchema("file")}}, // a kind before a block type
		{"types", `did you mean "type"?`, []v2model.Ref{v2model.RefGetSchema("type")}},
		{"filter", `did you mean "filters"?`, []v2model.Ref{v2model.RefGetSchema("filters")}},
		{"guides", `did you mean "guide"?`, []v2model.Ref{v2model.RefGetSchema("guide")}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			_, err := fx.SchemaKind(tc.kind)

			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusNotFound, apiErr.Status, "a tip resolves nothing")
			assert.Equal(t, v2model.CodeNotFound, apiErr.Code)
			assert.Contains(t, apiErr.Message, `unknown schema kind "`+tc.kind+`" — available kinds: `)
			require.Len(t, apiErr.Issues, 1)
			assert.Equal(t, "kind", apiErr.Issues[0].Path)
			assert.Contains(t, apiErr.Issues[0].Message, tc.message)
			assert.Equal(t, tc.refs, apiErr.Issues[0].SeeAlso, "the lookups are typed references, so a tool caller gets tool names")
		})
	}

	t.Run("a kind nothing is close to keeps the plain list", func(t *testing.T) {
		for _, kind := range []string{"zzz", strings.Repeat("block", 100)} {
			_, err := fx.SchemaKind(kind)

			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusNotFound, apiErr.Status)
			assert.Contains(t, apiErr.Message, "available kinds: chat, ")
			assert.Empty(t, apiErr.Issues, "nothing is computed for a value longer than any kind")
		}
	})
}

// TestV2SchemaOpLookupTips: an unknown get_op_schema op gets the did-you-mean
// the patch path gives (plural and singular fold included), through the same
// formatter, and a schema kind or a guide sent as an op is sent to the kind
// lookup.
func TestV2SchemaOpLookupTips(t *testing.T) {
	fx := newV2FixtureBare(t)

	for _, tc := range []struct {
		op    string
		names []string // the refused value and what the tip names, quoted
		refs  []v2model.Ref
	}{
		{"set_property", []string{`"set_property"`, `"set_properties"`}, []v2model.Ref{v2model.RefGetOpSchema("set_properties")}},
		{"add_properties", []string{`"add_properties"`, `"add_property"`}, []v2model.Ref{v2model.RefGetOpSchema("add_property")}},
		{"delete_blocks", []string{`"delete_blocks"`, `"delete_block"`}, []v2model.Ref{v2model.RefGetOpSchema("delete_block")}},
		{"insert_block", []string{`"insert_block"`, `"insert_blocks"`}, []v2model.Ref{v2model.RefGetOpSchema("insert_blocks")}},
		{"object", []string{`"object"`, "schema kind"}, []v2model.Ref{v2model.RefGetSchema("object")}},
		{"guide", []string{`"guide"`, "a guide"}, []v2model.Ref{v2model.RefGetSchema("guide")}},
	} {
		t.Run(tc.op, func(t *testing.T) {
			_, err := fx.SchemaOp(tc.op)

			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusNotFound, apiErr.Status, "a tip resolves nothing")
			assert.Equal(t, v2model.CodeNotFound, apiErr.Code)
			assert.Contains(t, apiErr.Message, `unknown op "`+tc.op+`" — available ops: set_properties, `)
			require.Len(t, apiErr.Issues, 1)
			assert.Equal(t, "op", apiErr.Issues[0].Path)
			for _, name := range tc.names {
				assert.Contains(t, apiErr.Issues[0].Message, name)
			}
			assert.Equal(t, tc.refs, apiErr.Issues[0].SeeAlso)
		})
	}

	t.Run("several candidates name no single lookup and keep the allowed list", func(t *testing.T) {
		_, err := fx.SchemaOp("move")

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		for _, candidate := range []string{`"move_block"`, `"move_view"`, `"move_property"`} {
			assert.Contains(t, apiErr.Issues[0].Message, candidate)
		}
		assert.Empty(t, apiErr.Issues[0].SeeAlso)
		assert.Equal(t, "allowed: "+strings.Join(v2AllOpNames(), ", "), apiErr.Issues[0].Hint)
	})

	t.Run("an op nothing is close to keeps the plain list", func(t *testing.T) {
		_, err := fx.SchemaOp("frobnicate")

		apiErr := v2Err(t, err)
		assert.Contains(t, apiErr.Message, "replace_text")
		assert.Empty(t, apiErr.Issues)
	})
}
