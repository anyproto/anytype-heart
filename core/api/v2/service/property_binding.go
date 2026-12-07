package v2service

// property_binding.go — the object's type decides between two properties
// that answer to one spelling, for an object read and an object edit.
//
// A space's own property may be served under the spelling of a built-in the
// space does not have (`author`). An object of a type that lists that
// property can still hold a value under the BUILT-IN's stored key: it was
// written before the space's own property existed, or it arrived from
// another device. Read and edit then treat the type's property as the one
// the spelling names:
//
//   - only the built-in value, of the same format: the read shows it as the
//     type's property, nothing is rewritten, and the first write that changes
//     the value moves it under the type's property;
//   - both values, or a built-in value of another format: the read shows the
//     type's property, and the built-in value stays as stored, said in a
//     warning and not editable here.
//
// Nothing here writes on a read. Search, list rows, streams and saved
// queries do not apply this rule: they read the store as it is.

import (
	"fmt"
	"maps"
	"slices"

	"github.com/gogo/protobuf/types"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// propertyBinding ties a property the object's type lists to the built-in
// whose spelling it is served under.
type propertyBinding struct {
	propertyEntry
	// fallback is the built-in's stored key, which the object may hold a
	// value under
	fallback string
	// compatible: the built-in's format is the property's, so the built-in
	// value reads as the property's
	compatible bool
}

// propertyBindings are the bindings of a type whose lists are scope, keyed
// by the stored key of the type's property. A property binds when it is the
// space's own, the type lists it, and its served spelling is the api slug of
// a built-in that keeps no claim on that slug and is not live in the space.
// Two listed properties under one built-in's spelling bind neither.
func propertyBindings(entries []propertyEntry, scope map[string]bool) map[string]propertyBinding {
	if len(scope) == 0 {
		return nil
	}
	holders := map[string][]propertyEntry{}
	for _, e := range entries {
		if e.Id == "" || !scope[e.Id] || e.Hidden || e.Slug == "" || bundle.HasRelation(domain.RelationKey(e.Key)) {
			continue
		}
		key, ok := bundle.RelationKeyByApiSlug(e.Slug)
		if !ok || bundle.RelationKeepsApiSlug(key) || propertyKeyInstalledIn(entries, key.String()) {
			continue
		}
		holders[key.String()] = append(holders[key.String()], e)
	}
	var bindings map[string]propertyBinding
	for fallback, bound := range holders {
		if len(bound) != 1 {
			continue
		}
		format, err := bundle.GetRelationFormat(domain.RelationKey(fallback))
		if bindings == nil {
			bindings = map[string]propertyBinding{}
		}
		bindings[bound[0].Key] = propertyBinding{
			propertyEntry: bound[0],
			fallback:      fallback,
			compatible:    err == nil && format == bound[0].Format && !optionBackedFormat(format),
		}
	}
	return bindings
}

// optionBackedFormat reports a format whose values are option ids. An option
// belongs to one property, so a built-in's value is never read or moved as
// another property's: the ids would name options that property does not have.
func optionBackedFormat(format model.RelationFormat) bool {
	return format == model.RelationFormat_status || format == model.RelationFormat_tag
}

// boundFallback is the binding whose built-in key is key.
func boundFallback(bindings map[string]propertyBinding, key string) (propertyBinding, bool) {
	for _, b := range bindings {
		if b.fallback == key {
			return b, true
		}
	}
	return propertyBinding{}, false
}

// movable reports whether the object's built-in value stands in for the
// type's property: it holds one, holds none under the property itself, and
// the formats agree — the built-in's, the property's, and the one the object
// recorded for the value when it has a link for it.
func (b propertyBinding) movable(has func(key string) bool, links []*model.RelationLink) bool {
	if !b.compatible || !has(b.fallback) || has(b.Key) {
		return false
	}
	for _, link := range links {
		if link.Key == b.fallback {
			return link.Format == b.Format
		}
	}
	return true
}

// projectBoundProperties is the snapshot an object read and an edit's
// rendering marshal: a movable built-in value is shown under the type's
// property, and a built-in value that is not movable is left out. preserved
// lists the bindings whose built-in value was left out. The snapshot given
// is never changed; with nothing to project it is returned as it is.
func projectBoundProperties(snapshot *model.SmartBlockSnapshotBase, bindings map[string]propertyBinding) (*model.SmartBlockSnapshotBase, []propertyBinding) {
	if snapshot == nil || len(bindings) == 0 {
		return snapshot, nil
	}
	stored := snapshot.GetDetails().GetFields()
	has := func(key string) bool { _, ok := stored[key]; return ok }
	var (
		out       *model.SmartBlockSnapshotBase
		preserved []propertyBinding
	)
	for _, key := range sortedKeys(bindings) {
		b := bindings[key]
		value, held := stored[b.fallback]
		if !held {
			continue
		}
		if out == nil {
			projected := *snapshot
			projected.Details = &types.Struct{Fields: maps.Clone(stored)}
			projected.RelationLinks = slices.Clone(snapshot.RelationLinks)
			out = &projected
		}
		delete(out.Details.Fields, b.fallback)
		out.RelationLinks = slices.DeleteFunc(out.RelationLinks, func(link *model.RelationLink) bool { return link.Key == b.fallback })
		if !b.movable(has, snapshot.RelationLinks) {
			preserved = append(preserved, b)
			continue
		}
		out.Details.Fields[key] = value
		if len(snapshot.RelationLinks) > 0 && !slices.ContainsFunc(out.RelationLinks, func(link *model.RelationLink) bool { return link.Key == key }) {
			out.RelationLinks = append(out.RelationLinks, &model.RelationLink{Key: key, Format: b.Format})
		}
		// a property block that shows the built-in value shows the type's
		// property, as the details above do
		for i, block := range out.Blocks {
			rel := block.GetRelation()
			if rel == nil || rel.Key != b.fallback {
				continue
			}
			if &out.Blocks[0] == &snapshot.Blocks[0] {
				out.Blocks = slices.Clone(snapshot.Blocks)
			}
			shown := *block
			shown.Content = &model.BlockContentOfRelation{Relation: &model.BlockContentRelation{Key: key}}
			out.Blocks[i] = &shown
		}
	}
	if out == nil {
		return snapshot, nil
	}
	return out, preserved
}

// preservedValueWarning says that the object holds a built-in value the
// document does not show. spelled is the type's property as the document
// spells it.
func preservedValueWarning(b propertyBinding, path, spelled string) v2model.Issue {
	name := b.fallback
	if rel, err := bundle.GetRelation(domain.RelationKey(b.fallback)); err == nil && rel.Name != "" {
		name = rel.Name
	}
	return v2model.Issue{
		Path: path,
		Message: fmt.Sprintf("this object also holds a value under the built-in property %q, which this space does not have: "+
			"it is kept as stored, apart from %q, and is not shown or edited here", name, spelled),
	}
}

// objectBindings are the bindings of the object a read returned: by its
// type, or for a template by its target. A scope or property list that
// cannot be read binds nothing, and the read serves the object as stored.
func (s *Service) objectBindings(spaceId string, pc *patchContext) map[string]propertyBinding {
	if pc == nil || len(pc.objectScope) == 0 {
		return nil
	}
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return nil
	}
	return propertyBindings(entries, pc.objectScope)
}

// bindings are the bindings of the type the object has NOW: a set_type or a
// retarget earlier in the batch has moved the scope they are read from.
func (a *v2StateApplier) bindings() map[string]propertyBinding {
	if a.resolvers == nil || len(a.resolvers.scope) == 0 {
		return nil
	}
	entries, err := a.propEntries()
	if err != nil {
		return nil
	}
	return propertyBindings(entries, a.resolvers.scope)
}

// boundValue is the value an edit of key starts from. For a bound property
// whose built-in value is movable that is the built-in's, and moved is true:
// a write that changes the value calls moveBound first.
func (a *v2StateApplier) boundValue(bindings map[string]propertyBinding, key string) (value domain.Value, has, moved bool) {
	details := a.st.CombinedDetails()
	if b, ok := bindings[key]; ok && b.movable(func(k string) bool { return details.Has(domain.RelationKey(k)) }, a.st.PickRelationLinks()) {
		return details.Get(domain.RelationKey(b.fallback)), true, true
	}
	return details.Get(domain.RelationKey(key)), details.Has(domain.RelationKey(key)), false
}

// moveBound takes the built-in value and its link off the object, in the
// state change that writes the type's property.
func (a *v2StateApplier) moveBound(bindings map[string]propertyBinding, key string) {
	b, ok := bindings[key]
	if !ok {
		return
	}
	// the value keeps its place in the object's header: the featured list
	// names the type's property where it named the built-in
	featured := a.st.Details().GetStringList(bundle.RelationKeyFeaturedRelations)
	if at := slices.Index(featured, b.fallback); at >= 0 && !slices.Contains(featured, key) {
		featured = slices.Clone(featured)
		featured[at] = key
		a.st.SetDetail(bundle.RelationKeyFeaturedRelations, domain.StringList(featured))
	}
	// and its property blocks show the type's property
	for _, block := range a.st.Blocks() {
		if rel := block.GetRelation(); rel != nil && rel.Key == b.fallback {
			if live := a.st.Get(block.Id); live != nil {
				if content := live.Model().GetRelation(); content != nil {
					content.Key = key
				}
			}
		}
	}
	a.st.RemoveRelation(domain.RelationKey(b.fallback))
}

// preserved reports a bound property whose built-in value the object keeps
// apart: it holds one, and the property does not stand for it.
func (a *v2StateApplier) preserved(bindings map[string]propertyBinding, key string) (propertyBinding, bool) {
	b, ok := bindings[key]
	if !ok {
		return propertyBinding{}, false
	}
	details := a.st.CombinedDetails()
	if !details.Has(domain.RelationKey(b.fallback)) {
		return propertyBinding{}, false
	}
	if b.movable(func(k string) bool { return details.Has(domain.RelationKey(k)) }, a.st.PickRelationLinks()) {
		return propertyBinding{}, false
	}
	return b, true
}

// clearRefusedIssue refuses clearing a property while the object keeps a
// built-in value apart from it: with the property empty, the kept value
// would read as the property's and the next clear would delete it.
func clearRefusedIssue(b propertyBinding, spelling, path string) v2model.Issue {
	name := b.fallback
	if rel, err := bundle.GetRelation(domain.RelationKey(b.fallback)); err == nil && rel.Name != "" {
		name = rel.Name
	}
	return v2model.Issue{
		Path:    path,
		Message: fmt.Sprintf("%q cannot be cleared on this object: it also holds a value under the built-in property %q, which the API keeps as stored", spelling, name),
		Hint:    fmt.Sprintf("set %q to another value instead", spelling),
	}
}

// valueFormat is the format a bound property's value is decoded and linked
// with: the one its binding was read with, so a format read that fails later
// cannot decode the same input another way.
func (a *v2StateApplier) valueFormat(bindings map[string]propertyBinding, key string) model.RelationFormat {
	if b, ok := bindings[key]; ok {
		return b.Format
	}
	return a.propertyFormat(key)
}

// boundFormats answers a bound property's format from its binding.
func boundFormats(opts anyblockjson.Options, bindings map[string]propertyBinding) anyblockjson.Options {
	if len(bindings) == 0 {
		return opts
	}
	inner := opts.ResolveFormat
	opts.ResolveFormat = func(key domain.RelationKey) (model.RelationFormat, bool) {
		if b, ok := bindings[string(key)]; ok {
			return b.Format, true
		}
		if inner == nil {
			return 0, false
		}
		return inner(key)
	}
	return opts
}

// sameValue compares a value written with the one the object shows. A
// list-shaped property holds one id as a scalar or as a one-item list, and a
// read serves both as a list: the two are one value.
func sameValue(format model.RelationFormat, a, b domain.Value) bool {
	if v2ListShapedFormats[format] {
		return slices.Equal(a.WrapToStringList(), b.WrapToStringList())
	}
	return a.Equal(b)
}

// unlistedCollision reports the built-in whose value this object holds and
// whose spelling a property of the space's own is served under, when the
// object's type does not list that property and the spelling the caller
// wrote addresses the built-in too: the spelling then names both, and
// nothing decides. A spelling only the property answers to (its display
// name, its stored key) is the property's.
func (a *v2StateApplier) unlistedCollision(bindings map[string]propertyBinding, entries []propertyEntry, key, spelling string) (propertyBinding, bool) {
	details := a.st.CombinedDetails()
	return collidingBuiltIn(bindings, entries, key, spelling, func(k string) bool { return details.Has(domain.RelationKey(k)) })
}

// collidingBuiltIn is unlistedCollision over any view of the object's
// details: has reports whether the object holds a value under a stored key.
func collidingBuiltIn(bindings map[string]propertyBinding, entries []propertyEntry, key, spelling string, has func(string) bool) (propertyBinding, bool) {
	if _, bound := bindings[key]; bound || spelling == key {
		return propertyBinding{}, false
	}
	at := slices.IndexFunc(entries, func(e propertyEntry) bool { return e.Key == key && e.Id != "" })
	if at < 0 {
		return propertyBinding{}, false
	}
	b, would := propertyBindings(entries, map[string]bool{entries[at].Id: true})[key]
	if !would || !has(b.fallback) {
		return propertyBinding{}, false
	}
	if named, ok := bundledPropertyNamed(spelling); !ok || named != b.fallback {
		return propertyBinding{}, false
	}
	return b, true
}

// unlistedCollisionError is the ambiguity refusal for unlistedCollision.
func unlistedCollisionError(b propertyBinding, spelling, path string) error {
	name := b.fallback
	if rel, err := bundle.GetRelation(domain.RelationKey(b.fallback)); err == nil && rel.Name != "" {
		name = rel.Name
	}
	own := fmt.Sprintf("this space's property %q, which this object's type does not list (address it as %q)", b.Name, b.Key)
	if spelling == b.fallback {
		// the built-in's stored key is the spelling just refused (Genre is
		// `genre` both ways): naming it as an address would send the same
		// request back
		return v2model.AmbiguousInput(
			fmt.Sprintf("property key %q is ambiguous", spelling),
			v2model.Issue{Path: path,
				Message: fmt.Sprintf("%q matches the value this object holds under the built-in property %q and %s", spelling, name, own),
				Hint: fmt.Sprintf("address this space's property as %q; the built-in value has no address of its own on this object, because its key is the spelling the space's property is served under",
					b.Key)})
	}
	return ambiguousKeyError("property key", spelling, path, []string{
		fmt.Sprintf("the value this object holds under the built-in property %q (address it as %q)", name, b.fallback),
		own,
	})
}

// propertyBlockSpellings collects, from document-form blocks, the spelling
// each property block that states an id gives its `property`, through
// nested children and table cells.
func propertyBlockSpellings(out map[string]string, nodes ...any) {
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case []any:
			for _, child := range node {
				walk(child)
			}
		case []map[string]any:
			for _, child := range node {
				walk(child)
			}
		case map[string]any:
			id, hasId := node["id"].(string)
			if prop, ok := node["property"].(string); ok && hasId && id != "" && node["type"] == "property" {
				out[id] = prop
			}
			for _, member := range []string{"children", "rows", "cells"} {
				walk(node[member])
			}
		}
	}
	for _, node := range nodes {
		walk(node)
	}
}

// cellRootProperty is the property a table cell's own block names, when the
// cell is a property block: the cell is one block object, or a run whose
// first element is the cell itself.
func cellRootProperty(cell any) (string, bool) {
	if run, ok := cell.([]any); ok && len(run) > 0 {
		cell = run[0]
	}
	root, ok := cell.(map[string]any)
	if !ok || root["type"] != "property" {
		return "", false
	}
	prop, ok := root["property"].(string)
	return prop, ok
}

// repointedPropertyBlocks are the ids of the property blocks a caller's
// payload spells differently from the document as rendered: an explicit
// change of the block's property. A block the payload sends back as it was
// served, or does not carry, is not in the set. Call it before the payload's
// key slots are rewritten.
func repointedPropertyBlocks(rendered []map[string]any, payload ...any) map[string]bool {
	sent := map[string]string{}
	propertyBlockSpellings(sent, payload...)
	if len(sent) == 0 {
		return nil
	}
	served := map[string]string{}
	propertyBlockSpellings(served, rendered)
	var out map[string]bool
	for id, spelling := range sent {
		if was, ok := served[id]; !ok || was != spelling {
			if out == nil {
				out = map[string]bool{}
			}
			out[id] = true
		}
	}
	return out
}

// keepBoundBlockKeys restores, on blocks an op re-imported from the rendered
// document, the stored key of a property block the op did not re-point: the
// render shows a bound built-in's block under the type's property, and only
// the value's move rewrites the block. One rule for update_block,
// replace_subtree and set_cell: a reused block whose property the caller
// left alone or sent back as served keeps the key it is stored under, and a
// block in repointed, whose property the caller spelled differently, takes
// what the caller named.
func (a *v2StateApplier) keepBoundBlockKeys(blocks []*model.Block, repointed map[string]bool) {
	bindings := a.bindings()
	if len(bindings) == 0 {
		return
	}
	for _, block := range blocks {
		rel := block.GetRelation()
		if rel == nil || repointed[block.Id] {
			continue
		}
		live := a.st.Pick(block.Id)
		if live == nil {
			continue
		}
		stored := live.Model().GetRelation()
		if stored == nil {
			continue
		}
		if b, bound := boundFallback(bindings, stored.Key); bound && rel.Key == b.Key {
			rel.Key = stored.Key
		}
	}
}

// warnPreserved says, once per PATCH and property, that an edit of key left
// a built-in value on the object untouched.
func (a *v2StateApplier) warnPreserved(bindings map[string]propertyBinding, key, path, spelled string) {
	b, ok := bindings[key]
	if !ok || !a.st.CombinedDetails().Has(domain.RelationKey(b.fallback)) {
		return
	}
	if a.preservedWarned == nil {
		a.preservedWarned = map[string]bool{}
	}
	if a.preservedWarned[key] {
		return
	}
	a.preservedWarned[key] = true
	a.warnings = append(a.warnings, preservedValueWarning(b, path, spelled))
}

// boundSpelling is the type's property as this request's documents spell it.
func (a *v2StateApplier) boundSpelling(b propertyBinding) string {
	if a.v.names && b.Name != "" {
		return b.Name
	}
	return b.Slug
}

// boundFallbackIssue refuses an edit that addresses a bound built-in value by
// the built-in's own key: the type's property is the address.
func boundFallbackIssue(b propertyBinding, spelling, path, property string) v2model.Issue {
	return v2model.Issue{
		Path: path,
		Message: fmt.Sprintf("%q is a built-in property this space does not have, and this object's type has %q under that spelling: "+
			"a value the object holds under the built-in is not edited by its key", spelling, property),
		Hint: fmt.Sprintf("address the property as %q", property),
	}
}
