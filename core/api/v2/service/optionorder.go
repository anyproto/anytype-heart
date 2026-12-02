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
//   - every option an API request creates goes through createRelationOption,
//     and the request then gives its new options orderIds in the order it
//     listed them, after the property's last ordered option, through the
//     same order service the desktop's drag uses (RelationOptionSetOrder);
//   - "option order" is one comparison (relationutils.CompareOptionOrder),
//     shared with the kanban core, which orders a select board's columns by
//     it wherever no stored group order arranges them.

import (
	"context"
	"fmt"
	"slices"

	"github.com/gogo/protobuf/types"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// optionsInOptionOrder lists a property's live options (by its STORED key) in
// option order, nil entries dropped.
func (s *Service) optionsInOptionOrder(spaceId, storedKey string) ([]*model.RelationOption, error) {
	options, err := s.store.SpaceIndex(spaceId).ListRelationOptions(domain.RelationKey(storedKey))
	if err != nil {
		return nil, fmt.Errorf("list options of property %s: %w", storedKey, err)
	}
	options = slices.DeleteFunc(options, func(option *model.RelationOption) bool { return option == nil })
	slices.SortFunc(options, relationutils.CompareOptionOrder)
	return options, nil
}

// createRelationOption is the one mint behind every option this API creates:
// the create-missing resolver (values, view filters, declared vocabularies)
// and POST /properties alike. Ordering is the caller's next step
// (optionOrderRun), because only the caller knows the run an option belongs to.
func (s *Service) createRelationOption(ctx context.Context, spaceId, storedKey, name, color string) (string, error) {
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
	resp := s.mw.ObjectCreateRelationOption(ctx, &pb.RpcObjectCreateRelationOptionRequest{SpaceId: spaceId, Details: details})
	if resp.Error != nil && resp.Error.Code != pb.RpcObjectCreateRelationOptionResponseError_NULL {
		return "", fmt.Errorf("%s", resp.Error.Description)
	}
	return resp.ObjectId, nil
}

// optionOrderRun is the options one request created for one property, in the
// order it listed them, and the existing option they follow: the one with the
// greatest orderId when the run began, empty when no option of the property
// had one (the run then starts the ordered range). Options without an
// orderId are left alone — giving every one of a busy tag property's options
// an orderId to append one tag would rewrite hundreds of objects — so they
// keep sorting after the ordered ones.
type optionOrderRun struct {
	after string
	ids   []string
}

// newOptionOrderRun starts a run for a property, anchored after its last
// ordered option. Called before the run's first option has an orderId, so
// the anchor can only be an option that existed before the request.
func (s *Service) newOptionOrderRun(spaceId, storedKey string) *optionOrderRun {
	run := &optionOrderRun{}
	options, err := s.optionsInOptionOrder(spaceId, storedKey)
	if err != nil {
		log.Warnf("order new options of property %s: %v", storedKey, err)
		return run
	}
	for _, option := range options {
		if option.OrderId != "" {
			run.after = option.Id // option order: the last ordered one wins
		}
	}
	return run
}

// add appends a created option to the run and (re)orders the run through the
// order service. The service keeps every orderId that is already in place, so
// re-sending the run as it grows only writes the new option's. Ordering is
// presentation: the option exists either way, so a failure is logged rather
// than failing the write that created it.
func (s *Service) addToOptionOrderRun(ctx context.Context, spaceId, storedKey string, run *optionOrderRun, optionId string) {
	if optionId == "" || slices.Contains(run.ids, optionId) {
		return
	}
	run.ids = append(run.ids, optionId)
	order := make([]string, 0, len(run.ids)+1)
	if run.after != "" {
		order = append(order, run.after)
	}
	order = append(order, run.ids...)
	resp := s.mw.RelationOptionSetOrder(ctx, &pb.RpcRelationOptionSetOrderRequest{
		SpaceId:             spaceId,
		RelationKey:         storedKey,
		RelationOptionOrder: order,
	})
	if resp == nil {
		log.Warnf("order new options of property %s: no response", storedKey)
		return
	}
	if resp.Error != nil && resp.Error.Code != pb.RpcRelationOptionSetOrderResponseError_NULL {
		log.Warnf("order new options of property %s: %s", storedKey, resp.Error.Description)
	}
}
