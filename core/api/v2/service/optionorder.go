package v2service

// optionorder.go gives select options a defined order on this surface.
//
// The store returns a property's options in no defined order, and the app
// orders them by their orderId (a lexid the desktop writes when a user drags
// an option). Options this API created carried none, so "the order the
// caller listed them in" was lost the moment they were created: a status
// declared Suggested, Upcoming, Watched read back alphabetically, and a
// kanban grouped by it showed its columns in store order.
//
// Two rules fix that:
//   - every option an API request creates goes through createRelationOption
//     with its orderId set at creation: the next lexid after the property's
//     last orderId, in the order the request listed the options (a property
//     with no options starts the range). No existing option is touched, so
//     appending Done to Planned, Doing leaves Planned, Doing where they were;
//   - "option order" is one comparison (relationutils.CompareOptionOrder),
//     the order the app's option picker lists options in.

import (
	"context"
	"fmt"
	"slices"

	"github.com/gogo/protobuf/types"

	"github.com/anyproto/anytype-heart/core/block/editor/order"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// optionsInOptionOrder lists a property's live options (by its STORED key) in
// option order (relationutils.CompareOptionOrder).
func (s *Service) optionsInOptionOrder(spaceId, storedKey string) ([]*model.RelationOption, error) {
	// ListRelationOptions' filters, read as details: option order breaks an
	// orderId tie by the creation date, which model.RelationOption lacks
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{Filters: []database.FilterRequest{
		{
			Condition:   model.BlockContentDataviewFilter_Equal,
			RelationKey: bundle.RelationKeyRelationKey,
			Value:       domain.String(storedKey),
		},
		{
			Condition:   model.BlockContentDataviewFilter_Equal,
			RelationKey: bundle.RelationKeyResolvedLayout,
			Value:       domain.Int64(model.ObjectType_relationOption),
		},
		{
			Condition:   model.BlockContentDataviewFilter_NotEqual,
			RelationKey: bundle.RelationKeyIsUninstalled,
			Value:       domain.Bool(true),
		},
	}})
	if err != nil {
		return nil, fmt.Errorf("list options of property %s: %w", storedKey, err)
	}
	type ranked struct {
		option *model.RelationOption
		order  relationutils.OptionOrder
	}
	sorted := make([]ranked, 0, len(records))
	for _, rec := range records {
		sorted = append(sorted, ranked{
			option: relationutils.OptionFromDetails(rec.Details).RelationOption,
			order:  relationutils.OptionOrderFromDetails(rec.Details),
		})
	}
	slices.SortFunc(sorted, func(a, b ranked) int { return relationutils.CompareOptionOrder(a.order, b.order) })
	options := make([]*model.RelationOption, 0, len(sorted))
	for _, entry := range sorted {
		options = append(options, entry.option)
	}
	return options, nil
}

// createRelationOption is the one mint behind every option this API creates:
// the create-missing resolver (values, view filters, declared vocabularies)
// and POST /properties alike. orderId is the option's place in option order
// (optionOrderRun.next); empty leaves it to the creator, which then places a
// new option as it places one the app creates.
func (s *Service) createRelationOption(ctx context.Context, spaceId, storedKey, name, color, orderId string) (string, error) {
	details := &types.Struct{Fields: map[string]*types.Value{
		// options bind to the STORED relation key (a minted BSON for a
		// space-created property)
		bundle.RelationKeyRelationKey.String(): pbtypes.String(storedKey),
		bundle.RelationKeyName.String():        pbtypes.String(name),
		bundle.RelationKeyOrigin.String():      pbtypes.Int64(int64(model.ObjectOrigin_api)),
	}}
	if color != "" {
		details.Fields[bundle.RelationKeyRelationOptionColor.String()] = pbtypes.String(color)
	}
	if orderId != "" {
		details.Fields[bundle.RelationKeyOrderId.String()] = pbtypes.String(orderId)
	}
	resp := s.mw.ObjectCreateRelationOption(ctx, &pb.RpcObjectCreateRelationOptionRequest{SpaceId: spaceId, Details: details})
	if resp.Error != nil && resp.Error.Code != pb.RpcObjectCreateRelationOptionResponseError_NULL {
		return "", fmt.Errorf("%s", resp.Error.Description)
	}
	return resp.ObjectId, nil
}

// optionOrderRun places the options one request creates for one property:
// each takes the next lexid after the previous one, so they read back in the
// order the request listed them, after every option the property already
// had. Existing options keep their orderIds: nothing is reordered.
type optionOrderRun struct {
	// ranked is false when the run assigns no orderId: the property has
	// options and none carries one (an order nobody set; ranking the new
	// option would put it before all of them)
	ranked bool
	// last is the orderId the next option goes after; empty starts the range
	last string
}

// newOptionOrderRun starts a run for a property, after its greatest orderId.
// Called before the run's first option exists, so the anchor is an option
// that existed before the request. A lookup that fails fails the create: an
// option sent without an orderId would be placed by the creator, first.
func (s *Service) newOptionOrderRun(spaceId, storedKey string) (*optionOrderRun, error) {
	options, err := s.optionsInOptionOrder(spaceId, storedKey)
	if err != nil {
		return nil, fmt.Errorf("place new options of property %s: %w", storedKey, err)
	}
	run := &optionOrderRun{ranked: len(options) == 0}
	for _, option := range options {
		if option.OrderId != "" {
			// option order puts the ranked options first, by orderId: the
			// last ranked one has the greatest
			run.ranked, run.last = true, option.OrderId
		}
	}
	return run, nil
}

// next is the orderId of the run's next option, empty when the run assigns
// none.
func (run *optionOrderRun) next() string {
	if run == nil || !run.ranked {
		return ""
	}
	if run.last == "" {
		run.last = order.LexId.Middle()
	} else {
		run.last = order.LexId.Next(run.last)
	}
	return run.last
}
