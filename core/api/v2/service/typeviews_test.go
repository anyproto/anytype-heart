package v2service

import (
	"context"
	"errors"
	"testing"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/editor/template"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// createdTypeRead is the type create_type just made, as the type editor
// builds it (ObjectType.dataviewTemplates, the core template): its
// recommended list carries the defaults an API-made type gets — Creation
// date, Created by, Links — beside its own field (severity), and the "All"
// view shows name and every listed property. inView names the properties
// the view was built with (the index may not have answered for all of them).
func createdTypeRead(t *testing.T, fx *v2Fixture, inView ...string) apicore.ObjectRead {
	t.Helper()
	fx.addSelectProperty(t) // rel-severity
	for _, key := range []string{"createdDate", "creator", "links"} {
		fx.addRelation(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-" + key),
			bundle.RelationKeyRelationKey:    domain.String(key),
			bundle.RelationKeyName:           domain.String(key),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(bundle.MustGetRelation(domain.RelationKey(key)).Format)),
		})
	}
	formats := map[string]model.RelationFormat{
		"createdDate": model.RelationFormat_date, "creator": model.RelationFormat_object,
		"severity": model.RelationFormat_status, "links": model.RelationFormat_object,
	}
	links := []*model.RelationLink{{Key: bundle.RelationKeyName.String(), Format: model.RelationFormat_longtext}}
	for _, key := range inView {
		links = append(links, &model.RelationLink{Key: key, Format: formats[key]})
	}
	dv := template.MakeDataviewContent(false, &model.ObjectType{Url: "type-chore", Name: "Chore", Key: "chore", RelationLinks: links}, links, nil)
	return apicore.ObjectRead{
		SbType: model.SmartBlockType_STType,
		Heads:  []string{"headA"},
		Snapshot: &model.SmartBlockSnapshotBase{
			Details: &types.Struct{Fields: map[string]*types.Value{
				bundle.RelationKeyId.String():   pbtypes.String("type-chore"),
				bundle.RelationKeyName.String(): pbtypes.String("Chore"),
				bundle.RelationKeyRecommendedRelations.String(): pbtypes.StringList(
					[]string{"rel-createdDate", "rel-creator", "rel-severity", "rel-links"}),
			}},
			Blocks: []*model.Block{
				{Id: "type-chore", ChildrenIds: []string{state.DataviewBlockID},
					Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}},
				{Id: state.DataviewBlockID, Content: dv},
			},
		},
	}
}

// expectCreatedTypeRead wires the type create RPC and the read of the new
// type, which answers with the built type. A later read fails: the receipt's
// etag must come from the settle's own commit, not from a read after it.
func (fx *v2Fixture) expectCreatedTypeRead(read apicore.ObjectRead) {
	fx.mwMock.EXPECT().ObjectCreateObjectType(mock.Anything, mock.Anything).Return(&pb.RpcObjectCreateObjectTypeResponse{
		ObjectId: "type-chore",
		Error:    &pb.RpcObjectCreateObjectTypeResponseError{Code: pb.RpcObjectCreateObjectTypeResponseError_NULL},
	})
	fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "type-chore").Return(read, nil).Once()
	fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "type-chore").Return(apicore.ObjectRead{}, errors.New("read failed")).Maybe()
}

// expectTypeViewsSettle runs the settle against a state built from the read
// and captures it.
func (fx *v2Fixture) expectTypeViewsSettle(read apicore.ObjectRead) **state.State {
	return fx.expectTypeViewsSettleOn(read.Snapshot)
}

// expectTypeViewsSettleOn runs the settle against a state built from the
// snapshot the lock finds, which may have moved on since the read.
func (fx *v2Fixture) expectTypeViewsSettleOn(locked *model.SmartBlockSnapshotBase) **state.State {
	var captured *state.State
	fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "type-chore", mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, spaceId, objectId string, needs apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
			st, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: locked})
			if err != nil {
				return nil, err
			}
			if err := apply(apicore.ObjectEdit{SbType: model.SmartBlockType_STType, Heads: []string{"headA"}, State: st}); err != nil {
				return nil, err
			}
			captured = st
			return []string{"headB"}, nil
		}).Once()
	return &captured
}

// viewColumns splits a type view's columns into shown and hidden keys.
func viewColumns(view *model.BlockContentDataviewView) (shown, hidden []string) {
	for _, column := range view.Relations {
		if column.IsVisible {
			shown = append(shown, column.Key)
		} else {
			hidden = append(hidden, column.Key)
		}
	}
	return shown, hidden
}

// TestCreatedTypeViewShowsTheTypesOwnFields: the "All" view the type editor
// builds for a type create_type makes showed Creation date, Created by and
// Links (an API-made type's default recommended properties) on every row
// and card. The create now settles it to the API's view default: the name
// and the type's own fields shown, the bookkeeping columns hidden. The core
// template, used for types made in the app, is untouched.
func TestCreatedTypeViewShowsTheTypesOwnFields(t *testing.T) {
	ctx := context.Background()

	for name, body := range map[string]string{
		"flat body":     `{"name":"Chore","property_definitions":[{"property":"severity"}]}`,
		"document body": `{"kind":"object_type","properties":{"name":"Chore"},"type_settings":{"property_definitions":[{"property":"severity"}]}}`,
	} {
		t.Run(name+": the bookkeeping columns are hidden, the type's own field stays shown", func(t *testing.T) {
			fx := newV2Fixture(t)
			read := createdTypeRead(t, fx, "createdDate", "creator", "severity", "links")
			fx.expectCreatedTypeRead(read)
			captured := fx.expectTypeViewsSettle(read)

			result, err := fx.CreateType(ctx, testSpaceId, []byte(body), false, true)

			require.NoError(t, err)
			assert.Equal(t, "type-chore", result.Id)
			assert.Empty(t, result.Warnings)
			assert.Equal(t, ComputeEtag([]string{"headB"}), result.Etag, "the etag is the settle's commit")
			require.NotNil(t, *captured)
			dv := (*captured).Pick(state.DataviewBlockID).Model().GetDataview()
			require.Len(t, dv.Views, 1)
			shown, hidden := viewColumns(dv.Views[0])
			assert.Equal(t, []string{"name", "severity"}, shown)
			assert.Subset(t, hidden, []string{"createdDate", "creator", "links", "lastModifiedDate", "lastModifiedBy", "lastOpenedDate", "backlinks"})
		})
	}

	t.Run("a field the build missed joins the view, shown", func(t *testing.T) {
		// the index had not answered for the property the same create minted
		fx := newV2Fixture(t)
		read := createdTypeRead(t, fx, "createdDate", "creator", "links")
		fx.expectCreatedTypeRead(read)
		captured := fx.expectTypeViewsSettle(read)

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Chore","property_definitions":[{"property":"severity"}]}`), false, true)

		require.NoError(t, err)
		shown, _ := viewColumns((*captured).Pick(state.DataviewBlockID).Model().GetDataview().Views[0])
		assert.Equal(t, []string{"name", "severity"}, shown)
	})

	t.Run("a view that already follows the default is not written", func(t *testing.T) {
		// no MutateObject expectation: a write here fails the test
		fx := newV2Fixture(t)
		read := createdTypeRead(t, fx, "severity")
		fx.expectCreatedTypeRead(read)

		result, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Chore","property_definitions":[{"property":"severity"}]}`), false, true)

		require.NoError(t, err)
		assert.Equal(t, ComputeEtag([]string{"headA"}), result.Etag)
	})

	t.Run("a view another client adds before the settle keeps its columns", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := createdTypeRead(t, fx, "createdDate", "creator", "severity", "links")
		fx.expectCreatedTypeRead(read)
		// the lock finds an "Audit" view the read did not have, showing the
		// creation date on purpose
		locked := pbtypes.CopyBlock(read.Snapshot.Blocks[1])
		dv := locked.GetDataview()
		dv.Views = append(dv.Views, &model.BlockContentDataviewView{Id: "audit", Name: "Audit",
			Relations: []*model.BlockContentDataviewRelation{{Key: "name", IsVisible: true}, {Key: "createdDate", IsVisible: true}}})
		snapshot := *read.Snapshot
		snapshot.Blocks = []*model.Block{read.Snapshot.Blocks[0], locked}
		captured := fx.expectTypeViewsSettleOn(&snapshot)

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Chore","property_definitions":[{"property":"severity"}]}`), false, true)

		require.NoError(t, err)
		views := (*captured).Pick(state.DataviewBlockID).Model().GetDataview().Views
		require.Len(t, views, 2)
		shown, _ := viewColumns(views[0])
		assert.Equal(t, []string{"name", "severity"}, shown, "the created view is settled")
		assert.Equal(t, []*model.BlockContentDataviewRelation{{Key: "name", IsVisible: true}, {Key: "createdDate", IsVisible: true}},
			views[1].Relations, "the other client's view is left as it was")
	})

	t.Run("a settle that fails is a warning: the type was created", func(t *testing.T) {
		fx := newV2Fixture(t)
		read := createdTypeRead(t, fx, "createdDate", "creator", "severity", "links")
		fx.expectCreatedTypeRead(read)
		fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, "type-chore", mock.Anything, mock.Anything).
			Return(nil, errors.New("object busy")).Once()

		result, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Chore","property_definitions":[{"property":"severity"}]}`), false, true)

		require.NoError(t, err)
		assert.Equal(t, "type-chore", result.Id)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, "the type was created")
	})

	t.Run("a property added later still becomes a shown column", func(t *testing.T) {
		// update_type add_property adds its column through the same
		// template.AddTypeDataviewColumn(…, visible) the settle uses for a
		// missed field; the settle hides only bookkeeping columns, so a new
		// field's column is shown as before (TestV2TypeOpsAddPutsTheColumnInEveryView
		// covers the update_type path end to end)
		fx := newV2Fixture(t)
		dv := createdTypeRead(t, fx, "createdDate", "creator", "severity", "links").Snapshot.Blocks[1].GetDataview()
		settleTypeDataview(dv, map[string]bool{dv.Views[0].Id: true}, nil)

		gained, changed := template.AddTypeDataviewColumn(dv, &model.RelationLink{Key: "due", Format: model.RelationFormat_date}, true)

		require.True(t, changed)
		require.Len(t, gained, 1)
		shown, _ := viewColumns(dv.Views[0])
		assert.Equal(t, []string{"name", "severity", "due"}, shown)
	})
}
