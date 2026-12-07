package v2service

import (
	"bytes"
	"encoding/json"
	"fmt"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
)

// blockKeys resolves the property key slots blocks carry — a property block's
// `property`, a dataview's `properties` and every view slot — to stored keys
// BEFORE the codec imports them. The codec's vocabulary takes an exact stored
// key verbatim and settles a shared spelling by the document's own type, so
// for a key two properties answer to (a space's own `priority` beside the
// installed built-in) it binds the built-in whatever the type lists, and for
// a dataview it asks the wrong type altogether: a query's views describe the
// type it queries, not the query object's own type.
type blockKeys struct {
	s       *Service
	spaceId string
	kc      *keyCanon
	// objectScope settles property blocks: the object's own type
	objectScope map[string]bool
	// sourceScope settles a dataview that names no source of its own: the
	// document's queried type (`query_source`, a set's setOf)
	sourceScope map[string]bool
	// changed reports whether any slot was respelled
	changed bool
	// introduced marks blocks the caller is adding (a new document, an
	// insert): their key slots are new references, so a built-in property
	// the space does not have is refused there (keyCanon.refuseAbsent)
	introduced bool
}

func (s *Service) newBlockKeys(spaceId string, objectScope, sourceScope map[string]bool) *blockKeys {
	return &blockKeys{s: s, spaceId: spaceId, objectScope: objectScope, sourceScope: sourceScope}
}

func (b *blockKeys) canon() (*keyCanon, error) {
	if b.kc == nil {
		kc, err := b.s.newKeyCanon(b.spaceId)
		if err != nil {
			return nil, fmt.Errorf("load property keys: %w", err)
		}
		kc.refuseAbsent = b.introduced
		b.kc = kc
	}
	return b.kc, nil
}

// rewrite walks decoded blocks in place; path is the JSON pointer of the list.
func (b *blockKeys) rewrite(blocks []any, path string) error {
	for i, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if err := b.rewriteBlock(block, fmt.Sprintf("%s/%d", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// rewriteMaps is rewrite over an already-typed block run.
func (b *blockKeys) rewriteMaps(blocks []map[string]any, path string) error {
	for i, block := range blocks {
		if err := b.rewriteBlock(block, fmt.Sprintf("%s/%d", path, i)); err != nil {
			return err
		}
	}
	return nil
}

func (b *blockKeys) rewriteBlock(block map[string]any, path string) error {
	switch block["type"] {
	case "property":
		prop, ok := block["property"].(string)
		if !ok || prop == "" {
			return nil
		}
		kc, err := b.canon()
		if err != nil {
			return err
		}
		kc.scope = b.objectScope
		canonical, err := kc.canonOrErr(prop, path+"/property")
		if err != nil {
			return err
		}
		b.set(block, "property", prop, canonical)
	case "link":
		if err := b.checkLinkProperties(block, path); err != nil {
			return err
		}
	case "dataview":
		kc, err := b.canon()
		if err != nil {
			return err
		}
		kc.scope = b.dataviewScope(block)
		if props, ok := block["properties"].([]any); ok {
			for j, rawProp := range props {
				prop, ok := rawProp.(map[string]any)
				if !ok {
					continue
				}
				key, ok := prop["property"].(string)
				if !ok || key == "" {
					continue
				}
				canonical, err := kc.canonOrErr(key, fmt.Sprintf("%s/properties/%d/property", path, j))
				if err != nil {
					return err
				}
				b.set(prop, "property", key, canonical)
			}
		}
		if views, ok := block["views"].([]any); ok {
			before, err := json.Marshal(views)
			if err != nil {
				return fmt.Errorf("encode views: %w", err)
			}
			if err := kc.rewriteViews(views, path+"/views"); err != nil {
				return err
			}
			after, err := json.Marshal(views)
			if err != nil {
				return fmt.Errorf("encode views: %w", err)
			}
			b.changed = b.changed || !bytes.Equal(before, after)
		}
	}
	if children, ok := block["children"].([]any); ok {
		if err := b.rewrite(children, path+"/children"); err != nil {
			return err
		}
	}
	return b.rewriteCells(block, path)
}

// checkLinkProperties resolves the properties a link card the caller is adding
// shows, as its other key slots are: a built-in property the space does not
// have is refused, and a spelling that names a property the space has is
// written back as its stored key — left as written, the codec would read a
// display name against the built-in table before the space's own property.
// An entry that names no live property stays as it is.
func (b *blockKeys) checkLinkProperties(block map[string]any, path string) error {
	shown, ok := block["properties"].([]any)
	if !ok || !b.introduced {
		return nil
	}
	kc, err := b.canon()
	if err != nil {
		return err
	}
	kc.scope = b.objectScope
	for j, raw := range shown {
		key, ok := raw.(string)
		if !ok || key == "" {
			continue
		}
		entry, resolved, ambiguous := b.s.resolvePropertyInputIn(key, kc.entries, kc.scope)
		if len(ambiguous) > 0 {
			// refused here, before the import writes a single option: the
			// importer refuses the card too, but only after it has created
			// the options the request's values ask for
			return ambiguousKeyError("property key", key, fmt.Sprintf("%s/properties/%d", path, j), ambiguous)
		}
		if !resolved {
			continue
		}
		if entry.Id != "" {
			if entry.Key != key {
				shown[j] = entry.Key
				b.changed = true
			}
			continue
		}
		if kc.carried[entry.Key] || !absentBuiltInProperty(kc.entries, entry.Key) {
			continue
		}
		v := errKeys{}
		return v2model.ValidationFailed(fmt.Sprintf("unknown %s", v.propertyWord()),
			propertyRefusalIssue(kc.entries, b.spaceId, key, fmt.Sprintf("%s/properties/%d", path, j), v))
	}
	return nil
}

// carry exempts the property references blocks already hold from the
// introduced-reference refusal: content the caller sends back unchanged is
// not a new reference. Called before a rewrite of the content replacing them.
func (b *blockKeys) carry(blocks ...any) error {
	kc, err := b.canon()
	if err != nil {
		return err
	}
	kc.scope = b.objectScope
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case []any:
			for _, child := range node {
				walk(child)
			}
		case map[string]any:
			var terms []string
			if prop, ok := node["property"].(string); ok {
				terms = append(terms, prop)
			}
			if shown, ok := node["properties"].([]any); ok && node["type"] == "link" {
				for _, raw := range shown {
					if term, ok := raw.(string); ok {
						terms = append(terms, term)
					}
				}
			}
			// a dataview's property list and its views' slots are
			// references too, read in the scope the rewrite gives them
			if node["type"] == "dataview" {
				terms = dataviewKeyTerms(node)
				kc.scope = b.dataviewScope(node)
			}
			for _, term := range terms {
				if canonical, ambiguous := kc.canon(term); len(ambiguous) == 0 {
					if kc.carried == nil {
						kc.carried = map[string]bool{}
					}
					kc.carried[canonical] = true
				}
			}
			kc.scope = b.objectScope
			for _, member := range []string{"children", "rows", "cells"} {
				walk(node[member])
			}
		}
	}
	for _, block := range blocks {
		walk(block)
	}
	return nil
}

// dataviewKeyTerms lists the property spellings a dataview block states, in
// the slots rewriteBlock and keyCanon.rewriteViews resolve: its property
// list, and each view's group, cover and end slots, sorts, columns and
// filters.
func dataviewKeyTerms(block map[string]any) []string {
	var terms []string
	add := func(v any) {
		if term, ok := v.(string); ok && term != "" {
			terms = append(terms, term)
		}
	}
	slotOf := func(list any) {
		entries, _ := list.([]any)
		for _, raw := range entries {
			if entry, ok := raw.(map[string]any); ok {
				add(entry["property"])
			}
		}
	}
	var filters func(list any)
	filters = func(list any) {
		nodes, _ := list.([]any)
		for _, raw := range nodes {
			if node, ok := raw.(map[string]any); ok {
				add(node["property"])
				filters(node["filters"])
			}
		}
	}
	slotOf(block["properties"])
	views, _ := block["views"].([]any)
	for _, raw := range views {
		view, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		add(view["group_by"])
		add(view["end_property"])
		if cover, ok := view["cover_property"].(string); ok && cover != viewCoverFromObject {
			add(cover)
		}
		slotOf(view["sorts"])
		slotOf(view["columns"])
		filters(view["filters"])
	}
	return terms
}

// rewriteCells walks a table's cells: a cell is a string, null, one block
// object, or a run of flat blocks (§6.1), and any of those blocks can be a
// property block.
func (b *blockKeys) rewriteCells(block map[string]any, path string) error {
	rows, ok := block["rows"].([]any)
	if !ok {
		return nil
	}
	for r, rawRow := range rows {
		row, ok := rawRow.(map[string]any)
		if !ok {
			continue
		}
		cells, ok := row["cells"].([]any)
		if !ok {
			continue
		}
		for c, rawCell := range cells {
			cellPath := fmt.Sprintf("%s/rows/%d/cells/%d", path, r, c)
			switch cell := rawCell.(type) {
			case map[string]any:
				if err := b.rewriteBlock(cell, cellPath); err != nil {
					return err
				}
			case []any:
				if err := b.rewrite(cell, cellPath); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// rewriteSet resolves the key slots of an update_block merge that the caller
// set, and only those: the block's live members already carry the bindings
// they were stored with, and re-resolving an untouched slot could move it.
// The merged block lends its type and its source members, so a dataview's
// scope is the one it will have after the merge.
func (b *blockKeys) rewriteSet(merged map[string]any, set []string, path string) error {
	part := map[string]any{}
	for _, member := range []string{"type", "source", "object_id"} {
		if v, ok := merged[member]; ok {
			part[member] = v
		}
	}
	for _, member := range set {
		if v, ok := merged[member]; ok {
			part[member] = v
		}
	}
	if err := b.rewriteBlock(part, path); err != nil {
		return err
	}
	for _, member := range set {
		if v, ok := part[member]; ok {
			merged[member] = v
		}
	}
	return nil
}

func (b *blockKeys) set(node map[string]any, field, from, to string) {
	if from != to {
		node[field] = to
		b.changed = true
	}
}

// rewriteRaw is rewrite over an encoded block list, returning raw unchanged
// when no slot was respelled (numbers keep their spelling: json.Number).
func (b *blockKeys) rewriteRaw(raw json.RawMessage, path string) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var blocks []any
	if err := dec.Decode(&blocks); err != nil {
		return raw, nil // shape errors belong to the document validator
	}
	if err := b.rewrite(blocks, path); err != nil {
		return nil, err
	}
	if !b.changed {
		return raw, nil
	}
	out, err := json.Marshal(blocks)
	if err != nil {
		return nil, fmt.Errorf("encode blocks: %w", err)
	}
	return out, nil
}

// dataviewScope is the type a dataview queries: its own single type source,
// else the single type of the query object it shows, else the document's.
func (b *blockKeys) dataviewScope(block map[string]any) map[string]bool {
	if source, ok := block["source"].([]any); ok && len(source) == 1 {
		if term, ok := source[0].(string); ok && term != "" {
			if typeId := b.typeId(term); typeId != "" {
				return b.s.typePropertyScope(b.spaceId, typeId)
			}
		}
		return nil
	}
	if objectId, ok := block["object_id"].(string); ok && objectId != "" {
		details, err := b.s.store.SpaceIndex(b.spaceId).GetDetails(objectId)
		if err != nil || details == nil {
			return nil
		}
		if setOf := details.GetStringList(bundle.RelationKeySetOf); len(setOf) == 1 {
			return b.s.typePropertyScope(b.spaceId, setOf[0])
		}
		return nil
	}
	return b.sourceScope
}

// typeId resolves a type term (id, stored key or slug) to the type's id; ""
// when it names no single live type.
func (b *blockKeys) typeId(term string) string {
	entries, err := b.s.liveTypes(b.spaceId)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.Id == term {
			return entry.Id
		}
	}
	entry, ok, ambiguous, err := b.s.resolveTypeInput(b.spaceId, term, entries)
	if err != nil || !ok || len(ambiguous) > 0 {
		return ""
	}
	return entry.Id
}
