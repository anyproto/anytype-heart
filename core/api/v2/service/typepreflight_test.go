package v2service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/pb"
)

// TestV2UpdateTypeViewOpsArePreflighted: update_type checks its view ops
// against the batch's planned properties and options before the first
// write, so a batch refused at its view half writes nothing, and a dry run
// gives the verdict the real run gives.
func TestV2UpdateTypeViewOpsArePreflighted(t *testing.T) {
	const addStage = `{"op":"add_property","property":"Stage","format":"select",` +
		`"options":[{"name":"Open"},{"name":"Done"}]}`
	valid := opsBody(addStage, `{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage","groups":["Done","Open"]}}`)
	typo := opsBody(addStage, `{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage","groups":["Typo"]}}`)

	// writes counts every write the batch could make
	type writes struct{ properties, options, details, views int }
	newFixture := func(t *testing.T) (*v2Fixture, *writes) {
		fx := newTypeOpsFixture(t)
		w := &writes{}
		fx.mintIntoStore(t)
		fx.mwMock.EXPECT().ObjectSetDetails(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, req *pb.RpcObjectSetDetailsRequest) *pb.RpcObjectSetDetailsResponse {
				w.details++
				return &pb.RpcObjectSetDetailsResponse{Error: &pb.RpcObjectSetDetailsResponseError{Code: pb.RpcObjectSetDetailsResponseError_NULL}}
			}).Maybe()
		read := typeReadWithViews(viewWithColumns("v-a", "All", "name", "location", "sun_needs", "water_needs"))
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, typeOpsTypeId).Return(read, nil).Maybe()
		fx.mutatorMock.EXPECT().MutateObject(mock.Anything, testSpaceId, typeOpsTypeId, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, spaceId, objectId string, needs apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
				st, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: read.Snapshot})
				if err != nil {
					return nil, err
				}
				if err := apply(apicore.ObjectEdit{SbType: read.SbType, Heads: read.Heads, State: st}); err != nil {
					return nil, err
				}
				w.views++
				return []string{"headY"}, nil
			}).Maybe()
		return fx, w
	}
	count := func(fx *v2Fixture, w *writes) writes {
		out := *w
		out.options = len(fx.optionCreates)
		for _, call := range fx.mwMock.Calls {
			if call.Method == "ObjectCreateRelation" {
				out.properties++
			}
		}
		return out
	}

	t.Run("a valid batch: the dry run previews it and writes nothing", func(t *testing.T) {
		fx, w := newFixture(t)
		result, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", valid, true, false)
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Equal(t, writes{}, count(fx, w))
	})

	t.Run("a filter on a declared option: both runs take it without consent", func(t *testing.T) {
		filtered := opsBody(addStage, `{"op":"insert_view","name":"Open work","set":{"filters":[`+
			`{"property":"stage","condition":"equal","value":"Open"}]}}`)
		for _, dryRun := range []bool{true, false} {
			fx, _ := newFixture(t)
			_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", filtered, dryRun, false)
			require.NoError(t, err, "dry run %v", dryRun)
		}
	})

	t.Run("a valid batch: the real run writes it", func(t *testing.T) {
		fx, w := newFixture(t)
		result, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", valid, false, false)
		require.NoError(t, err)
		require.Len(t, result.CreatedViews, 1)
		got := count(fx, w)
		assert.Equal(t, 1, got.properties)
		assert.Equal(t, 2, got.options)
		assert.Positive(t, got.views)
	})

	for _, dryRun := range []bool{true, false} {
		name := "the real run"
		if dryRun {
			name = "the dry run"
		}
		t.Run("a column the planned property will not have: "+name+" refuses it and writes nothing", func(t *testing.T) {
			fx, w := newFixture(t)
			_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", typo, dryRun, false)
			apiErr := v2Err(t, err)
			require.NotEmpty(t, apiErr.Issues)
			assert.Equal(t, "/ops/1.set.groups[0]", apiErr.Issues[0].Path)
			assert.Contains(t, apiErr.Issues[0].Message, `"Typo" is not an option of "stage"`)
			assert.Contains(t, apiErr.Issues[0].Hint, `"Open", "Done"`, "the hint names the options the batch declares")
			assert.Equal(t, writes{}, count(fx, w), "nothing is created or written")
		})
	}
}
