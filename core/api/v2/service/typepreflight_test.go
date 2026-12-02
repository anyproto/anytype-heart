package v2service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// preflightWrites counts every write an update_type batch could make.
type preflightWrites struct{ properties, options, details, views int }

// preflightFixture is the Plant type, minting into the store, counting the
// batch's writes and keeping the states it committed.
type preflightFixture struct {
	*v2Fixture
	writes    *preflightWrites
	committed []*state.State
}

// preflightOption is how a test's option create behaves: indexed (the row
// is in the store when the create returns) or not yet indexed.
type preflightOption bool

const (
	optionsIndexed    preflightOption = true
	optionsNotIndexed preflightOption = false
)

func newPreflightFixture(t *testing.T, options preflightOption, read apicore.ObjectRead) *preflightFixture {
	t.Helper()
	fx := &preflightFixture{v2Fixture: newTypeOpsFixture(t), writes: &preflightWrites{}}
	if options == optionsNotIndexed {
		// registered before mintIntoStore's, so this one answers: the
		// create returns the option's id, and the index has no row yet
		fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, req *pb.RpcObjectCreateRelationOptionRequest) *pb.RpcObjectCreateRelationOptionResponse {
				fx.optionCreates = append(fx.optionCreates, req)
				return &pb.RpcObjectCreateRelationOptionResponse{
					ObjectId: "opt-" + strings.ToLower(pbtypes.GetString(req.Details, bundle.RelationKeyName.String())),
					Error:    &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL}}
			}).Maybe()
	}
	fx.mintIntoStore(t)
	fx.mwMock.EXPECT().ObjectSetDetails(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, req *pb.RpcObjectSetDetailsRequest) *pb.RpcObjectSetDetailsResponse {
			fx.writes.details++
			return &pb.RpcObjectSetDetailsResponse{Error: &pb.RpcObjectSetDetailsResponseError{Code: pb.RpcObjectSetDetailsResponseError_NULL}}
		}).Maybe()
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
			fx.writes.views++
			fx.committed = append(fx.committed, st)
			return []string{"headY"}, nil
		}).Maybe()
	return fx
}

func plantRead() apicore.ObjectRead {
	return typeReadWithViews(viewWithColumns("v-a", "All", "name", "location", "sun_needs", "water_needs"))
}

// counted is every write the batch made.
func (fx *preflightFixture) counted() preflightWrites {
	out := *fx.writes
	out.options = len(fx.optionCreates)
	for _, call := range fx.mwMock.Calls {
		if call.Method == "ObjectCreateRelation" {
			out.properties++
		}
	}
	return out
}

// committedView is the named view as the view half committed it, with its
// group order. Each mutation of this fixture starts from the read, so the
// view half's commit is the one that holds the view.
func (fx *preflightFixture) committedView(t *testing.T, name string) (*model.BlockContentDataviewView, []string) {
	t.Helper()
	for i := len(fx.committed) - 1; i >= 0; i-- {
		dv := fx.committed[i].Pick(state.DataviewBlockID).Model().GetDataview()
		for _, view := range dv.Views {
			if view.Name != name {
				continue
			}
			var groups []string
			for _, order := range dv.GroupOrders {
				if order.ViewId == view.Id {
					for _, group := range order.ViewGroups {
						groups = append(groups, group.GroupId)
					}
				}
			}
			return view, groups
		}
	}
	require.Failf(t, "no committed view", "%q", name)
	return nil, nil
}

// bothRuns runs a test body as a dry run and as a real run.
func bothRuns(t *testing.T, body func(t *testing.T, dryRun bool)) {
	for _, dryRun := range []bool{true, false} {
		name := "real run"
		if dryRun {
			name = "dry run"
		}
		t.Run(name, func(t *testing.T) { body(t, dryRun) })
	}
}

const addStage = `{"op":"add_property","property":"Stage","format":"select",` +
	`"options":[{"name":"Open"},{"name":"Done"}]}`

// TestV2UpdateTypeViewOpsArePreflighted: update_type checks its view ops
// against the batch's planned properties and options before the first
// write, so a batch refused at its view half writes nothing, and a dry run
// gives the verdict the real run gives.
func TestV2UpdateTypeViewOpsArePreflighted(t *testing.T) {
	valid := opsBody(addStage, `{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage","groups":["Done","Open"]}}`)
	typo := opsBody(addStage, `{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage","groups":["Typo"]}}`)

	t.Run("a valid batch: the dry run previews it and writes nothing", func(t *testing.T) {
		fx := newPreflightFixture(t, optionsIndexed, plantRead())
		result, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", valid, true, false)
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Equal(t, preflightWrites{}, fx.counted())
	})

	t.Run("a filter on a declared option: both runs take it without consent", func(t *testing.T) {
		filtered := opsBody(addStage, `{"op":"insert_view","name":"Open work","set":{"filters":[`+
			`{"property":"stage","condition":"equal","value":"Open"}]}}`)
		bothRuns(t, func(t *testing.T, dryRun bool) {
			fx := newPreflightFixture(t, optionsIndexed, plantRead())
			_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", filtered, dryRun, false)
			require.NoError(t, err)
		})
	})

	t.Run("a valid batch: the real run writes it", func(t *testing.T) {
		fx := newPreflightFixture(t, optionsIndexed, plantRead())
		result, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", valid, false, false)
		require.NoError(t, err)
		require.Len(t, result.CreatedViews, 1)
		got := fx.counted()
		assert.Equal(t, 1, got.properties)
		assert.Equal(t, 2, got.options)
		assert.Positive(t, got.views)
	})

	t.Run("a column the planned property will not have is refused and nothing written", func(t *testing.T) {
		bothRuns(t, func(t *testing.T, dryRun bool) {
			fx := newPreflightFixture(t, optionsIndexed, plantRead())
			_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", typo, dryRun, false)
			apiErr := v2Err(t, err)
			require.NotEmpty(t, apiErr.Issues)
			assert.Equal(t, "/ops/1.set.groups[0]", apiErr.Issues[0].Path)
			assert.Contains(t, apiErr.Issues[0].Message, `"Typo" is not an option of "stage"`)
			assert.Contains(t, apiErr.Issues[0].Hint, `"Open", "Done"`, "the hint names the options the batch declares")
			assert.Equal(t, preflightWrites{}, fx.counted(), "nothing is created or written")
		})
	})
}

// TestUpdateTypePlannedDateFilterRefusesBeforeWrites: a structured filter on
// a date property the batch creates is checked as a date filter before the
// first write, as the real run checks it after.
func TestUpdateTypePlannedDateFilterRefusesBeforeWrites(t *testing.T) {
	body := opsBody(`{"op":"add_property","property":"Harvest Day","format":"date"}`,
		`{"op":"insert_view","name":"Soon","set":{"filters":[{"property":"harvest_day","condition":"equal","value":"later"}]}}`)
	bothRuns(t, func(t *testing.T, dryRun bool) {
		fx := newPreflightFixture(t, optionsIndexed, plantRead())

		_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", body, dryRun, false)

		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Path, "/ops/1")
		assert.Equal(t, preflightWrites{}, fx.counted(), "nothing is created or written")
	})
}

// TestUpdateTypeCompactFilterAcceptsPlannedProperty: the compact filter knows
// the properties the batch creates, with their formats.
func TestUpdateTypeCompactFilterAcceptsPlannedProperty(t *testing.T) {
	for name, body := range map[string][]byte{
		"a select": opsBody(addStage,
			`{"op":"insert_view","name":"Open work","set":{"filter":"stage = \"Open\""}}`),
		"a date": opsBody(`{"op":"add_property","property":"Review Day","format":"date"}`,
			`{"op":"insert_view","name":"Later","set":{"filter":"review_day >= \"2026-07-01\""}}`),
	} {
		t.Run(name, func(t *testing.T) {
			bothRuns(t, func(t *testing.T, dryRun bool) {
				fx := newPreflightFixture(t, optionsIndexed, plantRead())
				_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", body, dryRun, false)
				require.NoError(t, err)
			})
		})
	}
}

// TestUpdateTypeUndeclaredFilterOptionWritesNothing: a filter value naming an
// option the batch neither has nor declares is refused before any write; a
// declared one is stored as the option the batch created.
func TestUpdateTypeUndeclaredFilterOptionWritesNothing(t *testing.T) {
	filter := func(value string) []byte {
		return opsBody(addStage, `{"op":"insert_view","name":"Open work","set":{"filters":[`+
			`{"property":"stage","condition":"equal","value":"`+value+`"}]}}`)
	}

	t.Run("a misspelled option", func(t *testing.T) {
		bothRuns(t, func(t *testing.T, dryRun bool) {
			fx := newPreflightFixture(t, optionsIndexed, plantRead())

			_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", filter("Opne"), dryRun, false)

			apiErr := v2Err(t, err)
			require.NotEmpty(t, apiErr.Issues)
			assert.Contains(t, apiErr.Issues[0].Message, `no option named "Opne"`)
			assert.Equal(t, preflightWrites{}, fx.counted(), "nothing is created or written")
		})
	})

	t.Run("a declared option is stored by the id the batch created", func(t *testing.T) {
		fx := newPreflightFixture(t, optionsIndexed, plantRead())

		_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", filter("Open"), false, false)

		require.NoError(t, err)
		view, _ := fx.committedView(t, "Open work")
		require.Len(t, view.Filters, 1)
		assert.Contains(t, fmt.Sprint(view.Filters[0].Value), "opt-open")
	})
}

// TestUpdateTypeBoardUsesCreatedOptionBeforeIndexing: the board's columns
// resolve the options the same request created, before the index lists
// them, so the view half does not fail after the property half wrote.
func TestUpdateTypeBoardUsesCreatedOptionBeforeIndexing(t *testing.T) {
	fx := newPreflightFixture(t, optionsNotIndexed, plantRead())

	_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", opsBody(addStage,
		`{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage","groups":["Done"]}}`), false, false)

	require.NoError(t, err)
	_, groups := fx.committedView(t, "Pipeline")
	assert.Equal(t, []string{"empty", "opt-done", "opt-open"}, groups)
}

// TestUpdateTypePlannedEmptyOptionIsDistinctFromNoValue: an option named
// "empty" is a column of its own, not the no-value column.
func TestUpdateTypePlannedEmptyOptionIsDistinctFromNoValue(t *testing.T) {
	body := opsBody(`{"op":"add_property","property":"Stage","format":"select","options":[{"name":"Open"},{"name":"empty"}]}`,
		`{"op":"insert_view","name":"Pipeline","set":{"type":"kanban","group_by":"stage","groups":[null,"empty"]}}`)
	bothRuns(t, func(t *testing.T, dryRun bool) {
		fx := newPreflightFixture(t, optionsIndexed, plantRead())

		_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", body, dryRun, false)

		require.NoError(t, err)
		if !dryRun {
			_, groups := fx.committedView(t, "Pipeline")
			assert.Equal(t, []string{"empty", "opt-empty", "opt-open"}, groups)
		}
	})
}

// TestUpdateTypePreviewPrunesRemovedColumns: the preview drops the columns
// of the properties the batch removes before it runs the view ops, as the
// real run does, so an edit of such a column is refused before any write.
func TestUpdateTypePreviewPrunesRemovedColumns(t *testing.T) {
	// given: the type lists a property the user deleted, and its view shows
	// it as a column
	read := typeReadWithViews(viewWithColumns("v-a", "All", "name", "location", "old_field"))
	fx := newPreflightFixture(t, optionsIndexed, read)
	fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
		bundle.RelationKeyId:             domain.String("rel-old"),
		bundle.RelationKeyRelationKey:    domain.String("old_field"),
		bundle.RelationKeyName:           domain.String("Old field"),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		bundle.RelationKeyIsDeleted:      domain.Bool(true),
	}})
	details, err := fx.objectStore.SpaceIndex(testSpaceId).GetDetails(typeOpsTypeId)
	require.NoError(t, err)
	details.SetStringList(bundle.RelationKeyRecommendedRelations, []string{"rel-location", "rel-sun", "rel-water", "rel-old"})
	require.NoError(t, fx.objectStore.SpaceIndex(testSpaceId).UpdateObjectDetails(context.Background(), typeOpsTypeId, details))

	// when
	_, err = fx.UpdateType(context.Background(), testSpaceId, "plant", "", opsBody(
		`{"op":"remove_property","property":"old_field"}`,
		`{"op":"update_view","view":"v-a","columns":{"old_field":{"width":200}}}`), false, false)

	// then: refused at the column the remove takes away, before any write
	apiErr := v2Err(t, err)
	require.NotEmpty(t, apiErr.Issues)
	assert.Equal(t, "/ops/1.columns.old_field", apiErr.Issues[0].Path)
	assert.Equal(t, preflightWrites{}, fx.counted(), "nothing is written")
}

// TestUpdateTypeConsentedFilterOptionIsCreated: with consent, a new name in
// a view filter on a property the batch creates is created before the
// writes, as the dry run reports it, and the filter stores its id.
func TestUpdateTypeConsentedFilterOptionIsCreated(t *testing.T) {
	fx := newPreflightFixture(t, optionsIndexed, plantRead())

	_, err := fx.UpdateType(context.Background(), testSpaceId, "plant", "", opsBody(addStage,
		`{"op":"insert_view","name":"Rewatch","set":{"filters":[{"property":"stage","condition":"equal","value":"Rewatch"}]}}`), false, true)

	require.NoError(t, err)
	assert.Equal(t, []string{"Open", "Done", "Rewatch"}, createdInOrderIdOrder(t, fx.optionCreates))
	view, _ := fx.committedView(t, "Rewatch")
	require.Len(t, view.Filters, 1)
	assert.Contains(t, fmt.Sprint(view.Filters[0].Value), "opt-rewatch")
}
