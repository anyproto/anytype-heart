package v2service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// mintIntoStore wires the two create RPCs the way the middleware behaves for
// what these tests read back: a minted property or option is a store row the
// next read finds. Properties get a bson-shaped stored key and keep the slug
// they were asked for; options get "opt-" + their name.
func (fx *v2Fixture) mintIntoStore(t *testing.T) {
	t.Helper()
	minted := 0
	fx.mwMock.EXPECT().ObjectCreateRelation(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, req *pb.RpcObjectCreateRelationRequest) *pb.RpcObjectCreateRelationResponse {
			minted++
			id := fmt.Sprintf("rel-minted%d", minted)
			key := fmt.Sprintf("6a7663db61fab21cd4b9e7%02d", minted)
			fx.objectStore.AddObjects(t, req.SpaceId, []objectstore.TestObject{{
				bundle.RelationKeyId:             domain.String(id),
				bundle.RelationKeyUniqueKey:      domain.String("rel-" + key),
				bundle.RelationKeyRelationKey:    domain.String(key),
				bundle.RelationKeyApiObjectKey:   domain.String(pbtypes.GetString(req.Details, bundle.RelationKeyApiObjectKey.String())),
				bundle.RelationKeyName:           domain.String(pbtypes.GetString(req.Details, bundle.RelationKeyName.String())),
				bundle.RelationKeyRelationFormat: domain.Int64(pbtypes.GetInt64(req.Details, bundle.RelationKeyRelationFormat.String())),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			}})
			return &pb.RpcObjectCreateRelationResponse{ObjectId: id, Key: key,
				Error: &pb.RpcObjectCreateRelationResponseError{Code: pb.RpcObjectCreateRelationResponseError_NULL}}
		}).Maybe()
	fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, req *pb.RpcObjectCreateRelationOptionRequest) *pb.RpcObjectCreateRelationOptionResponse {
			fx.optionCreates = append(fx.optionCreates, req)
			name := pbtypes.GetString(req.Details, bundle.RelationKeyName.String())
			id := "opt-" + strings.ToLower(name)
			row := objectstore.TestObject{
				bundle.RelationKeyId:             domain.String(id),
				bundle.RelationKeyRelationKey:    domain.String(pbtypes.GetString(req.Details, bundle.RelationKeyRelationKey.String())),
				bundle.RelationKeyName:           domain.String(name),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
			}
			// the creator keeps an orderId the request carries
			// (objectcreator.createRelationOption); the API sends none only
			// where no option of the property has one, and the creator then
			// sets none either
			if orderId := pbtypes.GetString(req.Details, bundle.RelationKeyOrderId.String()); orderId != "" {
				row[bundle.RelationKeyOrderId] = domain.String(orderId)
			}
			fx.objectStore.AddObjects(t, req.SpaceId, []objectstore.TestObject{row})
			return &pb.RpcObjectCreateRelationOptionResponse{ObjectId: id,
				Error: &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL}}
		}).Maybe()
}

// createdInOrderIdOrder lists the names of the created options by the
// orderId each was created with, requiring every one to carry one.
func createdInOrderIdOrder(t *testing.T, reqs []*pb.RpcObjectCreateRelationOptionRequest) []string {
	t.Helper()
	sorted := slices.Clone(reqs)
	for _, req := range sorted {
		require.NotEmpty(t, pbtypes.GetString(req.Details, bundle.RelationKeyOrderId.String()),
			"option %q was created without an orderId", pbtypes.GetString(req.Details, bundle.RelationKeyName.String()))
	}
	slices.SortStableFunc(sorted, func(a, b *pb.RpcObjectCreateRelationOptionRequest) int {
		return strings.Compare(pbtypes.GetString(a.Details, bundle.RelationKeyOrderId.String()),
			pbtypes.GetString(b.Details, bundle.RelationKeyOrderId.String()))
	})
	names := make([]string, 0, len(sorted))
	for _, req := range sorted {
		names = append(names, pbtypes.GetString(req.Details, bundle.RelationKeyName.String()))
	}
	return names
}

func optionNames(rows []v2model.OptionRow) []string {
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}
	return names
}

func TestV2ListPropertyOptionsInOptionOrder(t *testing.T) {
	// given
	fx := newV2Fixture(t)
	fx.addSelectWithOptions(t, "stage")

	// when
	rows, total, _, err := fx.ListPropertyOptions(context.Background(), testSpaceId, "stage", "", 0, 25)

	// then: the app's order — by orderId, not by name
	require.NoError(t, err)
	assert.Equal(t, 4, total)
	assert.Equal(t, []string{"Suggested", "Upcoming", "Watched", "Dropped"}, optionNames(rows))

	t.Run("a page is a slice of that order", func(t *testing.T) {
		rows, total, hasMore, err := fx.ListPropertyOptions(context.Background(), testSpaceId, "stage", "", 1, 2)
		require.NoError(t, err)
		assert.Equal(t, 4, total)
		assert.True(t, hasMore)
		assert.Equal(t, []string{"Upcoming", "Watched"}, optionNames(rows))
	})
}

// TestV2CreatedOptionsTakeTheListedOrder: an option vocabulary a request
// lists reads back — and orders a board — in the order it was listed, on
// every channel that creates options.
func TestV2CreatedOptionsTakeTheListedOrder(t *testing.T) {
	ctx := context.Background()
	stages := []string{"Suggested", "Upcoming", "Watched", "Abandoned"}

	t.Run("create_property", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.mintIntoStore(t)

		// when
		result, err := fx.CreateProperty(ctx, testSpaceId, v2model.CreatePropertyRequest{
			Key: "stage", Name: "Stage", Format: "select",
			Options: []v2model.CreateOptionRequest{{Name: "Suggested"}, {Name: "Upcoming"}, {Name: "Watched"}, {Name: "Abandoned"}},
		}, false)

		// then
		require.NoError(t, err)
		rows, _, _, err := fx.ListPropertyOptions(ctx, testSpaceId, result.Key, "", 0, 25)
		require.NoError(t, err)
		assert.Equal(t, stages, optionNames(rows), "listed order, not alphabetical")
		assert.Equal(t, []string{"Suggested", "Upcoming", "Watched", "Abandoned"}, createdInOrderIdOrder(t, fx.optionCreates),
			"each option is created with its place: sequential orderIds in the listed order")
	})

	t.Run("create_type declares them with a new property, no flag needed", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.mintIntoStore(t)
		fx.expectTypeCreate("type-screening")
		body := []byte(`{"name":"Screening","property_definitions":[` +
			`{"name":"Stage","format":"select","options":[{"name":"Suggested"},{"name":"Upcoming"},{"name":"Watched"},{"name":"Abandoned"}]}]}`)

		// when: a real run at the documented default, consent withheld
		result, err := fx.CreateType(ctx, testSpaceId, body, false, false)

		// then
		require.NoError(t, err)
		require.NotNil(t, result.Created)
		require.Len(t, result.Created.Options, 4)
		rows, _, _, err := fx.ListPropertyOptions(ctx, testSpaceId, "stage", "", 0, 25)
		require.NoError(t, err)
		assert.Equal(t, stages, optionNames(rows))
	})

	t.Run("create_type's dry run previews them without the flag", func(t *testing.T) {
		fx := newV2Fixture(t)
		body := []byte(`{"name":"Screening","property_definitions":[` +
			`{"name":"Stage","format":"select","options":[{"name":"Suggested"},{"name":"Upcoming"}]}]}`)

		result, err := fx.CreateType(ctx, testSpaceId, body, true, false)

		require.NoError(t, err)
		require.NotNil(t, result.Created)
		var names []string
		for _, option := range result.Created.Options {
			names = append(names, option.Name)
		}
		assert.Equal(t, []string{"Suggested", "Upcoming"}, names)
	})

	t.Run("update_type add_property declares them with a new property", func(t *testing.T) {
		// given
		fx := newTypeOpsFixture(t)
		fx.mintIntoStore(t)
		fx.captureTypeDetails()
		fx.expectTypeViewEdit(typeReadWithViews(viewWithColumns("v-a", "All", "name", "location", "sun_needs", "water_needs")))

		// when: consent withheld
		_, err := fx.UpdateType(ctx, testSpaceId, "plant", "",
			opsBody(`{"op":"add_property","property":"Harvest Season","format":"select",`+
				`"options":[{"name":"Spring"},{"name":"Summer"},{"name":"Autumn"}]}`), false, false)

		// then
		require.NoError(t, err)
		rows, _, _, err := fx.ListPropertyOptions(ctx, testSpaceId, "harvest_season", "", 0, 25)
		require.NoError(t, err)
		assert.Equal(t, []string{"Spring", "Summer", "Autumn"}, optionNames(rows))
	})

	t.Run("values minted with consent follow the property's last ordered option", func(t *testing.T) {
		// given: an existing vocabulary, partly ordered
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String("rel-genres"),
				bundle.RelationKeyRelationKey:    domain.String("genres"),
				bundle.RelationKeyName:           domain.String("Genres"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			},
			{
				bundle.RelationKeyId:             domain.String("opt-comedy"),
				bundle.RelationKeyRelationKey:    domain.String("genres"),
				bundle.RelationKeyName:           domain.String("Comedy"),
				bundle.RelationKeyOrderId:        domain.String("b"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
			},
			{
				bundle.RelationKeyId:             domain.String("opt-western"),
				bundle.RelationKeyRelationKey:    domain.String("genres"),
				bundle.RelationKeyName:           domain.String("Western"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
			},
		})
		fx.mintIntoStore(t)
		fx.expectMutate(editRead(t, editBaseDoc), "headB")

		// when: one value list creates two options of a multi_select whose
		// existing options are ordered, and one select value
		_, err := fx.PatchObject(ctx, testSpaceId, "obj1",
			patchBody(`{"op":"set_properties","set":{"genres":["Noir","Drama","Comedy"],"stage":["Rewatch"]}}`), "", false, true)

		// then: the new genres follow the last ordered genre in listed order;
		// the unordered genre stays last
		require.NoError(t, err)
		rows, _, _, err := fx.ListPropertyOptions(ctx, testSpaceId, "genres", "", 0, 25)
		require.NoError(t, err)
		assert.Equal(t, []string{"Comedy", "Noir", "Drama", "Western"}, optionNames(rows))
		rows, _, _, err = fx.ListPropertyOptions(ctx, testSpaceId, "stage", "", 0, 25)
		require.NoError(t, err)
		assert.Equal(t, []string{"Suggested", "Upcoming", "Watched", "Rewatch", "Dropped"}, optionNames(rows))
	})
}

// TestV2DeclaredOptionsConsent: options declared WITH a property the request
// creates need no consent; a new name on a property that exists still does.
func TestV2DeclaredOptionsConsent(t *testing.T) {
	ctx := context.Background()

	t.Run("a new name on an existing property is refused before anything is minted", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		minted := 0
		fx.mwMock.EXPECT().ObjectCreateRelation(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, req *pb.RpcObjectCreateRelationRequest) *pb.RpcObjectCreateRelationResponse {
				minted++
				return &pb.RpcObjectCreateRelationResponse{ObjectId: "rel-minted",
					Error: &pb.RpcObjectCreateRelationResponseError{Code: pb.RpcObjectCreateRelationResponseError_NULL}}
			}).Maybe()
		body := []byte(`{"name":"Screening","property_definitions":[` +
			`{"name":"Venue","format":"select","options":[{"name":"Cinema"}]},` +
			`{"property":"stage","format":"select","options":[{"name":"Rewatch"}]}]}`)

		// when
		_, err := fx.CreateType(ctx, testSpaceId, body, false, false)

		// then
		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/property_definitions/1/options", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, `has no option named "Rewatch"`)
		assert.Zero(t, minted, "the refusal comes before the new property is minted")
	})

	t.Run("an existing property's own options need nothing", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addSelectWithOptions(t, "stage")
		fx.expectTypeCreate("type-screening")

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Screening","property_definitions":[`+
			`{"property":"stage","format":"select","options":[{"name":"Suggested"},{"name":"Watched"}]}]}`), false, false)

		require.NoError(t, err)
	})
}

// rankLookupFails is a store whose option-order query fails for one
// property: the lookup a new option's place is computed from.
type rankLookupFails struct {
	objectstore.ObjectStore
	key string
}

func (s rankLookupFails) SpaceIndex(spaceId string) spaceindex.Store {
	return rankLookupFailsIndex{Store: s.ObjectStore.SpaceIndex(spaceId), key: s.key}
}

type rankLookupFailsIndex struct {
	spaceindex.Store
	key string
}

func (s rankLookupFailsIndex) Query(q database.Query) ([]database.Record, error) {
	for _, filter := range q.Filters {
		if filter.RelationKey == bundle.RelationKeyRelationKey && filter.Value.String() == s.key {
			return nil, errors.New("index unavailable")
		}
	}
	return s.Store.Query(q)
}

// TestV2OptionRankLookupFailureCreatesNothing: when the property's greatest
// orderId cannot be read, the write fails before the option is created,
// rather than creating it without an orderId, where the creator would place
// it first.
func TestV2OptionRankLookupFailureCreatesNothing(t *testing.T) {
	fx := newV2Fixture(t)
	fx.addSelectWithOptions(t, "stage")
	fx.mintIntoStore(t)
	fx.Service.store = rankLookupFails{ObjectStore: fx.Service.store, key: "stage"}
	read := editRead(t, editBaseDoc)
	fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(read, nil).Maybe()
	fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "obj1", mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, spaceId, objectId string, needs apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
			st, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: read.Snapshot})
			if err != nil {
				return nil, err
			}
			return []string{"headB"}, apply(apicore.ObjectEdit{SbType: read.SbType, Heads: read.Heads, State: st})
		}).Maybe()

	_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
		patchBody(`{"op":"set_properties","set":{"stage":"Rewatch"}}`), "", false, true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "index unavailable")
	assert.Empty(t, fx.optionCreates, "no option is created without its place")
}
