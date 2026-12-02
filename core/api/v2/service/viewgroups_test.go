package v2service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/kanban"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// testOption is one option row: id, name, orderId ("" for none).
type testOption struct{ id, name, orderId string }

// addSelectWithOptions registers a select (status) property with the given
// options — the film club's watch stage by default, whose option order is
// Suggested, Upcoming, Watched (by orderId), then Dropped (no orderId).
func (fx *v2Fixture) addSelectWithOptions(t *testing.T, key string, options ...testOption) {
	t.Helper()
	if len(options) == 0 {
		options = []testOption{
			{"opt-watched", "Watched", "c"},
			{"opt-suggested", "Suggested", "a"},
			{"opt-dropped", "Dropped", ""},
			{"opt-upcoming", "Upcoming", "b"},
		}
	}
	rows := []objectstore.TestObject{{
		bundle.RelationKeyId:             domain.String("rel-" + key),
		bundle.RelationKeyUniqueKey:      domain.String("rel-" + key),
		bundle.RelationKeyRelationKey:    domain.String(key),
		bundle.RelationKeyName:           domain.String(key),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
	}}
	for _, option := range options {
		row := objectstore.TestObject{
			bundle.RelationKeyId:             domain.String(option.id),
			bundle.RelationKeyRelationKey:    domain.String(key),
			bundle.RelationKeyName:           domain.String(option.name),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
		}
		if option.orderId != "" {
			row[bundle.RelationKeyOrderId] = domain.String(option.orderId)
		}
		rows = append(rows, row)
	}
	fx.objectStore.AddObjects(t, testSpaceId, rows)
}

// boardColumns is the column order the kanban core gives a board grouped by
// the property stored under key when no stored group order arranges it —
// what the app shows, whichever path made the board.
func (fx *v2Fixture) boardColumns(t *testing.T, key string) []string {
	t.Helper()
	a := new(app.App)
	a.Register(fx.objectStore)
	srv := kanban.New()
	require.NoError(t, srv.Init(a))
	grouper, err := srv.Grouper(testSpaceId, key)
	require.NoError(t, err)
	require.NoError(t, grouper.InitGroups(testSpaceId, nil))
	groups, err := grouper.MakeDataViewGroups()
	require.NoError(t, err)
	return kanban.GroupsToStrSlice(groups)
}

// boardDoc is a film club's movie set: a table, a board grouped by stage with
// no stored column order, and a board whose order the app stored.
const boardDoc = `{"formatVersion":"2.0","id":"obj1","type":"set","properties":{"name":"Movies"},"query_source":{"types":["ot-movie"]},"blocks":[` +
	`{"id":"dataview","type":"dataview",` +
	`"properties":[{"property":"name","format":"text"},{"property":"stage","format":"select"}],` +
	`"views":[` +
	`{"id":"viewAll1","name":"All","columns":[{"property":"name"},{"property":"stage"}]},` +
	`{"id":"viewBoard2","name":"Board","type":"kanban","group_by":"stage","columns":[{"property":"name"}]},` +
	`{"id":"viewBoard3","name":"Stored","type":"kanban","group_by":"stage","columns":[{"property":"name"}],` +
	`"groups":[{"id":"opt-watched","hidden":true},{"id":"empty"},{"id":"opt-suggested","background_color":"red"}]}]}]}`

// groupIdsOf reads a view's group order from a captured state's document:
// the ids, and the full entries by id.
func groupIdsOf(t *testing.T, view map[string]any) ([]string, map[string]map[string]any) {
	t.Helper()
	raw, _ := view["groups"].([]any)
	ids := make([]string, 0, len(raw))
	byId := map[string]map[string]any{}
	for _, item := range raw {
		group := item.(map[string]any)
		id, _ := group["id"].(string)
		ids = append(ids, id)
		byId[id] = group
	}
	return ids, byId
}

func viewById(t *testing.T, st *state.State, viewId string) map[string]any {
	t.Helper()
	for _, view := range viewsOf(t, dataviewOf(t, st, "dataview")) {
		if view["id"] == viewId {
			return view
		}
	}
	t.Fatalf("view %q not found", viewId)
	return nil
}

func TestV2ViewGroupsAreWritable(t *testing.T) {
	ctx := context.Background()

	t.Run("groups names the columns; the rest follow in option order", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Watched","Suggested"]}}`), "", false, false)

		// then: the no-value column keeps its place in front, the named
		// columns come next, and the options left out follow in option order
		require.NoError(t, err)
		ids, _ := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
		assert.Equal(t, []string{"empty", "opt-watched", "opt-suggested", "opt-upcoming", "opt-dropped"}, ids)
	})

	t.Run("null places the no-value column and the object form hides and colours", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Suggested",null,{"name":"Watched","hidden":true,"background_color":"red"}]}}`), "", false, false)

		// then
		require.NoError(t, err)
		ids, byId := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
		assert.Equal(t, []string{"opt-suggested", "empty", "opt-watched", "opt-upcoming", "opt-dropped"}, ids)
		assert.Equal(t, true, byId["opt-watched"]["hidden"])
		assert.Equal(t, "red", byId["opt-watched"]["background_color"])
		_, hidden := byId["opt-suggested"]["hidden"]
		assert.False(t, hidden, "a name alone hides nothing")
	})

	t.Run("insert_view takes a board, its group_by and its columns in one set", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		// when: group_by sorts before groups, type after — the resolution
		// must see the view as the whole set leaves it
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage","groups":["Upcoming","Suggested","Watched"]}}`), "", false, false)

		// then
		require.NoError(t, err)
		views := viewsOf(t, dataviewOf(t, *captured, "dataview"))
		require.Len(t, views, 4)
		ids, _ := groupIdsOf(t, views[3])
		assert.Equal(t, []string{"empty", "opt-upcoming", "opt-suggested", "opt-watched", "opt-dropped"}, ids)
		assert.Empty(t, result.Warnings)
	})

	t.Run("an option id is accepted where a name is", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["opt-upcoming",{"id":"opt-watched"}]}}`), "", false, false)

		require.NoError(t, err)
		ids, _ := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
		assert.Equal(t, []string{"empty", "opt-upcoming", "opt-watched", "opt-suggested", "opt-dropped"}, ids)
	})

	t.Run("a copied id whose option is gone is left out with a warning", func(t *testing.T) {
		// given: the object document spells the stored order by id, and a
		// deleted option's id stays in it
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		// when
		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":[{"id":"opt-gone","hidden":true},{"id":"opt-watched"},{"id":"empty"}]}}`), "", false, false)

		// then
		require.NoError(t, err)
		ids, _ := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
		assert.Equal(t, []string{"opt-watched", "empty", "opt-suggested", "opt-upcoming", "opt-dropped"}, ids)
		require.Len(t, result.Warnings, 1)
		assert.Equal(t, "ops[0].set.groups[0]", result.Warnings[0].Path)
	})

	t.Run("a name the property does not have is refused with its options", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.expectMutate(editRead(t, boardDoc))

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Suggested","Wathced"]}}`), "", false, false)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].set.groups[1]", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `"Wathced" is not an option of "stage"`)
		assert.Contains(t, apiErr.Issues[0].Hint, "did you mean Watched")
		assert.Contains(t, apiErr.Issues[0].Hint, `"Suggested", "Upcoming", "Watched", "Dropped"`,
			"the options are listed in option order")
	})

	t.Run("a column named twice is refused", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.expectMutate(editRead(t, boardDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Suggested",null,"",{"id":"opt-suggested"}]}}`), "", false, false)

		apiErr := v2Err(t, err)
		paths := make([]string, 0, len(apiErr.Issues))
		for _, issue := range apiErr.Issues {
			paths = append(paths, issue.Path)
		}
		assert.Equal(t, []string{"ops[0].set.groups[2]", "ops[0].set.groups[3]"}, paths)
	})

	t.Run("a board grouped by a multi_select is told only select is supported", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.addTagProperty(t)
		fx.expectMutate(editRead(t, boardDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"group_by":"tags","groups":["Urgent"]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].set.groups", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "select property")
		assert.Contains(t, apiErr.Issues[0].Message, "multi_select")
	})

	t.Run("groups on a view that groups by nothing names group_by", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.expectMutate(editRead(t, boardDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewAll1","set":{"groups":["Watched"]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, "group_by")
		assert.Contains(t, apiErr.Issues[0].Hint, `"group_by":"status"`)
	})

	t.Run("a malformed entry is refused by its index", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.expectMutate(editRead(t, boardDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Watched",{"name":"Upcoming","background_color":"mauve"},7]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 2)
		assert.Equal(t, "ops[0].set.groups[1]", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "background_color takes one of")
		assert.Equal(t, "ops[0].set.groups[2]", apiErr.Issues[1].Path)
	})

	t.Run("groups on a table is stored and warned about", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewAll1","set":{"group_by":"stage","groups":["Watched"]}}`), "", false, false)

		require.NoError(t, err)
		ids, _ := groupIdsOf(t, viewById(t, *captured, "viewAll1"))
		assert.Equal(t, []string{"empty", "opt-watched", "opt-suggested", "opt-upcoming", "opt-dropped"}, ids)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, "kanban")
	})

	t.Run("null clears the stored order", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard3","set":{"groups":null}}`), "", false, false)

		require.NoError(t, err)
		_, has := viewById(t, *captured, "viewBoard3")["groups"]
		assert.False(t, has, "an authored null is a clear, not an invitation to the default order")
	})

	t.Run("a dry run reaches the real run's verdict", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(editRead(t, boardDoc), nil)

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Watched","Suggested"]}}`), "", true, false)

		require.NoError(t, err)
		assert.True(t, result.DryRun)
	})
}

// TestV2ViewGroupsNoWrittenDefault: a view op writes no column order the
// caller did not author. A select board without one shows the kanban core's
// order — the no-value column, then option order — which keeps tracking the
// options, where a written default would freeze them.
func TestV2ViewGroupsNoWrittenDefault(t *testing.T) {
	ctx := context.Background()

	t.Run("a new select board stores no order and shows option order", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage"}}`), "", false, false)

		// then
		require.NoError(t, err)
		views := viewsOf(t, dataviewOf(t, *captured, "dataview"))
		_, has := views[3]["groups"]
		assert.False(t, has)
		assert.Equal(t, []string{"empty", "opt-suggested", "opt-upcoming", "opt-watched", "opt-dropped"},
			fx.boardColumns(t, "stage"), "by orderId, the option without one last")
	})

	t.Run("an edit of a board with no stored order stores none", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","columns":{"stage":{"hidden":true}}}`), "", false, false)

		require.NoError(t, err)
		_, has := viewById(t, *captured, "viewBoard2")["groups"]
		assert.False(t, has)
	})

	t.Run("a stored order is kept, and a table gets none", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard3","set":{"name":"Renamed"}}`,
				`{"op":"update_view","view":"viewAll1","set":{"group_by":"stage"}}`), "", false, false)

		require.NoError(t, err)
		ids, byId := groupIdsOf(t, viewById(t, *captured, "viewBoard3"))
		assert.Equal(t, []string{"opt-watched", "empty", "opt-suggested"}, ids, "the app's stored order is the user's")
		assert.Equal(t, true, byId["opt-watched"]["hidden"])
		_, has := viewById(t, *captured, "viewAll1")["groups"]
		assert.False(t, has)
	})

	t.Run("changing group_by drops the old property's column order", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.addSelectProperty(t) // severity, one option "High"
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard3","set":{"group_by":"severity"}}`), "", false, false)

		require.NoError(t, err)
		_, has := viewById(t, *captured, "viewBoard3")["groups"]
		assert.False(t, has, "stage's column ids order no column of severity")
	})
}

// TestV2ViewGroupsLeaveOtherBoardsAlone: an op authors one view; every other
// view's stored column order must come out of the re-import exactly as it
// went in — indexes included, which the JSON round-trip would renumber.
func TestV2ViewGroupsLeaveOtherBoardsAlone(t *testing.T) {
	// given: the stored board's indexes are sparse, as the app leaves them
	fx := newV2Fixture(t)
	fx.addSelectWithOptions(t, "stage")
	read := editRead(t, boardDoc)
	var liveOrder *model.BlockContentDataviewGroupOrder
	for _, block := range read.Snapshot.Blocks {
		if dv := block.GetDataview(); dv != nil {
			for _, order := range dv.GroupOrders {
				if order.ViewId == "viewBoard3" {
					for i, group := range order.ViewGroups {
						group.Index = int32(i * 10)
					}
					liveOrder = order
				}
			}
		}
	}
	require.NotNil(t, liveOrder)
	want := cloneGroupOrder(liveOrder)
	captured := fx.expectMutate(read, "headB")

	// when: one op on each of the other two views
	_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
		patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Watched"]}}`,
			`{"op":"move_view","view":"viewAll1","position":"last"}`), "", false, false)

	// then
	require.NoError(t, err)
	dv := (*captured).Pick("dataview").Model().GetDataview()
	var got *model.BlockContentDataviewGroupOrder
	for _, order := range dv.GroupOrders {
		if order.ViewId == "viewBoard3" {
			got = order
		}
	}
	require.NotNil(t, got)
	assert.Equal(t, want, got)
	ids, _ := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
	assert.Equal(t, []string{"empty", "opt-watched", "opt-suggested", "opt-upcoming", "opt-dropped"}, ids,
		"the authored board's order survives the restore")
}

// TestV2ViewGroupsReadInNames: the views read serves a select board's column
// order as the names update_view takes, so what was read can be sent back.
func TestV2ViewGroupsReadInNames(t *testing.T) {
	// given: a stored order with a hidden column, a coloured no-value column,
	// a column whose option was deleted, and twins sharing a name
	fx := newV2Fixture(t)
	fx.addSelectWithOptions(t, "stage",
		testOption{"opt-watched", "Watched", "c"},
		testOption{"opt-suggested", "Suggested", "a"},
		testOption{"opt-upcoming", "Upcoming", "b"},
		testOption{"opt-upcoming-twin", "Upcoming", "d"},
	)
	dv := &model.BlockContentDataview{
		RelationLinks: []*model.RelationLink{{Key: "name", Format: model.RelationFormat_shorttext}, {Key: "stage", Format: model.RelationFormat_status}},
		Views: []*model.BlockContentDataviewView{{
			Id: "viewBoard1", Name: "Board", Type: model.BlockContentDataviewView_Kanban, GroupRelationKey: "stage",
			Relations: []*model.BlockContentDataviewRelation{{Key: "name", IsVisible: true}},
		}},
		GroupOrders: []*model.BlockContentDataviewGroupOrder{{ViewId: "viewBoard1", ViewGroups: []*model.BlockContentDataviewViewGroup{
			{GroupId: "opt-watched", Index: 0, Hidden: true},
			{GroupId: "empty", Index: 1, BackgroundColor: "grey"},
			{GroupId: "opt-gone", Index: 2},
			{GroupId: "opt-upcoming", Index: 3},
			{GroupId: "opt-upcoming-twin", Index: 4, Hidden: true},
			{GroupId: "opt-suggested", Index: 5},
		}}},
	}
	fx.expectListRead("query1", queryRead(dv))

	// when
	views, _, _, err := fx.GetQueryViews(context.Background(), testSpaceId, "query1", 0, 25)

	// then
	require.NoError(t, err)
	require.Len(t, views, 1)
	var view struct {
		Groups json.RawMessage `json:"groups"`
	}
	require.NoError(t, json.Unmarshal(views[0], &view))
	// the twins' shared name addresses neither, so each is served by id
	assert.JSONEq(t, `[{"name":"Watched","hidden":true},{"name":null,"background_color":"grey"},`+
		`{"id":"opt-upcoming"},{"id":"opt-upcoming-twin","hidden":true},"Suggested"]`, string(view.Groups))

	t.Run("and what was read is accepted back", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage",
			testOption{"opt-watched", "Watched", "c"},
			testOption{"opt-suggested", "Suggested", "a"},
			testOption{"opt-upcoming", "Upcoming", "b"},
			testOption{"opt-upcoming-twin", "Upcoming", "d"},
		)
		captured := fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":`+string(view.Groups)+`}}`), "", false, false)

		require.NoError(t, err)
		ids, byId := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
		assert.Equal(t, []string{"opt-watched", "empty", "opt-upcoming", "opt-upcoming-twin", "opt-suggested"}, ids)
		assert.Equal(t, true, byId["opt-watched"]["hidden"])
		assert.Equal(t, "grey", byId["empty"]["background_color"])
		assert.Equal(t, true, byId["opt-upcoming-twin"]["hidden"], "each twin keeps its own setting")
		assert.NotContains(t, byId["opt-upcoming"], "hidden")
	})
}

// TestV2ViewGroupsResolveIdsExactly: an explicit id is an id, never a name,
// and a name two options share is refused with their ids.
func TestV2ViewGroupsResolveIdsExactly(t *testing.T) {
	newBoard := func(t *testing.T) (*v2Fixture, **state.State) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage",
			testOption{"opt-empty", "empty", "a"},
			testOption{"opt-done", "Done", "b"},
			testOption{"opt-done-twin", "Done", "c"},
		)
		return fx, fx.expectMutate(editRead(t, boardDoc), "headB")
	}

	t.Run(`{"id":"empty"} is the no-value column, beside an option named "empty"`, func(t *testing.T) {
		fx, captured := newBoard(t)

		_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":[{"id":"empty","hidden":true},"empty"]}}`), "", false, false)

		require.NoError(t, err)
		ids, byId := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
		assert.Equal(t, []string{"empty", "opt-empty", "opt-done", "opt-done-twin"}, ids)
		assert.Equal(t, true, byId["empty"]["hidden"])
		assert.NotContains(t, byId["opt-empty"], "hidden", "the option named empty stays visible")
	})

	t.Run(`{"name":"empty"} names an option, never the no-value column`, func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage", testOption{"opt-done", "Done", "b"})
		fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":[{"name":"empty","hidden":true}]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, `"empty" is not an option of "stage"`)
	})

	t.Run("a name two options share is refused with their ids", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage",
			testOption{"opt-done", "Done", "b"},
			testOption{"opt-done-twin", "Done", "c"},
		)
		fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":[{"name":"Done","hidden":true}]}}`), "", false, false)

		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, `"Done" names 2 options of "stage": opt-done, opt-done-twin`)
		assert.Contains(t, apiErr.Issues[0].Hint, `{"id": "<one of those ids>"}`)
	})

	t.Run("the id form still addresses one of them", func(t *testing.T) {
		fx, captured := newBoard(t)

		_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":[{"id":"opt-done-twin","hidden":true}]}}`), "", false, false)

		require.NoError(t, err)
		_, byId := groupIdsOf(t, viewById(t, *captured, "viewBoard2"))
		assert.Equal(t, true, byId["opt-done-twin"]["hidden"])
		assert.NotContains(t, byId["opt-done"], "hidden")
	})
}

// TestV2ViewGroupsSchema pins the served field to the implementation.
func TestV2ViewGroupsSchema(t *testing.T) {
	fx := newV2Fixture(t)
	setProps := func(t *testing.T, op string) map[string]any {
		t.Helper()
		entry, err := fx.SchemaOp(op)
		require.NoError(t, err)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(entry.Schema, &schema))
		set := schema["properties"].(map[string]any)["set"].(map[string]any)
		require.EqualValues(t, len(set["properties"].(map[string]any)), set["maxProperties"],
			"maxProperties counts every member of the set channel")
		return set["properties"].(map[string]any)
	}

	for _, op := range []string{"update_view", "insert_view"} {
		t.Run(op+" takes groups", func(t *testing.T) {
			groups, ok := setProps(t, op)["groups"].(map[string]any)
			require.True(t, ok)
			assert.EqualValues(t, maxV2ViewGroups, groups["maxItems"])
			item := groups["items"].(map[string]any)
			color := item["properties"].(map[string]any)["background_color"].(map[string]any)
			var enum []string
			for _, v := range color["enum"].([]any) {
				enum = append(enum, v.(string))
			}
			assert.ElementsMatch(t, v2ViewGroupColors, enum)
			assert.Equal(t, "groups", v2ViewFieldKinds["groups"])
		})
	}

	t.Run("the insert_view example orders a board", func(t *testing.T) {
		entry, err := fx.SchemaOp("insert_view")
		require.NoError(t, err)
		assert.Contains(t, string(entry.Example), `"groups":[`)
	})

	t.Run("a query's created views do not advertise it", func(t *testing.T) {
		entry, err := fx.SchemaKind("query")
		require.NoError(t, err)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(entry.Schema, &schema))
		views := schema["properties"].(map[string]any)["views"].(map[string]any)
		props := views["items"].(map[string]any)["properties"].(map[string]any)
		_, has := props["groups"]
		assert.False(t, has, "a created view's JSON is imported as it is: names would land where ids belong")
		_, hasGroupBy := props["group_by"]
		assert.True(t, hasGroupBy)
	})
}

// TestV2ViewGroupsFilmClub is the eval's request end to end, on the type
// channel: one batch declares a status in life-cycle order WITHOUT
// create_missing_options and puts a board on it. The board's columns read in
// the order the status was declared — from the kanban core when the batch
// names no order, from the stored order when it does.
func TestV2ViewGroupsFilmClub(t *testing.T) {
	for _, tc := range []struct {
		name   string
		set    string
		stored bool
		want   []string
	}{
		{"the default order is the declared order", `{"type":"kanban","group_by":"stage"}`, false,
			[]string{"empty", "opt-suggested", "opt-upcoming", "opt-watched"}},
		{"an authored order wins", `{"type":"kanban","group_by":"stage","groups":["Watched",null,"Suggested"]}`, true,
			[]string{"opt-watched", "empty", "opt-suggested", "opt-upcoming"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newTypeOpsFixture(t)
			fx.mintIntoStore(t)
			fx.captureTypeDetails()
			read := typeReadWithViews(viewWithColumns("v-a", "All", "name", "location", "sun_needs", "water_needs"))
			fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, typeOpsTypeId).Return(read, nil).Maybe()
			var committed []*state.State
			fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, typeOpsTypeId, mock.Anything, mock.Anything).
				RunAndReturn(func(ctx context.Context, spaceId, objectId string, needs apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
					st, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: read.Snapshot})
					if err != nil {
						return nil, err
					}
					if err := apply(apicore.ObjectEdit{SbType: read.SbType, Heads: read.Heads, State: st}); err != nil {
						return nil, err
					}
					committed = append(committed, st)
					return []string{"headY"}, nil
				}).Maybe()

			// when: consent withheld — the vocabulary belongs to the property
			// this batch creates
			result, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", opsBody(
				`{"op":"add_property","property":"Stage","format":"select","section":"featured",`+
					`"options":[{"name":"Suggested"},{"name":"Upcoming"},{"name":"Watched"}]}`,
				`{"op":"insert_view","name":"Pipeline","set":`+tc.set+`}`), false, false)

			// then
			require.NoError(t, err)
			require.Len(t, result.CreatedViews, 1)
			var pipeline *model.BlockContentDataviewView
			var board *model.BlockContentDataviewGroupOrder
			for _, st := range committed {
				dv := st.Pick(state.DataviewBlockID).Model().GetDataview()
				for _, view := range dv.Views {
					if view.Name != "Pipeline" {
						continue
					}
					pipeline = view
					for _, order := range dv.GroupOrders {
						if order.ViewId == view.Id {
							board = order
						}
					}
				}
			}
			require.NotNil(t, pipeline)
			if !tc.stored {
				assert.Nil(t, board, "no order the batch did not author is stored")
				assert.Equal(t, tc.want, fx.boardColumns(t, pipeline.GroupRelationKey))
				return
			}
			require.NotNil(t, board, "the board carries the authored column order")
			ids := make([]string, 0, len(board.ViewGroups))
			for i, group := range board.ViewGroups {
				assert.EqualValues(t, i, group.Index)
				ids = append(ids, group.GroupId)
			}
			assert.Equal(t, tc.want, ids)
		})
	}
}

// TestV2ViewGroupsCreateQueryBoard: a board made with create_query's views —
// a path the view ops never see — shows its columns in option order too,
// because the order comes from the kanban core, not from anything the create
// writes.
func TestV2ViewGroupsCreateQueryBoard(t *testing.T) {
	// given: chore recommends severity, declared Low, Medium, High
	fx := newV2Fixture(t)
	fx.addSelectProperty(t)
	fx.addTaskType(t)
	severity := func(id, name, orderId string) objectstore.TestObject {
		return objectstore.TestObject{
			bundle.RelationKeyId:             domain.String(id),
			bundle.RelationKeyRelationKey:    domain.String("severity"),
			bundle.RelationKeyName:           domain.String(name),
			bundle.RelationKeyOrderId:        domain.String(orderId),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
		}
	}
	fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
		{
			bundle.RelationKeyId:             domain.String("rel-severity"),
			bundle.RelationKeyUniqueKey:      domain.String("rel-severity"),
			bundle.RelationKeyRelationKey:    domain.String("severity"),
			bundle.RelationKeyName:           domain.String("Severity"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		},
		severity("opt-high", "High", "c"),
		severity("opt-low", "Low", "a"),
		severity("opt-medium", "Medium", "b"),
	})
	captured := fx.expectCreate("newSet")
	fx.expectEtagRead("newSet")

	// when
	_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
		Name: "Chores", Type: "chore",
		Views: json.RawMessage(`[{"name":"Board","type":"kanban","group_by":"severity"}]`),
	}, false, false)

	// then: a board, no stored order, and the core shows option order — not
	// the name order (High, Low, Medium) nor the store's
	require.NoError(t, err)
	dv := (*captured).Blocks[1].GetDataview()
	require.NotNil(t, dv)
	require.Len(t, dv.Views, 1)
	assert.Equal(t, model.BlockContentDataviewView_Kanban, dv.Views[0].Type)
	assert.Equal(t, "severity", dv.Views[0].GroupRelationKey)
	assert.Empty(t, dv.GroupOrders)
	assert.Equal(t, []string{"empty", "opt-low", "opt-medium", "opt-high"}, fx.boardColumns(t, "severity"))
}

// TestV2ViewGroupsUnknownNameHintIsCapped: a misspelled column on a property
// with many options lists a capped selection of them, not every one.
func TestV2ViewGroupsUnknownNameHintIsCapped(t *testing.T) {
	fx := newV2Fixture(t)
	options := make([]testOption, 0, 40)
	for i := range 40 {
		options = append(options, testOption{fmt.Sprintf("opt-%02d", i), fmt.Sprintf("Stage %02d", i), fmt.Sprintf("o%02d", i)})
	}
	fx.addSelectWithOptions(t, "stage", options...)
	fx.expectMutate(editRead(t, boardDoc), "headB")

	_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
		patchBody(`{"op":"update_view","view":"viewBoard2","set":{"groups":["Nothing like it"]}}`), "", false, false)

	apiErr := v2Err(t, err)
	require.NotEmpty(t, apiErr.Issues)
	hint := apiErr.Issues[0].Hint
	assert.Contains(t, hint, `"Stage 00"`)
	assert.Contains(t, hint, "(40 total)")
	assert.NotContains(t, hint, `"Stage 39"`)
	assert.NotContains(t, apiErr.Issues[0].Message+hint, "—")
}

// TestV2ViewGroupsClearingSyncs: clearing a board's stored column order
// (groups:null, or a new group_by) reaches another device. The change the
// commit records is replayed on a copy of the board as it was, and that copy
// must lose the old order too.
func TestV2ViewGroupsClearingSyncs(t *testing.T) {
	for name, set := range map[string]string{
		"groups null":      `{"groups":null}`,
		"a new group_by":   `{"group_by":"status"}`,
		"Watched shown":    `{"groups":[{"name":"Watched","hidden":false}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			// given: viewBoard3 stores an order with Watched hidden
			fx := newV2Fixture(t)
			fx.addSelectWithOptions(t, "stage")
			fx.addSelectWithOptions(t, "status", testOption{"opt-open", "Open", "a"})
			read := editRead(t, boardDoc)
			var child *state.State
			fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
			fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "obj1", mock.Anything, mock.Anything).
				RunAndReturn(func(ctx context.Context, spaceId, objectId string, needs apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
					doc, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: read.Snapshot})
					if err != nil {
						return nil, err
					}
					child = doc.NewState()
					if err := apply(apicore.ObjectEdit{SbType: read.SbType, Heads: read.Heads, State: child}); err != nil {
						return nil, err
					}
					_, _, err = state.ApplyState(spaceId, child, false)
					return []string{"headB"}, err
				})

			// when
			_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
				patchBody(`{"op":"update_view","view":"viewBoard3","set":`+set+`}`), "", false, false)
			require.NoError(t, err)

			// then: another device at the prior board replays the change
			replica, err := state.NewDocFromSnapshot("obj1", &pb.ChangeSnapshot{Data: read.Snapshot})
			require.NoError(t, err)
			require.NoError(t, replica.ApplyChange(child.GetChanges()...))
			var replayed []string
			for _, order := range replica.Pick(state.DataviewBlockID).Model().GetDataview().GroupOrders {
				if order.ViewId != "viewBoard3" {
					continue
				}
				for _, group := range order.ViewGroups {
					if group.Hidden {
						replayed = append(replayed, group.GroupId)
					}
				}
			}
			assert.NotContains(t, replayed, "opt-watched", "the replayed board still hides Watched")
		})
	}
}
