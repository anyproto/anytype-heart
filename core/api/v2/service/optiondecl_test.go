package v2service

import (
	"context"
	"testing"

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

// countMints counts the property and option create RPCs a request made.
func countMints(fx *v2Fixture) (properties, options int) {
	for _, call := range fx.mwMock.Calls {
		switch call.Method {
		case "ObjectCreateRelation":
			properties++
		case "ObjectCreateRelationOption":
			options++
		}
	}
	return properties, options
}

func (fx *v2Fixture) addPlantType(t *testing.T) {
	t.Helper()
	fx.addType(t, testSpaceId, objectstore.TestObject{
		bundle.RelationKeyId:           domain.String("type-plant"),
		bundle.RelationKeyUniqueKey:    domain.String("ot-plant"),
		bundle.RelationKeyApiObjectKey: domain.String("plant"),
		bundle.RelationKeyName:         domain.String("Plant"),
	})
}

// TestV2DuplicateOptionNamesAreRefused: an option's name is its address, so a
// request that declares one name twice for a property is refused on every
// path that creates options, naming where the name was declared first, and
// nothing is created.
func TestV2DuplicateOptionNamesAreRefused(t *testing.T) {
	ctx := context.Background()
	const twice = `[{"name":"Open"},{"name":"Done","color":"lime"},{"name":"Done","color":"red"}]`

	refused := func(t *testing.T, fx *v2Fixture, err error, path, first string) {
		t.Helper()
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, path, apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `"Done"`)
		assert.Contains(t, apiErr.Issues[0].Message, "already declared at "+first)
		properties, options := countMints(fx)
		assert.Zero(t, properties, "no property is created")
		assert.Zero(t, options, "no option is created")
	}

	t.Run("create_property", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.mintIntoStore(t)

		_, err := fx.CreateProperty(ctx, testSpaceId, v2model.CreatePropertyRequest{
			Name: "Stage", Format: "select",
			Options: []v2model.CreateOptionRequest{{Name: "Open"}, {Name: "Done", Color: "lime"}, {Name: "Done", Color: "red"}},
		}, false)

		refused(t, fx, err, "/options/2/name", "/options/1/name")
	})

	t.Run("create_type property_definitions", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.mintIntoStore(t)

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Screening","property_definitions":[`+
			`{"name":"Stage","format":"select","options":`+twice+`}]}`), false, true)

		// the format refuses the document before the API's guard runs
		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/property_definitions/0/options/2", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `duplicate option "Done"`)
		properties, options := countMints(fx)
		assert.Zero(t, properties)
		assert.Zero(t, options)
	})

	t.Run("update_type property_definitions", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.mintIntoStore(t)
		fx.addPlantType(t)

		_, err := fx.UpdateType(ctx, testSpaceId, "plant", "", []byte(`{"type_settings":{"property_definitions":[`+
			`{"name":"Stage","format":"select","options":`+twice+`}]}}`), false, true)

		refused(t, fx, err, "/type_settings/property_definitions/0/options/2/name", "/type_settings/property_definitions/0/options/1/name")
	})

	t.Run("update_type add_property", func(t *testing.T) {
		fx := newTypeOpsFixture(t)
		fx.mintIntoStore(t)

		_, err := fx.UpdateType(ctx, testSpaceId, "plant", "",
			opsBody(`{"op":"add_property","property":"Stage","format":"select","options":`+twice+`}`), false, true)

		refused(t, fx, err, "/ops/0/options/2/name", "/ops/0/options/1/name")
	})

	t.Run("update_type: two ops declaring one name for a property", func(t *testing.T) {
		fx := newTypeOpsFixture(t)
		fx.mintIntoStore(t)

		_, err := fx.UpdateType(ctx, testSpaceId, "plant", "", opsBody(
			`{"op":"add_property","property":"Stage","format":"select","options":[{"name":"Done"}]}`,
			`{"op":"add_property","property":"Stage","options":[{"name":"Done","color":"red"}]}`), false, true)

		refused(t, fx, err, "/ops/1/options/0/name", "/ops/0/options/0/name")
	})

	t.Run("update_type: one property under two spellings", func(t *testing.T) {
		// harvest_stage and "Harvest stage" are the same property; its
		// options are declared once
		fx := newV2Fixture(t)
		fx.mintIntoStore(t)
		fx.addPlantType(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("rel-harvest"),
			bundle.RelationKeyUniqueKey:      domain.String("rel-6a7663db61fab21cd4b9e7ff"),
			bundle.RelationKeyRelationKey:    domain.String("6a7663db61fab21cd4b9e7ff"),
			bundle.RelationKeyApiObjectKey:   domain.String("harvest_stage"),
			bundle.RelationKeyName:           domain.String("Harvest stage"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		}})

		_, err := fx.UpdateType(ctx, testSpaceId, "plant", "", []byte(`{"type_settings":{"property_definitions":[`+
			`{"property":"harvest_stage","options":[{"name":"Done","color":"lime"}]},`+
			`{"property":"Harvest stage","options":[{"name":"Done","color":"red"}]}]}}`), false, true)

		refused(t, fx, err, "/type_settings/property_definitions/1/options/0/name", "/type_settings/property_definitions/0/options/0/name")
	})

	t.Run("a dry run refuses as the real run does", func(t *testing.T) {
		fx := newTypeOpsFixture(t)

		_, err := fx.UpdateType(ctx, testSpaceId, "plant", "",
			opsBody(`{"op":"add_property","property":"Stage","format":"select","options":`+twice+`}`), true, true)

		refused(t, fx, err, "/ops/0/options/2/name", "/ops/0/options/1/name")
	})

	t.Run("create_missing_options on a write reuses the option a name has", func(t *testing.T) {
		// a value names an option; it never declares a second one. An
		// existing name resolves to its option, and a new name listed twice
		// is created once.
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.mintIntoStore(t)
		fx.expectMutate(editRead(t, boardDoc), "headB")

		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"stage":"Watched"}}`,
				`{"op":"insert_view","name":"New","set":{"filters":[{"property":"stage","condition":"in","value":["Rewatch","Rewatch","Watched"]}]}}`),
			"", false, true)

		require.NoError(t, err)
		require.Len(t, fx.optionCreates, 1)
		assert.Equal(t, "Rewatch", pbtypes.GetString(fx.optionCreates[0].Details, bundle.RelationKeyName.String()))
	})
}

// TestV2DeclaredOptionsNeedAnEffectiveSelectFormat: a property a type request
// creates with options but no format would be a text property, which holds
// no options; the request is refused before anything is created.
func TestV2DeclaredOptionsNeedAnEffectiveSelectFormat(t *testing.T) {
	ctx := context.Background()

	for name, call := range map[string]func(fx *v2Fixture) error{
		"create_type": func(fx *v2Fixture) error {
			_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Screening","property_definitions":[`+
				`{"name":"Stagecode","options":[{"name":"Done"}]}]}`), false, true)
			return err
		},
		"update_type": func(fx *v2Fixture) error {
			fx.addPlantType(t)
			_, err := fx.UpdateType(ctx, testSpaceId, "plant", "", []byte(`{"type_settings":{"property_definitions":[`+
				`{"name":"Stagecode","options":[{"name":"Done"}]}]}}`), false, true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newV2Fixture(t)
			fx.mintIntoStore(t)

			err := call(fx)

			apiErr := v2Err(t, err)
			assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
			require.NotEmpty(t, apiErr.Issues)
			assert.Contains(t, apiErr.Issues[0].Message, "no format")
			assert.Contains(t, apiErr.Issues[0].Hint, `"format"`)
			properties, options := countMints(fx)
			assert.Zero(t, properties)
			assert.Zero(t, options)
		})
	}

	t.Run("an existing select property needs no format", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.addPlantType(t)
		fx.captureTypeDetails()

		_, err := fx.UpdateType(ctx, testSpaceId, "plant", "", []byte(`{"type_settings":{"property_definitions":[`+
			`{"property":"stage","options":[{"name":"Watched"}]}]}}`), true, false)

		require.NoError(t, err)
	})
}

// TestV2MintedPropertyKeyComesFromTheCreate: the options declared with a new
// property are created against the key the property create returned, so an
// index that has not caught up with the new property does not strand it
// without its options.
func TestV2MintedPropertyKeyComesFromTheCreate(t *testing.T) {
	// given: the create answers with the stored key and the index has no row
	fx := newTypeOpsFixture(t)
	fx.mwMock.EXPECT().ObjectCreateRelation(mock.Anything, mock.Anything).Return(&pb.RpcObjectCreateRelationResponse{
		ObjectId: "rel-stage", Key: "6a7663db61fab21cd4b9e7aa",
		Error: &pb.RpcObjectCreateRelationResponseError{Code: pb.RpcObjectCreateRelationResponseError_NULL},
	})
	var optionKeys []string
	fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, req *pb.RpcObjectCreateRelationOptionRequest) *pb.RpcObjectCreateRelationOptionResponse {
			optionKeys = append(optionKeys, pbtypes.GetString(req.Details, bundle.RelationKeyRelationKey.String()))
			return &pb.RpcObjectCreateRelationOptionResponse{ObjectId: "opt-" + pbtypes.GetString(req.Details, bundle.RelationKeyName.String()),
				Error: &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL}}
		})
	fx.captureTypeDetails()
	fx.expectTypeViewEdit(typeReadWithViews(viewWithColumns("v-a", "All", "name", "location", "sun_needs", "water_needs")))

	// when
	result, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "",
		opsBody(`{"op":"add_property","property":"Stage","format":"select","options":[{"name":"Open"},{"name":"Done"}]}`), false, false)

	// then
	require.NoError(t, err)
	assert.Equal(t, []string{"6a7663db61fab21cd4b9e7aa", "6a7663db61fab21cd4b9e7aa"}, optionKeys)
	require.NotNil(t, result.Created)
	assert.Len(t, result.Created.Options, 2)
}
