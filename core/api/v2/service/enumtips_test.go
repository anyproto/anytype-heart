package v2service

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
)

var testBlockTypes = []string{"paragraph", "heading_1", "heading_2", "heading_3", "heading_4", "header_4", "quote", "code",
	"checkbox", "bulleted_list_item", "numbered_list_item", "toggle", "callout", "toggle_heading_1", "divider", "table",
	"table_of_contents", "dataview"}

func TestClosestValues(t *testing.T) {
	palette := v2ViewGroupColors
	viewTypes := anyblockjson.ViewTypeNames()
	formats := v2PropertyFormatNames()
	for _, tc := range []struct {
		name    string
		sent    string
		allowed []string
		want    []string
	}{
		{"case and separators", "Heading 1", testBlockTypes, []string{"heading_1"}},
		{"separators squashed", "multiselect", formats, []string{"multi_select"}},
		{"a dash for the underscore", "multi-select", formats, []string{"multi_select"}},
		{"a prefix of the allowed value", "bulleted", testBlockTypes, []string{"bulleted_list_item"}},
		{"another prefix", "numbered", testBlockTypes, []string{"numbered_list_item"}},
		{"the allowed value is a prefix of the sent one", "ascending", []string{"asc", "desc", "custom"}, []string{"asc"}},
		{"a whole word of the sent value", "kanban_board", viewTypes, []string{"kanban"}},
		{"several prefixed values, capped at three in list order", "heading", testBlockTypes, []string{"heading_1", "heading_2", "heading_3"}},
		{"one edit", "kanbn", viewTypes, []string{"kanban"}},
		{"a transposition is one edit", "qoute", testBlockTypes, []string{"quote"}},
		{"two edits on a longer word", "galery_x", viewTypes, nil},
		{"two edits", "callaut", testBlockTypes, []string{"callout"}},
		{"a colour from the tip table", "green", palette, []string{"lime"}},
		{"gray", "gray", palette, []string{"grey"}},
		{"cyan", "cyan", palette, []string{"ice"}},
		{"violet", "Violet", palette, []string{"purple"}},
		{"the table only where its target is allowed", "green", viewTypes, nil},
		{"nothing close", "board", viewTypes, nil},
		{"no synonym lists", "todo", testBlockTypes, nil},
		{"too short to guess", "t", formats, nil},
		{"two letters get no edit distance", "tx", formats, nil},
		{"empty", "", formats, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, closestValues(tc.sent, tc.allowed))
		})
	}
}

// allocatedBy reports the bytes fn allocates.
func allocatedBy(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestTipCostIsBounded: a refused value of any length costs no more than a
// short one: the tip is computed on a path the caller controls.
func TestTipCostIsBounded(t *testing.T) {
	t.Run("a value over maxSuggestibleLen gets no tip", func(t *testing.T) {
		// it would normalize to "kanbn", one edit from kanban
		padded := strings.Repeat(" ", maxSuggestibleLen) + "kanbn"
		assert.Empty(t, valueTip(padded, anyblockjson.ViewTypeNames()))

		huge := strings.Repeat("x", 4<<20)
		var tip string
		allocated := allocatedBy(func() { tip = valueTip(huge, testBlockTypes) })
		assert.Empty(t, tip)
		assert.Less(t, allocated, uint64(1<<20), "no edit-distance matrix over a 4 MiB value")
	})

	t.Run("a candidate past the cutoff by length alone costs no matrix", func(t *testing.T) {
		long := strings.Repeat("y", maxSuggestibleLen)
		allowed := make([]string, 0, 200)
		for i := range 200 {
			allowed = append(allowed, fmt.Sprintf("value_%03d", i))
		}
		var tip string
		allocated := allocatedBy(func() { tip = valueTip(long, allowed) })
		assert.Empty(t, tip)
		assert.Less(t, allocated, uint64(256<<10), "no matrix for a candidate whose length is past the cutoff")
	})
}

func TestValueTip(t *testing.T) {
	assert.Equal(t, `did you mean "bulleted_list_item"?`, valueTip("bulleted", testBlockTypes))
	assert.Equal(t, `did you mean "heading_1", "heading_2" or "heading_3"?`, valueTip("heading", testBlockTypes))
	assert.Equal(t, "", valueTip("board", anyblockjson.ViewTypeNames()))
}

func TestEnumTipIssue(t *testing.T) {
	t.Run("the format's enum verdict reads the value back", func(t *testing.T) {
		doc := docLookup([]byte(`{"blocks":[{"type":"paragraph"},{"type":"bulleted"}]}`))
		got := enumTipIssue(v2model.Issue{Path: "/blocks/1/type", Message: "value must be one of 'paragraph', 'bulleted_list_item', 'numbered_list_item'"}, doc)
		assert.Equal(t, v2model.Issue{
			Path:    "/blocks/1/type",
			Message: `"bulleted" is not a block type: did you mean "bulleted_list_item"?`,
			Hint:    "allowed: paragraph, bulleted_list_item, numbered_list_item",
		}, got)
	})

	t.Run("the format's unknown-word verdict names the value itself", func(t *testing.T) {
		got := enumTipIssue(v2model.Issue{Path: "/sorts/0/direction", Message: `unknown direction "ascending" — allowed: asc, desc, custom`}, nil)
		assert.Equal(t, `unknown direction "ascending": did you mean "asc"?`, got.Message)
		assert.Equal(t, "allowed: asc, desc, custom", got.Hint)
	})

	t.Run("an issue with a hint of its own keeps the list in the message", func(t *testing.T) {
		got := enumTipIssue(v2model.Issue{Message: `unknown condition "equals" — allowed: equal, not_equal`, Hint: "see the schema"}, nil)
		assert.Equal(t, `unknown condition "equals": did you mean "equal"? (allowed: equal, not_equal)`, got.Message)
		assert.Equal(t, "see the schema", got.Hint)
	})

	t.Run("nothing close leaves the verdict as it was", func(t *testing.T) {
		in := v2model.Issue{Path: "/blocks/0/views/0/type", Message: "value must be one of 'table', 'kanban'"}
		doc := docLookup([]byte(`{"blocks":[{"views":[{"type":"board"}]}]}`))
		assert.Equal(t, in, enumTipIssue(in, doc))
	})

	t.Run("no document, no value, no tip", func(t *testing.T) {
		in := v2model.Issue{Path: "/blocks/0/type", Message: "value must be one of 'paragraph', 'bulleted_list_item'"}
		assert.Equal(t, in, enumTipIssue(in, nil))
	})
}

// TestV2EnumRefusalsCarryATip: the refusals a model gets most often, each
// with the value it most likely meant.
func TestV2EnumRefusalsCarryATip(t *testing.T) {
	ctx := context.Background()

	t.Run("a document's block type", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"type":"page","properties":{"name":"Notes"},"blocks":[{"type":"paragraph","text":"a"},{"type":"bulleted","text":"b"}]}`), true, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/blocks/1/type", apiErr.Issues[0].Path)
		assert.Equal(t, `"bulleted" is not a block type: did you mean "bulleted_list_item"?`, apiErr.Issues[0].Message)
		assert.Contains(t, apiErr.Issues[0].Hint, "allowed: paragraph, heading_1")
	})

	t.Run("a block type in an op's payload", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"type":"numbered","text":"one"}]}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].blocks[0].type", apiErr.Issues[0].Path)
		assert.Equal(t, `"numbered" is not a block type: did you mean "numbered_list_item"?`, apiErr.Issues[0].Message)
	})

	t.Run("a create_type option colour", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Screening","property_definitions":[`+
			`{"name":"Stage","format":"select","options":[{"name":"Suggested"},{"name":"Watched","color":"green"}]}]}`), true, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/property_definitions/0/options/1/color", apiErr.Issues[0].Path, "addressed in the flat body sent")
		assert.Equal(t, `"green" is not a color: did you mean "lime"?`, apiErr.Issues[0].Message, "refused, with the tip")
		assert.Equal(t, "allowed: grey, yellow, orange, red, pink, purple, blue, ice, teal, lime", apiErr.Issues[0].Hint)
	})

	t.Run("a view type typo", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editSetDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"type":"kanbn"}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].set.type", apiErr.Issues[0].Path)
		assert.Equal(t, `"kanbn" is not a view type: did you mean "kanban"?`, apiErr.Issues[0].Message)
		assert.Equal(t, "allowed: table, list, gallery, kanban, calendar, graph", apiErr.Issues[0].Hint)
	})

	t.Run("a view type nothing is close to keeps the list alone", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editSetDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"type":"board"}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "type takes one of: table, list, gallery, kanban, calendar, graph", apiErr.Issues[0].Message)
	})

	t.Run("a sort direction", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editSetDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"sorts":[{"property":"name","direction":"descending"}]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].set.sorts[0].direction", apiErr.Issues[0].Path)
		assert.Equal(t, `unknown direction "descending": did you mean "desc"?`, apiErr.Issues[0].Message)
	})

	t.Run("a property format", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateProperty(ctx, testSpaceId, v2model.CreatePropertyRequest{Name: "Stage", Format: "multiselect"}, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, `"multiselect" is not a property format: did you mean "multi_select"?`, apiErr.Issues[0].Message)
		assert.Contains(t, apiErr.Issues[0].Hint, "allowed: text, number, select, multi_select")
	})

	t.Run("a kanban column's colour", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.expectMutate(editRead(t, boardDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":[{"name":"Watched","background_color":"green"}]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].set.groups[0].background_color", apiErr.Issues[0].Path)
		assert.Equal(t, `"green" is not a color: did you mean "lime"?`, apiErr.Issues[0].Message)
	})
}

// TestV2EnumTipOnCreateQueryViews: the query create re-addresses the document
// verdict onto the views the caller sent, and the tip and its list survive.
func TestV2EnumTipOnCreateQueryViews(t *testing.T) {
	fx := newV2Fixture(t)
	fx.addSelectProperty(t)
	fx.addTaskType(t)

	_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
		Name: "Chores", Type: "chore",
		Views: []byte(`[{"name":"Board","type":"kanbn","group_by":"severity"}]`),
	}, true, false)

	apiErr := v2Err(t, err)
	require.Len(t, apiErr.Issues, 1)
	assert.Equal(t, "/views/0/type", apiErr.Issues[0].Path)
	assert.Equal(t, `"kanbn" is not a view type: did you mean "kanban"? (allowed: table, list, gallery, kanban, calendar, graph)`, apiErr.Issues[0].Message)
}
