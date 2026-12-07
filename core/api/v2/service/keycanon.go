package v2service

// keycanon.go — input canonicalization for the QUERY channels (search
// fields/filters/sorts, list fields, set creation): the listings advertise
// served spellings (a BSON-keyed property answers to its slug), so every
// channel that takes a property key must accept that spelling and translate
// it to the STORED key the store binds (review cause 3 — before this, the
// API advertised exactly the key its query channels rejected). One primed
// snapshot per request (§7.5a-2); translation through the same §7.5a-5
// chain every other channel walks, file aliases folded in front.

import (
	"encoding/json"
	"fmt"
	"strings"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
)

// keyCanon is the per-request canonicalizer.
type keyCanon struct {
	s       *Service
	spaceId string
	entries []propertyEntry
	aliases map[string]domain.RelationKey // chain-aware active file aliases
	// removed is the space's removed properties, loaded on the first input
	// no live entry answers to (one bounded query, and only on that path)
	removed       []propertyEntry
	removedLoaded bool
	// scope is the request's type, when it names one: its listed property
	// ids settle a term two properties answer to (resolvePropertyInputIn)
	scope map[string]bool
	// refuseAbsent makes canonOrErr refuse a built-in property the space
	// does not have (absentBuiltInProperty): set where the keys are
	// references the caller INTRODUCES — the blocks of a new document or of
	// an insert — and left off where a slot may be one the object already
	// carries
	refuseAbsent bool
	// carried are stored keys exempt from refuseAbsent: references the
	// content being replaced already holds (blockKeys.carry)
	carried map[string]bool
}

func (s *Service) newKeyCanon(spaceId string) (*keyCanon, error) {
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return nil, err
	}
	return &keyCanon{s: s, spaceId: spaceId, entries: entries, aliases: s.activeFieldAliasesIn(entries)}, nil
}

// canon translates one concrete input to its stored spelling: an active
// file alias maps to its backing relation; otherwise the §7.5a-5 chain
// resolves (stored key, slug, bundled, fold). Ambiguity returns the
// candidates (the caller owes the loud 400); a miss passes through
// verbatim — membership validation owns that refusal.
func (k *keyCanon) canon(input string) (string, []string) {
	if backing, ok := k.aliases[input]; ok {
		return string(backing), nil
	}
	// an exact removed slug outranks a live display name (the served
	// spelling is the caller's intent), never an exact live key or slug
	if stored, found := k.removedStoredKey(input); found {
		keyTaken, slugHolders := servedPropertyKeySets(k.entries)
		if !keyTaken[input] && len(slugHolders[input]) == 0 {
			return stored, nil
		}
	}
	entry, ok, ambiguous := k.s.resolvePropertyInputIn(input, k.entries, k.scope)
	if len(ambiguous) > 0 {
		return input, ambiguous
	}
	if ok && entry.Key != "" {
		return entry.Key, nil
	}
	return input, nil
}

// removedStoredKey resolves a removed property's served slug to its stored
// key (apikeyvocab.go serves it), so an edit of a value already on a
// document lands where it lives and an off-document write is refused as
// removed rather than as unknown; the removed set is loaded on first use.
// A tombstone an older build left is blind here (indexed by nothing a slug
// can find, and served under its stored key): an in-document edit still
// lands, because canon passes an unresolved key through, but an
// off-document write to it is refused as unknown until the next load
// rebuilds the row.
func (k *keyCanon) removedStoredKey(input string) (string, bool) {
	if k.spaceId == "" {
		return "", false
	}
	if !k.removedLoaded {
		k.removedLoaded = true
		k.removed, _ = k.s.removedProperties(k.spaceId)
	}
	for _, e := range k.removed {
		if e.Slug != "" && e.Slug == input && e.Key != input {
			return e.Key, true
		}
	}
	return "", false
}

// withServedSpellings widens a stored-key reference set with every
// spelling the chain resolves for it: the served spelling (the listing's —
// C2's one-vocabulary promise, kept across mint and listing) and, for
// bundled keys, the derived slug (`due_date` for `dueDate` — the routes
// and documents accept it, so the string-form filter validator must too;
// acceptance is wider than advertising).
func (k *keyCanon) withServedSpellings(stored []string) []string {
	keyTaken, slugHolders := servedPropertyKeySets(k.entries)
	bySlug := map[string]string{}
	for _, entry := range k.entries {
		if served := servedKey(entry.Key, entry.Slug, keyTaken, slugHolders); served != entry.Key {
			bySlug[entry.Key] = served
		}
	}
	out := append([]string{}, stored...)
	for _, key := range stored {
		if served, ok := bySlug[key]; ok {
			out = append(out, served)
		}
		if bundle.HasRelation(domain.RelationKey(key)) {
			if slug := bundle.ApiSlug(key); slug != key {
				out = append(out, slug)
			}
		}
	}
	return sortedDistinct(out)
}

// servedSpellings maps a stored-key list to its served spellings (for
// candidate lists and did-you-mean — never advertise a spelling the
// channels reject).
func (k *keyCanon) servedSpellings(stored []string) []string {
	return k.candidateSpellings(stored, errKeys{})
}

// referenceSpellings is servedSpellings in the request's error vocabulary
// (?keys — §4.3): the served key by default, the entry's display name in
// name mode (the served key standing in for an unnamed entry). It feeds the
// known-key lists and did-you-mean suggestions a refusal shows — never the
// acceptance set, which stays vocabulary-wide (D3).
func (k *keyCanon) referenceSpellings(stored []string, v errKeys) []string {
	return k.candidateSpellings(stored, v)
}

// routeKey is the key a route takes for a stored key: its served spelling,
// a valid path segment whatever the caller spelled (a display name such as
// "Sales/Stage" is not one). Falls back to the caller's spelling for a key
// the space does not serve.
func (k *keyCanon) routeKey(stored, spelled string) string {
	if served := k.servedSpellings([]string{stored}); len(served) == 1 {
		return served[0]
	}
	return spelled
}

// candidateSpellings is the one builder of a refusal's candidate list. Only
// a live, visible, publicly addressable property makes it: a removed one a
// type still recommends has no live entry, and a hidden one (the discussion
// counters) is accepted but never advertised. Falling back to the stored key
// for either advertised a bson id. A built-in the space has not installed is
// offered by its derived slug, or its name under ?keys=name.
func (k *keyCanon) candidateSpellings(stored []string, v errKeys) []string {
	keyTaken, slugHolders := servedPropertyKeySets(k.entries)
	byKey := make(map[string]propertyEntry, len(k.entries))
	for _, entry := range k.entries {
		byKey[entry.Key] = entry
	}
	out := make([]string, 0, len(stored))
	for _, key := range stored {
		if entry, ok := byKey[key]; ok {
			if !entry.Hidden {
				out = append(out, v.spell(servedKey(entry.Key, entry.Slug, keyTaken, slugHolders), entry.Name))
			}
			continue
		}
		if bundle.HasRelation(domain.RelationKey(key)) {
			out = append(out, servedBundledSpellings([]string{key}, v)...)
		}
		// neither live nor built-in: a removed property — nothing to offer
	}
	return sortedDistinct(out)
}

// ---- generic JSON rewriters for the §6.2 channels ----
//
// The set-create request carries filters/sorts/views as raw JSON that lands
// in the set document verbatim — a served-slug property key there would
// bind a dataview filter to a spelling no relation owns, silently.
// The rewriters walk generic JSON (no partial-struct re-marshal, so no
// field is ever dropped) and canonicalize exactly the key slots
// collectViewPropertyKeys reads: filter nodes' property (recursive), sorts'
// property, views' groupBy/sorts/columns/filters.

func (k *keyCanon) canonOrErr(input, path string) (string, error) {
	canonical, ambiguous := k.canon(input)
	if len(ambiguous) > 0 {
		return "", ambiguousKeyError("property key", input, path, ambiguous)
	}
	if k.refuseAbsent && !k.carried[canonical] && absentBuiltInProperty(k.entries, canonical) {
		v := errKeys{}
		return "", v2model.ValidationFailed(fmt.Sprintf("unknown %s", v.propertyWord()),
			propertyRefusalIssue(k.entries, k.spaceId, input, path, v))
	}
	return canonical, nil
}

// canonKey is canon without its ambiguity arm, for the passes that run AFTER
// canonOrErr over the same inputs: an ambiguous one was already refused
// there, so nothing here can meet one. It exists so a validator can keep the
// caller's spelling in its messages and resolve the stored key only where the
// semantics need it — a refusal quoting the rewritten key names, for a
// space-minted property, a 24-hex id the caller never sent and cannot look up
// (F11, round-six R6-7).
func (k *keyCanon) canonKey(input string) string {
	canonical, _ := k.canon(input)
	return canonical
}

func (k *keyCanon) rewriteFilterNodes(nodes []any, path string) error {
	for i, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		nodePath := fmt.Sprintf("%s/%d", path, i)
		if prop, ok := node["property"].(string); ok && prop != "" {
			canonical, err := k.canonOrErr(prop, nodePath+"/property")
			if err != nil {
				return err
			}
			node["property"] = canonical
		}
		if nested, ok := node["filters"].([]any); ok {
			if err := k.rewriteFilterNodes(nested, nodePath+"/filters"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (k *keyCanon) rewriteSorts(sorts []any, path string) error {
	for i, raw := range sorts {
		sort, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if prop, ok := sort["property"].(string); ok && prop != "" {
			canonical, err := k.canonOrErr(prop, fmt.Sprintf("%s/%d/property", path, i))
			if err != nil {
				return err
			}
			sort["property"] = canonical
		}
	}
	return nil
}

func (k *keyCanon) rewriteViews(views []any, path string) error {
	for i, raw := range views {
		view, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		prefix := fmt.Sprintf("%s/%d", path, i)
		if groupBy, ok := view["group_by"].(string); ok && groupBy != "" {
			canonical, err := k.canonOrErr(groupBy, prefix+"/group_by")
			if err != nil {
				return err
			}
			view["group_by"] = canonical
		}
		// a board's cover and a timeline's end are property slots too
		for _, slot := range []string{"cover_property", "end_property"} {
			prop, ok := view[slot].(string)
			if !ok || prop == "" || (slot == "cover_property" && prop == viewCoverFromObject) {
				continue
			}
			canonical, err := k.canonOrErr(prop, prefix+"/"+slot)
			if err != nil {
				return err
			}
			view[slot] = canonical
		}
		if sorts, ok := view["sorts"].([]any); ok {
			if err := k.rewriteSorts(sorts, prefix+"/sorts"); err != nil {
				return err
			}
		}
		if columns, ok := view["columns"].([]any); ok {
			for j, rawCol := range columns {
				column, ok := rawCol.(map[string]any)
				if !ok {
					continue
				}
				if prop, ok := column["property"].(string); ok && prop != "" {
					canonical, err := k.canonOrErr(prop, fmt.Sprintf("%s/columns/%d/property", prefix, j))
					if err != nil {
						return err
					}
					column["property"] = canonical
				}
			}
		}
		if filters, ok := view["filters"].([]any); ok {
			if err := k.rewriteFilterNodes(filters, prefix+"/filters"); err != nil {
				return err
			}
		}
	}
	return nil
}

// canonicalizeRawChannel decodes one raw §6.2 channel, rewrites its key
// slots, and re-encodes. kind selects the walker.
func (k *keyCanon) canonicalizeRawChannel(raw json.RawMessage, kind, path string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	// numbers keep their spelling (json.Number): a float64 round trip would
	// round an integer past 2^53 the codec would otherwise refuse
	var decoded []any
	if err := decodeJSONUseNumber(raw, &decoded); err != nil {
		return raw, nil // shape errors belong to the channel's own decoder
	}
	var err error
	switch kind {
	case "filters":
		err = k.rewriteFilterNodes(decoded, path)
	case "sorts":
		err = k.rewriteSorts(decoded, path)
	case "views":
		err = k.rewriteViews(decoded, path)
	}
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(decoded)
	if err != nil {
		return nil, fmt.Errorf("re-encode %s: %w", kind, err)
	}
	return out, nil
}

// canonFormatName wraps a format-name resolver with canonicalization, so a
// served slug's format resolves during filter parsing/validation exactly as
// the stored spelling's does. The key resolves first: a spelling that names
// the space's own property must not take the format of a built-in that merely
// shares it (a dormant `priority` is a number, the space's own may be a date).
func canonFormatName(base func(string) (string, bool), kc *keyCanon) func(string) (string, bool) {
	return func(key string) (string, bool) {
		canonical, ambiguous := kc.canon(key)
		if len(ambiguous) > 0 {
			return "", false
		}
		if canonical != key {
			if name, ok := base(canonical); ok {
				return name, ok
			}
		}
		return base(key)
	}
}

// ambiguousInputIssue converts chain candidates to a path-addressed issue
// (shared shape with ambiguousKeyError, for issue-list callers).
func ambiguousInputIssue(what, input, path string, candidates []string) v2model.Issue {
	return v2model.Issue{Path: path,
		Message: fmt.Sprintf("%s %q matches %s", what, input, joinAnd(candidates)),
		Hint:    ambiguityHint(candidates)}
}

func joinAnd(parts []string) string {
	return strings.Join(parts, " and ")
}
