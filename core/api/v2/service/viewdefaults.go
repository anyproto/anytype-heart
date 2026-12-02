package v2service

// viewdefaults.go decides the columns a view starts with when its author
// names none — insert_view without copy_from and columns, and a create_query
// view without columns: the name and the object's own fields shown, the
// app's bookkeeping columns hidden.
//
// The bare default used to show every column the dataview listed, and a
// type's or collection's dataview lists the bookkeeping ones (Creation date,
// Created by, Last modified date and by, Last opened date, Backlinks) from the
// moment it is built. In the eval, 29 of 36 model-added type views and 17 of
// 24 kanbans carried all six on every card; the clean views were the ones
// copied from the default view or given explicit columns.
//
// The object's own fields are:
//   - on a type's dataview, the type's property definitions (its featured and
//     recommended lists, as the type's own default view shows them);
//   - on a query's or collection's, the dataview's properties.
//
// Either way a bookkeeping property stays hidden, and on a collection so do
// the filler columns the app's collection default lists for every collection
// (tag, description), which it hides too. A hidden column is still a column:
// one update_view flips it.

import (
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// systemViewColumn reports whether a stored key is one of the app's own
// bookkeeping properties: a built-in the app maintains, read-only or hidden
// in the bundle (Creation date, Created by, Last modified date and by, Last
// opened date, Backlinks, Links, Object type, …). The name is not: it is the
// row's title.
func systemViewColumn(stored string) bool {
	if stored == bundle.RelationKeyName.String() {
		return false
	}
	rel, err := bundle.GetRelation(domain.RelationKey(stored))
	if err != nil {
		return false
	}
	return rel.ReadOnly || rel.Hidden
}

// collectionFillerColumns are the editable built-ins the app's collection
// default lists, hidden, for every collection whatever it holds.
var collectionFillerColumns = map[string]bool{
	bundle.RelationKeyTag.String():         true,
	bundle.RelationKeyDescription.String(): true,
}

// typeFieldRelationLists are the type lists whose properties are the type's
// own fields in a view: the ones the type's default view shows.
var typeFieldRelationLists = []domain.RelationKey{
	bundle.RelationKeyRecommendedFeaturedRelations,
	bundle.RelationKeyRecommendedRelations,
}

// typeFieldKeys is the stored keys of a type's own fields, read off its
// details; byId resolves a relation object id to its stored key. It is nil
// when an id does not resolve (a relation not indexed yet): the caller then
// falls back to the dataview's own properties rather than hide a field.
func typeFieldKeys(details *domain.Details, byId func(id string) (string, bool)) map[string]bool {
	out := map[string]bool{}
	if details == nil {
		return out
	}
	for _, list := range typeFieldRelationLists {
		for _, id := range details.GetStringList(list) {
			key, ok := byId(id)
			if !ok || key == "" {
				return nil
			}
			out[key] = true
		}
	}
	return out
}

// defaultColumnShown is the rule for one property of a view built without
// columns. typeFields is the type's own fields when the dataview is a type's
// (nil otherwise).
func defaultColumnShown(stored string, typeFields map[string]bool, isCollection bool) bool {
	switch {
	case stored == bundle.RelationKeyName.String():
		return true
	case systemViewColumn(stored):
		return false
	case typeFields != nil:
		return typeFields[stored]
	case isCollection:
		return !collectionFillerColumns[stored]
	}
	return true
}

// bareViewColumns is the column list of an insert_view that names neither
// copy_from nor columns: one column per property the dataview lists, in its
// order, the name and the object's own fields shown and the rest hidden.
func (a *v2StateApplier) bareViewColumns(edited map[string]any) []any {
	isCollection, _ := edited["is_collection"].(bool)
	var typeFields map[string]bool
	if a.sbType == model.SmartBlockType_STType {
		a.marshalOptions() // primes the resolver this PATCH reuses
		typeFields = typeFieldKeys(a.st.Details(), func(id string) (string, bool) {
			def, ok := a.marshalResolver.PropertyById(id)
			return string(def.Key), ok
		})
	}
	props, _ := edited["properties"].([]any)
	columns := make([]any, 0, len(props))
	for _, raw := range props {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		spelling, _ := p["property"].(string)
		if spelling == "" {
			continue
		}
		stored := a.storedViewKey(spelling)
		if stored == "" {
			stored = spelling
		}
		column := map[string]any{"property": spelling}
		if !defaultColumnShown(stored, typeFields, isCollection) {
			column["hidden"] = true
		}
		columns = append(columns, column)
	}
	if len(columns) == 0 {
		columns = []any{map[string]any{"property": "name"}}
	}
	return columns
}
