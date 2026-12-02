package kanban

import (
	"fmt"
	"slices"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

type GroupStatus struct {
	key     domain.RelationKey
	store   objectstore.ObjectStore
	Options []*model.RelationOption
	// order holds each option's order fields (orderId, creation date), by id
	order map[string]relationutils.OptionOrder
}

// InitGroups loads the property's options in the store's listing order, with
// the fields their column order is computed from (MakeGroups).
func (gs *GroupStatus) InitGroups(spaceID string, f *database.Filters) error {
	if spaceID == "" {
		return fmt.Errorf("spaceId is required")
	}
	// the filters of ListRelationOptions, read as details: the creation date
	// a column order tie-break needs is not on model.RelationOption
	records, err := gs.store.SpaceIndex(spaceID).Query(database.Query{Filters: []database.FilterRequest{
		{
			Condition:   model.BlockContentDataviewFilter_Equal,
			RelationKey: bundle.RelationKeyRelationKey,
			Value:       domain.String(gs.key),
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
		return err
	}
	gs.Options = make([]*model.RelationOption, 0, len(records))
	gs.order = make(map[string]relationutils.OptionOrder, len(records))
	for _, rec := range records {
		option := relationutils.OptionFromDetails(rec.Details).RelationOption
		gs.Options = append(gs.Options, option)
		gs.order[option.Id] = relationutils.OptionOrderFromDetails(rec.Details)
	}
	return nil
}

// MakeGroups makes one group per distinct option name, in column order.
//
// Which option carries a name's group is decided in the store's listing
// order, never in the column order: a group's id is its filter value and the
// key its stored hidden/color settings are saved under, so a reorder that
// handed the group to a twin would drop that twin's cards from the column and
// the settings from the board.
//
// The columns, where no stored group order arranges them (a user's drag wins
// in the client), come in option order (relationutils.CompareOptionOrder),
// the order the app's option picker lists the options in: a column sits
// where the first of its options does.
func (gs *GroupStatus) MakeGroups() (GroupSlice, error) {
	type column struct {
		group Group
		rank  relationutils.OptionOrder
	}
	var columns []column
	byName := make(map[string]int)

	for _, rel := range gs.Options {
		rank, ok := gs.order[rel.Id]
		if !ok {
			rank = relationutils.OptionOrder{Id: rel.Id, OrderId: rel.OrderId}
		}
		i, seen := byName[rel.Text]
		if !seen {
			byName[rel.Text] = len(columns)
			columns = append(columns, column{
				group: Group{Id: rel.Id, Data: GroupData{Ids: []string{rel.Id}}},
				rank:  rank,
			})
			continue
		}
		if relationutils.CompareOptionOrder(rank, columns[i].rank) < 0 {
			columns[i].rank = rank
		}
	}

	slices.SortFunc(columns, func(a, b column) int { return relationutils.CompareOptionOrder(a.rank, b.rank) })

	groups := make(GroupSlice, 0, len(columns))
	for _, c := range columns {
		groups = append(groups, c.group)
	}
	return groups, nil
}

// MakeDataViewGroups lists the no-value group ("empty") first, then the
// option groups in column order (MakeGroups).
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
