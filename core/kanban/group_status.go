package kanban

import (
	"fmt"
	"slices"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

type GroupStatus struct {
	key     domain.RelationKey
	store   objectstore.ObjectStore
	Options []*model.RelationOption
}

// InitGroups loads the property's options in option order
// (relationutils.CompareOptionOrder): the store lists them in no defined
// order, and that order is the board's column order wherever the view has
// no stored group order of its own — a board made by any client or the API
// shows a status in the order its options were declared or reordered in,
// and an option added later takes its place in that order. A stored group
// order (the user's drag) still wins in the client.
func (gs *GroupStatus) InitGroups(spaceID string, f *database.Filters) error {
	if spaceID == "" {
		return fmt.Errorf("spaceId is required")
	}
	options, err := gs.store.SpaceIndex(spaceID).ListRelationOptions(gs.key)
	if err != nil {
		return err
	}
	options = slices.DeleteFunc(options, func(option *model.RelationOption) bool { return option == nil })
	slices.SortFunc(options, relationutils.CompareOptionOrder)

	gs.Options = options

	return nil
}

// MakeGroups makes one group per distinct option name, in option order; of
// options sharing a name, the first in option order carries the group.
func (gs *GroupStatus) MakeGroups() (GroupSlice, error) {
	var groups GroupSlice

	uniqMap := make(map[string]bool)

	for _, rel := range gs.Options {
		if !uniqMap[rel.Text] {
			uniqMap[rel.Text] = true
			groups = append(groups, Group{
				Id:   rel.Id,
				Data: GroupData{Ids: []string{rel.Id}},
			})
		}
	}

	return groups, nil
}

// MakeDataViewGroups lists the no-value group ("empty") first, then the
// option groups in option order.
func (gs *GroupStatus) MakeDataViewGroups() ([]*model.BlockContentDataviewGroup, error) {
	var result []*model.BlockContentDataviewGroup

	groups, err := gs.MakeGroups()
	if err != nil {
		return nil, err
	}

	for _, g := range groups {
		if len(g.Data.Ids) < 1 {
			continue
		}
		result = append(result, &model.BlockContentDataviewGroup{
			Id: g.Id,
			Value: &model.BlockContentDataviewGroupValueOfStatus{
				Status: &model.BlockContentDataviewStatus{
					Id: g.Data.Ids[0],
				}},
		})
	}

	result = append([]*model.BlockContentDataviewGroup{{
		Id:    "empty",
		Value: &model.BlockContentDataviewGroupValueOfStatus{Status: &model.BlockContentDataviewStatus{}},
	}}, result...)

	return result, nil
}
