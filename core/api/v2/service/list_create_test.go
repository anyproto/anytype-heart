package v2service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

func TestV2CreateQuery(t *testing.T) {
	setup := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t) // type "chore" recommending "severity"
		return fx
	}

	t.Run("query lands with a fully-formed dataview block in one change set", func(t *testing.T) {
		// given
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")

		// when
		result, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:    "Open chores",
			Type:    "chore",
			Filters: json.RawMessage(`[{"property":"severity","condition":"in","value":["High"]}]`),
			Sorts:   json.RawMessage(`[{"property":"severity","direction":"desc"}]`),
		}, false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newSet", result.Id)
		assert.Equal(t, "query", result.Type,
			"the receipt answers in the api vocabulary, where this type is `query` — the same word the route says")
		snapshot := *captured
		require.NotNil(t, snapshot)
		assert.Equal(t, []string{"ot-set"}, snapshot.ObjectTypes,
			"and the STORE is untouched: below the API it is still keyed `set`")
		assert.Equal(t, []string{"type-chore"}, pbtypes.GetStringList(snapshot.Details, bundle.RelationKeySetOf.String()))

		require.Len(t, snapshot.Blocks, 2, "root + dataview")
		dvBlock := snapshot.Blocks[1]
		assert.Equal(t, "dataview", dvBlock.Id, "the editor finds its dataview under the template block id")
		dv := dvBlock.GetDataview()
		require.NotNil(t, dv)
		require.Len(t, dv.Views, 1)
		view := dv.Views[0]
		assert.Equal(t, "All", view.Name)
		require.Len(t, view.Filters, 1)
		assert.Equal(t, "severity", view.Filters[0].RelationKey)
		// option NAME resolved to the existing option id (SPEC §3/§6.2)
		assert.Equal(t, []string{"opt-high"}, pbtypes.GetStringListValue(view.Filters[0].Value))
		require.Len(t, view.Sorts, 1)
		assert.Equal(t, "severity", view.Sorts[0].RelationKey)
		assert.Equal(t, model.BlockContentDataviewSort_Desc, view.Sorts[0].Type)
	})

	t.Run("a gallery view's cover may be each object's own cover, which names no property", func(t *testing.T) {
		// given: `pageCover` is what the clients store for "the object's cover"
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")
		want := "pageCover"

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:  "Chore cards",
			Type:  "chore",
			Views: json.RawMessage(`[{"name":"Cards","type":"gallery","cover_property":"pageCover"}]`),
		}, false, true)

		// then
		require.NoError(t, err)
		require.NotNil(t, *captured)
		dv := (*captured).Blocks[1].GetDataview()
		require.NotNil(t, dv)
		require.Len(t, dv.Views, 1)
		assert.Equal(t, want, dv.Views[0].CoverRelationKey)
		for _, link := range dv.RelationLinks {
			assert.NotEqual(t, want, link.Key, "the sentinel is not a column")
		}
	})

	t.Run("the cover sentinel stays itself beside a property served as page_cover", func(t *testing.T) {
		// given: a property of the space's own that the sentinel folds onto
		fx := setup(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-pagecover"),
			bundle.RelationKeyRelationKey:    domain.String("6a8f2c1d9e4b7a3f5c2d8e44"),
			bundle.RelationKeyApiObjectKey:   domain.String("page_cover"),
			bundle.RelationKeyName:           domain.String("Page cover"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_file)),
		})
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")
		want := "pageCover"

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:  "Chore cards",
			Type:  "chore",
			Views: json.RawMessage(`[{"name":"Cards","type":"gallery","cover_property":"pageCover"}]`),
		}, false, true)

		// then
		require.NoError(t, err)
		require.NotNil(t, *captured)
		dv := (*captured).Blocks[1].GetDataview()
		require.NotNil(t, dv)
		require.Len(t, dv.Views, 1)
		assert.Equal(t, want, dv.Views[0].CoverRelationKey)
	})

	t.Run("a view's cover that names a property the type lacks is still refused", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:  "Chore cards",
			Type:  "chore",
			Views: json.RawMessage(`[{"name":"Cards","type":"gallery","cover_property":"nonesuch"}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/views/0/cover_property", apiErr.Issues[0].Path)
	})

	t.Run("a gallery's cover and a calendar's end may name a live property the type does not list", func(t *testing.T) {
		// given: two properties of the space's own that type "chore" does not list
		fx := setup(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-artwork"),
			bundle.RelationKeyRelationKey:    domain.String("artwork"),
			bundle.RelationKeyName:           domain.String("Artwork"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_file)),
		})
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-finish"),
			bundle.RelationKeyRelationKey:    domain.String("finish"),
			bundle.RelationKeyName:           domain.String("Finish"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_date)),
		})
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")
		wantCover := []string{"artwork", ""}
		wantEnd := []string{"", "finish"}

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "Chore cards",
			Type: "chore",
			Views: json.RawMessage(`[{"name":"Cards","type":"gallery","cover_property":"artwork"},` +
				`{"name":"Plan","type":"calendar","end_property":"finish"}]`),
		}, false, true)

		// then
		require.NoError(t, err)
		require.NotNil(t, *captured)
		dv := (*captured).Blocks[1].GetDataview()
		require.NotNil(t, dv)
		var gotCover, gotEnd []string
		for _, view := range dv.Views {
			gotCover = append(gotCover, view.CoverRelationKey)
			gotEnd = append(gotEnd, view.EndRelationKey)
		}
		assert.Equal(t, wantCover, gotCover)
		assert.Equal(t, wantEnd, gotEnd)
	})

	t.Run("a view's cover naming a built-in property the space does not have is refused", func(t *testing.T) {
		// given: the built-in Picture is not in the space
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:  "Chore cards",
			Type:  "chore",
			Views: json.RawMessage(`[{"name":"Cards","type":"gallery","cover_property":"picture"}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/views/0/cover_property", apiErr.Issues[0].Path)
	})

	t.Run("filter naming a property the type lacks lists the actual keys (R9)", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:    "Broken",
			Type:    "chore",
			Filters: json.RawMessage(`[{"property":"sevirity","condition":"equal","value":true}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/filters/0/property", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "severity", "the error lists the type's actual keys")
		assert.Contains(t, apiErr.Issues[0].Hint, "severity", "did-you-mean suggests the close key")
	})

	t.Run("unknown type key gets a did-you-mean 400", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId,
			v2model.CreateQueryRequest{Name: "X", Type: "chores"}, false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/type", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "chore")
	})

	t.Run("a type filter gets a targeted message, not unknown-property (string form)", func(t *testing.T) {
		// given: the discovery-served grammar example uses `type IN (…)`,
		// which search accepts — a query is already type-scoped, and the error
		// must say that instead of "unknown property key"
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:   "Open work",
			Type:   "chore",
			Filter: `type IN ("chore") AND severity IS EMPTY`,
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, `a query is already scoped to type "chore" — drop the type filter`)
		assert.Contains(t, apiErr.Issues[0].Hint, "POST /v2/spaces/space1/search")
		assert.Equal(t, []v2model.Ref{v2model.RefSearchSpace(testSpaceId)}, apiErr.Issues[0].SeeAlso)
	})

	t.Run("a type filter gets the targeted message in the structured form too", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:    "Open work",
			Type:    "chore",
			Filters: json.RawMessage(`[{"property":"type","condition":"in","value":["chore"]}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/filters/0/property", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `a query is already scoped to type "chore"`)
	})

	// M3 (surface review): the same match-everything shapes the search path
	// rejects. Here the stakes are higher — a query PERSISTS its filter, so a
	// malformed one is not a bad request but a query that quietly contains
	// the whole space, permanently.
	t.Run("M3: a match-everything filter shape is refused, not persisted", func(t *testing.T) {
		fx := setup(t)

		for _, tc := range []struct {
			name    string
			filters string
			path    string
		}{
			{"group and leaf in one node", `[{"operator":"and","property":"severity","condition":"equal","value":"High"}]`, "/filters/0"},
			{"leaf with no condition", `[{"property":"severity","value":"High"}]`, "/filters/0/condition"},
			{"group with no filters", `[{"operator":"and","filters":[]}]`, "/filters/0/filters"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// no creator expectation: reaching the create path fails the test
				_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
					Name:    "Open work",
					Type:    "chore",
					Filters: json.RawMessage(tc.filters),
				}, false, true)

				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status)
				require.NotEmpty(t, apiErr.Issues)
				assert.Equal(t, tc.path, apiErr.Issues[0].Path)
			})
		}
	})

	t.Run("filter and filters together are ambiguous_input (C6)", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "X", Type: "chore",
			Filter:  `done = false`,
			Filters: json.RawMessage(`[]`),
		}, false, true)

		// then — note: `[]` is non-empty as raw JSON
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		assert.Contains(t, apiErr.Message, "not both")
	})

	t.Run("the compact filter string parses into the stored structured array", func(t *testing.T) {
		// given
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")

		// when
		result, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name:   "High chores",
			Type:   "chore",
			Filter: `severity IN ("High") AND name CONTAINS "fix"`,
		}, false, true)

		// then — the query document stores the structured array (SPEC §6.2.1:
		// the document field `filter` stays reserved; export writes filters)
		require.NoError(t, err)
		assert.Equal(t, "newSet", result.Id)
		snapshot := *captured
		require.NotNil(t, snapshot)
		dv := snapshot.Blocks[1].GetDataview()
		require.NotNil(t, dv)
		require.Len(t, dv.Views, 1)
		filters := dv.Views[0].Filters
		require.Len(t, filters, 2)
		assert.Equal(t, "severity", filters[0].RelationKey)
		assert.Equal(t, model.BlockContentDataviewFilter_In, filters[0].Condition)
		assert.Equal(t, []string{"opt-high"}, pbtypes.GetStringListValue(filters[0].Value),
			"the option NAME in the string resolves to the existing option id")
		assert.Equal(t, "name", filters[1].RelationKey)
		assert.Equal(t, model.BlockContentDataviewFilter_Like, filters[1].Condition)
	})

	t.Run("a filter-string parse error is offset-addressed with did-you-mean", func(t *testing.T) {
		// given
		fx := setup(t)

		// when — "sevirity" is a typo of the type's "severity"
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "X", Type: "chore", Filter: `sevirity IN ("High")`,
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/filter", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `parse error at offset 0 near "sevirity"`)
		assert.Contains(t, apiErr.Issues[0].Message, `unknown property key "sevirity"`)
		assert.Contains(t, apiErr.Issues[0].Hint, "did you mean severity? — if not, ")
		assert.Equal(t, []v2model.Ref{v2model.RefListProperties(testSpaceId)}, apiErr.Issues[0].SeeAlso)
	})

	t.Run("system keys pass the queries reference set (rule 2)", func(t *testing.T) {
		// given
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")

		// when — lastModifiedDate is in no type's recommended lists
		result, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "Fresh chores", Type: "chore",
			Filter: `lastModifiedDate > daysAgo(7)`,
		}, false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newSet", result.Id)
		dv := (*captured).Blocks[1].GetDataview()
		require.Len(t, dv.Views[0].Filters, 1)
		assert.Equal(t, "lastModifiedDate", dv.Views[0].Filters[0].RelationKey)
		assert.Equal(t, model.BlockContentDataviewFilter_NumberOfDaysAgo, dv.Views[0].Filters[0].QuickOption)
	})

	t.Run("views with top-level filters are ambiguous_input", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "X", Type: "chore",
			Views:   json.RawMessage(`[{"name":"V"}]`),
			Filters: json.RawMessage(`[{"property":"severity","condition":"not_empty"}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
	})

	t.Run("M6: the advertised sorts cap is enforced", func(t *testing.T) {
		fx := setup(t)
		sorts := make([]map[string]string, maxV2QuerySorts+1)
		for i := range sorts {
			sorts[i] = map[string]string{"property": "severity"}
		}
		raw, err := json.Marshal(sorts)
		require.NoError(t, err)

		_, err = fx.CreateQuery(context.Background(), testSpaceId,
			v2model.CreateQueryRequest{Name: "Sorted", Type: "chore", Sorts: raw}, false, true)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/sorts", apiErr.Issues[0].Path)
	})

	t.Run("dry run validates without creating", func(t *testing.T) {
		// given: no creator expectations
		fx := setup(t)

		// when
		result, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "Open chores", Type: "chore",
			Filters: json.RawMessage(`[{"property":"severity","condition":"not_empty"}]`),
		}, true, true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Empty(t, result.Id)
	})
}

func TestV2CreateCollection(t *testing.T) {
	t.Run("collection carries its items through the import path", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("member1"),
			bundle.RelationKeyName:           domain.String("Member"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
		}})
		captured := fx.expectCreate("newCollection")
		fx.expectEtagRead("newCollection")

		// when
		result, err := fx.CreateCollection(context.Background(), testSpaceId,
			v2model.CreateCollectionRequest{Name: "Reading list", Items: []string{"member1"}}, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newCollection", result.Id)
		snapshot := *captured
		require.NotNil(t, snapshot)
		assert.Equal(t, []string{"ot-collection"}, snapshot.ObjectTypes)
		require.NotNil(t, snapshot.Collections, "items land in the collection store")
		objects := snapshot.Collections.Fields["objects"]
		require.NotNil(t, objects)
		assert.Equal(t, []string{"member1"}, pbtypes.GetStringListValue(objects))
	})

	t.Run("unknown items are rejected with their index", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateCollection(context.Background(), testSpaceId,
			v2model.CreateCollectionRequest{Name: "X", Items: []string{"ghost"}}, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/items/0", apiErr.Issues[0].Path)
	})

	t.Run("M6: the items cap is enforced before any store lookup", func(t *testing.T) {
		fx := newV2Fixture(t)
		items := make([]string, maxV2CollectionItems+1)
		for i := range items {
			items[i] = fmt.Sprintf("obj%d", i)
		}

		_, err := fx.CreateCollection(context.Background(), testSpaceId,
			v2model.CreateCollectionRequest{Name: "Big", Items: items}, false)

		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/items", apiErr.Issues[0].Path)
		assert.NotContains(t, apiErr.Message, "not found",
			"the cap must fire before the per-item existence walk")
	})

	t.Run("name is required", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateCollection(context.Background(), testSpaceId, v2model.CreateCollectionRequest{}, false)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
	})
}

// TestV2CreateQueryDateFiltersTakeDateStrings is the queries-route half of
// R6-1: a date string in a view's filters, or in the top-level filters, is
// stored as unix seconds — never verbatim, where the view would match
// nothing.
func TestV2CreateQueryDateFiltersTakeDateStrings(t *testing.T) {
	setup := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t)
		return fx
	}

	t.Run("a view's date filter string is stored as unix seconds", func(t *testing.T) {
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")

		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "This quarter", Type: "chore",
			Views: json.RawMessage(`[{"name":"Q3","filters":[{"property":"lastModifiedDate","condition":"greater_or_equal","value":"2026-07-01"}]}]`),
		}, false, true)

		require.NoError(t, err)
		dv := (*captured).Blocks[1].GetDataview()
		require.Len(t, dv.Views, 1)
		require.Len(t, dv.Views[0].Filters, 1)
		assert.Equal(t, "lastModifiedDate", dv.Views[0].Filters[0].RelationKey)
		assert.Equal(t, float64(1782864000), dv.Views[0].Filters[0].Value.GetNumberValue())
	})

	t.Run("a top-level date filter string is stored as unix seconds", func(t *testing.T) {
		fx := setup(t)
		captured := fx.expectCreate("newSet")
		fx.expectEtagRead("newSet")

		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "Recent", Type: "chore",
			Filters: json.RawMessage(`[{"property":"lastModifiedDate","condition":"greater","value":"2026-07-01T00:00:00Z"}]`),
		}, false, true)

		require.NoError(t, err)
		dv := (*captured).Blocks[1].GetDataview()
		require.Len(t, dv.Views[0].Filters, 1)
		assert.Equal(t, float64(1782864000), dv.Views[0].Filters[0].Value.GetNumberValue())
	})

	t.Run("a string that is no date is refused under the view it came in", func(t *testing.T) {
		fx := setup(t)

		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "X", Type: "chore",
			Views: json.RawMessage(`[{"name":"V","filters":[{"property":"lastModifiedDate","condition":"greater","value":"soon"}]}]`),
		}, false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/views/0/filters/0/value", apiErr.Issues[0].Path)
		assert.Equal(t, `property "lastModifiedDate" is a date, and "soon" is not one`, apiErr.Issues[0].Message)
	})
}

// TestV2CreateQueryRefusalsNameTheCallersSpelling is round-six R6-7 on the
// query-create channel: the request's property spellings are canonicalized to
// stored keys before validation, because the query DOCUMENT persists those
// keys, so a refusal that read its property from the rewritten tree named a
// spelling the caller never sent — for a space-minted property a 24-hex id
// they cannot look up. Each gate now reads the reference the caller wrote and
// resolves the stored key beside it.
func TestV2CreateQueryRefusalsNameTheCallersSpelling(t *testing.T) {
	const hexKey = "6aadcde161fab2f86565765c"

	// a space-minted date property the type does NOT recommend: stored key a
	// bson id, served as its slug
	setup := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t) // type "chore" recommending "severity"
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-close-date"),
			bundle.RelationKeyRelationKey:    domain.String(hexKey),
			bundle.RelationKeyApiObjectKey:   domain.String("close_date"),
			bundle.RelationKeyName:           domain.String("Close date"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_date)),
		})
		return fx
	}

	t.Run("M3's missing-condition refusal names the slug the caller sent", func(t *testing.T) {
		// given
		fx := setup(t)

		// when — no creator expectation: reaching the create path fails the test
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "Closing soon", Type: "chore",
			Filters: json.RawMessage(`[{"property":"close_date"}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/filters/0/condition", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `filter on "close_date" has no condition`)
		assert.NotContains(t, apiErr.Issues[0].Message, hexKey)
	})

	t.Run("a display name under ?keys=name is not answered with a slug", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		_, err := fx.CreateQuery(CtxWithNameKeys(context.Background()), testSpaceId, v2model.CreateQueryRequest{
			Name: "Closing soon", Type: "chore",
			Filters: json.RawMessage(`[{"property":"Close date","condition":"empty"}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/filters/0/property", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `type "chore" has no property "Close date"`)
		assert.NotContains(t, apiErr.Issues[0].Message, hexKey)
		assert.NotContains(t, apiErr.Issues[0].Message, "close_date",
			"a name-mode caller is answered in names, not in the slug the served vocabulary happens to use")
	})

	t.Run("the removal gate's repair names the spelling the caller sent", func(t *testing.T) {
		// given — the space removed the bundled `dueDate` property, and the
		// type still recommends the corpse: nothing strips a deleted relation
		// from a type's recommended lists (§8.41)
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:            domain.String("rel-due-date"),
			bundle.RelationKeyRelationKey:   domain.String("dueDate"),
			bundle.RelationKeyName:          domain.String("Due date"),
			bundle.RelationKeyIsUninstalled: domain.Bool(true),
		})
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:                           domain.String("type-chore"),
			bundle.RelationKeyName:                         domain.String("Chore"),
			bundle.RelationKeyUniqueKey:                    domain.String("ot-chore"),
			bundle.RelationKeyRecommendedFeaturedRelations: domain.StringList([]string{"rel-severity", "rel-due-date"}),
		})

		// when — the caller filters on the spelling the surface serves
		_, err := fx.CreateQuery(context.Background(), testSpaceId, v2model.CreateQueryRequest{
			Name: "Overdue chores", Type: "chore",
			Filters: json.RawMessage(`[{"property":"due_date","condition":"not_empty"}]`),
		}, false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, `property "due_date" was removed from this space`)
		assert.Contains(t, apiErr.Issues[0].Hint, `remove "due_date" from the request`)
		assert.NotContains(t, apiErr.Issues[0].Hint, `"dueDate"`,
			"the repair is written in the spelling the request used — removing a key it never contained is no repair")
	})
}
