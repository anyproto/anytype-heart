package v2service

// typeviews.go settles the first view of a type create_type made. The view
// itself is built by the type editor when the type is created
// (ObjectType.CreationStateMigration → dataviewTemplates): name, the type's
// featured and recommended properties shown, the bookkeeping columns listed
// and hidden. A type the API creates carries Creation date, Created by and
// Links among its recommended properties (ObjectCreateObjectType's defaults,
// ensureRegularRecommendedList), so its "All" view showed all three on every
// row and card — the clutter left in the eval once inserted views were
// clean. The core template is the product's default for types made in the
// app and stays as it is; this pass applies the API's own view default
// (viewdefaults.go) to the views of a type the API just created: the name and
// the type's own fields shown, the app's bookkeeping columns hidden.

import (
	"context"
	"fmt"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/block/editor/template"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// settleCreatedTypeViews applies the view default to a type create_type
// just made, reading it first and committing only when a view shows a
// bookkeeping column or lacks one of the type's own fields. It returns the
// read the receipt's etag comes from (re-read after a commit), and a warning
// when the views could not be settled: the type exists either way, so a
// failure here is reported, never turned into a failed create.
func (s *Service) settleCreatedTypeViews(ctx context.Context, spaceId, typeId, typeKey string) (apicore.ObjectRead, *v2model.Issue, error) {
	read, err := s.reader.ReadObject(ctx, spaceId, typeId)
	if err != nil {
		return read, nil, err
	}
	if read.Snapshot == nil {
		return read, nil, nil
	}
	var probe *model.BlockContentDataview
	for _, block := range read.Snapshot.Blocks {
		if dv := block.GetDataview(); dv != nil {
			probe = pbtypes.CopyBlock(block).GetDataview()
			break
		}
	}
	own := s.typeOwnFieldLinks(spaceId, domain.NewDetailsFromProto(read.Snapshot.Details))
	if probe == nil || !settleTypeDataview(probe, own) {
		return read, nil, nil
	}
	_, err = s.mutator.MutateObject(ctx, spaceId, typeId, apicore.EditNeeds{}, func(edit apicore.ObjectEdit) error {
		block := typeDataviewBlock(edit.State)
		if block == nil {
			return nil
		}
		edited := block.Copy()
		if !settleTypeDataview(edited.Model().GetDataview(), s.typeOwnFieldLinks(spaceId, edit.State.Details())) {
			return nil
		}
		edit.State.Set(edited)
		return nil
	})
	if err != nil {
		warning := v2model.Issue{
			Message: fmt.Sprintf("the type was created, but its default view still shows the app's bookkeeping columns: %v", err),
		}.Hintf("hide them with update_view through %s", v2model.RefUpdateType(spaceId, typeKey))
		return read, &warning, nil
	}
	if again, err := s.reader.ReadObject(ctx, spaceId, typeId); err == nil {
		read = again
	}
	return read, nil, nil
}

// typeOwnFieldLinks is a type's own fields as dataview links — its featured
// and recommended properties, the lists its default view shows — without the
// object type itself and the app's bookkeeping properties. A relation the
// index cannot answer for yet is left out: the view keeps whatever it has
// for it.
func (s *Service) typeOwnFieldLinks(spaceId string, details *domain.Details) []*model.RelationLink {
	if details == nil {
		return nil
	}
	index := s.store.SpaceIndex(spaceId)
	var links []*model.RelationLink
	seen := map[string]bool{}
	for _, list := range typeFieldRelationLists {
		for _, id := range details.GetStringList(list) {
			rel, err := index.GetRelationById(id)
			if err != nil || rel == nil || rel.Key == "" || seen[rel.Key] {
				continue
			}
			seen[rel.Key] = true
			if rel.Key == bundle.RelationKeyType.String() || systemViewColumn(rel.Key) {
				continue
			}
			links = append(links, &model.RelationLink{Key: rel.Key, Format: rel.Format})
		}
	}
	return links
}

// settleTypeDataview applies the view default to every view of a type's
// dataview: a shown bookkeeping column is hidden, and a field of the type's
// own the view lacks (the index had not caught up with a property the same
// create minted when the view was built) joins it, shown — through the same
// add update_type's add_property uses. Reports whether anything changed.
func settleTypeDataview(dv *model.BlockContentDataview, own []*model.RelationLink) bool {
	if dv == nil {
		return false
	}
	changed := false
	for _, view := range dv.Views {
		if view == nil {
			continue
		}
		for _, column := range view.Relations {
			if column != nil && column.IsVisible && systemViewColumn(column.Key) {
				column.IsVisible = false
				changed = true
			}
		}
	}
	for _, link := range own {
		if _, added := template.AddTypeDataviewColumn(dv, link, true); added {
			changed = true
		}
	}
	return changed
}
