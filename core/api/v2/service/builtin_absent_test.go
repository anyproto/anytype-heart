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

	for _, withRows := range []bool{false, true} {
		name := "without index rows"
		if withRows {
			name = "with hidden rows"
		}
		t.Run("an option object of a live property is created under its system type and relation_key "+name, func(t *testing.T) {
			// given: severity is live; relationOption and relationKey are the
			// system's own, hidden or not indexed at all
			fx := newV2Fixture(t)
			fx.addSelectProperty(t)
			if withRows {
				fx.addType(t, testSpaceId, hiddenType("type-relationOption", bundle.TypeKeyRelationOption))
				fx.addRelation(t, testSpaceId, objectstore.TestObject{
					bundle.RelationKeyId:          domain.String("rel-relationKey"),
					bundle.RelationKeyRelationKey: domain.String("relationKey"),
					bundle.RelationKeyName:        domain.String("Relation key"),
					bundle.RelationKeyIsHidden:    domain.Bool(true),
				})
			}
			captured := fx.expectCreate("opt-new")
			fx.expectEtagRead("opt-new")

			// when
			result, err := fx.CreateObject(context.Background(), testSpaceId,
				[]byte(`{"formatVersion":"2.0","type":"relation_option","properties":{"name":"Blocker","relation_key":"severity"}}`), false, true)

			// then
			require.NoError(t, err)
			assert.Equal(t, "relation_option", result.Type)
			require.NotNil(t, *captured)
			assert.Equal(t, []string{"ot-relationOption"}, (*captured).ObjectTypes)
			assert.Equal(t, "severity", pbtypes.GetString((*captured).Details, bundle.RelationKeyRelationKey.String()))
		})
	}

	t.Run("an option's owner is stored by the property's stored key, whatever spelling named it", func(t *testing.T) {
		// given: the space's own Stage is stored under a bson key and served as `stage`
		const stageKey = "6a8f2c1d9e4b7a3f5c2d8e66"
		fx := newV2Fixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-stage"),
			bundle.RelationKeyRelationKey:    domain.String(stageKey),
			bundle.RelationKeyApiObjectKey:   domain.String("stage"),
			bundle.RelationKeyName:           domain.String("Stage"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		})
		captured := fx.expectCreate("opt-new")
		fx.expectEtagRead("opt-new")

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"relation_option","properties":{"name":"Ready","relation_key":"stage"}}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, stageKey, pbtypes.GetString((*captured).Details, bundle.RelationKeyRelationKey.String()))
	})

	t.Run("an option for a built-in property the space does not have is refused", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			// given: no creator expectation — a create fails the test
			fx := newV2Fixture(t)

			// when
			_, err := fx.CreateObject(context.Background(), testSpaceId,
				[]byte(`{"formatVersion":"2.0","type":"relation_option","properties":{"name":"Open","relation_key":"status"}}`), dryRun, true)

			// then
			requireAbsentBuiltIn(t, err, "/properties/relation_key", `"status" is the built-in property "Status"`, v2model.RefCreateProperty(testSpaceId))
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

	t.Run("a pageCover value in the type's own properties lands on the space's property served as page_cover", func(t *testing.T) {
		// given: pageCover is a word of a view's cover slot only; here it is
		// an ordinary spelling of the space's own "Page cover"
		const pageCoverKey = "6a8f2c1d9e4b7a3f5c2d8e45"
		fx := newV2Fixture(t)
		live(fx, t, system...)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-pagecover"),
			bundle.RelationKeyRelationKey:    domain.String(pageCoverKey),
			bundle.RelationKeyApiObjectKey:   domain.String("page_cover"),
			bundle.RelationKeyName:           domain.String("Page cover"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
		})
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

		// when
		_, err := fx.CreateType(context.Background(), testSpaceId,
			[]byte(`{"kind":"object_type","properties":{"name":"Album","pageCover":"Front"},"type_settings":{"api_key":"album","layout":"basic"}}`), false, true)

		// then
		require.NoError(t, err)
		require.NotNil(t, sent)
		assert.Equal(t, "Front", pbtypes.GetString(sent.Details, pageCoverKey))
		assert.NotContains(t, sent.Details.GetFields(), "pageCover")
	})

	t.Run("a pageCover value two properties answer to is refused, not stored under a key nobody owns", func(t *testing.T) {
		// given: two properties named "pageCover"; no create expectation
		fx := newV2Fixture(t)
		live(fx, t, system...)
		for _, cover := range []struct{ id, key, slug string }{
			{"rel-cover-front", "6a8f2c1d9e4b7a3f5c2d8e46", "cover_front"},
			{"rel-cover-back", "6a8f2c1d9e4b7a3f5c2d8e47", "cover_back"},
		} {
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String(cover.id),
				bundle.RelationKeyRelationKey:    domain.String(cover.key),
				bundle.RelationKeyApiObjectKey:   domain.String(cover.slug),
				bundle.RelationKeyName:           domain.String("pageCover"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
			})
		}

		// when
		_, err := fx.CreateType(context.Background(), testSpaceId,
			[]byte(`{"kind":"object_type","properties":{"name":"Album","pageCover":"Front"},"type_settings":{"api_key":"album","layout":"basic"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/properties/pageCover", apiErr.Issues[0].Path)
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

// References a caller INTRODUCES in a full document or an insert are gated
// like the properties map: a query source, a property block, a dataview's
// own keys.
func TestV2AbsentBuiltInInIntroducedReferences(t *testing.T) {
	ctx := context.Background()

	t.Run("a query document's source type that is a built-in the space does not have is refused", func(t *testing.T) {
		for _, spelling := range []string{"ot-book", "type-book", "_otbook", "book"} {
			// given: no creator expectation
			fx := newV2Fixture(t)

			// when
			_, err := fx.CreateObject(ctx, testSpaceId,
				[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"Books"},"query_source":{"types":["`+spelling+`"]}}`), true, true)

			// then
			requireAbsentBuiltIn(t, err, "/query_source/types/0", `is the built-in type "Book"`, v2model.RefCreateType(testSpaceId))
		}
	})

	t.Run("a property identifier in a query document's type list is refused", func(t *testing.T) {
		// given: Severity is live under the id rel-severity; no creator expectation
		// a property's object id is refused bare and inside a type id form:
		// the import strips the prefix and would store the property's id
		for _, id := range []string{"rel-author", "_brauthor", "rel-severity", "bafyprop1", "type-bafyprop1", "ot-bafyprop1", "_otbafyprop1"} {
			for _, dryRun := range []bool{false, true} {
				fx := newV2Fixture(t)
				fx.addSelectProperty(t)
				fx.addRelation(t, testSpaceId, objectstore.TestObject{
					bundle.RelationKeyId:             domain.String("bafyprop1"),
					bundle.RelationKeyRelationKey:    domain.String("6a8f2c1d9e4b7a3f5c2d8e33"),
					bundle.RelationKeyApiObjectKey:   domain.String("stage"),
					bundle.RelationKeyName:           domain.String("Stage"),
					bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
				})

				// when
				_, err := fx.CreateObject(ctx, testSpaceId,
					[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"By author"},"query_source":{"types":["`+id+`"]}}`), dryRun, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status, id)
				assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code, id)
				require.Len(t, apiErr.Issues, 1, id)
				assert.Equal(t, "/query_source/types/0", apiErr.Issues[0].Path, id)
				assert.Contains(t, apiErr.Issues[0].Message, `"`+id+`" is a property's id`)
				assert.Contains(t, apiErr.Issues[0].Hint, "query_source.properties")
			}
		}
	})

	t.Run("a live type whose name looks like a property id is still a type", func(t *testing.T) {
		// given: a type of the space's own named "rel-notes"
		fx := newV2Fixture(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:           domain.String("type-relnotes"),
			bundle.RelationKeyUniqueKey:    domain.String("ot-6a8f2c1d9e4b7a3f5c2d8e77"),
			bundle.RelationKeyApiObjectKey: domain.String("rel_notes"),
			bundle.RelationKeyName:         domain.String("rel-notes"),
		})

		// when
		result, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"Notes"},"query_source":{"types":["rel-notes"]}}`), true, true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
	})

	t.Run("a query document's source property given by object id is stored as that property, and none is created", func(t *testing.T) {
		// given: Severity is live; no relation-create expectation — a mint fails the test
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		captured := fx.expectCreate("set-new")
		fx.expectEtagRead("set-new")
		want := []string{severityId(t, fx)}

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"By severity"},"query_source":{"properties":["`+want[0]+`"]}}`), false, true)

		// then
		require.NoError(t, err)
		require.NotNil(t, *captured)
		assert.Equal(t, want, pbtypes.GetStringList((*captured).Details, bundle.RelationKeySetOf.String()))
		fx.mwMock.AssertNotCalled(t, "ObjectCreateRelation", mock.Anything, mock.Anything)
	})

	t.Run("a query document's source property is a lookup: an absent built-in is refused, nothing is created", func(t *testing.T) {
		// given: no relation-create expectation — a mint fails the test
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"By author"},"query_source":{"properties":["author"]}}`), false, true)

		// then
		requireAbsentBuiltIn(t, err, "/query_source/properties/0", `"author" is the built-in property "Author"`, v2model.RefCreateProperty(testSpaceId))
	})

	t.Run("a query document's source type named like an absent built-in's key is stored as the type the space has", func(t *testing.T) {
		// given: the space's own type is NAMED "book" under a key of its
		// own; the built-in Book is not here
		fx := newV2Fixture(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:        domain.String("type-reading-log"),
			bundle.RelationKeyUniqueKey: domain.String("ot-readinglog"),
			bundle.RelationKeyName:      domain.String("book"),
		})
		captured := fx.expectCreate("set-new")
		fx.expectEtagRead("set-new")
		want := []string{"type-reading-log"}

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"Reading"},"query_source":{"types":["book"]}}`), false, true)

		// then: not the built-in key the name spells
		require.NoError(t, err)
		require.NotNil(t, *captured)
		assert.Equal(t, want, pbtypes.GetStringList((*captured).Details, bundle.RelationKeySetOf.String()))
	})

	// the space's own type is NAMED like another type's address
	namedLike := func(t *testing.T, name string) *v2Fixture {
		fx := newV2Fixture(t)
		fx.addBuiltInTask(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:        domain.String("type-work-log"),
			bundle.RelationKeyUniqueKey: domain.String("ot-worklog"),
			bundle.RelationKeyName:      domain.String(name),
		})
		return fx
	}

	t.Run("a query document's source type given by an id form is not captured by a type of that name", func(t *testing.T) {
		// given
		fx := namedLike(t, "type-task")
		captured := fx.expectCreate("set-new")
		fx.expectEtagRead("set-new")
		want := []string{"drv-ot-task"}

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"Rows"},"query_source":{"types":["type-task"]}}`), false, true)

		// then: the id form decodes to Task, as it did before the type was named so
		require.NoError(t, err)
		require.NotNil(t, *captured)
		assert.Equal(t, want, pbtypes.GetStringList((*captured).Details, bundle.RelationKeySetOf.String()))
	})

	t.Run("a query document's source type given by a system type's served key is not captured by a type of that name", func(t *testing.T) {
		// given: no create expectation
		fx := namedLike(t, "query")

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"Rows"},"query_source":{"types":["query"]}}`), false, true)

		// then: the term reaches the import as sent, which finds two types
		// under it and says so; it is not rewritten to the named type
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/query_source/types/0", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `"query" names 2 live types`)
	})

	t.Run("a query document's source type name two types share is refused", func(t *testing.T) {
		// given: two types of the space's own named "book"; the built-in
		// Book is not here. No create expectation.
		fx := newV2Fixture(t)
		for _, key := range []string{"readinglog", "ledger"} {
			fx.addType(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:        domain.String("type-" + key),
				bundle.RelationKeyUniqueKey: domain.String("ot-" + key),
				bundle.RelationKeyName:      domain.String("book"),
			})
		}

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"Reading"},"query_source":{"types":["book"]}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/query_source/types/0", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "readinglog")
		assert.Contains(t, apiErr.Issues[0].Message, "ledger")
	})

	t.Run("a query document's source property two properties answer to is refused before anything is written", func(t *testing.T) {
		// given: two properties named "Stage", and a select the document
		// would mint an option on. No create and no option expectation.
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		for _, stage := range []struct{ id, key, slug string }{
			{"rel-stage-one", "6a8f2c1d9e4b7a3f5c2d8ef1", "stage_plan"},
			{"rel-stage-two", "6a8f2c1d9e4b7a3f5c2d8ef2", "stage_build"},
		} {
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String(stage.id),
				bundle.RelationKeyRelationKey:    domain.String(stage.key),
				bundle.RelationKeyApiObjectKey:   domain.String(stage.slug),
				bundle.RelationKeyName:           domain.String("Stage"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
			})
		}

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"set","properties":{"name":"By stage","severity":"Brand new"},"query_source":{"properties":["Stage"]}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/query_source/properties/0", apiErr.Issues[0].Path)
		fx.mwMock.AssertNotCalled(t, "ObjectCreateRelationOption", mock.Anything, mock.Anything)
	})

	t.Run("a property block in a new document on an absent built-in is refused", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"property","property":"due_date"}]}`), true, true)

		// then
		requireAbsentBuiltIn(t, err, "/blocks/0/property", `"due_date" is the built-in property "Due date"`, v2model.RefCreateProperty(testSpaceId))
	})

	t.Run("an inserted property block on an absent built-in is refused and nothing is written", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"type":"property","property":"due_date"}]}`), "", false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, `"due_date" is the built-in property "Due date", which this space does not have`)
	})
}

// A link card's shown properties and the blocks a set_cell writes into a
// table are references the caller introduces, like an inserted property block.
func TestV2AbsentBuiltInInLinkCardsAndCells(t *testing.T) {
	ctx := context.Background()
	says := `"due_date" is the built-in property "Due date", which this space does not have`

	t.Run("a link card in a new document showing an absent built-in is refused", func(t *testing.T) {
		// given: no creator expectation
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"link","object_id":"obj2","properties":["name","due_date"]}]}`), true, true)

		// then
		requireAbsentBuiltIn(t, err, "/blocks/0/properties/1", `"due_date" is the built-in property "Due date"`, v2model.RefCreateProperty(testSpaceId))
	})

	t.Run("an inserted link card showing an absent built-in is refused and nothing is written", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, editBaseDoc))

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"type":"link","object_id":"obj2","properties":["due_date"]}]}`), "", false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, says)
	})

	t.Run("an inserted link card showing the space's own properties and card parts is written", func(t *testing.T) {
		// given: `cover` is a card part, not a property
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"type":"link","object_id":"obj2","properties":["severity","cover","type"]}]}`), "", false, true)

		// then
		require.NoError(t, err)
	})

	t.Run("a link card names the space's own property by its stored key, whatever spelling named it", func(t *testing.T) {
		// given: the space's own property is served as `author`; the built-in
		// Author, whose display name the codec knows, is not in the space
		const writerKey = "6a8f2c1d9e4b7a3f5c2d8e55"
		fx := newV2Fixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-writer"),
			bundle.RelationKeyRelationKey:    domain.String(writerKey),
			bundle.RelationKeyApiObjectKey:   domain.String("author"),
			bundle.RelationKeyName:           domain.String("Writer"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
		})
		captured := fx.expectMutate(editRead(t, editBaseDoc), "headB")
		want := []string{writerKey, "cover", "type"}

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"insert_blocks","blocks":[{"type":"link","object_id":"obj2","properties":["Author","cover","type"]}]}`), "", false, true)

		// then
		require.NoError(t, err)
		var got []string
		for _, block := range (*captured).Blocks() {
			if link := block.GetLink(); link != nil {
				got = link.Relations
			}
		}
		assert.Equal(t, want, got)
	})

	t.Run("a link card showing a name two properties answer to is refused before any option is written", func(t *testing.T) {
		// given: two properties named "Stage", and a select the document
		// would mint an option on. No create and no option expectation.
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		for _, stage := range []struct{ id, key, slug string }{
			{"rel-stage-one", "6a8f2c1d9e4b7a3f5c2d8ef1", "stage_plan"},
			{"rel-stage-two", "6a8f2c1d9e4b7a3f5c2d8ef2", "stage_build"},
		} {
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId:             domain.String(stage.id),
				bundle.RelationKeyRelationKey:    domain.String(stage.key),
				bundle.RelationKeyApiObjectKey:   domain.String(stage.slug),
				bundle.RelationKeyName:           domain.String("Stage"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
			})
		}

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc","severity":"Brand new"},"blocks":[{"type":"link","object_id":"obj2","properties":["name","Stage"]}]}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeAmbiguousInput, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/blocks/0/properties/1", apiErr.Issues[0].Path)
		fx.mwMock.AssertNotCalled(t, "ObjectCreateRelationOption", mock.Anything, mock.Anything)
	})

	t.Run("a cell sent back with the reference it already holds is written", func(t *testing.T) {
		// given: the cell holds a paragraph and a property block on a built-in
		// the space does not have (any more)
		fx := newV2Fixture(t)
		fx.expectMutate(editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"tblOne1","type":"table","columns":[{"id":"colA"}],`+
			`"rows":[{"id":"rowB","cells":[[{"type":"paragraph","text":"old"},{"indent":1,"type":"property","property":"dueDate"}]]}]}]}`), "headB")

		// when: only the paragraph changes
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colA","value":[{"type":"paragraph","text":"new"},{"indent":1,"type":"property","property":"due_date"}]}`), "", false, true)

		// then
		require.NoError(t, err)
	})

	t.Run("a cell sent back with the view column it already holds is written", func(t *testing.T) {
		// given: the cell holds a dataview whose property list and view
		// column name a built-in the space does not have (any more)
		fx := newV2Fixture(t)
		captured := fx.expectMutate(editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[`+
			`{"id":"tblOne1","type":"table","columns":[{"id":"colA"}],`+
			`"rows":[{"id":"rowB","cells":[[{"type":"paragraph","text":"old"},`+
			`{"id":"cellView1","indent":1,"type":"dataview","properties":[{"property":"dueDate","format":"date"}],`+
			`"views":[{"id":"view1","name":"All","columns":[{"property":"dueDate"}],"sorts":[{"property":"dueDate","direction":"asc"}]}]}]]}]}]}`), "headB")

		// when: only the view's name changes; the keys come back as served
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colA","value":[{"type":"paragraph","text":"old"},`+
				`{"id":"cellView1","indent":1,"type":"dataview","properties":[{"property":"due_date","format":"date"}],`+
				`"views":[{"id":"view1","name":"Renamed","columns":[{"property":"due_date"}],"sorts":[{"property":"due_date","direction":"asc"}]}]}]}`), "", false, true)

		// then
		require.NoError(t, err)
		var names []string
		for _, block := range (*captured).Blocks() {
			if dv := block.GetDataview(); dv != nil {
				for _, view := range dv.Views {
					names = append(names, view.Name)
				}
			}
		}
		assert.Equal(t, []string{"Renamed"}, names)
	})

	for name, value := range map[string]string{
		"one block":     `{"type":"property","property":"due_date"}`,
		"a run":         `[{"type":"paragraph","text":"cell"},{"indent":1,"type":"property","property":"due_date"}]`,
		"a link card":   `{"type":"link","object_id":"obj2","properties":["due_date"]}`,
		"by stored key": `{"type":"property","property":"dueDate"}`,
	} {
		t.Run("set_cell content on an absent built-in is refused and nothing is written: "+name, func(t *testing.T) {
			// given
			fx := newV2Fixture(t)
			fx.expectMutate(editRead(t, editTableDoc))

			// when
			_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
				patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colB","value":`+value+`}`), "", false, true)

			// then
			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusBadRequest, apiErr.Status)
			assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
			require.NotEmpty(t, apiErr.Issues)
			assert.Contains(t, apiErr.Issues[0].Message, `is the built-in property "Due date", which this space does not have`)
		})
	}

	t.Run("set_cell content on a property the space has is written", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.expectMutate(editRead(t, editTableDoc), "headB")

		// when
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colB","value":{"type":"property","property":"severity"}}`), "", false, true)

		// then
		require.NoError(t, err)
	})
}

func TestV2TypeDocumentValuesAndLists(t *testing.T) {
	ctx := context.Background()

	t.Run("a value in a type document under an absent built-in is refused before anything is created", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			// given: no middleware expectation
			fx := newV2Fixture(t)

			// when
			_, err := fx.CreateType(ctx, testSpaceId,
				[]byte(`{"kind":"object_type","properties":{"name":"Sprint","due_date":"2027-01-01"}}`), dryRun, true)

			// then
			requireAbsentBuiltIn(t, err, "/properties/due_date", `"due_date" is the built-in property "Due date"`, v2model.RefCreateProperty(testSpaceId))
		}
	})

	t.Run("a raw recommended list takes live property ids of the space only", func(t *testing.T) {
		// a list arrives as an array or, as the import reads it, as one string
		for _, tc := range []struct{ list, value, id string }{
			{"recommendedRelations", `["_brauthor"]`, "_brauthor"},
			{"recommendedRelations", `"rel-author"`, "rel-author"},
			{"recommendedRelations", `["rel-author"]`, "rel-author"},
			{"recommendedFeaturedRelations", `"_brauthor"`, "_brauthor"},
			{"recommendedHiddenRelations", `"_brauthor"`, "_brauthor"},
			{"recommendedFileRelations", `"_brauthor"`, "_brauthor"},
		} {
			for _, dryRun := range []bool{false, true} {
				// given: no middleware expectation — the built-in id must not reach it
				fx := newV2Fixture(t)

				// when
				_, err := fx.CreateType(ctx, testSpaceId,
					[]byte(`{"kind":"object_type","properties":{"name":"Sprint","`+tc.list+`":`+tc.value+`}}`), dryRun, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status, tc)
				require.Len(t, apiErr.Issues, 1, tc)
				assert.Equal(t, "/properties/"+tc.list, apiErr.Issues[0].Path)
				assert.Contains(t, apiErr.Issues[0].Message, `"`+tc.id+`" is not the id of a`)
				assert.Contains(t, apiErr.Issues[0].Hint, "type_settings.property_definitions")
			}
		}
	})

	t.Run("a recommended list that is not strings is refused: the middleware would read it as empty and fill the defaults", func(t *testing.T) {
		for _, list := range []string{"recommendedRelations", "recommendedFeaturedRelations", "recommendedHiddenRelations", "recommendedFileRelations"} {
			for _, value := range []string{`["rel-severity",1]`, `[1]`, `7`, `{"id":"rel-severity"}`} {
				// given: Severity is live; no middleware expectation
				fx := newV2Fixture(t)
				fx.addSelectProperty(t)

				// when
				_, err := fx.CreateType(ctx, testSpaceId,
					[]byte(`{"kind":"object_type","properties":{"name":"Sprint","`+list+`":`+value+`}}`), false, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status, list+value)
				assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code, list+value)
			}
		}
	})

	t.Run("the middleware's own reading decides whether the regular list is filled", func(t *testing.T) {
		live := []propertyEntry{{Id: "rel-author", Key: "author"}}
		list := func(ids ...string) *types.Struct {
			return &types.Struct{Fields: map[string]*types.Value{
				bundle.RelationKeyRecommendedRelations.String(): pbtypes.StringList(ids),
			}}
		}
		for _, tc := range []struct {
			name    string
			details *types.Struct
			entries []propertyEntry
			want    bool
		}{
			{"empty", list(), live, false},
			{"a built-in url", list("_brauthor"), live, false},
			{"a built-in's rel- id the space does not have", list("rel-author"), nil, false},
			{"the same id, live in the space", list("rel-author"), live, true},
			{"an id of the space", list("bafyreiabc"), nil, true},
			{"a rel- id that names no built-in", list("rel-6a8f2c1d9e4b7a3f5c2d8e66"), nil, true},
		} {
			assert.Equal(t, tc.want, regularListStartsLocal(tc.details, tc.entries), tc.name)
		}
	})

	t.Run("with nothing indexed yet, the regular list still starts with ids of the space, so the middleware installs nothing", func(t *testing.T) {
		// given: no property row at all. An empty regular list, or one that
		// starts with a built-in id, makes ObjectCreateObjectType fill the
		// defaults itself and install the built-ins among them.
		fx := newV2Fixture(t)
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
		want := []string{"drv-rel-createdDate", "drv-rel-creator", "drv-rel-links"}

		// when
		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Recipe card"}`), false, true)

		// then: the derived ids of the system's own properties, no built-in id
		require.NoError(t, err)
		require.NotNil(t, sent)
		assert.Equal(t, want, pbtypes.GetStringList(sent.Details, bundle.RelationKeyRecommendedRelations.String()))
	})

	t.Run("a formatless definition of an absent built-in is refused: no format is guessed", func(t *testing.T) {
		// given: no middleware expectation
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateType(ctx, testSpaceId,
			[]byte(`{"kind":"object_type","properties":{"name":"Errand"},"type_settings":{"api_key":"errand","property_definitions":[{"property":"due_date"}]}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/type_settings/property_definitions/0", apiErr.Issues[0].Path)
		assert.Equal(t, `"due_date" is a built-in property this space does not have; to declare your own, state its format`, apiErr.Issues[0].Message)
	})
}

// A value the object holds is addressed by either spelling of its key.
func TestV2CarriedValueByStoredSpelling(t *testing.T) {
	holdingDoc := `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc","dueDate":"2026-01-01"},"blocks":[{"id":"blockOne1","type":"paragraph","text":"hi"}]}`
	for _, spelling := range []string{"due_date", "dueDate"} {
		t.Run("set by "+spelling, func(t *testing.T) {
			// given
			fx := newV2Fixture(t)
			read := editRead(t, holdingDoc)
			before := pbtypes.GetInt64(read.Snapshot.Details, bundle.RelationKeyDueDate.String())
			captured := fx.expectMutate(read, "headB")

			// when
			_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
				patchBody(`{"op":"set_properties","set":{"`+spelling+`":"2030-12-31"}}`), "", false, true)

			// then
			require.NoError(t, err)
			details := (*captured).CombinedDetails()
			assert.NotEqual(t, before, details.GetInt64(bundle.RelationKeyDueDate))
			assert.False(t, details.Has("due_date"))
		})
	}
}

// The generic object route creates under the system types `object_type` and
// `relation`, which the type gate lets through: it must not also let the
// caller choose the stored identity the definition is created under.
func TestV2ObjectCreateDoesNotMintADefinitionIdentity(t *testing.T) {
	ctx := context.Background()

	for name, body := range map[string]string{
		"a type object under a built-in type's key":     `{"formatVersion":"2.0","type":"object_type","internal_key":"book","properties":{"name":"Book"}}`,
		"a type object, the type spelled by stored key": `{"formatVersion":"2.0","type":"objectType","internal_key":"book","properties":{"name":"Book"}}`,
		"a property object stating a stored root key":   `{"formatVersion":"2.0","type":"relation","internal_key":"author","properties":{"name":"Author"}}`,
	} {
		t.Run("internal_key is refused: "+name, func(t *testing.T) {
			for _, dryRun := range []bool{false, true} {
				// given: no creator expectation — a create fails the test
				fx := newV2Fixture(t)

				// when
				_, err := fx.CreateObject(ctx, testSpaceId, []byte(body), dryRun, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status)
				assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
				require.Len(t, apiErr.Issues, 1)
				assert.Equal(t, "/internal_key", apiErr.Issues[0].Path)
				assert.Contains(t, apiErr.Issues[0].SeeAlso, v2model.RefCreateType(testSpaceId))
				assert.Contains(t, apiErr.Issues[0].SeeAlso, v2model.RefCreateProperty(testSpaceId))
			}
		})
	}

	t.Run("a page read back with its internal_key still creates a copy", func(t *testing.T) {
		// given: an export writes the member on an ordinary object that has one
		fx := newV2Fixture(t)
		captured := fx.expectCreate("copy1")
		fx.expectEtagRead("copy1")
		want := "oldprofile"

		// when
		_, err := fx.CreateObject(ctx, testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","internal_key":"oldprofile","properties":{"name":"Doc"}}`), false, true)

		// then
		require.NoError(t, err)
		require.NotNil(t, *captured)
		assert.Equal(t, want, (*captured).Key)
	})

	t.Run("a property object under a built-in property's key is refused", func(t *testing.T) {
		for _, key := range []string{"author", "dueDate"} {
			for _, dryRun := range []bool{false, true} {
				// given: no creator expectation — a create fails the test
				fx := newV2Fixture(t)

				// when
				_, err := fx.CreateObject(ctx, testSpaceId,
					[]byte(`{"formatVersion":"2.0","type":"relation","properties":{"name":"Mine","relation_key":"`+key+`"}}`), dryRun, true)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status, key)
				assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code, key)
				require.Len(t, apiErr.Issues, 1, key)
				assert.Equal(t, "/properties/relation_key", apiErr.Issues[0].Path, key)
				assert.Contains(t, apiErr.Issues[0].Message, `"`+key+`" is the stored key of a built-in property`)
				assert.Contains(t, apiErr.Issues[0].SeeAlso, v2model.RefCreateProperty(testSpaceId))
				assert.NotContains(t, apiErr.Issues[0].Message+apiErr.Issues[0].Hint, "install")
			}
		}
	})
}

// severityId is the object id of the fixture's live Severity property.
func severityId(t *testing.T, fx *v2Fixture) string {
	t.Helper()
	entries, err := fx.liveProperties(testSpaceId)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.Key == "severity" {
			require.NotEmpty(t, entry.Id)
			return entry.Id
		}
	}
	t.Fatal("the fixture has no live severity property")
	return ""
}

// A view-only type PATCH with option consent creates the option names its
// filters carry BEFORE the view edit, so the edit is checked first: a view
// that is refused must not leave an option behind.
func TestV2TypeViewOpRefusedBeforeItsOptionsAreCreated(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		// given: Sun Needs is a live select with no option "Scorching"; the
		// space does not have Due date. No option-create expectation — the
		// middleware mock fails the test on any call it was not told of.
		fx := newTypeOpsFixture(t)
		committed := fx.expectTypeViewEdit(typeReadWithViews(viewWithColumns("v-a", "All", "name", "sun_needs")))

		// when
		_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "",
			opsBody(`{"op":"update_view","view":"v-a","set":{"filters":[`+
				`{"property":"sun_needs","condition":"in","value":["Scorching"]},`+
				`{"property":"due_date","condition":"not_empty"}]}}`), dryRun, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusBadRequest, apiErr.Status)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Message, `"due_date" is the built-in property "Due date", which this space does not have`)
		assert.Nil(t, *committed, "the view edit was not committed")
		fx.mwMock.AssertNotCalled(t, "ObjectCreateRelationOption", mock.Anything, mock.Anything)
	}
}
