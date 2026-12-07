package v2service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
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

// addTaskType registers a custom type "chore" with one recommended property
// (the select property from addSelectProperty) in the test space.
func (fx *v2Fixture) addTaskType(t *testing.T) {
	fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
		bundle.RelationKeyId:                           domain.String("type-chore"),
		bundle.RelationKeyName:                         domain.String("Chore"),
		bundle.RelationKeyUniqueKey:                    domain.String("ot-chore"),
		bundle.RelationKeyResolvedLayout:               domain.Int64(int64(model.ObjectType_objectType)),
		bundle.RelationKeyRecommendedFeaturedRelations: domain.StringList([]string{"rel-severity"}),
	}})
}

func TestV2CreateType(t *testing.T) {
	t.Run("type document creates missing properties atomically", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t) // "severity" exists — must NOT be re-created
		fx.mwMock.EXPECT().ObjectCreateRelation(mock.Anything, mock.MatchedBy(func(req *pb.RpcObjectCreateRelationRequest) bool {
			// the (a) identity layer: the document's key becomes the slug,
			// NEVER the stored relation key (a BSON is minted downstream)
			return pbtypes.GetString(req.Details, bundle.RelationKeyRelationKey.String()) == "" &&
				pbtypes.GetString(req.Details, bundle.RelationKeyApiObjectKey.String()) == "spiciness" &&
				pbtypes.GetString(req.Details, bundle.RelationKeyName.String()) == "Spiciness" &&
				pbtypes.GetInt64(req.Details, bundle.RelationKeyRelationFormat.String()) == int64(model.RelationFormat_number)
		})).Return(&pb.RpcObjectCreateRelationResponse{
			ObjectId: "rel-spiciness", Key: "6a7663db61fab21cd4b9e745",
			Error: &pb.RpcObjectCreateRelationResponseError{Code: pb.RpcObjectCreateRelationResponseError_NULL},
		})
		var createdDetails *pb.RpcObjectCreateObjectTypeRequest
		fx.mwMock.EXPECT().ObjectCreateObjectType(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, req *pb.RpcObjectCreateObjectTypeRequest) *pb.RpcObjectCreateObjectTypeResponse {
				createdDetails = req
				return &pb.RpcObjectCreateObjectTypeResponse{
					ObjectId: "type-workout",
					Error:    &pb.RpcObjectCreateObjectTypeResponseError{Code: pb.RpcObjectCreateObjectTypeResponseError_NULL},
				}
			})
		fx.expectEtagRead("type-workout")

		// when
		result, err := fx.CreateType(context.Background(), testSpaceId, []byte(`{"kind":"object_type","properties":{"name":"Workout"},"type_settings":{"api_key":"workout","property_definitions":[{"property":"severity","section":"featured"},{"property":"spiciness","name":"Spiciness","format":"number"}],"layout":"todo"}}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "type-workout", result.Id)
		assert.Equal(t, "workout", result.Key)
		require.NotNil(t, result.Created)
		require.Len(t, result.Created.Properties, 1, "only the unknown key is created")
		assert.Equal(t, "spiciness", result.Created.Properties[0].Key)

		require.NotNil(t, createdDetails)
		details := createdDetails.Details
		assert.Empty(t, pbtypes.GetString(details, bundle.RelationKeyUniqueKey.String()),
			"the document key must not become the uniqueKey — objectcreator mints a BSON (ADDRESSING §7.5)")
		assert.Equal(t, "workout", pbtypes.GetString(details, bundle.RelationKeyApiObjectKey.String()))
		assert.Equal(t, "Workout", pbtypes.GetString(details, bundle.RelationKeyName.String()))
		assert.Equal(t, int64(model.ObjectType_todo), pbtypes.GetInt64(details, bundle.RelationKeyRecommendedLayout.String()),
			"the layout NAME maps to the stored enum")
		assert.Equal(t, []string{"rel-severity"}, pbtypes.GetStringList(details, bundle.RelationKeyRecommendedFeaturedRelations.String()))
		assert.Equal(t, []string{"rel-spiciness"}, pbtypes.GetStringList(details, bundle.RelationKeyRecommendedRelations.String()))
		assert.Empty(t, pbtypes.GetString(details, "id"), "the minted document id never travels into the RPC")
	})

	t.Run("all-featured typeProperties keep the featured list (regular seeded)", func(t *testing.T) {
		// FillRecommendedRelations detects "already filled" by the FIRST
		// entry of recommendedRelations; an empty regular section would send
		// it down the layout-defaults path and clobber the featured list.
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String("rel-createdDate"),
				bundle.RelationKeyRelationKey:    domain.String("createdDate"),
				bundle.RelationKeyName:           domain.String("Created date"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			},
			{
				bundle.RelationKeyId:             domain.String("rel-creator"),
				bundle.RelationKeyRelationKey:    domain.String("creator"),
				bundle.RelationKeyName:           domain.String("Creator"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			},
			{
				bundle.RelationKeyId:             domain.String("rel-links"),
				bundle.RelationKeyRelationKey:    domain.String("links"),
				bundle.RelationKeyName:           domain.String("Links"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			},
		})
		var createdDetails *pb.RpcObjectCreateObjectTypeRequest
		fx.mwMock.EXPECT().ObjectCreateObjectType(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, req *pb.RpcObjectCreateObjectTypeRequest) *pb.RpcObjectCreateObjectTypeResponse {
				createdDetails = req
				return &pb.RpcObjectCreateObjectTypeResponse{
					ObjectId: "type-workout",
					Error:    &pb.RpcObjectCreateObjectTypeResponseError{Code: pb.RpcObjectCreateObjectTypeResponseError_NULL},
				}
			})
		fx.expectEtagRead("type-workout")

		// when
		_, err := fx.CreateType(context.Background(), testSpaceId, []byte(`{"kind":"object_type","type_settings":{"api_key":"workout","property_definitions":[{"property":"severity","section":"featured"}]}}`), false, true)

		// then
		require.NoError(t, err)
		details := createdDetails.Details
		assert.Equal(t, []string{"rel-severity"}, pbtypes.GetStringList(details, bundle.RelationKeyRecommendedFeaturedRelations.String()),
			"the document's featured list survives")
		assert.Equal(t, []string{"rel-createdDate", "rel-creator", "rel-links"},
			pbtypes.GetStringList(details, bundle.RelationKeyRecommendedRelations.String()),
			"the empty regular section is seeded with the system defaults")
	})

	t.Run("dry run reports would-be properties without creating", func(t *testing.T) {
		// given: no RPC expectations — any call fails the test
		fx := newV2Fixture(t)

		// when
		result, err := fx.CreateType(context.Background(), testSpaceId, []byte(`{"kind":"object_type","type_settings":{"api_key":"workout","property_definitions":[{"property":"spiciness","format":"number"}]}}`), true, true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		require.NotNil(t, result.Created)
		require.Len(t, result.Created.Properties, 1)
		assert.Equal(t, "spiciness", result.Created.Properties[0].Key)
	})

	t.Run("a pasted GET-type read body creates — etag and warnings are stripped", func(t *testing.T) {
		// this pass taught GetType to serve etag (the ?ids= threading), but
		// CreateType never got normalizeCreateBody — so POST types 400ed on
		// the etag of its own read while POST objects stripped the same
		// field. Dry run: no RPC expectations, any call fails the test.
		fx := newV2Fixture(t)

		result, err := fx.CreateType(context.Background(), testSpaceId, []byte(`{"kind":"object_type","etag":"abcd1234","warnings":[{"message":"from the read"}],"type_settings":{"api_key":"workout","property_definitions":[{"property":"spiciness","format":"number"}]}}`), true, true)

		require.NoError(t, err, "a GET-type body must create without hand-stripping envelope fields")
		assert.True(t, result.DryRun)
	})

	t.Run("a ?block= subtree read is refused by name, not as an unknown field", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateType(context.Background(), testSpaceId, []byte(`{"kind":"object_type","subtree":true,"type_settings":{"api_key":"workout","property_definitions":[{"property":"spiciness","format":"number"}]}}`), true, true)

		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/subtree", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "subtree read", "the refusal names the partial-read marker")
	})

	t.Run("bundled type key is rejected", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateType(context.Background(), testSpaceId,
			[]byte(`{"kind":"object_type","type_settings":{"api_key":"task"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/type_settings/api_key", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `the built-in type "Task"`)
	})

	t.Run("existing type key is rejected with PATCH steering", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t)

		// when
		_, err := fx.CreateType(context.Background(), testSpaceId,
			[]byte(`{"kind":"object_type","type_settings":{"api_key":"chore"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Hint, "PATCH /v2/spaces/"+testSpaceId+"/types/chore")
	})

	t.Run("blocks on a type document are rejected explicitly", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateType(context.Background(), testSpaceId,
			[]byte(`{"kind":"object_type","blocks":[{"type":"dataview"}],"type_settings":{"api_key":"workout"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/blocks", apiErr.Issues[0].Path)
	})

	t.Run("wrong kind is rejected", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateType(context.Background(), testSpaceId,
			[]byte(`{"kind":"page","key":"workout"}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
	})

}

func TestV2UpdateType(t *testing.T) {
	t.Run("patch updates details and rebuilds recommended lists", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t)
		var setDetails *pb.RpcObjectSetDetailsRequest
		fx.mwMock.EXPECT().ObjectSetDetails(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, req *pb.RpcObjectSetDetailsRequest) *pb.RpcObjectSetDetailsResponse {
				setDetails = req
				return &pb.RpcObjectSetDetailsResponse{Error: &pb.RpcObjectSetDetailsResponseError{Code: pb.RpcObjectSetDetailsResponseError_NULL}}
			})
		fx.expectEtagRead("type-chore")

		// when
		result, err := fx.UpdateType(context.Background(), testSpaceId, "chore", "", []byte(`{
			"properties":{"name":"Chores"},
			"type_settings":{"property_definitions":[{"property":"severity","section":"featured"}]}}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "type-chore", result.Id)
		require.NotNil(t, setDetails)
		assert.Equal(t, "type-chore", setDetails.ContextId)
		byKey := map[string]*types.Value{}
		for _, d := range setDetails.Details {
			byKey[d.Key] = d.Value
		}
		require.Contains(t, byKey, "name")
		assert.Equal(t, "Chores", byKey["name"].GetStringValue())
		require.Contains(t, byKey, bundle.RelationKeyRecommendedFeaturedRelations.String())
		require.Contains(t, byKey, bundle.RelationKeyRecommendedRelations.String())
	})

	// The wire spelling the swagger, the served type schema, the hint text and
	// SPEC all teach. `name` folds identically in both vocabularies, which is
	// why the subtest above stayed green while two of this surface's four
	// fields were dead: the map is keyed by the wire spelling and the value was
	// read back with the stored one. Any fixture here must use a key the two
	// vocabularies SPELL DIFFERENTLY.
	t.Run("the slug spellings the surface teaches actually work", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			body      string
			detailKey string
			want      *types.Value
		}{
			// §2b: the icon is the typed envelope member, and the format's own
			// importer decides which stored key a variant sets
			{"icon", `{"icon":{"format":"emoji","emoji":"✅"}}`, "iconEmoji", pbtypes.String("✅")},
			// §2a: the layout lives in type_settings, and still takes a NAME
			{"type_settings.layout", `{"type_settings":{"layout":"todo"}}`, "recommendedLayout", pbtypes.Int64(int64(model.ObjectType_todo))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				fx := newV2Fixture(t)
				fx.addTaskType(t)
				var setDetails *pb.RpcObjectSetDetailsRequest
				fx.mwMock.EXPECT().ObjectSetDetails(mock.Anything, mock.Anything).
					RunAndReturn(func(ctx context.Context, req *pb.RpcObjectSetDetailsRequest) *pb.RpcObjectSetDetailsResponse {
						setDetails = req
						return &pb.RpcObjectSetDetailsResponse{Error: &pb.RpcObjectSetDetailsResponseError{Code: pb.RpcObjectSetDetailsResponseError_NULL}}
					})
				fx.expectEtagRead("type-chore")

				// when
				_, err := fx.UpdateType(context.Background(), testSpaceId, "chore", "", []byte(tc.body), false, true)

				// then
				require.NoError(t, err)
				require.NotNil(t, setDetails)
				require.Len(t, setDetails.Details, 1)
				assert.Equal(t, tc.detailKey, setDetails.Details[0].Key, "the STORED spelling reaches the store")
				assert.Equal(t, tc.want, setDetails.Details[0].Value)
			})
		}
	})

	t.Run("a rejection names the caller's own spelling", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addTaskType(t)

		// when
		_, err := fx.UpdateType(context.Background(), testSpaceId, "chore",
			"", []byte(`{"properties":{"recommended_layout":"frobnicate"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/properties/recommended_layout", apiErr.Issues[0].Path,
			"an issue path naming a key the request never sent is unactionable")
	})

	t.Run("non-updatable property key is rejected", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t)

		// when
		_, err := fx.UpdateType(context.Background(), testSpaceId, "chore",
			"", []byte(`{"properties":{"uniqueKey":"ot-hack"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/properties/uniqueKey", apiErr.Issues[0].Path)
	})

	t.Run("unknown type is a 404", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.UpdateType(context.Background(), testSpaceId, "ghost", "", []byte(`{}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
	})
}

func TestV2DeleteType(t *testing.T) {
	t.Run("delete archives the type object", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t)
		fx.expectSchemaArchive("type-chore")

		// when
		result, err := fx.DeleteType(context.Background(), testSpaceId, "chore", false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "type-chore", result.Id)
		assert.Equal(t, "chore", result.Key)
	})

	t.Run("dry run does not archive", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addTaskType(t)
		fx.expectNotInBin("type-chore")

		// when
		result, err := fx.DeleteType(context.Background(), testSpaceId, "chore", true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
	})
}

func TestV2CreateProperty(t *testing.T) {
	t.Run("create with options", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		const mintedKey = "6a7663db61fab21cd4b9e745"
		fx.mwMock.EXPECT().ObjectCreateRelation(mock.Anything, mock.MatchedBy(func(req *pb.RpcObjectCreateRelationRequest) bool {
			// the caller's key becomes the apiObjectKey slug; the stored
			// relation key is minted downstream (ADDRESSING §7.5)
			return pbtypes.GetString(req.Details, bundle.RelationKeyRelationKey.String()) == "" &&
				pbtypes.GetString(req.Details, bundle.RelationKeyApiObjectKey.String()) == "vibe" &&
				pbtypes.GetInt64(req.Details, bundle.RelationKeyRelationFormat.String()) == int64(model.RelationFormat_status)
		})).Return(&pb.RpcObjectCreateRelationResponse{
			ObjectId: "rel-vibe", Key: mintedKey,
			Error: &pb.RpcObjectCreateRelationResponseError{Code: pb.RpcObjectCreateRelationResponseError_NULL},
		})
		fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.MatchedBy(func(req *pb.RpcObjectCreateRelationOptionRequest) bool {
			// options bind to the STORED (minted) relation key
			return pbtypes.GetString(req.Details, bundle.RelationKeyRelationKey.String()) == mintedKey &&
				pbtypes.GetString(req.Details, bundle.RelationKeyName.String()) == "Happy" &&
				pbtypes.GetString(req.Details, bundle.RelationKeyRelationOptionColor.String()) == "yellow"
		})).Return(&pb.RpcObjectCreateRelationOptionResponse{
			ObjectId: "opt-happy",
			Error:    &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL},
		})

		// when
		result, err := fx.CreateProperty(context.Background(), testSpaceId, v2model.CreatePropertyRequest{
			Key: "vibe", Name: "Mood", Format: "select",
			Options: []v2model.CreateOptionRequest{{Name: "Happy", Color: "yellow"}},
		}, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "rel-vibe", result.Id)
		assert.Equal(t, "vibe", result.Key)
		require.NotNil(t, result.Created)
		assert.Equal(t, []v2model.CreatedOption{{Property: "vibe", Name: "Happy"}}, result.Created.Options)
	})

	t.Run("M6: the advertised bounds are enforced, path-addressed", func(t *testing.T) {
		// the property kind's schema advertises key pattern/length, name
		// length and the options cap — without enforcement a strict-mode
		// agent is told bounds the endpoint never checks; no create RPC is
		// expected, so slipping through fails the test twice over
		fx := newV2Fixture(t)

		// the review's reproduced input: a key the pattern forbids
		_, err := fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Key: "my key!!", Name: "My key", Format: "text"}, false)
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/key", apiErr.Issues[0].Path)

		// a name over the advertised maxLength
		_, err = fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Name: strings.Repeat("x", maxV2NameLength+1), Format: "text"}, false)
		apiErr = v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/name", apiErr.Issues[0].Path)

		// more options than the advertised maxItems
		options := make([]v2model.CreateOptionRequest, maxV2PropertyOptions+1)
		for i := range options {
			options[i] = v2model.CreateOptionRequest{Name: fmt.Sprintf("o%d", i)}
		}
		_, err = fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Name: "Tags", Format: "multi_select", Options: options}, false)
		apiErr = v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/options", apiErr.Issues[0].Path)
	})

	t.Run("unknown format names the allowed set", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Name: "X", Format: "picklist"}, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/format", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "multi_select")
	})

	t.Run("options on a non-select format are rejected", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateProperty(context.Background(), testSpaceId, v2model.CreatePropertyRequest{
			Name: "X", Format: "number", Options: []v2model.CreateOptionRequest{{Name: "One"}},
		}, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/options", apiErr.Issues[0].Path)
	})

	t.Run("existing key is rejected", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)

		// when
		_, err := fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Key: "severity", Name: "Again", Format: "select"}, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/key", apiErr.Issues[0].Path)
	})

	t.Run("a name that mints a slug several properties answer to is refused with a repair that can be followed", func(t *testing.T) {
		// given: twin slugs (keys_input_test.go) — neither "update it" nor
		// "use the existing property" by that slug can be followed, since
		// addressing it is refused as ambiguous; the only repair is an
		// explicit key of the caller's own
		fx := slugSpaceFixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:           domain.String("rel-manual-twin"),
			bundle.RelationKeyRelationKey:  domain.String("6a7663db61fab21cd4b9e104"),
			bundle.RelationKeyApiObjectKey: domain.String("manual_property"),
			bundle.RelationKeyName:         domain.String("Manual property twin"),
		})

		for _, req := range []v2model.CreatePropertyRequest{
			{Name: "Manual property", Format: "text"},
			{Key: "manual_property", Name: "Again", Format: "text"},
		} {
			// when
			_, err := fx.CreateProperty(context.Background(), testSpaceId, req, false)

			// then
			apiErr := v2Err(t, err)
			require.Len(t, apiErr.Issues, 1)
			issue := apiErr.Issues[0]
			assert.Contains(t, issue.Hint, "several properties answer to \"manual_property\"")
			assert.Contains(t, issue.Hint, "pass an explicit different key")
			assert.NotContains(t, issue.Hint, "use the existing property", "that key cannot be addressed")
			assert.Empty(t, issue.SeeAlso, "no update reference: an update by that slug would be refused as ambiguous")
		}
	})

	t.Run("a built-in property's key is reserved, not offered for update", func(t *testing.T) {
		// given: createdDate is bundled and read-only — an update by its key
		// is refused, so the repair must not offer one
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Key: "created_date", Name: "Again", Format: "date"}, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		issue := apiErr.Issues[0]
		assert.Contains(t, issue.Hint, "reserved by the built-in property")
		assert.NotContains(t, issue.Hint, "update it with")
		assert.Empty(t, issue.SeeAlso)
	})

	t.Run("a built-in property the space has not installed leaves its key free", func(t *testing.T) {
		// given: priority is bundled, and this space never installed it
		fx := newV2Fixture(t)

		// when
		result, err := fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Key: "priority", Name: "Priority", Format: "select"}, true)

		// then
		require.NoError(t, err)
		require.Len(t, result.Created.Properties, 1)
		assert.Equal(t, "priority", result.Created.Properties[0].Key)
	})

	t.Run("an installed built-in property's key stays its own", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-priority"),
			bundle.RelationKeyRelationKey:    domain.String("priority"),
			bundle.RelationKeyName:           domain.String("Priority"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_number)),
		})

		// when
		_, err := fx.CreateProperty(context.Background(), testSpaceId,
			v2model.CreatePropertyRequest{Key: "priority", Name: "Level", Format: "select"}, false)

		// then
		issue := v2Err(t, err).Issues[0]
		assert.Equal(t, `key "priority" is reserved by the built-in property "Priority" — pick a different key`, issue.Hint)
	})

	t.Run("dry run reports without creating", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		result, err := fx.CreateProperty(context.Background(), testSpaceId, v2model.CreatePropertyRequest{
			Key: "vibe", Name: "Mood", Format: "select",
			Options: []v2model.CreateOptionRequest{{Name: "Happy"}},
		}, true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		require.NotNil(t, result.Created)
		require.Len(t, result.Created.Properties, 1)
		require.Len(t, result.Created.Options, 1)
	})
}

func TestV2UpdateDeleteProperty(t *testing.T) {
	t.Run("update renames the property", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		newName := "Urgency"
		fx.mwMock.EXPECT().ObjectSetDetails(mock.Anything, mock.MatchedBy(func(req *pb.RpcObjectSetDetailsRequest) bool {
			return req.ContextId == "rel-severity" && len(req.Details) == 1 && req.Details[0].Key == "name"
		})).Return(&pb.RpcObjectSetDetailsResponse{Error: &pb.RpcObjectSetDetailsResponseError{Code: pb.RpcObjectSetDetailsResponseError_NULL}})

		// when
		result, err := fx.UpdateProperty(context.Background(), testSpaceId, "severity",
			v2model.UpdatePropertyRequest{Name: &newName}, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "rel-severity", result.Id)
	})

	t.Run("a case-variant key resolves through the fold layer", func(t *testing.T) {
		// §7.5a-3: the Title-Case guess folds onto the stored key and the
		// PATCH lands on the intended property
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.mwMock.EXPECT().ObjectSetDetails(mock.Anything, mock.MatchedBy(func(req *pb.RpcObjectSetDetailsRequest) bool {
			return req.ContextId == "rel-severity"
		})).Return(&pb.RpcObjectSetDetailsResponse{Error: &pb.RpcObjectSetDetailsResponseError{Code: pb.RpcObjectSetDetailsResponseError_NULL}})
		name := "X"

		result, err := fx.UpdateProperty(context.Background(), testSpaceId, "Severity",
			v2model.UpdatePropertyRequest{Name: &name}, false)

		require.NoError(t, err)
		assert.Equal(t, "rel-severity", result.Id)
	})

	t.Run("unknown property is a 404 listing the space's keys", func(t *testing.T) {
		// given: the not-found family lists candidates (§8.21) — a
		// candidate-less tip left a benchmarked small model with nothing to
		// act on
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		name := "X"

		// when: a genuine miss — no fold candidate either
		_, err := fx.UpdateProperty(context.Background(), testSpaceId, "sev",
			v2model.UpdatePropertyRequest{Name: &name}, false)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message, "known property keys: severity")
		assert.Contains(t, apiErr.Message, "did you mean severity?")
	})

	t.Run("delete archives the property object", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.expectSchemaArchive("rel-severity")

		// when
		result, err := fx.DeleteProperty(context.Background(), testSpaceId, "severity", false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "rel-severity", result.Id)
		assert.Empty(t, result.Warnings, "nothing holds or lists the property")
	})

	t.Run("delete says what it leaves behind, on the dry run too", func(t *testing.T) {
		// given: two objects hold a value of the property and one type lists it
		// (round-two eval F1: a silent 200 here is how a caller destroyed data)
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String("obj-a"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
				"severity":                       domain.String("opt-high"),
			},
			{
				bundle.RelationKeyId:             domain.String("obj-b"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
				"severity":                       domain.String("opt-low"),
			},
			{
				bundle.RelationKeyId:                   domain.String("type-chore"),
				bundle.RelationKeyResolvedLayout:       domain.Int64(int64(model.ObjectType_objectType)),
				bundle.RelationKeyName:                 domain.String("Chore"),
				bundle.RelationKeyUniqueKey:            domain.String("ot-chore"),
				bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-severity"}),
			},
		})

		fx.expectNotInBin("rel-severity")

		// when
		result, err := fx.DeleteProperty(context.Background(), testSpaceId, "severity", true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		require.Len(t, result.Warnings, 2)
		assert.Contains(t, result.Warnings[0].Message, `2 objects hold a value of "severity"`)
		assert.Contains(t, result.Warnings[0].Message, "set_properties would give no other object one", "a dry run deleted nothing")
		assert.Equal(t, "key", result.Warnings[0].Path)
		assert.Contains(t, result.Warnings[1].Message, `1 type lists "severity" (Chore)`)
		assert.Contains(t, result.Warnings[1].Message, "keep the entry", "the delete does not edit the type: the entry stays until taken off")
		assert.Equal(t, []v2model.Ref{v2model.RefGetOpSchema("remove_property")}, result.Warnings[1].SeeAlso)

		// and the real run carries the same warnings
		fx.expectSchemaArchive("rel-severity")
		real, err := fx.DeleteProperty(context.Background(), testSpaceId, "severity", false)
		require.NoError(t, err)
		assert.False(t, real.DryRun)
		require.Len(t, real.Warnings, 2)
	})

	t.Run("the warnings spell the key reads will serve, not the spelling the delete used", func(t *testing.T) {
		// given: deleted by display name; the values will read under "severity"
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("obj-a"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
			"severity":                       domain.String("opt-high"),
		}})

		fx.expectNotInBin("rel-severity")

		// when
		result, err := fx.DeleteProperty(context.Background(), testSpaceId, "Severity", true)

		// then
		require.NoError(t, err)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, `1 object holds a value of "severity"`)
		assert.NotContains(t, result.Warnings[0].Message, `"Severity"`)
	})
}

// expectSchemaArchive expects a real schema delete: the Bin read that finds
// the type or property not yet in the Bin, then the archive.
func (fx *v2Fixture) expectSchemaArchive(id string) {
	fx.expectNotInBin(id)
	fx.mwMock.EXPECT().ObjectSetIsArchived(mock.Anything, &pb.RpcObjectSetIsArchivedRequest{ContextId: id, IsArchived: true}).
		Return(&pb.RpcObjectSetIsArchivedResponse{Error: &pb.RpcObjectSetIsArchivedResponseError{Code: pb.RpcObjectSetIsArchivedResponseError_NULL}}).Once()
}

// expectNotInBin is the Bin read a schema delete makes before it acts, on
// the dry run and the real run alike.
func (fx *v2Fixture) expectNotInBin(id string) {
	fx.readerMock.EXPECT().InBin(mock.Anything, testSpaceId, id).Return(false, nil).Once()
}

// newSchemaDeleteFixture is a space where the type "chore" has two objects,
// one of them holds a value of the property "severity", and chore lists it.
func newSchemaDeleteFixture(t *testing.T) *v2Fixture {
	fx := newV2Fixture(t)
	fx.addSelectProperty(t)
	fx.addTaskType(t)
	fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
		{
			bundle.RelationKeyId:             domain.String("c1"),
			bundle.RelationKeyType:           domain.String("type-chore"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
			"severity":                       domain.String("opt-high"),
		},
		{
			bundle.RelationKeyId:             domain.String("c2"),
			bundle.RelationKeyType:           domain.String("type-chore"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
		},
	})
	return fx
}

// A schema delete speaks for the run it rides on. Both runs carry the same
// warnings, what the delete leaves behind; a dry run words them as what the
// delete would do, a real delete as what it did. Neither promises how reads
// will spell what is left: that depends on the read's key mode and on every
// other removed property or type, so the receipt says where the values and
// objects stay instead.
func TestV2SchemaDeleteSpeaksForTheRun(t *testing.T) {
	ctx := context.Background()
	holders := func(dryRun bool) v2model.Issue {
		if dryRun {
			return v2model.Issue{Path: "key", Message: `1 object holds a value of "severity"; after the delete those values would stay on the objects, readable and editable in place, but set_properties would give no other object one, until this same property is restored in the app (a new property with the same name is a different property)`}.
				WithHint(v2model.Plain("a dry run reports this without deleting"))
		}
		return v2model.Issue{Path: "key", Message: `1 object holds a value of "severity"; those values stay on the objects, readable and editable in place, but set_properties gives no other object one, until this same property is restored in the app (a new property with the same name is a different property)`}.
			WithHint(v2model.Plain("the property was moved to the Bin; to use it again, restore it from the Bin in the Anytype app"))
	}
	typeList := func(dryRun bool) v2model.Issue {
		message := `1 type lists "severity" (Chore); their property lists and views keep the entry until it is taken off them`
		if dryRun {
			message = `1 type lists "severity" (Chore); after the delete their property lists and views would keep the entry until it is taken off them`
		}
		return v2model.Issue{Path: "key", Message: message}.
			Hintf("take it off a type with the remove_property op (%s)", v2model.RefGetOpSchema("remove_property"))
	}

	t.Run("property delete", func(t *testing.T) {
		for _, dryRun := range []bool{false, true} {
			// given
			fx := newSchemaDeleteFixture(t)
			if dryRun {
				fx.expectNotInBin("rel-severity")
			} else {
				fx.expectSchemaArchive("rel-severity")
			}
			want := []v2model.Issue{holders(dryRun), typeList(dryRun)}

			// when
			result, err := fx.DeleteProperty(ctx, testSpaceId, "severity", dryRun)

			// then
			require.NoError(t, err, "dryRun=%v", dryRun)
			assert.Equal(t, dryRun, result.DryRun)
			assert.Equal(t, want, result.Warnings, "dryRun=%v", dryRun)
		}
	})

	t.Run("type delete", func(t *testing.T) {
		cases := []struct {
			dryRun bool
			want   v2model.Issue
		}{
			{want: v2model.Issue{Path: "type", Message: `2 objects are of type "chore"; they keep it, but nothing new is created in it and it is not listed or filterable, until this same type is restored in the app`}.
				WithHint(v2model.Plain("the type was moved to the Bin; to use it again, restore it from the Bin in the Anytype app"))},
			{dryRun: true, want: v2model.Issue{Path: "type", Message: `2 objects are of type "chore"; after the delete they would keep it, but nothing new could be created in it and it would not be listed or filterable, until this same type is restored in the app`}.
				WithHint(v2model.Plain("a dry run reports this without deleting; to keep the type usable, keep it"))},
		}
		for _, tc := range cases {
			// given
			fx := newSchemaDeleteFixture(t)
			if tc.dryRun {
				fx.expectNotInBin("type-chore")
			} else {
				fx.expectSchemaArchive("type-chore")
			}

			// when
			result, err := fx.DeleteType(ctx, testSpaceId, "chore", tc.dryRun)

			// then
			require.NoError(t, err, "dryRun=%v", tc.dryRun)
			assert.Equal(t, tc.dryRun, result.DryRun)
			assert.Equal(t, []v2model.Issue{tc.want}, result.Warnings, "dryRun=%v", tc.dryRun)
		}
	})

	t.Run("a recreated slug changes nothing the receipt promises", func(t *testing.T) {
		// given: "severity" was deleted once and recreated under the same
		// slug, and an object holds a value of the replacement. Which key
		// reads spell the values by after the second delete depends on the
		// read's key mode and on the removed twin, so the receipt names none
		const oldKey, newKey = "6a8f2c1d9e4b7a3f5c2d8e01", "6a8f2c1d9e4b7a3f5c2d8e02"
		for _, dryRun := range []bool{false, true} {
			fx := newV2Fixture(t)
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId: domain.String("rel-sev-old"), bundle.RelationKeyRelationKey: domain.String(oldKey),
				bundle.RelationKeyApiObjectKey: domain.String("severity"), bundle.RelationKeyName: domain.String("Severity"),
				bundle.RelationKeyIsArchived: domain.Bool(true),
			})
			fx.addRelation(t, testSpaceId, objectstore.TestObject{
				bundle.RelationKeyId: domain.String("rel-sev-new"), bundle.RelationKeyRelationKey: domain.String(newKey),
				bundle.RelationKeyApiObjectKey: domain.String("severity"), bundle.RelationKeyName: domain.String("Severity"),
			})
			fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
				bundle.RelationKeyId:             domain.String("holder"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
				domain.RelationKey(newKey):       domain.String("high"),
			}})
			if dryRun {
				fx.expectNotInBin("rel-sev-new")
			} else {
				fx.expectSchemaArchive("rel-sev-new")
			}
			want := []v2model.Issue{holders(dryRun)}

			// when
			result, err := fx.DeleteProperty(ctx, testSpaceId, "severity", dryRun)

			// then
			require.NoError(t, err, "dryRun=%v", dryRun)
			assert.Equal(t, want, result.Warnings, "dryRun=%v", dryRun)
		}
	})

	t.Run("an unnamed type listing the property is spelled by its served key, not its unique key", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:                   domain.String("type-gizmo"),
			bundle.RelationKeyUniqueKey:            domain.String("ot-6aad7fbf61fab205fe53c2f1"),
			bundle.RelationKeyApiObjectKey:         domain.String("gizmo"),
			bundle.RelationKeyRecommendedRelations: domain.StringList([]string{"rel-severity"}),
		})
		fx.expectNotInBin("rel-severity")

		// when
		result, err := fx.DeleteProperty(ctx, testSpaceId, "severity", true)

		// then
		require.NoError(t, err)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, `1 type lists "severity" (gizmo)`)
		assert.NotContains(t, result.Warnings[0].Message, "ot-")
	})
}

// Heart's archive skips the system types and properties its own features
// depend on and still answers success, so a delete of one would report a
// Bin move that never happened. Both runs refuse it up front, addressed at
// the route's own parameter.
func TestV2SchemaDeleteRefusesSystemTargets(t *testing.T) {
	ctx := context.Background()
	newFx := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:        domain.String("type-page"),
			bundle.RelationKeyUniqueKey: domain.String("ot-page"),
			bundle.RelationKeyName:      domain.String("Page"),
		})
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:          domain.String("rel-name"),
			bundle.RelationKeyRelationKey: domain.String("name"),
			bundle.RelationKeyName:        domain.String("Name"),
		})
		return fx
	}
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("the system type page, dryRun=%v", dryRun), func(t *testing.T) {
			// given: no Bin read or archive expectation, so reaching either
			// fails the test
			fx := newFx(t)
			want := v2model.NewError(http.StatusForbidden, v2model.CodeForbidden,
				`type "page" is built into Anytype and cannot be deleted`,
				v2model.Issue{Path: "type", Message: "the app's own features depend on this type"})

			// when
			_, err := fx.DeleteType(ctx, testSpaceId, "page", dryRun)

			// then
			assert.Equal(t, want, v2Err(t, err))
		})
		t.Run(fmt.Sprintf("the system property name, dryRun=%v", dryRun), func(t *testing.T) {
			// given
			fx := newFx(t)
			want := v2model.NewError(http.StatusForbidden, v2model.CodeForbidden,
				`property "name" is built into Anytype and cannot be deleted`,
				v2model.Issue{Path: "key", Message: "the app's own features depend on this property"})

			// when
			_, err := fx.DeleteProperty(ctx, testSpaceId, "name", dryRun)

			// then
			assert.Equal(t, want, v2Err(t, err))
		})
	}
}

// statefulBin is a Bin whose membership follows the archive RPC, the way the
// real one does: the archive adds the target, and a restore elsewhere can
// take it out again.
type statefulBin struct {
	mu    sync.Mutex
	in    map[string]bool
	calls int
}

func (b *statefulBin) wire(fx *v2Fixture, afterArchive func(b *statefulBin, id string)) {
	fx.readerMock.EXPECT().InBin(mock.Anything, testSpaceId, mock.Anything).RunAndReturn(
		func(_ context.Context, _ string, id string) (bool, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.in[id], nil
		}).Maybe()
	fx.mwMock.EXPECT().ObjectSetIsArchived(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, req *pb.RpcObjectSetIsArchivedRequest) *pb.RpcObjectSetIsArchivedResponse {
			b.mu.Lock()
			b.calls++
			b.in[req.ContextId] = req.IsArchived
			b.mu.Unlock()
			if afterArchive != nil {
				afterArchive(b, req.ContextId)
			}
			return &pb.RpcObjectSetIsArchivedResponse{Error: &pb.RpcObjectSetIsArchivedResponseError{Code: pb.RpcObjectSetIsArchivedResponseError_NULL}}
		}).Maybe()
}

// A schema delete reads the Bin before it acts. The index row that resolves
// the type or property as live trails the archive, so a delete repeated
// before the index catches up would archive again and claim another move;
// the Bin itself says it is already there, which is the documented 404.
func TestV2SchemaDeleteReadsTheBinFirst(t *testing.T) {
	ctx := context.Background()
	inBinRefusal := func(kind, param, spelling string) *v2model.Error {
		return v2model.NotFound(fmt.Sprintf("%s %q is already deleted: it is in the Bin", kind, spelling),
			v2model.Issue{Path: param, Message: "restore it from the Bin in the Anytype app to use it again"})
	}
	deletes := []struct {
		name, id string
		call     func(fx *v2Fixture, dryRun bool) error
		refusal  *v2model.Error
	}{
		{
			name: "type", id: "type-chore",
			call: func(fx *v2Fixture, dryRun bool) error {
				_, err := fx.DeleteType(ctx, testSpaceId, "chore", dryRun)
				return err
			},
			refusal: inBinRefusal("type", "type", "chore"),
		},
		{
			name: "property", id: "rel-severity",
			call: func(fx *v2Fixture, dryRun bool) error {
				_, err := fx.DeleteProperty(ctx, testSpaceId, "severity", dryRun)
				return err
			},
			refusal: inBinRefusal("property", "key", "severity"),
		},
	}
	for _, d := range deletes {
		t.Run("a "+d.name+" deleted again before the index catches up is a 404, archived once", func(t *testing.T) {
			// given: the index still says live after the first delete
			fx := newSchemaDeleteFixture(t)
			bin := &statefulBin{in: map[string]bool{}}
			bin.wire(fx, nil)

			// when
			first := d.call(fx, false)
			again := d.call(fx, false)
			preview := d.call(fx, true)

			// then
			require.NoError(t, first)
			assert.Equal(t, d.refusal, v2Err(t, again))
			assert.Equal(t, d.refusal, v2Err(t, preview), "a dry run reads the same Bin")
			assert.Equal(t, 1, bin.calls)
		})

		t.Run("a "+d.name+" restored right after its archive still answers the delete that happened", func(t *testing.T) {
			// given: the app restores the target between the archive and any
			// later read
			fx := newSchemaDeleteFixture(t)
			bin := &statefulBin{in: map[string]bool{}}
			bin.wire(fx, func(b *statefulBin, id string) {
				b.mu.Lock()
				b.in[id] = false
				b.mu.Unlock()
			})

			// when
			err := d.call(fx, false)

			// then
			require.NoError(t, err)
			assert.Equal(t, 1, bin.calls)
		})

		t.Run("a "+d.name+" delete whose Bin read fails is an error, never a guess", func(t *testing.T) {
			for _, dryRun := range []bool{false, true} {
				// given: no archive expectation, so an archive fails the test
				fx := newSchemaDeleteFixture(t)
				fx.readerMock.EXPECT().InBin(mock.Anything, testSpaceId, d.id).Return(false, errors.New("bin unavailable")).Once()

				// when
				err := d.call(fx, dryRun)

				// then
				require.Error(t, err, "dryRun=%v", dryRun)
				assert.Contains(t, err.Error(), "bin unavailable", "dryRun=%v", dryRun)
				var apiErr *v2model.Error
				assert.False(t, errors.As(err, &apiErr), "an infrastructure failure is a 500, not a shaped refusal")
			}
		})
	}
}

// A space rebuilding on restart can still publish its previous Ok, so a
// schema dry run decides from the load itself, without waiting for it: it
// leaves the Bin unopened (opening it would wait for the load) and says the
// index it answered from can be incomplete, from that same decision.
func TestV2SchemaDeleteDryRunOfALoadingSpaceWhoseViewSaysOk(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		call func(fx *v2Fixture) (*v2model.CreateResult, error)
	}{
		{"type", func(fx *v2Fixture) (*v2model.CreateResult, error) {
			return fx.DeleteType(ctx, testSpaceId, "chore", true)
		}},
		{"property", func(fx *v2Fixture) (*v2model.CreateResult, error) {
			return fx.DeleteProperty(ctx, testSpaceId, "severity", true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: no Bin read expectation, so opening the Bin fails the test
			fx := newSchemaDeleteFixture(t)
			loads := fx.withLoadingSpace(testSpaceId)
			require.Empty(t, fx.LoadingSpaceWarnings(ctx, testSpaceId), "the view says Ok")
			loading := spaceLoadingWarning(fx.servedSpaceRef(ctx, testSpaceId))

			// when
			result, err := tc.call(fx)

			// then
			require.NoError(t, err)
			assert.True(t, result.DryRun)
			assert.Contains(t, result.Warnings, loading)
			assert.Empty(t, loads.waitedFor(), "the readiness probe does not wait")
		})
	}
}
