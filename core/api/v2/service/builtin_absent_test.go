package v2service

// builtin_absent_test.go — the API never chooses or installs a built-in type
// or property the space does not have.
//
// The resolution chain still SPELLS such a built-in (dormantBundledType,
// absentBuiltInProperty in keys.go say why): what these tests pin is that no
// channel USES one. Each test runs on a fixture whose creator, mutator and
// middleware mocks carry no expectation the test did not state, so a create,
// an install or a property mint the test did not ask for fails it.
//
// The other channels are pinned beside their own tests: object create and
// template_for in corpse_addressability_test.go ("a NEVER-installed …"),
// set_type in settype_test.go, type definitions in mint_test.go, type ops in
// typeops_test.go, template listing in templates_test.go, the type and
// property routes in builtintype_test.go and refs_test.go.

import (
	"context"
	"net/http"
	"testing"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// requireAbsentBuiltIn asserts the one refusal every channel gives: a 400
// validation_failed whose issue says the space does not have the built-in,
// names an operation that makes one of the caller's own, and never speaks of
// installing.
func requireAbsentBuiltIn(t *testing.T, err error, path, says string, repair v2model.Ref) {
	t.Helper()
	apiErr := v2Err(t, err)
	assert.Equal(t, http.StatusBadRequest, apiErr.Status)
	assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
	require.Len(t, apiErr.Issues, 1)
	issue := apiErr.Issues[0]
	assert.Equal(t, path, issue.Path)
	assert.Contains(t, issue.Message, says)
	assert.Contains(t, issue.Message, "which this space does not have")
	assert.Contains(t, issue.SeeAlso, repair)
	assert.NotContains(t, issue.Message+issue.Hint, "install")
	assert.NotContains(t, issue.Message, "removed")
}

func TestV2AbsentBuiltInPropertyOnPatch(t *testing.T) {
	ctx := context.Background()

	t.Run("set_properties refuses a built-in property the space does not have and writes nothing", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			// given: the op is judged under the lock, as every key is; a
			// refused batch commits nothing
			fx := newV2Fixture(t)
			if dryRun {
				fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(editRead(t, editBaseDoc), nil)
			} else {
				fx.expectMutate(editRead(t, editBaseDoc))
			}

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"set_properties","set":{"due_date":"2027-01-01"}}`), "", dryRun, true)

			// then
			requireAbsentBuiltIn(t, err, "ops[0].set.due_date",
				`"due_date" is the built-in property "Due date"`, v2model.RefCreateProperty(testSpaceId))
		}
	})

	t.Run("the stored-key spelling is refused the same way", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"dueDate":"2027-01-01"}}`), "", false, true)

		// then
		requireAbsentBuiltIn(t, err, "ops[0].set.dueDate",
			`"dueDate" is the built-in property "Due date"`, v2model.RefCreateProperty(testSpaceId))
	})

	// A value the object already carries under a built-in key stays the
	// object's: it is edited and removed under the stored key it has, and
	// nothing is installed or created for it.
	holdingDoc := `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc","dueDate":"2026-01-01"},"blocks":[{"id":"blockOne1","type":"paragraph","text":"hi"}]}`

	t.Run("a value the object already carries under a built-in key is edited under that stored key", func(t *testing.T) {
		// given: no property object for dueDate anywhere in the space
		fx := newV2Fixture(t)
		read := editRead(t, holdingDoc)
		before := pbtypes.GetInt64(read.Snapshot.Details, bundle.RelationKeyDueDate.String())
		require.NotZero(t, before)
		captured := fx.expectMutate(read, "headB")

		// when: by the spelling the read serves
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"due_date":"2030-12-31"}}`), "", false, true)

		// then: written back under dueDate, never under the served spelling
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		after := details.GetInt64(bundle.RelationKeyDueDate)
		assert.NotZero(t, after)
		assert.NotEqual(t, before, after)
		assert.False(t, details.Has("due_date"), "the value must not land under the served spelling")
	})

	t.Run("a value the object already carries under a built-in key is removed by its served spelling", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, holdingDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","unset":["due_date"]}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.False(t, (*captured).CombinedDetails().Has(bundle.RelationKeyDueDate))
	})

	t.Run("a property of the space's own that took the built-in's key is written, not refused", func(t *testing.T) {
		// given: the space's own Due date holds the api key due_date
		const ownKey = "6a8f2c1d9e4b7a3f5c2d8e55"
		fx := newV2Fixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-own-due"),
			bundle.RelationKeyRelationKey:    domain.String(ownKey),
			bundle.RelationKeyApiObjectKey:   domain.String("due_date"),
			bundle.RelationKeyName:           domain.String("Due date"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
		})
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"due_date":"soon"}}`), "", false, true)

		// then: the space's own property got the value; the built-in key did not
		require.NoError(t, err)
		details := (*captured).CombinedDetails()
		assert.Equal(t, "soon", details.GetString(domain.RelationKey(ownKey)))
		assert.False(t, details.Has(bundle.RelationKeyDueDate))
	})
}

func TestV2AbsentBuiltInPropertyOnViews(t *testing.T) {
	ctx := context.Background()
	plainViewDoc := `{"formatVersion":"2.0","id":"obj1","type":"set","properties":{"name":"Bugs"},"query_source":{"types":["ot-bug"]},"blocks":[` +
		`{"id":"dataview","type":"dataview","properties":[{"property":"name","format":"text"}],` +
		`"views":[{"id":"viewAll1","name":"All","columns":[{"property":"name"}]}]}]}`

	t.Run("a view cannot gain a column on a built-in property the space does not have", func(t *testing.T) {
		for _, spelling := range []string{"due_date", "dueDate"} {
			// given
			fx := newV2Fixture(t)
			fx.expectMutate(editRead(t, plainViewDoc), "headB")

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"update_view","view":"viewAll1","columns":{"`+spelling+`":{"width":80}}}`), "", false, true)

			// then
			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusBadRequest, apiErr.Status, spelling)
			require.NotEmpty(t, apiErr.Issues, spelling)
			assert.Contains(t, apiErr.Issues[0].Message, `is the built-in property "Due date", which this space does not have`, spelling)
			assert.NotContains(t, apiErr.Issues[0].Message+apiErr.Issues[0].Hint, "install", spelling)
		}
	})

	t.Run("a column the dataview already carries on such a key stays editable by its served spelling", func(t *testing.T) {
		// given: editSetDoc carries a dueDate column and sort; the space has
		// no property object for dueDate
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, editSetDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"update_view","view":"viewAll1","columns":{"due_date":{"width":200}}}`), "", false, true)

		// then: the existing column changed, under the key it already had
		require.NoError(t, err)
		dv := (*captured).Pick("dataview").Model().GetDataview()
		require.Len(t, dv.Views, 1)
		widths := map[string]int32{}
		for _, rel := range dv.Views[0].Relations {
			widths[rel.Key] = rel.Width
		}
		assert.Equal(t, int32(200), widths["dueDate"])
		_, underSpelling := widths["due_date"]
		assert.False(t, underSpelling)
	})
}

func TestV2AbsentBuiltInTypeOnQueries(t *testing.T) {
	ctx := context.Background()

	t.Run("a query over a built-in type the space does not have is refused", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			// given: no creator expectation — a create fails the test
			fx := newV2Fixture(t)

			// when
			_, err := fx.CreateQuery(ctx, testSpaceId, v2model.CreateQueryRequest{Name: "Books", Type: "book"}, dryRun, true)

			// then
			requireAbsentBuiltIn(t, err, "/type", `"book" is the built-in type "Book"`, v2model.RefCreateType(testSpaceId))
		}
	})
}

// A system type and a property that keeps its key are the space's own in
// every space: they resolve and are served under their shipped api keys
// whether their rows are hidden, or not indexed at all.
func TestV2SystemBuiltInsAreNotAbsent(t *testing.T) {
	hiddenType := func(id string, key domain.TypeKey) objectstore.TestObject {
		return objectstore.TestObject{
			bundle.RelationKeyId:        domain.String(id),
			bundle.RelationKeyUniqueKey: domain.String(key.URL()),
			bundle.RelationKeyName:      domain.String(bundle.MustGetType(key).Name),
			bundle.RelationKeyIsHidden:  domain.Bool(true),
		}
	}

	for _, withRows := range []bool{false, true} {
		name := "without index rows"
		if withRows {
			name = "with hidden rows"
		}
		t.Run("system types resolve by their shipped api key "+name, func(t *testing.T) {
			// given
			fx := newV2Fixture(t)
			if withRows {
				for _, key := range []domain.TypeKey{bundle.TypeKeyRelationOption, bundle.TypeKeyObjectType, bundle.TypeKeyRelation, bundle.TypeKeyDate, bundle.TypeKeyTemplate} {
					fx.addType(t, testSpaceId, hiddenType("type-"+key.String(), key))
				}
			}
			entries, err := fx.liveTypes(testSpaceId)
			require.NoError(t, err)

			for term, want := range map[string]string{
				"relation_option": "relationOption",
				"object_type":     "objectType",
				"relation":        "relation",
				"date":            "date",
				"template":        "template",
				"page":            "page",
				"collection":      "collection",
			} {
				// when
				entry, ok, ambiguous, err := fx.resolveTypeInput(testSpaceId, term, entries)

				// then
				require.NoError(t, err, term)
				assert.Empty(t, ambiguous, term)
				require.True(t, ok, term)
				assert.Equal(t, want, entry.Key, term)
				assert.False(t, dormantBundledType(entry.Key, entries), "%s is the system's own", term)
			}
		})
	}

	t.Run("a built-in type that is not the system's own is absent without a row", func(t *testing.T) {
		fx := newV2Fixture(t)
		entries, err := fx.liveTypes(testSpaceId)
		require.NoError(t, err)
		for _, key := range []string{"task", "book", "note", "project"} {
			assert.True(t, dormantBundledType(key, entries), key)
		}
	})

	t.Run("properties that keep their key resolve without a row; the others are absent", func(t *testing.T) {
		fx := newV2Fixture(t)
		entries, err := fx.liveProperties(testSpaceId)
		require.NoError(t, err)

		for term, want := range map[string]string{
			"relation_key": "relationKey",
			"name":         "name",
			"created_date": "createdDate",
		} {
			entry, ok, ambiguous := fx.resolvePropertyInput(term, entries)
			assert.Empty(t, ambiguous, term)
			require.True(t, ok, term)
			assert.Equal(t, want, entry.Key, term)
			assert.False(t, absentBuiltInProperty(entries, entry.Key), "%s keeps its key in every space", term)
		}
		for _, key := range []string{"author", "dueDate", "priority", "status"} {
			assert.True(t, absentBuiltInProperty(entries, key), key)
		}
	})

	t.Run("an option object is created with its system type and relation_key", func(t *testing.T) {
		// given: nothing indexed for relationOption or relationKey
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)

		// when: a dry run reaches no creator, and must pass every gate
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"relation_option","properties":{"name":"Blocker","relation_key":"severity"}}`), true, true)

		// then: whatever this route answers, it is not the absent-built-in refusal
		if err != nil {
			apiErr := v2Err(t, err)
			for _, issue := range apiErr.Issues {
				assert.NotContains(t, issue.Message, "which this space does not have")
			}
		}
	})
}

// A type created without property definitions gets the default lists a type
// gets in the app, from the properties the space has LIVE. The middleware
// fills the same defaults itself when the lists arrive empty, and installs
// every built-in among them the space lacks — so the API sends them filled.
func TestV2CreateTypeDefaultListsUseLivePropertiesOnly(t *testing.T) {
	live := func(fx *v2Fixture, t *testing.T, keys ...domain.RelationKey) {
		for _, key := range keys {
			rel := bundle.MustGetRelation(key)
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String("live-" + key.String()),
				bundle.RelationKeyRelationKey:    domain.String(key.String()),
				bundle.RelationKeyName:           domain.String(rel.Name),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(rel.Format)),
				bundle.RelationKeyIsHidden:       domain.Bool(rel.Hidden),
			})
		}
	}
	createType := func(t *testing.T, fx *v2Fixture) *types.Struct {
		var sent *pb.RpcObjectCreateObjectTypeRequest
		fx.mwMock.EXPECT().ObjectCreateObjectType(mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, req *pb.RpcObjectCreateObjectTypeRequest) *pb.RpcObjectCreateObjectTypeResponse {
				sent = req
				return &pb.RpcObjectCreateObjectTypeResponse{
					ObjectId: "type-new",
					Error:    &pb.RpcObjectCreateObjectTypeResponseError{Code: pb.RpcObjectCreateObjectTypeResponseError_NULL},
				}
			}).Once()
		fx.expectEtagRead("type-new")
		_, err := fx.CreateType(context.Background(), testSpaceId, []byte(`{"name":"Recipe card"}`), false, true)
		require.NoError(t, err)
		require.NotNil(t, sent)
		return sent.Details
	}
	system := []domain.RelationKey{
		bundle.RelationKeyCreatedDate, bundle.RelationKeyCreator, bundle.RelationKeyLinks,
		bundle.RelationKeyType, bundle.RelationKeyBacklinks,
		bundle.RelationKeyLastModifiedDate, bundle.RelationKeyLastModifiedBy, bundle.RelationKeyLastOpenedDate,
	}

	t.Run("a space that has Tag gets the app's defaults, Tag featured", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		live(fx, t, append(system, bundle.RelationKeyTag)...)

		// when
		details := createType(t, fx)

		// then: the regular list is filled, so the middleware installs nothing
		regular := pbtypes.GetStringList(details, bundle.RelationKeyRecommendedRelations.String())
		assert.Subset(t, regular, []string{"live-createdDate", "live-creator", "live-links"})
		assert.Equal(t, []string{"live-type", "live-backlinks", "live-tag"},
			pbtypes.GetStringList(details, bundle.RelationKeyRecommendedFeaturedRelations.String()))
		assert.Equal(t, []string{"live-lastModifiedDate", "live-lastModifiedBy", "live-lastOpenedDate"},
			pbtypes.GetStringList(details, bundle.RelationKeyRecommendedHiddenRelations.String()))
	})

	t.Run("a space without Tag gets the defaults without it, and no built-in id", func(t *testing.T) {
		// given: Tag is not in this space
		fx := newV2Fixture(t)
		live(fx, t, system...)

		// when
		details := createType(t, fx)

		// then
		regular := pbtypes.GetStringList(details, bundle.RelationKeyRecommendedRelations.String())
		require.NotEmpty(t, regular, "an empty regular list is what makes the middleware fill and install the defaults")
		assert.Equal(t, []string{"live-type", "live-backlinks"},
			pbtypes.GetStringList(details, bundle.RelationKeyRecommendedFeaturedRelations.String()))
		for _, listKey := range typeRecommendedListKeys {
			for _, id := range pbtypes.GetStringList(details, listKey.String()) {
				assert.Contains(t, id, "live-", "only live property ids are sent, got %s", id)
			}
		}
	})
}

// A type definition that names a built-in the space does not have declares a
// property of the space's own, so it states its format like any other new
// property: the built-in's format is not borrowed for its options.
func TestV2TypeDefinitionOptionsOnAnAbsentBuiltInNeedAFormat(t *testing.T) {
	// given: status is a built-in select this space does not have. No
	// middleware expectation: a property or type create fails the test.
	fx := newV2Fixture(t)
	require.True(t, absentBuiltInProperty(nil, bundle.RelationKeyStatus.String()))

	// when
	_, err := fx.CreateType(context.Background(), testSpaceId,
		[]byte(`{"kind":"object_type","properties":{"name":"Errand"},"type_settings":{"api_key":"errand","property_definitions":[{"property":"status","options":[{"name":"Open"}]}]}}`), false, true)

	// then
	apiErr := v2Err(t, err)
	assert.Equal(t, http.StatusBadRequest, apiErr.Status)
	require.NotEmpty(t, apiErr.Issues)
	assert.Contains(t, apiErr.Issues[0].Message, "is created by this request with no format")
}

// Search: a type the space does not have cannot scope a search, and a
// filter names the space's properties, so one on a built-in the space does
// not have is refused like any other key the space lacks.
func TestV2AbsentBuiltInOnSearch(t *testing.T) {
	ctx := context.Background()

	t.Run("a search scoped to a built-in type the space does not have is refused", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Type: "book"}, 0, 25)

		// then
		requireAbsentBuiltIn(t, err, "/type", `"book" is the built-in type "Book"`, v2model.RefCreateType(testSpaceId))
	})

	t.Run("a filter on a built-in property the space does not have is refused: filters name the space's properties", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Filter: `due_date > "2026-01-01"`}, 0, 25)

		// then
		var apiErr *v2model.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, "due_date")
	})
}
