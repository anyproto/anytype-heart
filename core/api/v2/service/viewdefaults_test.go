package v2service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// editRecipeCollectionDoc is a collection whose dataview lists what the app's
// collection default lists — name, type, the six bookkeeping columns, tag and
// description — plus one field of its members, the way the eval's recipe
// collection read back. Last opened date is spelled lastOpenedDate, as the
// format writes it.
const editRecipeCollectionDoc = `{"formatVersion":"2.0","id":"obj1","type":"collection","properties":{"name":"Recipes"},"blocks":[` +
	`{"id":"dataview","type":"dataview","is_collection":true,` +
	`"properties":[{"property":"name","format":"text"},{"property":"type","format":"objects"},` +
	`{"property":"createdDate","format":"date"},{"property":"creator","format":"objects"},` +
	`{"property":"lastModifiedDate","format":"date"},{"property":"lastModifiedBy","format":"objects"},` +
	`{"property":"lastOpenedDate","format":"date"},{"property":"backlinks","format":"objects"},` +
	`{"property":"tag","format":"multi_select"},{"property":"description","format":"text"},` +
	`{"property":"severity","format":"select"}],` +
	`"views":[{"id":"viewAll1","name":"All","columns":[{"property":"name"},{"property":"type"},` +
	`{"property":"createdDate","hidden":true},{"property":"lastOpenedDate"},{"property":"severity"}]}]}]}`

// editTypeViewsDoc is a type's own dataview: the bookkeeping columns, a
// property the type lists (severity) and one it does not (tag).
const editTypeViewsDoc = `{"formatVersion":"2.0","kind":"object_type","id":"obj1","type_settings":{"api_key":"bug"},"properties":{"name":"Bug"},"blocks":[` +
	`{"id":"dataview","type":"dataview",` +
	`"properties":[{"property":"name","format":"text"},{"property":"createdDate","format":"date"},` +
	`{"property":"lastOpenedDate","format":"date"},{"property":"backlinks","format":"objects"},` +
	`{"property":"severity","format":"select"},{"property":"tag","format":"multi_select"}],` +
	`"views":[{"id":"viewAll1","name":"All","columns":[{"property":"name"},{"property":"severity"}]}]}]}`

// shownColumns splits a view's columns into the shown and hidden property
// spellings, in order.
func shownColumns(t *testing.T, view map[string]any) (shown, hidden []string) {
	t.Helper()
	for _, col := range columnsOf(t, view) {
		key, _ := col["property"].(string)
		if h, _ := col["hidden"].(bool); h {
			hidden = append(hidden, key)
			continue
		}
		shown = append(shown, key)
	}
	return shown, hidden
}

// installRelations registers bundled relations as installed in the test
// space, the way list_properties showed them in the eval's spaces.
func (fx *v2Fixture) installRelations(t *testing.T, keys ...string) {
	for _, key := range keys {
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:          domain.String("rel-" + key),
			bundle.RelationKeyRelationKey: domain.String(key),
			bundle.RelationKeyName:        domain.String(key),
		})
	}
}

// TestBareInsertViewShowsTheObjectsOwnFields: insert_view without copy_from
// starts from the name and the object's own fields, with the app's
// bookkeeping columns (Creation date, Created by, Last modified date and by,
// Last opened date, Backlinks) hidden rather than on every card.
func TestBareInsertViewShowsTheObjectsOwnFields(t *testing.T) {
	ctx := CtxWithFullIds(context.Background())

	t.Run("a collection shows the name and its members' fields", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		captured := fx.expectMutate(editRead(t, editRecipeCollectionDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Board","set":{"type":"kanban","group_by":"severity"}}`), "", false, true)

		require.NoError(t, err)
		views := viewsOf(t, dataviewOf(t, *captured, "dataview"))
		require.Len(t, views, 2)
		shown, hidden := shownColumns(t, views[1])
		assert.Equal(t, []string{"name", "severity"}, shown)
		assert.ElementsMatch(t, []string{"type", "created_date", "creator", "last_modified_date", "last_modified_by",
			"lastOpenedDate", "backlinks", "tag", "description"}, hidden,
			"bookkeeping and collection filler columns are listed, hidden")
	})

	t.Run("a type's dataview shows the name and the type's property definitions", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		read := editRead(t, editTypeViewsDoc)
		require.Equal(t, model.SmartBlockType_STType, read.SbType)
		captured := fx.expectMutateState(read, func(st *state.State) {
			st.SetDetail(bundle.RelationKeyRecommendedRelations, domain.StringList([]string{"rel-severity"}))
		}, "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Table"}`), "", false, true)

		require.NoError(t, err)
		views := viewsOf(t, dataviewOf(t, *captured, "dataview"))
		require.Len(t, views, 2)
		shown, hidden := shownColumns(t, views[1])
		assert.Equal(t, []string{"name", "severity"}, shown)
		assert.Equal(t, []string{"created_date", "lastOpenedDate", "backlinks", "tag"}, hidden,
			"a property the type does not list stays hidden too")
	})

	t.Run("a type whose fields cannot be read yet falls back to the dataview's own properties", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		captured := fx.expectMutateState(editRead(t, editTypeViewsDoc), func(st *state.State) {
			st.SetDetail(bundle.RelationKeyRecommendedRelations, domain.StringList([]string{"rel-severity", "rel-not-indexed-yet"}))
		}, "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Table"}`), "", false, true)

		require.NoError(t, err)
		shown, hidden := shownColumns(t, viewsOf(t, dataviewOf(t, *captured, "dataview"))[1])
		assert.Equal(t, []string{"name", "severity", "tag"}, shown, "no field is hidden for a lookup that missed")
		assert.Equal(t, []string{"created_date", "lastOpenedDate", "backlinks"}, hidden)
	})

	t.Run("a query shows its dataview's non-system properties", func(t *testing.T) {
		fx := newV2Fixture(t)
		doc := `{"formatVersion":"2.0","id":"obj1","type":"set","properties":{"name":"Bugs"},"query_source":{"types":["ot-bug"]},"blocks":[` +
			`{"id":"dataview","type":"dataview",` +
			`"properties":[{"property":"name","format":"text"},{"property":"severity","format":"select"},` +
			`{"property":"dueDate","format":"date"},{"property":"lastModifiedBy","format":"objects"}],` +
			`"views":[{"id":"viewAll1","name":"All","columns":[{"property":"name"}]}]}]}`
		captured := fx.expectMutate(editRead(t, doc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Recent"}`), "", false, true)

		require.NoError(t, err)
		shown, hidden := shownColumns(t, viewsOf(t, dataviewOf(t, *captured, "dataview"))[1])
		assert.Equal(t, []string{"name", "severity", "due_date"}, shown)
		assert.Equal(t, []string{"last_modified_by"}, hidden)
	})

	t.Run("the columns channel merges over the clean default", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		captured := fx.expectMutate(editRead(t, editRecipeCollectionDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Log","columns":{"created_date":{"hidden":false}}}`), "", false, true)

		require.NoError(t, err)
		shown, _ := shownColumns(t, viewsOf(t, dataviewOf(t, *captured, "dataview"))[1])
		assert.Equal(t, []string{"name", "created_date", "severity"}, shown)
	})

	t.Run("copy_from still copies the source's columns as they are", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		captured := fx.expectMutate(editRead(t, editRecipeCollectionDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_view","name":"Copy","copy_from":"viewAll1"}`), "", false, true)

		require.NoError(t, err)
		shown, hidden := shownColumns(t, viewsOf(t, dataviewOf(t, *captured, "dataview"))[1])
		assert.Equal(t, []string{"name", "type", "lastOpenedDate", "severity"}, shown)
		assert.Equal(t, []string{"created_date"}, hidden)
	})
}

// TestColumnPatchesAddressTheColumnShown: a column patch reaches the column
// a read shows, under every spelling of its property. Last opened date is
// written by the format under its stored key (lastOpenedDate), while the
// canonical spelling of the key is the slug (last_opened_date): matching by
// the slug missed the column, appended a hidden duplicate and left the shown
// one visible — accepted, and a no-op (9 calls in the eval).
func TestColumnPatchesAddressTheColumnShown(t *testing.T) {
	ctx := CtxWithFullIds(context.Background())

	for _, installed := range []bool{true, false} {
		for _, spelling := range []string{"lastOpenedDate", "last_opened_date"} {
			name := spelling + " hides the shown column"
			if !installed {
				name += " (relation not installed in the space)"
			}
			t.Run(name, func(t *testing.T) {
				fx := newV2Fixture(t)
				fx.addSelectProperty(t)
				if installed {
					fx.installRelations(t, "lastOpenedDate", "createdDate", "backlinks", "tag", "description")
				}
				captured := fx.expectMutate(editRead(t, editRecipeCollectionDoc), "headB")

				result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
					patchBody(`{"op":"update_view","columns":{"`+spelling+`":{"hidden":true}}}`), "", false, true)

				require.NoError(t, err)
				assert.Equal(t, v2model.DiffStats{BlocksChanged: 1}, result.DiffStats)
				dv := dataviewOf(t, *captured, "dataview")
				shown, hidden := shownColumns(t, viewsOf(t, dv)[0])
				assert.Equal(t, []string{"name", "type", "severity"}, shown)
				assert.Equal(t, []string{"created_date", "lastOpenedDate"}, hidden, "the existing column is hidden, no duplicate appended")
				props, _ := dv["properties"].([]any)
				assert.Len(t, props, 11, "the properties list does not grow a second entry")
			})
		}
	}

	t.Run("the slug addresses the property in sorts too, without a second properties entry", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.installRelations(t, "lastOpenedDate")
		captured := fx.expectMutate(editRead(t, editRecipeCollectionDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","set":{"sorts":[{"property":"last_opened_date","direction":"desc"}]}}`), "", false, true)

		require.NoError(t, err)
		dv := dataviewOf(t, *captured, "dataview")
		props, _ := dv["properties"].([]any)
		assert.Len(t, props, 11)
	})

	t.Run("a column key that is neither in the dataview nor resolvable is refused with the column it resembles", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.expectMutate(editRead(t, editRecipeCollectionDoc))

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","columns":{"lastOpendDate":{"hidden":true}}}`), "", false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "ops[0].columns.lastOpendDate", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `did you mean "lastOpenedDate"?`)
		assert.Contains(t, apiErr.Issues[0].Hint, "this dataview's columns: ")
	})

	t.Run("a commit that records no change reports no change", func(t *testing.T) {
		// the editor normalizes the write back to what was there: the heads
		// do not move, so the receipt must not say blocks_changed
		fx := newV2Fixture(t)
		read := editRead(t, editSetDoc)
		fx.expectMutate(read, read.Heads...)

		result, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","columns":{"severity":{"hidden":false}}}`), "", false, true)

		require.NoError(t, err)
		assert.Equal(t, v2model.DiffStats{}, result.DiffStats)
		assert.Equal(t, ComputeEtag(read.Heads), result.Etag)
	})
}

// TestCreateQueryViewsWithoutColumns: a create_query view that names no
// columns follows the insert_view rule — the name and the queried type's own
// fields shown, the bookkeeping columns it references hidden; a view with
// columns keeps them.
func TestCreateQueryViewsWithoutColumns(t *testing.T) {
	setup := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t) // type "chore" featuring "severity"
		return fx
	}
	columns := func(t *testing.T, view *model.BlockContentDataviewView) (shown, hidden []string) {
		t.Helper()
		for _, rel := range view.Relations {
			if rel.IsVisible {
				shown = append(shown, rel.Key)
			} else {
				hidden = append(hidden, rel.Key)
			}
		}
		return shown, hidden
	}

	t.Run("the default view shows the name and the type's fields", func(t *testing.T) {
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")

		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:  "Recent chores",
			Type:  "chore",
			Sorts: json.RawMessage(`[{"property":"created_date","direction":"desc"}]`),
		}, false, true)

		require.NoError(t, err)
		dv := (*captured).Blocks[1].GetDataview()
		require.Len(t, dv.Views, 1)
		shown, hidden := columns(t, dv.Views[0])
		assert.Equal(t, []string{"name", "severity"}, shown)
		assert.Equal(t, []string{"createdDate"}, hidden, "a referenced bookkeeping key is listed, hidden")
		var linked []string
		for _, link := range dv.RelationLinks {
			linked = append(linked, link.Key)
		}
		assert.Equal(t, []string{"name", "severity", "createdDate"}, linked, "the type's fields join the properties list")
	})

	t.Run("an explicit view without columns gets the same; one with columns keeps them", func(t *testing.T) {
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")

		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "Chores",
			Type: "chore",
			Views: json.RawMessage(`[{"name":"Board","type":"kanban","group_by":"severity","filters":[{"property":"severity","condition":"not_empty"}]},` +
				`{"name":"Table","columns":[{"property":"name"}],"filters":[{"property":"severity","condition":"not_empty"}]}]`),
		}, false, true)

		require.NoError(t, err)
		dv := (*captured).Blocks[1].GetDataview()
		require.Len(t, dv.Views, 2)
		shown, hidden := columns(t, dv.Views[0])
		assert.Equal(t, []string{"name", "severity"}, shown)
		assert.Empty(t, hidden)
		shown, _ = columns(t, dv.Views[1])
		assert.Equal(t, []string{"name"}, shown, "explicit columns are kept as sent")
		require.Len(t, dv.Views[1].Relations, 1)
	})
}
