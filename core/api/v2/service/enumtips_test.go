package v2service

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

var testBlockTypes = []string{"paragraph", "heading_1", "heading_2", "heading_3", "heading_4", "header_4", "quote", "code",
	"checkbox", "bulleted_list_item", "numbered_list_item", "toggle", "callout", "toggle_heading_1", "divider", "table",
	"table_of_contents", "dataview"}

func TestClosestValues(t *testing.T) {
	palette := v2ViewGroupColors
	viewTypes := anyblockjson.ViewTypeNames()
	formats := v2PropertyFormatNames()
	positions := []string{"first", "last"}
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
		{"the plural of an op", "set_property", v2AllOpNames(), []string{"set_properties"}},
		{"the singular of an op", "add_properties", v2AllOpNames(), []string{"add_property"}},
		{"a trailing s", "delete_blocks", v2AllOpNames(), []string{"delete_block"}},
		{"a plural kind", "widgets", []string{"object", "type", "widget"}, []string{"widget"}},
		{"the list-end synonyms are not consulted for other enums", "end", positions, nil},
		{"a key named first is not offered for start", "start", []string{"first", "start_date"}, []string{"start_date"}},
		{"nothing is computed for a value longer than any allowed one", strings.Repeat("kanban", 100), viewTypes, nil},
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

// TestClosestValuesWithEndSynonyms: the list-end synonyms, which only the
// position and empty_placement slots consult.
func TestClosestValuesWithEndSynonyms(t *testing.T) {
	positions := []string{"first", "last"}
	emptyPlacements := []string{"start", "end"}
	for _, tc := range []struct {
		name    string
		sent    string
		allowed []string
		want    []string
	}{
		{"end is a position's last", "end", positions, []string{"last"}},
		{"start is a position's first", "start", positions, []string{"first"}},
		{"bottom", "bottom", positions, []string{"last"}},
		{"top", "Top", positions, []string{"first"}},
		{"last is an empty placement's end", "last", emptyPlacements, []string{"end"}},
		{"first is an empty placement's start", "first", emptyPlacements, []string{"start"}},
		{"a row only where its target is allowed", "end", anyblockjson.ViewTypeNames(), nil},
		{"no synonym for middle", "middle", positions, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, closestValuesWith(tc.sent, tc.allowed, v2EndTipTable))
		})
	}
}

// TestTipCostIsBounded: a refused value of any length costs no more than a
// short one — the tip is computed on a path the caller controls.
func TestTipCostIsBounded(t *testing.T) {
	huge := strings.Repeat("x", 4<<20)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	issue := positionIssue("/ops/0/position", huge, v2model.Issue{Path: "/ops/0/position", Message: "unknown position"})
	tip := valueTip(huge, v2AllOpNames())
	runtime.ReadMemStats(&after)

	assert.Equal(t, "unknown position", issue.Message, "no tip")
	assert.Empty(t, tip)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "no edit-distance matrix over a 4 MiB value")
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

// TestTipCostIsBoundedPerCandidate: the two bounds one at a time, the input
// length and the per-candidate length difference.
func TestTipCostIsBoundedPerCandidate(t *testing.T) {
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

	t.Run("a patch op in the singular", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_property","set":{"name":"x"}}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].op", apiErr.Issues[0].Path)
		assert.Equal(t, `"set_property" is not an op — did you mean "set_properties"?`, apiErr.Issues[0].Message)
		assert.Contains(t, apiErr.Issues[0].Hint, "allowed ops: set_properties, ")
	})

	t.Run("a type op in the plural", func(t *testing.T) {
		fx := newTypeOpsFixture(t)

		_, err := fx.UpdateType(ctx, testSpaceId, "plant",
			"", opsBody(`{"op":"add_properties","property":"location"}`), true, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/ops/0/op", apiErr.Issues[0].Path)
		assert.Equal(t, `"add_properties" is not a type op — did you mean "add_property"?`, apiErr.Issues[0].Message)
	})

	t.Run("an insert at the end", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","markdown":"closing line","position":"end"}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status, "still refused")
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].position", apiErr.Issues[0].Path)
		assert.Equal(t, `"end" is not a position — did you mean "last"?`, apiErr.Issues[0].Message)
		assert.Equal(t, "allowed: first, last", apiErr.Issues[0].Hint)
	})

	t.Run("a block moved to the start", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_block","id":"blockSibling2","position":"start"}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, `"start" is not a position — did you mean "first"?`, apiErr.Issues[0].Message)
	})

	t.Run("a view moved to the top", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editTwoViewsDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"move_view","view":"viewBoard2","position":"top"}`), "", false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, `"top" is not a position — did you mean "first"?`, apiErr.Issues[0].Message)
	})

	t.Run("a type field moved to the end", func(t *testing.T) {
		fx := newTypeOpsFixture(t)

		_, err := fx.UpdateType(ctx, testSpaceId, "plant",
			"", opsBody(`{"op":"move_property","property":"water_needs","position":"end"}`), true, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/ops/0/position", apiErr.Issues[0].Path)
		assert.Equal(t, `"end" is not a position — did you mean "last"?`, apiErr.Issues[0].Message)
		assert.Equal(t, `position is "first" or "last"`, apiErr.Issues[0].Hint, "the slot's own hint stays")
	})

	t.Run("a widget pinned at the bottom", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addWidgetTarget(t, "page1", model.ObjectType_basic)
		fx.allowWidgets(apicore.WidgetScopeSpace, true)
		fx.holdWidgets(apicore.WidgetScopeSpace)

		_, err := fx.CreateWidget(ctx, testSpaceId, v2model.CreateWidgetRequest{Target: "page1", Scope: "space", Position: strPtr("bottom")}, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/position", apiErr.Issues[0].Path)
		assert.Equal(t, `"bottom" is not a position — did you mean "last"?`, apiErr.Issues[0].Message)
	})

	t.Run("a sort's legal empty placement is accepted", func(t *testing.T) {
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editSetDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"sorts":[{"property":"name","direction":"asc","empty_placement":"start"}]}}`), "", false, false)

		require.NoError(t, err)
		sorts, _ := viewsOf(t, dataviewOf(t, *captured, "dataview"))[0]["sorts"].([]any)
		require.Len(t, sorts, 1)
		assert.Equal(t, "start", sorts[0].(map[string]any)["empty_placement"])
	})

	t.Run("a sort's empty placement spelled first", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editSetDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"sorts":[{"property":"name","direction":"asc","empty_placement":"first"}]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, `did you mean "start"?`)
	})

	t.Run("a position nothing is close to keeps each slot's own refusal", func(t *testing.T) {
		fx := newTypeOpsFixture(t)
		_, err := fx.UpdateType(ctx, testSpaceId, "plant",
			"", opsBody(`{"op":"move_property","property":"water_needs","position":"middle"}`), true, false)
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/ops/0/position", apiErr.Issues[0].Path)
		assert.Equal(t, `"middle" is not a position`, apiErr.Issues[0].Message)

		wfx := newV2Fixture(t)
		wfx.addWidgetTarget(t, "page1", model.ObjectType_basic)
		wfx.allowWidgets(apicore.WidgetScopeSpace, true)
		wfx.holdWidgets(apicore.WidgetScopeSpace)
		_, err = wfx.CreateWidget(ctx, testSpaceId, v2model.CreateWidgetRequest{Target: "page1", Scope: "space", Position: strPtr("middle")}, true)
		apiErr = v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/position", apiErr.Issues[0].Path)
		assert.Equal(t, "position is first or last; after and before place relative to a sibling", apiErr.Issues[0].Message)
	})

	t.Run("a column key is never offered a list-end synonym", func(t *testing.T) {
		// columns first and start_date: "start" means start_date, and a
		// position's synonym table must not send it to first
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"set","properties":{"name":"Bugs"},"query_source":{"types":["ot-bug"]},"blocks":[`+
			`{"id":"dataview","type":"dataview",`+
			`"properties":[{"property":"name","format":"text"},{"property":"first","format":"text"},{"property":"start_date","format":"date"}],`+
			`"views":[{"id":"viewAll1","name":"All","columns":[{"property":"name"},{"property":"first"},{"property":"start_date"}]}]}]}`))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","columns":{"start":{"hidden":true}}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, `did you mean "start_date"?`)
		assert.NotContains(t, apiErr.Issues[0].Message, `"first"`)
	})

	t.Run("a sort's empty placement spelled like a position", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editSetDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"sorts":[{"property":"name","direction":"asc","empty_placement":"last"}]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, `"last"`)
		assert.Contains(t, apiErr.Issues[0].Message, `did you mean "end"?`)

		resent := newV2Fixture(t)
		captured := resent.expectMutate(editRead(t, editSetDoc), "headB")
		_, err = resent.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"sorts":[{"property":"name","direction":"asc","empty_placement":"end"}]}}`), "", false, false)
		require.NoError(t, err, "the value the tip names is accepted")
		sorts, _ := viewsOf(t, dataviewOf(t, *captured, "dataview"))[0]["sorts"].([]any)
		require.Len(t, sorts, 1)
		assert.Equal(t, "end", sorts[0].(map[string]any)["empty_placement"])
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
