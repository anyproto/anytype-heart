package v2service

// keys.go implements the space's live type/property key surface. One
// bounded details query per kind primes entries carrying the
// stored key, the stored api slug (apiObjectKey), name and format.
//
// "Live" is the §7.5-requirement-2 corpse policy: archived and deleted
// objects are excluded by the store's injected defaults, and *uninstalled* —
// the UI-delete flag, which nothing else in the query layer filters (the
// §2.3-6 defect: a UI-deleted property still resolved by key, still listed
// in GET /properties, and blocked a same-key create) — is excluded here
// explicitly. A corpse must neither list, nor resolve as an address, nor
// hold its slug against a same-key create.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// propertyEntry is one live relation's identity row.
type propertyEntry struct {
	Id     string
	Key    string // stored relation key (bundled word, legacy readable, or BSON)
	Slug   string // stored apiObjectKey; empty for pre-slug keys
	Name   string
	Format model.RelationFormat
	// Hidden entries stay addressable by their exact stored key but do NOT
	// participate in the slug namespace (resolution, fold, collision,
	// serving): a hidden holder is invisible and undeletable to the caller,
	// so letting it block or ambiguate a visible holder's slug would make
	// that slug permanently unusable through no visible cause.
	Hidden bool
}

// typeEntry is one live type object's identity row.
type typeEntry struct {
	Id     string
	Key    string // internal type key (uniqueKey's internal part)
	Slug   string
	Name   string
	Hidden bool
	// Layout is the type's recommended layout — what its objects get, and
	// what a set_type conversion has to reach. Read with the row so a
	// compatibility listing costs no lookup per type.
	Layout model.ObjectTypeLayout
}

// livePropertyFilters are the corpse-policy filters for relation queries:
// layout, plus the explicit isUninstalled exclusion (isArchived/isDeleted
// ride the store's injected defaults).
func livePropertyFilters() []database.FilterRequest {
	return []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(int64(model.ObjectType_relation)),
		},
		{
			RelationKey: bundle.RelationKeyIsUninstalled,
			Condition:   model.BlockContentDataviewFilter_NotEqual,
			Value:       domain.Bool(true),
		},
	}
}

// liveTypeFilters is livePropertyFilters for type objects.
func liveTypeFilters() []database.FilterRequest {
	return []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(int64(model.ObjectType_objectType)),
		},
		{
			RelationKey: bundle.RelationKeyIsUninstalled,
			Condition:   model.BlockContentDataviewFilter_NotEqual,
			Value:       domain.Bool(true),
		},
	}
}

// liveProperties lists the space's live properties in one bounded query
// (tens to low
// hundreds of rows; never one query per reference). A store error is
// returned, never swallowed: the collision check and the resolution chain
// are load-bearing, and an empty-looking namespace on a store hiccup would
// wave every collision through (fail closed, not open).
func (s *Service) liveProperties(spaceId string) ([]propertyEntry, error) {
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{Filters: livePropertyFilters()})
	if err != nil {
		return nil, fmt.Errorf("query live properties of space %s: %w", spaceId, err)
	}
	return propertyEntriesOf(records), nil
}

// propertyEntriesOf builds the entries of live relation records, in their
// order; a record without a relation key is no property.
func propertyEntriesOf(records []database.Record) []propertyEntry {
	entries := make([]propertyEntry, 0, len(records))
	for _, record := range records {
		key := record.Details.GetString(bundle.RelationKeyRelationKey)
		if key == "" {
			continue
		}
		entries = append(entries, propertyEntry{
			Id:     record.Details.GetString(bundle.RelationKeyId),
			Key:    key,
			Slug:   record.Details.GetString(bundle.RelationKeyApiObjectKey),
			Name:   record.Details.GetString(bundle.RelationKeyName),
			Format: model.RelationFormat(record.Details.GetInt64(bundle.RelationKeyRelationFormat)),
			Hidden: record.Details.GetBool(bundle.RelationKeyIsHidden),
		})
	}
	return entries
}

// removedProperties lists the space's REMOVED relation objects — archived
// (v2 DELETE), uninstalled (UI delete) or deleted — with the slug each still
// carries. Both injected defaults are suppressed so every corpse shape is
// seen. This is the OUTPUT side's source only: a value an object still holds
// under a removed property, a type list that still names it and a view
// column that still shows it must keep spelling the slug the caller was
// taught, not the stored key (which is a bson id for a space-minted
// property, and which no route accepts back). Nothing here feeds the accept
// side: writing to a removed property stays refused.
func (s *Service) removedProperties(spaceId string) ([]propertyEntry, error) {
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyResolvedLayout,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.Int64(int64(model.ObjectType_relation)),
			},
			{RelationKey: bundle.RelationKeyIsArchived, Condition: model.BlockContentDataviewFilter_None},
			{RelationKey: bundle.RelationKeyIsDeleted, Condition: model.BlockContentDataviewFilter_None},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("query removed properties of space %s: %w", spaceId, err)
	}
	var entries []propertyEntry
	for _, record := range records {
		if !corpseFlagged(record.Details) {
			continue
		}
		key := record.Details.GetString(bundle.RelationKeyRelationKey)
		if key == "" {
			continue
		}
		entries = append(entries, propertyEntry{
			Id:     record.Details.GetString(bundle.RelationKeyId),
			Key:    key,
			Slug:   record.Details.GetString(bundle.RelationKeyApiObjectKey),
			Name:   record.Details.GetString(bundle.RelationKeyName),
			Format: model.RelationFormat(record.Details.GetInt64(bundle.RelationKeyRelationFormat)),
			Hidden: record.Details.GetBool(bundle.RelationKeyIsHidden),
		})
	}
	return entries, nil
}

// referencedCorpses returns the REMOVED relation objects among ids — the
// entries a type's recommended lists still name after a delete — with the
// slug and stored key each still carries (removedProperties: the corpse row
// a delete leaves, full details with a lifecycle flag). What a type served
// under a slug it must understand back (the echo baseline), so these are
// the corpses whose slugs a type write remembers before resolving its
// definitions.
func (s *Service) referencedCorpses(spaceId string, ids map[string]bool) []propertyEntry {
	if len(ids) == 0 {
		return nil
	}
	var out []propertyEntry
	if removed, err := s.removedProperties(spaceId); err == nil {
		for _, e := range removed {
			if ids[e.Id] {
				out = append(out, e)
			}
		}
	}
	return out
}

// liveTypes lists the space's live type objects (error contract as above).
func (s *Service) liveTypes(spaceId string) ([]typeEntry, error) {
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{Filters: liveTypeFilters()})
	if err != nil {
		return nil, fmt.Errorf("query live types of space %s: %w", spaceId, err)
	}
	return typeEntriesOf(records), nil
}

// typeEntriesOf builds the entries of live type records, in their order; a
// record without a type unique key is no type.
func typeEntriesOf(records []database.Record) []typeEntry {
	entries := make([]typeEntry, 0, len(records))
	for _, record := range records {
		key, err := domain.GetTypeKeyFromRawUniqueKey(record.Details.GetString(bundle.RelationKeyUniqueKey))
		if err != nil {
			continue
		}
		entries = append(entries, typeEntry{
			Id:     record.Details.GetString(bundle.RelationKeyId),
			Key:    string(key),
			Slug:   record.Details.GetString(bundle.RelationKeyApiObjectKey),
			Name:   record.Details.GetString(bundle.RelationKeyName),
			Hidden: record.Details.GetBool(bundle.RelationKeyIsHidden),
			Layout: model.ObjectTypeLayout(record.Details.GetInt64(bundle.RelationKeyRecommendedLayout)), //nolint:gosec
		})
	}
	return entries
}

// resolvePropertyInput applies the resolution chain for one inbound
// property term over a primed live set (entries are mandatory —
// the caller loads them and owns the load error, so a store hiccup fails
// closed, never open): (1) exact live stored key; (2) the space's live
// slug namespace; (3) the bundled vocabulary — exact key or derived slug
// (`due_date` names bundled dueDate); (4) the forgiving fold layer
// (lowercase, `_`/`-` stripped — `dueDate` for `due_date`).
// (5) display names (exact NFC name over visible live
// entries and the bundled name tables, then the format's wider FoldKeyTerm
// fold, which also strips whitespace, so "Due date" and "due date" land).
// Hidden entries answer to their exact stored key only (step 1) and are
// invisible to the slug, fold and name steps — see propertyEntry.Hidden.
// Ambiguity at any step returns the candidate descriptions and never a
// guess (the git rule); a full miss returns ok=false and the caller's R9
// machinery owns the refusal. A resolved bundled term that is not installed
// in the space has Id == "" — address routes require an installed entry,
// existence checks do not. A built-in the space has not installed yields
// its spelling to a live property of the space's own (dormantBundledProperty).
func (s *Service) resolvePropertyInput(input string, entries []propertyEntry) (propertyEntry, bool, []string) {
	return s.resolvePropertyInputIn(input, entries, nil)
}

// resolvePropertyInputIn is resolvePropertyInput with a type in view: scope
// holds the ids of the properties the type lists (typePropertyScope). When
// the chain finds several candidates, the one the type lists wins, so a
// space holding both a property of its own and the built-in under one
// spelling answers each object by its type. With no type, or with none or
// several of the candidates listed, the term stays ambiguous.
func (s *Service) resolvePropertyInputIn(input string, entries []propertyEntry, scope map[string]bool) (propertyEntry, bool, []string) {
	entry, ok, candidates := resolvePropertyChain(input, entries)
	if len(candidates) == 0 {
		return entry, ok, nil
	}
	// the refusal lists the holders by stored key, then id: the store's row
	// order is not one a caller can rely on
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i].entry, candidates[j].entry
		if a.Key != b.Key {
			return a.Key < b.Key
		}
		return a.Id < b.Id
	})
	var listed []propertyEntry
	for _, candidate := range candidates {
		if candidate.entry.Id != "" && scope[candidate.entry.Id] {
			listed = append(listed, candidate.entry)
		}
	}
	if len(listed) == 1 {
		return listed[0], true, nil
	}
	return propertyEntry{}, false, describePropertyCandidates(candidates, entries)
}

// typePropertyScope is the set of property ids a type lists, across its four
// lists: the tie-break resolvePropertyInputIn applies to an object of that
// type. A type the store does not hold lists nothing.
func (s *Service) typePropertyScope(spaceId, typeId string) map[string]bool {
	if typeId == "" {
		return nil
	}
	scope, err := s.typePropertyScopeOf(spaceId, typeId)
	if err != nil {
		return nil
	}
	return scope
}

// typePropertyScopeOf is typePropertyScope with the store error kept: a
// write decision taken on a list that could not be read would settle a name
// by another type's list instead.
func (s *Service) typePropertyScopeOf(spaceId, typeId string) (map[string]bool, error) {
	details, err := s.store.SpaceIndex(spaceId).GetDetails(typeId)
	if err != nil {
		return nil, fmt.Errorf("read type %s of space %s: %w", typeId, spaceId, err)
	}
	if details == nil {
		return nil, nil
	}
	scope := map[string]bool{}
	for _, listKey := range typeRecommendedListKeys {
		for _, id := range details.GetStringList(listKey) {
			scope[id] = true
		}
	}
	return scope, nil
}

// typeKeyPropertyScope is typePropertyScope by the type's stored key.
func (s *Service) typeKeyPropertyScope(spaceId, typeKey string) map[string]bool {
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.Key == typeKey {
			return s.typePropertyScope(spaceId, entry.Id)
		}
	}
	return nil
}

// createPropertyScope is the scope of a created document's own keys, by
// stored keys: a template's is its target's list (scopeTypeKey), read off
// the target's exact live row, and its own type's when the target has none.
// A store failure is an error: falling back on one would settle a name by
// the template type's list.
func (s *Service) createPropertyScope(spaceId, kind, typeKey, templateFor string) (map[string]bool, error) {
	if key := scopeTypeKey(kind, typeKey, templateFor); key != typeKey {
		target, found, err := s.liveTypeByKey(spaceId, key)
		if err != nil {
			return nil, fmt.Errorf("resolve template target: %w", err)
		}
		if found {
			return s.typePropertyScopeOf(spaceId, target.Id)
		}
	}
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Key == typeKey && entry.Id != "" {
			return s.typePropertyScopeOf(spaceId, entry.Id)
		}
	}
	return nil, nil
}

// propertyCandidate is one holder of an ambiguous term. bundled marks the
// built-in itself, which the refusal names as such.
type propertyCandidate struct {
	entry   propertyEntry
	bundled bool
}

func liveCandidates(entries []propertyEntry) []propertyCandidate {
	out := make([]propertyCandidate, 0, len(entries))
	for _, entry := range entries {
		out = append(out, propertyCandidate{entry: entry})
	}
	return out
}

// bundledCandidate is the built-in holder of a term: its live entry when
// installed (so a type listing it can pick it), described as the bundled
// property either way.
func bundledCandidate(key string, entries []propertyEntry) propertyCandidate {
	return propertyCandidate{entry: bundledPropertyCandidate(key, entries), bundled: true}
}

// visibleSlugHolders are the live visible entries answering to slug, other
// than the one stored under except.
func visibleSlugHolders(slug, except string, entries []propertyEntry) []propertyEntry {
	var out []propertyEntry
	for _, entry := range entries {
		if !entry.Hidden && entry.Slug != "" && entry.Slug == slug && entry.Key != except {
			out = append(out, entry)
		}
	}
	return out
}

func resolvePropertyChain(input string, entries []propertyEntry) (propertyEntry, bool, []propertyCandidate) {
	keyTaken, slugHolders := servedPropertyKeySets(entries)
	// 1: exact stored key (hidden included — the stored key is always an
	// address)
	for _, entry := range entries {
		if entry.Key != input {
			continue
		}
		// a built-in installed after a property of the space's own took
		// its spelling (a library type brought it in, an older peer synced
		// it): the stored key alone no longer says which of the two is meant
		if !entry.Hidden && bundle.RelationInApiVocabulary(domain.RelationKey(input)) {
			if others := visibleSlugHolders(input, input, entries); len(others) > 0 {
				return propertyEntry{}, false, append(liveCandidates(others), bundledCandidate(input, entries))
			}
		}
		return entry, true, nil
	}
	// 2: exact live slug — two visible holders is the loud ambiguity
	slugMatches := visibleSlugHolders(input, "", entries)
	if len(slugMatches) == 1 {
		// a live holder of a bundled spelling neither silently wins over an
		// installed or reserved built-in nor silently loses to it; a dormant
		// one has yielded the spelling
		if key, ok := bundle.RelationKeyByApiSlug(input); ok && string(key) != slugMatches[0].Key && !dormantBundledProperty(string(key), keyTaken) {
			return propertyEntry{}, false, append(liveCandidates(slugMatches), bundledCandidate(string(key), entries))
		}
		return slugMatches[0], true, nil
	}
	if len(slugMatches) > 1 {
		return propertyEntry{}, false, liveCandidates(slugMatches)
	}
	// 3: the bundled vocabulary (exact key, then the derived table)
	// (a bundled key the vocabulary leaves out is not found by its exact key
	// either: the input goes on to the fold layer, where a property of the
	// space's own that folds to it answers)
	if rel, err := bundle.PickRelation(domain.RelationKey(input)); err == nil && bundle.RelationInApiVocabulary(domain.RelationKey(input)) {
		return propertyEntry{Key: input, Name: rel.Name, Format: rel.Format}, true, nil
	}
	if key, ok := bundle.RelationKeyByApiSlug(input); ok {
		return bundledPropertyCandidate(string(key), entries), true, nil
	}
	// 4: the fold layer — exact has failed everywhere, so a single folded
	// candidate is the intended forgiveness and several are a loud 400
	fold := bundle.FoldApiKey(input)
	var candidates []propertyEntry
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.Hidden {
			continue
		}
		if bundle.FoldApiKey(entry.Key) == fold || (entry.Slug != "" && bundle.FoldApiKey(entry.Slug) == fold) {
			if !seen[entry.Key] {
				seen[entry.Key] = true
				candidates = append(candidates, entry)
			}
		}
	}
	for _, key := range bundle.RelationKeysByApiFold(input) {
		if seen[string(key)] || yieldedBundledProperty(string(key), keyTaken, slugHolders) {
			continue
		}
		// a hidden internal key is reached by its exact stored key only
		// (steps 1 and 3): "Score" folds onto `_score`, and binding a
		// caller's own property to fulltext machinery is never the
		// forgiveness this layer means. id stays, as the format keeps its
		// name: its refusal names the envelope member to use.
		if key != bundle.RelationKeyId && hiddenInternalProperty(string(key)) {
			continue
		}
		seen[string(key)] = true
		rel := bundle.MustGetRelation(key)
		candidates = append(candidates, propertyEntry{Key: string(key), Name: rel.Name, Format: rel.Format})
	}
	if len(candidates) == 1 {
		return candidates[0], true, nil
	}
	if len(candidates) > 1 {
		return propertyEntry{}, false, liveCandidates(candidates)
	}
	// 5: display names — an agent reading "Due date" from
	// a ?keys=name body must be able to use it on every channel. Names join
	// the chain LAST: a live stored key or slug always outranks a name (the
	// verbatim-first obligation — a name may never shadow an address), and
	// running after step 4 keeps every resolution that works today working
	// identically (FoldApiKey keeps spaces, so only spellings with
	// whitespace — or matching nothing at all — ever reach here). Nothing is
	// ever auto-created from this step.
	// 5a: exact NFC name over VISIBLE live entries (NFC on both sides — a
	// decomposed spelling names the same property; FoldKeyTerm's docs own
	// the why). Two visible holders of one name is the loud ambiguity;
	// hidden entries never answer by name (propertyEntry.Hidden).
	nfcInput := norm.NFC.String(input)
	var nameMatches []propertyEntry
	for _, entry := range entries {
		if !entry.Hidden && entry.Name != "" && norm.NFC.String(entry.Name) == nfcInput {
			nameMatches = append(nameMatches, entry)
		}
	}
	if len(nameMatches) > 1 {
		return propertyEntry{}, false, liveCandidates(nameMatches)
	}
	if len(nameMatches) == 1 {
		// the slug step's no-shadowing discipline, on names: a live visible
		// holder of a bundled NAME neither silently wins over the bundled
		// binding nor silently loses to it — the input is ambiguous, refused
		// with both holders named (wrong-and-silent becomes actionable)
		if key, ok := anyblockjson.BundledPropertyKeyByName(nfcInput); ok && key != nameMatches[0].Key && !yieldedBundledProperty(key, keyTaken, slugHolders) {
			return propertyEntry{}, false, append(liveCandidates(nameMatches), bundledCandidate(key, entries))
		}
		return nameMatches[0], true, nil
	}
	// 5a-bundled: the exact bundled display name, nothing live claiming it —
	// the installed entry wins where present (a renamed installed bundled
	// property still answers to its bundled name WITH its Id, exactly as the
	// bundled slug does at step 3)
	if key, ok := anyblockjson.BundledPropertyKeyByName(nfcInput); ok && !yieldedBundledProperty(key, keyTaken, slugHolders) {
		return bundledPropertyCandidate(key, entries), true, nil
	}
	// 5b: the format's fold (FoldKeyTerm — case, `_`/`-`, whitespace,
	// invisibles) over visible NAMES and the bundled name fold tables;
	// single candidate resolves, several refuse — exactly step 4's rule
	nameFold := anyblockjson.FoldKeyTerm(input)
	if nameFold == "" {
		return propertyEntry{}, false, nil
	}
	var nameCandidates []propertyEntry
	nameSeen := map[string]bool{}
	for _, entry := range entries {
		if entry.Hidden || entry.Name == "" {
			continue
		}
		if anyblockjson.FoldKeyTerm(entry.Name) == nameFold && !nameSeen[entry.Key] {
			nameSeen[entry.Key] = true
			nameCandidates = append(nameCandidates, entry)
		}
	}
	for _, key := range anyblockjson.BundledPropertyKeysByFold(input) {
		if nameSeen[key] || yieldedBundledProperty(key, keyTaken, slugHolders) {
			continue
		}
		nameSeen[key] = true
		nameCandidates = append(nameCandidates, bundledPropertyCandidate(key, entries))
	}
	if len(nameCandidates) == 1 {
		return nameCandidates[0], true, nil
	}
	if len(nameCandidates) > 1 {
		return propertyEntry{}, false, liveCandidates(nameCandidates)
	}
	return propertyEntry{}, false, nil
}

// dormantBundledProperty reports whether a built-in property has no claim
// on its key in this space: it is not installed here (keyTaken is the live
// stored-key set), and it is not the app's own machinery or record keeping,
// which every space carries. A dormant key is free for a property of the
// space's own, and once one takes it, the built-in yields its spellings
// (yieldedBundledProperty). Installing the built-in later ends the yield:
// the term turns ambiguous, settled by an object's type
// (resolvePropertyInputIn).
func dormantBundledProperty(key string, keyTaken map[string]bool) bool {
	relKey := domain.RelationKey(key)
	if !bundle.RelationInApiVocabulary(relKey) || keyTaken[key] || bundle.RelationKeepsApiSlug(relKey) || internalPropertyKeys[key] {
		return false
	}
	return !builtInReadOnly(bundle.ApiSlug(key))
}

// yieldedBundledProperty reports whether a dormant built-in's spelling is
// held by a live property of the space's own, which then answers to it alone.
func yieldedBundledProperty(key string, keyTaken map[string]bool, slugHolders map[string][]string) bool {
	if !dormantBundledProperty(key, keyTaken) {
		return false
	}
	return len(slugHolders[key]) > 0 || len(slugHolders[bundle.ApiSlug(key)]) > 0
}

// dormantBundledType reports whether a built-in type is absent from this
// space: no live row holds its key, and it is not one of the system's own
// types (bundle.SystemTypes: the internal ones, and page, collection, set,
// bookmark and the chat types), which every space is provisioned with and
// cannot remove, whether or not their rows are visible or indexed yet.
//
// The chain below still SPELLS a dormant type (and resolvePropertyChain a
// dormant property): a term has to reach its stored key for a removed
// built-in to be told from an unknown one, and for a value or a column a
// document already carries under that key to stay addressable. What a
// dormant built-in is not is usable: every channel that would create,
// retype, declare or list by one refuses it (refuseAbsentBuiltInType,
// absentBuiltInProperty), and nothing installs it.
func dormantBundledType(key string, entries []typeEntry) bool {
	typeKey := domain.TypeKey(key)
	if !bundle.HasObjectTypeByKey(typeKey) || bundle.IsSystemType(typeKey) {
		return false
	}
	for _, entry := range entries {
		if entry.Key == key {
			return false
		}
	}
	return true
}

// absentBuiltInProperty reports whether key is a built-in property this
// space does not have and the API will not add: not live here, not the
// system's own machinery, which answers in every space
// (dormantBundledProperty), and not a spelling a property of the space's own
// is served under.
func absentBuiltInProperty(entries []propertyEntry, key string) bool {
	if propertyKeyInstalledIn(entries, key) || !dormantBundledProperty(key, nil) {
		return false
	}
	// a property of the space's own that took the spelling answers to it
	_, served := servedPropertyEntry(entries, key)
	return !served
}

// resolveTypeInput is resolvePropertyInput for the type namespace.
func (s *Service) resolveTypeInput(spaceId, input string, entries []typeEntry) (typeEntry, bool, []string, error) {
	for _, entry := range entries {
		if entry.Key == input {
			return entry, true, nil, nil
		}
	}
	var slugMatches []typeEntry
	for _, entry := range entries {
		if !entry.Hidden && entry.Slug != "" && entry.Slug == input {
			slugMatches = append(slugMatches, entry)
		}
	}
	if len(slugMatches) == 1 {
		if _, shadowKey, ok := shadowedBundledType(input, slugMatches[0].Key); ok {
			return typeEntry{}, false, describeTypeCandidates(slugMatches, shadowKey, entries), nil
		}
		return slugMatches[0], true, nil, nil
	}
	if len(slugMatches) > 1 {
		return typeEntry{}, false, describeTypeCandidates(slugMatches, "", entries), nil
	}
	if t, err := bundle.GetType(domain.TypeKey(input)); err == nil {
		return typeEntry{Key: input, Name: t.Name}, true, nil, nil
	}
	if key, ok := bundle.TypeKeyByApiSlug(input); ok {
		for _, entry := range entries {
			if entry.Key == string(key) {
				return entry, true, nil, nil
			}
		}
		t := bundle.MustGetType(key)
		return typeEntry{Key: string(key), Name: t.Name}, true, nil, nil
	}
	// the exact spelling a read served for a REMOVED type stops here: no
	// live key, slug or bundled entry answered to it above, and the
	// forgiving fold and name steps below must not land it on a live type
	// that happens to be NAMED that way (round-four review: a removed
	// "widget" resolved to live "machine" named "widget", and a create,
	// a search and even a DELETE went to the wrong type). The caller's
	// refusal then says removed (unknownTypeKeyError).
	// a lookup error is an outcome of its own (the caller says so and
	// retries nothing): a removal set that could not be read must neither
	// authorize the fold and name steps below nor read as "unknown"
	if _, removed, err := s.removedTypeBySpelling(spaceId, input); err != nil {
		return typeEntry{}, false, nil, unverifiableTypeError(input, spaceId, err)
	} else if removed {
		return typeEntry{}, false, nil, nil
	}
	fold := bundle.FoldApiKey(input)
	var candidates []typeEntry
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.Hidden {
			continue
		}
		if bundle.FoldApiKey(entry.Key) == fold || (entry.Slug != "" && bundle.FoldApiKey(entry.Slug) == fold) {
			if !seen[entry.Key] {
				seen[entry.Key] = true
				candidates = append(candidates, entry)
			}
		}
	}
	for _, key := range bundle.TypeKeysByApiFold(input) {
		if seen[string(key)] {
			continue
		}
		seen[string(key)] = true
		t := bundle.MustGetType(key)
		candidates = append(candidates, typeEntry{Key: string(key), Name: t.Name})
	}
	if len(candidates) == 1 {
		return candidates[0], true, nil, nil
	}
	if len(candidates) > 1 {
		return typeEntry{}, false, describeTypeCandidates(candidates, "", entries), nil
	}
	// 5: display names — resolvePropertyInput's step 5 on the type
	// namespace, same order, same shadow discipline, same refusal rules
	nfcInput := norm.NFC.String(input)
	var nameMatches []typeEntry
	for _, entry := range entries {
		if !entry.Hidden && entry.Name != "" && norm.NFC.String(entry.Name) == nfcInput {
			nameMatches = append(nameMatches, entry)
		}
	}
	if len(nameMatches) > 1 {
		return typeEntry{}, false, describeTypeCandidates(nameMatches, "", entries), nil
	}
	if len(nameMatches) == 1 {
		if _, shadowKey, ok := shadowedBundledTypeName(nfcInput, nameMatches[0].Key); ok {
			return typeEntry{}, false, describeTypeCandidates(nameMatches, shadowKey, entries), nil
		}
		return nameMatches[0], true, nil, nil
	}
	if key, ok := anyblockjson.BundledTypeKeyByName(nfcInput); ok {
		return bundledTypeCandidate(key, entries), true, nil, nil
	}
	nameFold := anyblockjson.FoldKeyTerm(input)
	if nameFold == "" {
		return typeEntry{}, false, nil, nil
	}
	var nameCandidates []typeEntry
	nameSeen := map[string]bool{}
	for _, entry := range entries {
		if entry.Hidden || entry.Name == "" {
			continue
		}
		if anyblockjson.FoldKeyTerm(entry.Name) == nameFold && !nameSeen[entry.Key] {
			nameSeen[entry.Key] = true
			nameCandidates = append(nameCandidates, entry)
		}
	}
	for _, key := range anyblockjson.BundledTypeKeysByFold(input) {
		if nameSeen[key] {
			continue
		}
		nameSeen[key] = true
		nameCandidates = append(nameCandidates, bundledTypeCandidate(key, entries))
	}
	if len(nameCandidates) == 1 {
		return nameCandidates[0], true, nil, nil
	}
	if len(nameCandidates) > 1 {
		return typeEntry{}, false, describeTypeCandidates(nameCandidates, "", entries), nil
	}
	return typeEntry{}, false, nil, nil
}

// shadowedBundledProperty reports whether a STORED slug that just matched at
// chain step 2 shadows a different key in the bundled vocabulary — the
// live-defect shape: a UI property named "Due Date"
// took `due_date`, which is bundled `dueDate`'s derived slug, and every
// `set_properties {"set": {"due_date": …}}` since has landed in that property
// instead of the bundled one. Silently.
//
// New shadows are unreachable through every write channel that stamps
// `apiObjectKey`: the heart-side mint runs the union check
// (objectcreator/apikey.go), v2's POST refuses a taken slug, and v1's rename
// channel — which never enters objectcreator and so was NOT covered by the
// mint hardening, only by a per-space cache with no row for an uninstalled
// bundled relation — now applies the bundled arm too (service/property.go's
// shadowsBundledRelationKey). A space that already holds a shadow still cannot
// be repaired without re-pointing a slug v1 has been serving as an address.
// What CAN be fixed without touching
// stored data is the failure mode: chain step 2 no longer picks the squatter
// over the bundled property — the input is ambiguous, and ambiguity at any
// step is a loud 400 listing every holder (§7.5-req-1). Wrong-and-silent
// becomes refused-and-actionable.
//
// The check is exact, never folded: only a slug that the bundled table
// itself resolves to a DIFFERENT key shadows anything. A bundled relation
// carrying its own derived slug (dueDate/due_date) is not a shadow, and a
// stored KEY spelled like a bundled slug still wins at step 1 — that is the
// chain's documented precedence (§8.23's stored-key-shadow case), not this.
func shadowedBundledProperty(input, matchedKey string) (string, bool) {
	key, ok := bundle.RelationKeyByApiSlug(input)
	if !ok || string(key) == matchedKey {
		return "", false
	}
	rel := bundle.MustGetRelation(key)
	return fmt.Sprintf("the bundled %q (key %s)", rel.Name, key), true
}

// shadowedBundledType is shadowedBundledProperty for the type namespace.
func shadowedBundledType(input, matchedKey string) (desc, key string, ok bool) {
	typeKey, found := bundle.TypeKeyByApiSlug(input)
	if !found || string(typeKey) == matchedKey {
		return "", "", false
	}
	return fmt.Sprintf("the bundled %q (key %s)", bundle.MustGetType(typeKey).Name, typeKey), string(typeKey), true
}

// shadowedBundledTypeName is the type namespace's name shadow (chain step
// 5a): only a name the bundled table itself binds to a DIFFERENT key shadows
// anything — a bundled type answering to its own name is not a shadow, and
// an ambiguous bundled name binds nobody (the table refuses it at build
// time), so it cannot shadow either.
func shadowedBundledTypeName(name, matchedKey string) (desc, key string, ok bool) {
	key, ok = anyblockjson.BundledTypeKeyByName(name)
	if !ok || key == matchedKey {
		return "", "", false
	}
	return fmt.Sprintf("the bundled %q (key %s)", bundle.MustGetType(domain.TypeKey(key)).Name, key), key, true
}

// bundledPropertyCandidate answers a bundled key that step 5 resolved: the
// installed live entry when the space holds one (so address routes see its
// Id even under a live rename), the synthetic Id=="" entry otherwise —
// exactly the shape step 3's bundled arm returns.
func bundledPropertyCandidate(key string, entries []propertyEntry) propertyEntry {
	for _, entry := range entries {
		if entry.Key == key {
			return entry
		}
	}
	rel := bundle.MustGetRelation(domain.RelationKey(key))
	return propertyEntry{Key: key, Name: rel.Name, Format: rel.Format}
}

// bundledTypeCandidate is bundledPropertyCandidate for the type namespace.
func bundledTypeCandidate(key string, entries []typeEntry) typeEntry {
	for _, entry := range entries {
		if entry.Key == key {
			return entry
		}
	}
	return typeEntry{Key: key, Name: bundle.MustGetType(domain.TypeKey(key)).Name}
}

// describePropertyCandidates renders ambiguity candidates ACTIONABLY: each
// by an address that resolves back to that holder. The first choice is the
// key the listings serve it under (servedKey, over the whole live namespace,
// so a slug another property's stored key shadows is never offered); the
// fallback is the stored key, the one address that always resolves, marked
// as such. Every address is verified through the chain itself, so a retry
// with it reaches the holder it was offered for.
func describePropertyCandidates(candidates []propertyCandidate, entries []propertyEntry) []string {
	keyTaken, slugHolders := servedPropertyKeySets(entries)
	out := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		key := propertyCandidateAddress(candidate.entry, entries, keyTaken, slugHolders)
		if candidate.bundled {
			out = append(out, fmt.Sprintf("the bundled %q (%s)", bundle.MustGetRelation(domain.RelationKey(candidate.entry.Key)).Name, key))
			continue
		}
		out = append(out, fmt.Sprintf("%q (%s, id %s)", candidate.entry.Name, key, candidate.entry.Id))
	}
	return out
}

// propertyCandidateAddress is "key <served>" when the served key resolves
// back to the holder, else "stored key <stored>".
func propertyCandidateAddress(holder propertyEntry, entries []propertyEntry, keyTaken map[string]bool, slugHolders map[string][]string) string {
	served := servedKey(holder.Key, holder.Slug, keyTaken, slugHolders)
	if entry, ok, ambiguous := resolvePropertyChain(served, entries); ok && len(ambiguous) == 0 && entry.Key == holder.Key {
		return "key " + served
	}
	return "stored key " + holder.Key
}

// describeTypeCandidates is describePropertyCandidates for the type
// namespace. bundledKey, when set, is the built-in the live candidates
// shadow, named last as the bundled type; entries is the whole live set.
func describeTypeCandidates(candidates []typeEntry, bundledKey string, entries []typeEntry) []string {
	keyTaken, slugHolders := servedTypeKeySets(entries)
	address := func(key, slug string) string {
		served := servedTypeKeyOf(key, slug, keyTaken, slugHolders)
		if typeAddressResolves(served, key, entries) {
			return "key " + served
		}
		return "stored key " + key
	}
	// by stored key, then id: the store's row order is not one a caller can
	// rely on (§1.6). The built-in has no id, so it leads the holders of its
	// own key.
	sorted := slices.Clone(candidates)
	if bundledKey != "" {
		sorted = append(sorted, typeEntry{Key: bundledKey})
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Key != sorted[j].Key {
			return sorted[i].Key < sorted[j].Key
		}
		return sorted[i].Id < sorted[j].Id
	})
	out := make([]string, 0, len(sorted))
	for _, entry := range sorted {
		if entry.Id == "" {
			out = append(out, fmt.Sprintf("the bundled %q (%s)", bundle.MustGetType(domain.TypeKey(entry.Key)).Name, address(entry.Key, "")))
			continue
		}
		out = append(out, fmt.Sprintf("%q (%s, id %s)", entry.Name, address(entry.Key, entry.Slug), entry.Id))
	}
	return out
}

// typeAddressResolves reports whether an exact address reaches the type
// stored under holderKey, by the type chain's exact steps (stored key, sole
// visible slug holder unshadowed, the built-in table). It mirrors them
// rather than calling resolveTypeInput, which describes its own
// ambiguities through this file.
func typeAddressResolves(addr, holderKey string, entries []typeEntry) bool {
	for _, entry := range entries {
		if entry.Key == addr {
			return entry.Key == holderKey
		}
	}
	var slugMatches []typeEntry
	for _, entry := range entries {
		if !entry.Hidden && entry.Slug != "" && entry.Slug == addr {
			slugMatches = append(slugMatches, entry)
		}
	}
	if len(slugMatches) == 1 {
		if _, _, shadowed := shadowedBundledType(addr, slugMatches[0].Key); shadowed {
			return false
		}
		return slugMatches[0].Key == holderKey
	}
	if len(slugMatches) > 1 {
		return false
	}
	if _, err := bundle.GetType(domain.TypeKey(addr)); err == nil {
		return addr == holderKey
	}
	if key, ok := bundle.TypeKeyByApiSlug(addr); ok {
		return string(key) == holderKey
	}
	return false
}

// ambiguityHint is the repair an ambiguity refusal offers. Every candidate
// is listed by an address verified to resolve back to it, so the exact key
// shown is the repair; renaming would not be one — a slug is frozen at
// mint, so a renamed twin still answers to the shared slug.
func ambiguityHint([]string) string {
	return "address the intended one by its exact key"
}

// ambiguousKeyError is the loud 400 the chain owes an input that several
// holders answer to — candidates listed, never a guess (C6/§7.5a-3).
func ambiguousKeyError(what, input, path string, candidates []string) error {
	return v2model.AmbiguousInput(
		fmt.Sprintf("%s %q is ambiguous", what, input),
		v2model.Issue{Path: path,
			Message: fmt.Sprintf("%q matches %s", input, strings.Join(candidates, " and ")),
			Hint:    ambiguityHint(candidates)})
}

// requireLiveProperty resolves a property-addressing route param: ambiguity
// is a 400, anything not installed live in the space is the keyed 404, and
// a store failure propagates (fail closed).
func (s *Service) requireLiveProperty(spaceId, input string, v errKeys) (propertyEntry, error) {
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return propertyEntry{}, err
	}
	entry, ok, ambiguous := s.resolvePropertyInput(input, entries)
	if len(ambiguous) > 0 {
		return propertyEntry{}, ambiguousKeyError(v.propertyWord(), input, "/key", ambiguous)
	}
	if !ok || entry.Id == "" {
		return propertyEntry{}, s.propertyNotFoundError(spaceId, input, v)
	}
	return entry, nil
}

// requireLiveType is requireLiveProperty for type routes.
func (s *Service) requireLiveType(spaceId, input, path string, v errKeys) (typeEntry, error) {
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return typeEntry{}, err
	}
	entry, ok, ambiguous, err := s.resolveTypeInput(spaceId, input, entries)
	if err != nil {
		return typeEntry{}, err
	}
	if len(ambiguous) > 0 {
		return typeEntry{}, ambiguousKeyError(v.typeWord(), input, path, ambiguous)
	}
	if !ok || entry.Id == "" {
		return typeEntry{}, s.typeNotFoundError(spaceId, input, v)
	}
	return entry, nil
}

// propertiesPointer is the pointer to one member of a body's `properties`
// map, by the spelling the caller wrote it under. Every refusal addressed at
// such a member builds its path here, so no site appends a name raw.
func propertiesPointer(name string) string {
	return "/properties/" + v2model.PointerToken(name)
}

// refuseTwoSpellingsBoundAlike refuses a properties map carrying one
// property under two spellings, naming both as sent. It binds each spelling
// exactly as the importer does — the vocabulary the import runs with, on the
// NFC form — so it refuses precisely the pairs the codec would, whose own
// refusal names the stored key both resolve to (a bson id the caller never
// wrote). Two spellings that are one name in two Unicode forms are left to
// the codec, which names their code points apart.
func refuseTwoSpellingsBoundAlike(props map[string]json.RawMessage, keys anyblockjson.KeyVocabulary) error {
	if len(props) < 2 || keys == nil {
		return nil
	}
	boundBy := make(map[string]string, len(props))
	for _, term := range sortedKeys(props) {
		key, _ := keys.PropertyKey(norm.NFC.String(term))
		if key == "" {
			key = term
		}
		if first, dup := boundBy[key]; dup && norm.NFC.String(first) != norm.NFC.String(term) {
			return v2model.ValidationFailed("duplicate property key",
				v2model.Issue{Path: propertiesPointer(term),
					Message: fmt.Sprintf("%q and %q both address one property — keep one", first, term)})
		}
		boundBy[key] = term
	}
	return nil
}

// slugHolder names the existing holder of a proposed api key — the material
// for the loud refusal the union collision check owes the caller.
type slugHolder struct {
	Kind string // "bundled property", "property", "bundled type", "type"
	Key  string // the holder's key: the bundled slug, or a live holder's STORED key
	// Served is the spelling a caller addresses a live holder by — the
	// collision-checked served key. A repair the refusal offers names this,
	// never Key, which for a space-minted holder is a bson id.
	Served string
	Name   string
	// Format is a bundled holder's, for the refusal to say what the
	// built-in property would hold
	Format model.RelationFormat
}

// propertySlugConflict runs the §7.5a-6 union collision check for a
// property mint by asking the resolution chain itself: a slug is free iff
// NOTHING resolves for it — live stored keys, live slugs, bundled keys,
// bundled-derived slugs AND the fold layer (a `moodlevel` minted beside
// `mood_level` would make the folded spelling permanently ambiguous for
// every caller, so an occupied fold class refuses too). Corpses and hidden
// holders vacate the namespace (§8-OQ2 / propertyEntry.Hidden). The check
// ships WITH the mint it guards (§7.6-3).
func (s *Service) propertySlugConflict(slug string, entries []propertyEntry) (slugHolder, bool) {
	entry, ok, ambiguous := s.resolvePropertyInput(slug, entries)
	if len(ambiguous) > 0 {
		return slugHolder{Kind: "properties", Key: slug, Name: strings.Join(ambiguous, " and ")}, true
	}
	if !ok {
		return slugHolder{}, false
	}
	if entry.Id == "" {
		if keyTaken, _ := servedPropertyKeySets(entries); dormantBundledProperty(entry.Key, keyTaken) {
			return slugHolder{}, false // not installed here: the key is free (dormantBundledProperty)
		}
		return slugHolder{Kind: "bundled property", Key: bundle.ApiSlug(entry.Key), Name: entry.Name, Format: entry.Format}, true
	}
	keyTaken, slugHolders := servedPropertyKeySets(entries)
	return slugHolder{Kind: "property", Key: entry.Key, Served: servedKey(entry.Key, entry.Slug, keyTaken, slugHolders), Name: entry.Name}, true
}

// typeSlugConflict is propertySlugConflict for the type namespace.
func (s *Service) typeSlugConflict(spaceId, slug string, entries []typeEntry) (slugHolder, bool, error) {
	entry, ok, ambiguous, err := s.resolveTypeInput(spaceId, slug, entries)
	if err != nil {
		return slugHolder{}, false, err
	}
	if len(ambiguous) > 0 {
		return slugHolder{Kind: "types", Key: slug, Name: strings.Join(ambiguous, " and ")}, true, nil
	}
	if !ok {
		return slugHolder{}, false, nil
	}
	if entry.Id == "" {
		return slugHolder{Kind: "bundled type", Key: bundle.TypeApiSlug(entry.Key), Name: entry.Name}, true, nil
	}
	keyTaken, slugHolders := servedTypeKeySets(entries)
	return slugHolder{Kind: "type", Key: entry.Key, Served: servedTypeKeyOf(entry.Key, entry.Slug, keyTaken, slugHolders), Name: entry.Name}, true, nil
}

// There is exactly ONE authority for the wire spelling of a key: servedKeyOf
// below. The rival propertyEntry.publicKey/typeEntry.publicKey pair used to
// live here — "the stored slug when the stored key is a BSON, the stored key
// otherwise" — with NONE of servedKeyOf's three round-trip guards, and dead
// repo-wide. Methods never trip an unused-symbol check, so it would have sat
// here until the next listing picked it up and re-opened the class of defect
// this file exists to close. Deleted deliberately: if a listing needs a wire
// spelling, it calls servedKey/servedTypeKeyOf. Its only helper,
// isBsonLikeKey, went with it — the BSON-or-not distinction was the rival
// rule's whole basis, and servedKeyOf does not make it.

// propertyDefinition adapts an entry to the anyblockjson definition shape.
func (e propertyEntry) propertyDefinition() anyblockjson.PropertyDefinition {
	return anyblockjson.PropertyDefinition{
		Key:    domain.RelationKey(e.Key),
		Name:   e.Name,
		Format: e.Format,
	}
}

// sanitizeApiSlug constrains a DERIVED slug (from a display name or a
// document key — inputs no pattern ever checked) to the advertised key
// grammar ^[a-zA-Z0-9_]+$ and maxV2KeyLength: every disallowed rune
// becomes `_`, runs collapse, edges trim. Without this, "50% done", "C++"
// or "☕" (unidecode: "?") became identity-bearing apiObjectKey values the
// create returned as keys that no /properties/{key} route could accept.
// Empty result = no derivable slug; the caller falls back to the minted
// BSON as the only address. The transform itself lives in pkg/lib/bundle
// beside ApiSlug — the slug grammar is one thing, and the heart-side mint
// and the apiObjectKey backfill apply the same one.
func sanitizeApiSlug(raw string) string {
	return bundle.SanitizeApiSlug(raw, maxV2KeyLength)
}

// servedKeySets primes the two maps the served-spelling rule needs from one
// live set: every live stored key, and the stored keys HOLDING each slug
// (hidden holders don't participate in the slug namespace — a hidden twin
// must not downgrade the visible row's spelling). Holders, not a count:
// a bundled key's slug is DERIVED, so the round-trip test is "does anyone
// ELSE answer to this spelling", which a count of zero cannot express.
func servedPropertyKeySets(entries []propertyEntry) (keys map[string]bool, slugHolders map[string][]string) {
	keys = make(map[string]bool, len(entries))
	slugHolders = map[string][]string{}
	for _, entry := range entries {
		keys[entry.Key] = true
		if !entry.Hidden && entry.Slug != "" {
			slugHolders[entry.Slug] = append(slugHolders[entry.Slug], entry.Key)
		}
	}
	return keys, slugHolders
}

func servedTypeKeySets(entries []typeEntry) (keys map[string]bool, slugHolders map[string][]string) {
	keys = make(map[string]bool, len(entries))
	slugHolders = map[string][]string{}
	for _, entry := range entries {
		keys[entry.Key] = true
		if !entry.Hidden && entry.Slug != "" {
			slugHolders[entry.Slug] = append(slugHolders[entry.Slug], entry.Key)
		}
	}
	return keys, slugHolders
}

// servedKey is the wire spelling of one live entry's key under the §7.5a
// surface rule — **the slug, always**, from whichever authority owns it:
//
//   - a BUNDLED key spells as its DERIVED slug (`dueDate` → `due_date`),
//     because the table in code is that key's authority in every space and
//     offline (§7.5a-1); no stored detail is consulted or needed;
//   - every other key spells as its STORED slug (apiObjectKey), when it has
//     one. Pre-backfill entities have none and keep the stored key — the
//     honest degradation, not a second vocabulary.
//
// The round-trip guard is unchanged in spirit and sharper in fact: an
// address the API serves MUST resolve back to the row it labels. All THREE
// ways it can fail are checked, one per chain step — a live stored key wins
// the spelling at step 1; any OTHER live holder makes it ambiguous at step 2;
// and the bundled table resolving it to a different key is the §7.5a-6 shadow
// at step 3, which resolvePropertyInput refuses as ambiguous. The third was
// missing: with the bundled relation NOT installed, nothing in the space
// revealed the clash, so a listing advertised `due_date` for a squatter and
// the very next request to /properties/due_date 400'd.
func servedKey(storedKey, slug string, keyTaken map[string]bool, slugHolders map[string][]string) string {
	// a dormant built-in has yielded its spelling (dormantBundledProperty)
	shadowed := func(input, matchedKey string) (string, bool) {
		if key, ok := bundle.RelationKeyByApiSlug(input); ok && dormantBundledProperty(string(key), keyTaken) {
			return "", false
		}
		return shadowedBundledProperty(input, matchedKey)
	}
	return servedKeyOf(storedKey, slug, keyTaken, slugHolders,
		bundle.HasRelation(domain.RelationKey(storedKey)), shadowed, bundle.ApiSlug)
}

// servedTypeKeyOf is servedKey for the type namespace (its bundled tests are
// the type tables, not the relation ones).
func servedTypeKeyOf(storedKey, slug string, keyTaken map[string]bool, slugHolders map[string][]string) string {
	return servedKeyOf(storedKey, slug, keyTaken, slugHolders,
		bundle.HasObjectTypeByKey(domain.TypeKey(storedKey)), func(input, matchedKey string) (string, bool) {
			desc, _, ok := shadowedBundledType(input, matchedKey)
			return desc, ok
		}, bundle.TypeApiSlug)
}

// slugOf is the namespace's own derivation, and the two namespaces do not
// share one: the TYPE table may rename a bundled key on the api surface
// (bundle.TypeApiSlug), and a served spelling derived from the other
// function would advertise an address the routes then refuse.
func servedKeyOf(storedKey, slug string, keyTaken map[string]bool, slugHolders map[string][]string, bundled bool, shadowed func(input, matchedKey string) (string, bool), slugOf func(string) string) string {
	candidate := slug
	if bundled {
		candidate = slugOf(storedKey)
	}
	if candidate == "" || candidate == storedKey {
		return storedKey
	}
	if keyTaken[candidate] {
		return storedKey // a live stored key wins the spelling at chain step 1
	}
	for _, holder := range slugHolders[candidate] {
		if holder != storedKey {
			return storedKey // someone else answers to it — ambiguous, so honest
		}
	}
	if _, isShadow := shadowed(candidate, storedKey); isShadow {
		return storedKey // the bundled table answers to it — the input side refuses it
	}
	return candidate
}

// corpseFlagged reports whether an index row carries any lifecycle-exit
// flag: isUninstalled (UI delete), isArchived (v2 DELETE — §8.41 made it
// refuse writes like an uninstall) or isDeleted (the re-derived local flag a
// prod corpse always carries).
func corpseFlagged(details *domain.Details) bool {
	return details.GetBool(bundle.RelationKeyIsUninstalled) ||
		details.GetBool(bundle.RelationKeyIsArchived) ||
		details.GetBool(bundle.RelationKeyIsDeleted)
}

// relationObjectHoldingKey returns the ID of the relation object holding the
// stored key — live, corpse or tombstoned — and is the one probe that
// deliberately sees EVERY store shape a relation row can have.
//
// A corpse has THREE store shapes, not two (§8.41). A UI delete sets
// isUninstalled and the same Apply stamps isDeleted (smartblock's
// detailsinject, since GO-1978) — the full row with both flags, which is
// what a delete by THIS build leaves (core/block deleteDerivedObject) and
// what every other device holds. An OLDER build's delete then TOMBSTONED
// the index row down to {id, spaceId, isDeleted} — no relationKey, no
// resolvedLayout — until the next space load re-indexed the surviving tree;
// such rows exist until that load. So:
//
//   - the query below (both injected defaults suppressed via the no-op
//     Condition None clauses) sees the full-detail shapes, flag-only and
//     two-flag alike;
//   - the tombstone, which no key-filtered query can return, is found by its
//     ID instead: a derived object's id is a pure function of (space, kind,
//     internal key), verified for every relation creation
//     path — so RelationIdByKey computes where the row MUST be and a point
//     lookup answers whether it is there. The tree the tombstone stands for
//     still exists; the row's absence of fields is a window, not a fact.
//
// When several rows hold one key (a live relation beside a corpse), the LIVE
// row wins — callers reach this probe after the live resolution chain
// misses, but that ordering is a convention of today's call sites, not a
// contract this probe may lean on. Ties break by id for determinism.
//
// The error return is load-bearing: PropertyId's mint decision consults this
// probe, and a probe that swallowed a store or derivation error would turn
// "could not look" into "not held" and mint a duplicate of a property that
// exists (§7.5a-2's fail-closed rule).
func (s *Service) relationObjectHoldingKey(ctx context.Context, spaceId, key string) (string, bool, error) {
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyRelationKey,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.String(key),
			},
			{
				RelationKey: bundle.RelationKeyResolvedLayout,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.Int64(int64(model.ObjectType_relation)),
			},
			{
				RelationKey: bundle.RelationKeyIsArchived,
				Condition:   model.BlockContentDataviewFilter_None,
			},
			{
				RelationKey: bundle.RelationKeyIsDeleted,
				Condition:   model.BlockContentDataviewFilter_None,
			},
		},
	})
	if err != nil {
		return "", false, fmt.Errorf("query relation objects holding %q in space %s: %w", key, spaceId, err)
	}
	best := ""
	bestLive := false
	for _, record := range records {
		id := record.Details.GetString(bundle.RelationKeyId)
		if id == "" {
			continue
		}
		live := !corpseFlagged(record.Details)
		switch {
		case best == "",
			live && !bestLive,
			live == bestLive && id < best:
			best, bestLive = id, live
		}
	}
	if best != "" {
		return best, true, nil
	}
	// a tombstone an older build left: the row may exist with nothing but
	// {id, isDeleted} until the next load rebuilds it
	details, id, err := s.derivedRelationRow(ctx, spaceId, key)
	if err != nil {
		return "", false, err
	}
	if details != nil && details.GetString(bundle.RelationKeyId) != "" {
		return id, true, nil
	}
	return "", false, nil
}

// derivedRelationRow computes the id the relation object for `key` MUST have
// in this space from its derived identity and point-looks-up its
// index row, bypassing every injected default. A nil details return means
// "no row at all" — the relation was never installed here. Requires the
// creator port (id derivation runs in the space); a read-only service has
// none and reports no row, which the write paths that consult this never
// reach.
func (s *Service) derivedRelationRow(ctx context.Context, spaceId, key string) (*domain.Details, string, error) {
	if s.creator == nil {
		return nil, "", nil
	}
	id, err := s.creator.RelationIdByKey(ctx, spaceId, domain.RelationKey(key))
	if err != nil {
		return nil, "", fmt.Errorf("derive relation id for %q in space %s: %w", key, spaceId, err)
	}
	details, err := s.store.SpaceIndex(spaceId).GetDetails(id)
	if err != nil {
		return nil, "", fmt.Errorf("read relation row %s in space %s: %w", id, spaceId, err)
	}
	return details, id, nil
}

// propertyKeyHeldByAnyRelation reports whether ANY relation object holds the
// stored key — live, corpse or tombstoned. This is the create path's
// round-trip tolerance (§8.29); it is never an ADDRESS — nothing resolves a
// corpse key to a property object, and no listing advertises it.
//
// The tolerance is DELIBERATELY a bare existence probe. It cannot tell a
// pasted read body (the clone loop it was written for) from a fresh value
// authored onto the corpse key of a brand-new object: the API has no
// provenance signal, and the §8.41 review settled that none is worth
// building — a custom corpse's stored key is a BSON id that resolves
// nowhere, so the worst a fresh value can do is join the dormant freight the
// clone loop already carries. Rows with only isDeleted set (no
// isUninstalled/isArchived) pass too, and that is intended: whatever exotic
// path exited the relation, a document value under its stored key is the
// same inert freight. On a probe error the key reads as not held and create
// refuses — fail closed, never a silent mint of presence.
func (s *Service) propertyKeyHeldByAnyRelation(ctx context.Context, spaceId, key string) bool {
	_, held, err := s.relationObjectHoldingKey(ctx, spaceId, key)
	return err == nil && held
}

// bundledRemovalSet is the set of BUNDLED relation keys this space has
// REMOVED: a relation object exists and carries isUninstalled (UI delete) or
// isArchived (v2 DELETE — §8.41: the API's own delete verb must not leave a
// property that 404s on its route yet accepts writes). One bounded query per
// request (§7.5a-2), never one per reference; both injected defaults are
// suppressed so every full-detail corpse shape is seen.
//
// The set is deliberately narrow. A bundled relation that was NEVER
// installed has no object at all and is absent here — it is refused as a
// built-in the space does not have (absentBuiltInProperty), not as removed.
// Only removals land in
// this set, which is the whole distinction the two refusals rest on: "not
// installed yet" and "you deleted it" look identical through
// bundle.HasRelation and could not be told apart without this probe. The
// TOMBSTONE shape an older build left is invisible to this query too (no
// relationKey field) — per-key consultation goes through
// bundledPropertyRemoved, which adds the derived-id probe for that window.
func (s *Service) bundledRemovalSet(spaceId string) (map[string]bool, error) {
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyResolvedLayout,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.Int64(int64(model.ObjectType_relation)),
			},
			{RelationKey: bundle.RelationKeyIsArchived, Condition: model.BlockContentDataviewFilter_None},
			{RelationKey: bundle.RelationKeyIsDeleted, Condition: model.BlockContentDataviewFilter_None},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("query removed relations of space %s: %w", spaceId, err)
	}
	removed := map[string]bool{}
	for _, record := range records {
		if !corpseFlagged(record.Details) {
			continue
		}
		key := record.Details.GetString(bundle.RelationKeyRelationKey)
		// custom corpses are NOT in this set: their stored key is a BSON id
		// no bundled table knows, they can never be reinstalled, and the
		// §8.29 tolerance carries their in-document values instead
		if key != "" && bundle.HasRelation(domain.RelationKey(key)) {
			removed[key] = true
		}
	}
	return removed, nil
}

// bundledPropertyRemoved is the per-key removal verdict for a BUNDLED
// property key: the space explicitly removed it (bundledRemovalSet), or its
// relation object is a tombstone an OLDER build left — a row at the derived
// id carrying isDeleted and no relationKey, which no query-built set can
// contain, until the next load rebuilds it. A live installed entry always outvotes; a missing row means
// never-installed, which is not this refusal's to give (absentBuiltInProperty).
func (s *Service) bundledPropertyRemoved(ctx context.Context, spaceId string, entries []propertyEntry, removed map[string]bool, key string) (bool, error) {
	if propertyKeyRemovedIn(entries, removed, key) {
		return true, nil
	}
	if !bundle.HasRelation(domain.RelationKey(key)) || propertyKeyInstalledIn(entries, key) {
		return false, nil
	}
	details, _, err := s.derivedRelationRow(ctx, spaceId, key)
	if err != nil {
		return false, err
	}
	if details == nil || details.GetString(bundle.RelationKeyId) == "" {
		return false, nil // no row: never installed
	}
	if _, hasKey := details.TryString(bundle.RelationKeyRelationKey); hasKey {
		return false, nil // a full-detail row belongs to the query-built sets
	}
	return details.GetBool(bundle.RelationKeyIsDeleted), nil
}

// bundledTypeRemovalSet is bundledRemovalSet for the TYPE namespace: bundled
// type keys whose type object exists and carries a removal flag. Same
// query discipline, same never-installed boundary, same tombstone blind spot
// (bundledTypeRemoved owns that window).
func (s *Service) bundledTypeRemovalSet(spaceId string) (map[string]bool, error) {
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyResolvedLayout,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.Int64(int64(model.ObjectType_objectType)),
			},
			{RelationKey: bundle.RelationKeyIsArchived, Condition: model.BlockContentDataviewFilter_None},
			{RelationKey: bundle.RelationKeyIsDeleted, Condition: model.BlockContentDataviewFilter_None},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("query removed types of space %s: %w", spaceId, err)
	}
	removed := map[string]bool{}
	for _, record := range records {
		if !corpseFlagged(record.Details) {
			continue
		}
		key, err := domain.GetTypeKeyFromRawUniqueKey(record.Details.GetString(bundle.RelationKeyUniqueKey))
		if err != nil {
			continue
		}
		if bundle.HasObjectTypeByKey(key) {
			removed[string(key)] = true
		}
	}
	return removed, nil
}

// typeKeyInstalledIn is propertyKeyInstalledIn for the type namespace.
func typeKeyInstalledIn(entries []typeEntry, key string) bool {
	for _, entry := range entries {
		if entry.Key == key {
			return true
		}
	}
	return false
}

// bundledTypeRemoved is bundledPropertyRemoved for the type namespace.
func (s *Service) bundledTypeRemoved(ctx context.Context, spaceId string, entries []typeEntry, removed map[string]bool, key string) (bool, error) {
	if removed[key] && !typeKeyInstalledIn(entries, key) {
		return true, nil
	}
	if !bundle.HasObjectTypeByKey(domain.TypeKey(key)) || typeKeyInstalledIn(entries, key) {
		return false, nil
	}
	if s.creator == nil {
		return false, nil
	}
	id, err := s.creator.TypeIdByKey(ctx, spaceId, domain.TypeKey(key))
	if err != nil {
		return false, fmt.Errorf("derive type id for %q in space %s: %w", key, spaceId, err)
	}
	details, err := s.store.SpaceIndex(spaceId).GetDetails(id)
	if err != nil {
		return false, fmt.Errorf("read type row %s in space %s: %w", id, spaceId, err)
	}
	if details.GetString(bundle.RelationKeyId) == "" {
		return false, nil // no row: never installed
	}
	if _, hasKey := details.TryString(bundle.RelationKeyUniqueKey); hasKey {
		return false, nil // a full-detail row belongs to the query-built set
	}
	return details.GetBool(bundle.RelationKeyIsDeleted), nil
}

// canonicalizeDocumentKeys rewrites an inbound document's addressing terms
// to their canonical stored spellings BEFORE validation and import: the
// envelope's type/templateFor (slug → internal type key — the import path
// derives `ot-<key>` URLs from them) and the properties-map keys (slug →
// stored relation key — they become detail keys verbatim). Terms already
// canonical, or resolving to nothing (the R9 validation owns that refusal),
// pass through verbatim so errors keep the caller's spelling. Ambiguity is
// a path-addressed 400; two spellings canonicalizing onto one key is too.
//
// The second return maps every REWRITTEN property key back to the spelling
// the caller sent (canonical → original), so validation that runs after the
// rewrite can address its refusals to the request as sent (§8.41-10).
func (s *Service) canonicalizeDocumentKeys(spaceId string, body []byte) ([]byte, map[string]string, error) {
	spellings := map[string]string{}
	fields, err := parseEnvelope(body)
	if err != nil {
		return body, spellings, nil // not an object — the document validator owns this
	}
	changed := false

	var typeEntries []typeEntry
	// the resolved type slots, by field: the caller's term and stored key
	terms, resolvedKeys := map[string]string{}, map[string]string{}
	for _, field := range []string{"type", "template_for"} {
		raw, ok := fields[field]
		if !ok {
			continue
		}
		var term string
		if err := json.Unmarshal(raw, &term); err != nil || term == "" {
			continue
		}
		terms[field] = term
		if typeEntries == nil {
			if typeEntries, err = s.liveTypes(spaceId); err != nil {
				return nil, nil, err
			}
		}
		entry, ok, ambiguous, rerr := s.resolveTypeInput(spaceId, term, typeEntries)
		if rerr != nil {
			return nil, nil, rerr
		}
		if len(ambiguous) > 0 {
			return nil, nil, ambiguousKeyError("type key", term, "/"+field, ambiguous)
		}
		if ok {
			resolvedKeys[field] = entry.Key
		}
		if ok && entry.Key != term {
			if fields[field], err = rawJSON(entry.Key); err != nil {
				return nil, nil, err
			}
			changed = true
		}
	}
	kind := envelopeString(fields, "kind")
	ownKey := resolvedKeys["type"]
	// a template kind on another type would resolve its property names
	// against the target and then be created as that other type: refused
	// before any of them resolves (validateDocumentRefs repeats the rule for
	// a type this pass could not resolve)
	if kind == "template" && ownKey != "" && ownKey != string(bundle.TypeKeyTemplate) {
		return nil, nil, templateTypeMismatch(terms["type"])
	}
	// the object's type settles a term two properties answer to
	// (resolvePropertyInputIn); a template's, the type it is for
	// (scopeTypeKey), or its own when that one has no row
	scope, err := s.createPropertyScope(spaceId, kind, ownKey, resolvedKeys["template_for"])
	if err != nil {
		return nil, nil, err
	}

	if raw, ok := fields["properties"]; ok {
		var props map[string]json.RawMessage
		if err := json.Unmarshal(raw, &props); err == nil && len(props) > 0 {
			propEntries, err := s.liveProperties(spaceId)
			if err != nil {
				return nil, nil, err
			}
			renames := map[string]string{}
			keyTaken, slugHolders := servedPropertyKeySets(propEntries)
			var removed []propertyEntry
			removedLoaded := false
			removedStored := func(key string) (string, bool) {
				// a REMOVED property's served slug (apikeyvocab.go): a read
				// body pasted back carries it, and it canonicalizes to the
				// stored key the value lives under, as the create's paste
				// tolerance (validateDocumentRefs) expects. It outranks a
				// live property's display name — the exact spelling a read
				// served is the caller's intent — but never an exact live
				// key or slug
				if keyTaken[key] || len(slugHolders[key]) > 0 {
					return "", false
				}
				if !removedLoaded {
					removedLoaded = true
					removed, _ = s.removedProperties(spaceId)
				}
				for _, corpse := range removed {
					if corpse.Slug != "" && corpse.Slug == key && corpse.Key != key {
						return corpse.Key, true
					}
				}
				return "", false
			}
			for _, key := range sortedKeys(props) {
				if stored, ok := removedStored(key); ok {
					renames[key] = stored
					continue
				}
				entry, ok, ambiguous := s.resolvePropertyInputIn(key, propEntries, scope)
				if len(ambiguous) > 0 {
					return nil, nil, ambiguousKeyError("property key", key, propertiesPointer(key), ambiguous)
				}
				if ok && entry.Key != key {
					renames[key] = entry.Key
				}
			}
			if len(renames) > 0 {
				rewritten := make(map[string]json.RawMessage, len(props))
				// the refusal names both spellings the caller sent; the
				// canonical one is the stored key, a bson id for a
				// space-minted property
				spelledBy := make(map[string]string, len(props))
				// deterministic order, so a duplicate-spelling refusal
				// names the same path on every run
				for _, key := range sortedKeys(props) {
					canonical := key
					if to, ok := renames[key]; ok {
						canonical = to
						spellings[canonical] = key
					}
					if first, dup := spelledBy[canonical]; dup {
						return nil, nil, v2model.ValidationFailed("duplicate property key",
							v2model.Issue{Path: propertiesPointer(key),
								Message: fmt.Sprintf("%q and %q both address one property — keep one", first, key)})
					}
					spelledBy[canonical] = key
					rewritten[canonical] = props[key]
				}
				if fields["properties"], err = rawJSON(rewritten); err != nil {
					return nil, nil, err
				}
				changed = true
			}
		}
	}

	if raw, ok := fields["blocks"]; ok {
		blocks := s.newBlockKeys(spaceId, scope, s.querySourceScope(spaceId, fields["query_source"]))
		blocks.introduced = true // a new document's blocks are all the caller's
		rewritten, err := blocks.rewriteRaw(raw, "/blocks")
		if err != nil {
			return nil, nil, err
		}
		if blocks.changed {
			fields["blocks"] = rewritten
			changed = true
		}
	}

	if !changed {
		return body, spellings, nil
	}
	body, err = encodeEnvelope(fields)
	return body, spellings, err
}

// querySourceScope is the property scope of a document's `query_source` when
// it queries exactly one type.
func (s *Service) querySourceScope(spaceId string, raw json.RawMessage) map[string]bool {
	if len(raw) == 0 {
		return nil
	}
	var source struct {
		Types []string `json:"types"`
	}
	if err := json.Unmarshal(raw, &source); err != nil || len(source.Types) != 1 {
		return nil
	}
	return s.newBlockKeys(spaceId, nil, nil).dataviewScope(map[string]any{"source": []any{source.Types[0]}})
}

// sortedDistinct returns the sorted distinct non-empty values.
func sortedDistinct(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// removedTypes is removedProperties for the type namespace: every type row
// the store still has a full-detail record of that carries a lifecycle-exit
// flag. The query suppresses both injected defaults, as typeKeysById does,
// so the prod corpse shape (isDeleted) is returned too.
func (s *Service) removedTypes(spaceId string) ([]typeEntry, error) {
	records, err := s.store.SpaceIndex(spaceId).Query(database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyResolvedLayout,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.Int64(int64(model.ObjectType_objectType)),
			},
			{RelationKey: bundle.RelationKeyIsArchived, Condition: model.BlockContentDataviewFilter_None},
			{RelationKey: bundle.RelationKeyIsDeleted, Condition: model.BlockContentDataviewFilter_None},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("query removed types of space %s: %w", spaceId, err)
	}
	var entries []typeEntry
	for _, record := range records {
		if !corpseFlagged(record.Details) {
			continue
		}
		key, err := domain.GetTypeKeyFromRawUniqueKey(record.Details.GetString(bundle.RelationKeyUniqueKey))
		if err != nil {
			continue
		}
		entries = append(entries, typeEntry{
			Id:     record.Details.GetString(bundle.RelationKeyId),
			Key:    string(key),
			Slug:   record.Details.GetString(bundle.RelationKeyApiObjectKey),
			Name:   record.Details.GetString(bundle.RelationKeyName),
			Hidden: record.Details.GetBool(bundle.RelationKeyIsHidden),
		})
	}
	return entries, nil
}

// removedTypeBySpelling finds a REMOVED space-minted type a caller may have
// addressed by the slug or stored key a read served for it — the object's
// `type` after the type was deleted — so a refusal can say removed rather
// than unknown, and so the resolution chain stops there. Live entries are
// the caller's to check first. A removed type is a corpse ROW: a delete
// leaves the full details in place under a lifecycle flag (core/block
// deleteDerivedObject), the same row every other device holds, so the
// query-visible set is the whole answer. An error is returned, never
// swallowed: a lookup that could not complete must not read as "nothing
// was removed".
func (s *Service) removedTypeBySpelling(spaceId, input string) (typeEntry, bool, error) {
	if input == "" || bundle.HasObjectTypeByKey(domain.TypeKey(input)) {
		return typeEntry{}, false, nil // bundled removals have their own gate (refuseRemovedType)
	}
	removed, err := s.removedTypes(spaceId)
	if err != nil {
		return typeEntry{}, false, err
	}
	for _, e := range removed {
		if bundle.HasObjectTypeByKey(domain.TypeKey(e.Key)) {
			continue
		}
		if input == e.Key || (e.Slug != "" && input == e.Slug) {
			return e, true, nil
		}
	}
	return typeEntry{}, false, nil
}
