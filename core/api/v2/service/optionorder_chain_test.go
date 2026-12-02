package v2service

import (
	"context"
	"strings"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	editororder "github.com/anyproto/anytype-heart/core/block/editor/order"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator"
	"github.com/anyproto/anytype-heart/core/block/template/mock_template"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/order"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
)

// creatorDeps stands in for the creator's bookmark and archive services,
// which an option create never calls.
type creatorDeps struct{}

func (creatorDeps) Init(*app.App) error { return nil }
func (creatorDeps) Name() string        { return "creatorDeps" }
func (creatorDeps) CreateObjectAndFetch(context.Context, string, string, *domain.Details) (string, *domain.Details, error) {
	panic("not an option create")
}
func (creatorDeps) SetIsArchived(session.Context, context.Context, string, bool, bool) error {
	panic("not an option create")
}

// productionOptionCreates routes the option-create RPC to the production
// creator (objectcreator), the way core/create.go does; a created option is
// then the store row the indexer would write from its details.
func (fx *v2Fixture) productionOptionCreates(t *testing.T) {
	t.Helper()
	spaceSvc := mock_space.NewMockService(t)
	spaceSvc.EXPECT().Name().Return("space").Maybe()
	templates := mock_template.NewMockService(t)
	templates.EXPECT().Name().Return("template").Maybe()
	a := new(app.App)
	a.Register(fx.objectStore).Register(spaceSvc).Register(templates).Register(creatorDeps{})
	creator := objectcreator.NewCreator()
	require.NoError(t, creator.Init(a))

	spc := mock_clientspace.NewMockSpace(t)
	spc.EXPECT().Id().Return(testSpaceId).Maybe()
	spaceSvc.EXPECT().Get(mock.Anything, testSpaceId).Return(spc, nil).Maybe()
	spc.EXPECT().DeriveTreeObject(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, params objectcache.TreeDerivationParams) (smartblock.SmartBlock, error) {
			id := "opt-" + strings.ToLower(params.InitFunc("").State.Details().GetString(bundle.RelationKeyName))
			init := params.InitFunc(id)
			sb := smarttest.New(id)
			sb.Doc = init.State
			details := init.State.CombinedDetails().Copy()
			details.SetString(bundle.RelationKeyId, id)
			details.SetInt64(bundle.RelationKeyResolvedLayout, int64(model.ObjectType_relationOption))
			require.NoError(t, fx.objectStore.SpaceIndex(testSpaceId).UpdateObjectDetails(ctx, id, details))
			return sb, nil
		}).Maybe()

	fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *pb.RpcObjectCreateRelationOptionRequest) *pb.RpcObjectCreateRelationOptionResponse {
			id, details, err := creator.CreateObject(ctx, req.SpaceId, objectcreator.CreateObjectRequest{
				ObjectTypeKey: bundle.TypeKeyRelationOption,
				Details:       domain.NewDetailsFromProto(req.Details),
			})
			if err != nil {
				return &pb.RpcObjectCreateRelationOptionResponse{Error: &pb.RpcObjectCreateRelationOptionResponseError{
					Code: pb.RpcObjectCreateRelationOptionResponseError_UNKNOWN_ERROR, Description: err.Error()}}
			}
			return &pb.RpcObjectCreateRelationOptionResponse{ObjectId: id, Details: details.ToProto(),
				Error: &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL}}
		}).Maybe()
}

// indexedOption is an option object for the order service: setting its
// order is the store write the indexer makes of the applied detail.
type indexedOption struct {
	*smarttest.SmartTest
	fx *v2Fixture
}

func (o indexedOption) GetOrder() string {
	details, _ := o.fx.objectStore.SpaceIndex(testSpaceId).GetDetails(o.Id())
	return details.GetString(bundle.RelationKeyOrderId)
}

func (o indexedOption) SetOrder(orderId string) error {
	index := o.fx.objectStore.SpaceIndex(testSpaceId)
	details, err := index.GetDetails(o.Id())
	if err != nil {
		return err
	}
	details.SetString(bundle.RelationKeyOrderId, orderId)
	return index.UpdateObjectDetails(context.Background(), o.Id(), details)
}

func (o indexedOption) UnsetOrder() error { return o.SetOrder("") }

type indexedOptions struct{ fx *v2Fixture }

func (indexedOptions) Init(*app.App) error { return nil }
func (indexedOptions) Name() string        { return "indexedOptions" }
func (g indexedOptions) GetObject(_ context.Context, id string) (smartblock.SmartBlock, error) {
	return indexedOption{SmartTest: smarttest.New(id), fx: g.fx}, nil
}
func (g indexedOptions) GetObjectByFullID(ctx context.Context, id domain.FullID) (smartblock.SmartBlock, error) {
	return g.GetObject(ctx, id.ObjectID)
}

type techSpaceStub struct{}

func (techSpaceStub) Init(*app.App) error { return nil }
func (techSpaceStub) Name() string        { return "techSpaceStub" }
func (techSpaceStub) TechSpaceId() string { return "tech" }

// productionOrderSetter is the order service the app's option drag calls
// (RelationOptionSetOrder), over the fixture's store.
func (fx *v2Fixture) productionOrderSetter(t *testing.T) order.OrderSetter {
	t.Helper()
	a := new(app.App)
	a.Register(fx.objectStore).Register(indexedOptions{fx: fx}).Register(techSpaceStub{})
	setter := order.New()
	require.NoError(t, setter.Init(a))
	return setter
}

// TestV2AppendedOptionKeepsTheOrder: a status the app arranged Planned, Doing
// gets Done appended through the API, and every existing option stays where
// it was: Planned, Doing, Done in option order and on a board. Run through
// the production creator, the production order service and the kanban core.
func TestV2AppendedOptionKeepsTheOrder(t *testing.T) {
	ctx := context.Background()
	fx := newV2Fixture(t)
	fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
		bundle.RelationKeyId:             domain.String("rel-stage"),
		bundle.RelationKeyUniqueKey:      domain.String("rel-stage"),
		bundle.RelationKeyRelationKey:    domain.String("stage"),
		bundle.RelationKeyName:           domain.String("Stage"),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
	}})
	fx.productionOptionCreates(t)

	// given: Planned and Doing created as the app creates them, then arranged
	// by a drag through the order service
	appCreate := func(name string) string {
		resp := fx.mw.ObjectCreateRelationOption(ctx, &pb.RpcObjectCreateRelationOptionRequest{SpaceId: testSpaceId,
			Details: domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
				bundle.RelationKeyRelationKey: domain.String("stage"),
				bundle.RelationKeyName:        domain.String(name),
			}).ToProto()})
		require.Equal(t, pb.RpcObjectCreateRelationOptionResponseError_NULL, resp.Error.Code, resp.Error.Description)
		return resp.ObjectId
	}
	planned, doing := appCreate("Planned"), appCreate("Doing")
	_, err := fx.productionOrderSetter(t).SetOptionsOrder(testSpaceId, "stage", []string{planned, doing})
	require.NoError(t, err)
	require.Equal(t, []string{"empty", planned, doing}, fx.boardColumns(t, "stage"))
	rank := func(id string) string {
		details, err := fx.objectStore.SpaceIndex(testSpaceId).GetDetails(id)
		require.NoError(t, err)
		return details.GetString(bundle.RelationKeyOrderId)
	}
	plannedRank, doingRank := rank(planned), rank(doing)
	require.NotEmpty(t, plannedRank)
	require.NotEmpty(t, doingRank)

	// when: the API creates Done as a value, with consent
	fx.expectMutate(editRead(t, editBaseDoc), "headB")
	_, err = fx.PatchObject(ctx, testSpaceId, "obj1",
		patchBody(`{"op":"set_properties","set":{"stage":"Done"}}`), "", false, true)
	require.NoError(t, err)

	// then
	rows, _, _, err := fx.ListPropertyOptions(ctx, testSpaceId, "stage", "", 0, 25)
	require.NoError(t, err)
	assert.Equal(t, []string{"Planned", "Doing", "Done"}, optionNames(rows))
	assert.Equal(t, []string{"empty", planned, doing, "opt-done"}, fx.boardColumns(t, "stage"))
	assert.Equal(t, plannedRank, rank(planned), "Planned keeps its rank byte for byte")
	assert.Equal(t, doingRank, rank(doing), "Doing keeps its rank byte for byte")
	assert.Equal(t, editororder.LexId.Next(doingRank), rank("opt-done"), "Done takes the next rank after Doing")

	t.Run("the app's own create still puts a new option first", func(t *testing.T) {
		appCreate("Idea")
		rows, _, _, err := fx.ListPropertyOptions(ctx, testSpaceId, "stage", "", 0, 25)
		require.NoError(t, err)
		assert.Equal(t, []string{"Idea", "Planned", "Doing", "Done"}, optionNames(rows))
	})
}
