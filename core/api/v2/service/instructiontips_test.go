package v2service

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

// TestV2FilterBareWordInstruction: a compact filter refused for a bare word
// gets the form's writing rules as its repair, beside the grammar reference
// — the same instruction on every surface that takes a filter, and never a
// rewrite of the caller's filter.
func TestV2FilterBareWordInstruction(t *testing.T) {
	ctx := context.Background()
	assertInstruction := func(t *testing.T, err error, path string) {
		t.Helper()
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status, "a bare word is never read as a string")
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, path, apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `unexpected bare word "High"`)
		assert.True(t, strings.HasPrefix(apiErr.Issues[0].Hint, bareWordInstruction+" — "), apiErr.Issues[0].Hint)
		assert.NotContains(t, apiErr.Issues[0].Hint, `"High"`, "the caller's value is not rewritten")
		assert.Equal(t, []v2model.Ref{v2model.RefGetSchema("filters")}, apiErr.Issues[0].SeeAlso)
	}

	t.Run("a view's filter", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.expectMutate(editRead(t, editSetDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"filter":"severity = High"}}`), "", false, true)

		assertInstruction(t, err, "ops[0].set.filter")
	})

	t.Run("a query's filter", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t)

		_, err := fx.CreateQuery(ctx, testSpaceId, v2model.CreateQueryRequest{Name: "High", Type: "chore", Filter: "severity = High"}, true, false)

		assertInstruction(t, err, "/filter")
	})

	t.Run("a search filter", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)

		_, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Filter: "severity = High"}, 0, 25)

		assertInstruction(t, err, "/filter")
	})

	t.Run("another parse error keeps the parser's own steer", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editSetDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"filter":"severity ="}}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.NotContains(t, apiErr.Issues[0].Hint, bareWordInstruction)
	})
}

// markerDoc holds blocks of the types a markdown read writes a marker for,
// and a paragraph whose own text starts like a list item.
const markerDoc = `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc"},"blocks":[` +
	`{"id":"blockPlan","type":"heading_2","text":"Plan"},` +
	`{"id":"blockItem","type":"bulleted_list_item","text":"child item"},` +
	`{"id":"blockQuote","type":"quote","text":"quoted words"},` +
	`{"id":"blockLiteral","type":"paragraph","text":"- not a list"}]}`

// TestV2LocatorMarkerInstruction: locator text copied from a markdown read
// with its line's block marker is refused with the instruction that the
// marker is not part of a block's text — and no shorter locator: which
// block the line was is the caller's to read.
func TestV2LocatorMarkerInstruction(t *testing.T) {
	ctx := context.Background()
	refuse := func(t *testing.T, op string) v2model.Issue {
		t.Helper()
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, markerDoc))
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1", patchBody(op), "", false, true)
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status, "still refused: the locator strips nothing itself")
		assert.Equal(t, v2model.CodeNotFound, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		return apiErr.Issues[0]
	}

	for _, tc := range []struct{ name, op, path, marker string }{
		{"a list marker on replace_text", `{"op":"replace_text","find":"- child item","replace":"kid"}`, "ops[0].find", `"- "`},
		{"a heading marker on delete_block", `{"op":"delete_block","match":"## Plan"}`, "ops[0].match", `"## "`},
		{"a quote marker on update_block", `{"op":"update_block","match":"> quoted words","set":{"text":"said"}}`, "ops[0].match", `"> "`},
		{"a nested line's indent before the marker", `{"op":"replace_text","find":"    - child item","replace":"kid"}`, "ops[0].find", `"- "`},
		{"a marker before text no block holds", `{"op":"replace_text","find":"- nowhere","replace":"x"}`, "ops[0].find", `"- "`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := refuse(t, tc.op)
			assert.Equal(t, tc.path, issue.Path)
			assert.Contains(t, issue.Message, tc.marker)
			assert.Contains(t, issue.Message, "not part of a block's text")
			assert.NotContains(t, issue.Message, "send find \"", "no shorter locator is offered")
			assert.NotContains(t, issue.Message, "send match \"", "no shorter locator is offered")
			assert.NotEmpty(t, issue.SeeAlso, "the read-and-copy steer stays")
		})
	}

	t.Run("text without a marker keeps the plain steer", func(t *testing.T) {
		issue := refuse(t, `{"op":"replace_text","find":"nowhere","replace":"x"}`)
		assert.Contains(t, issue.Message, "must appear in exactly one block")
	})

	t.Run("a block whose own text starts with a marker is matched as it is", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, markerDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"replace_text","find":"- not a list","replace":"plain"}`), "", false, true)

		require.NoError(t, err)
		for _, block := range docBlocks(stateDoc(t, *captured)) {
			if block["id"] == "blockLiteral" {
				assert.Equal(t, "plain", block["text"])
			}
		}
	})
}
