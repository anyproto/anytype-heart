package v2service

// viewops.go implements the update_view PATCH op (APIV2.md §8.17): the
// targeted edit of ONE dataview view — the write path for view and column
// configuration that GET …/views could read but nothing could change. The
// op speaks SPEC §6.2's vocabulary throughout: the merge happens on the
// block's exported JSON form and the result re-imports through the format
// codec, exactly the set_cell pattern for tables — untouched views, columns
// and editor state (groups, objectOrders) round-trip unchanged.
//
// Two merge channels, both scoped so one flip never rewrites an array (the
// documented small-model trap):
//   - `set` merges §6.2 view-level fields (update_block semantics: named
//     fields change, explicit null clears one; sorts/filters replace whole —
//     they are small ordered lists; `filter` is the compact-string
//     alternative to `filters`);
//   - `columns` merges per column, keyed by property key (a null removes the
//     column, a key without a column appends one).
//
// Everything is validated against a private copy FIRST — an op that fails
// leaves neither the state nor the applier's document view touched.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson/filterstring"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// maxV2ViewColumns bounds one update_view's columns map — the maxProperties
// the served op schema advertises (M6: advertised bounds are enforced).
const maxV2ViewColumns = 64

// maxV2ViewPageSize bounds pageSize — the maximum the served schema
// advertises.
const maxV2ViewPageSize = 1000

// maxV2ColumnWidth bounds a column width in pixels (SPEC §6.2: the editor's
// own drag-resize stays within 54…1000; the schema advertises this cap).
const maxV2ColumnWidth = 10000

// maxV2ViewFilterNodes bounds the TOP-LEVEL nodes of a set.filters array —
// the maxItems the served schema advertises (M6). Nesting stays unbounded:
// the recursive tree is the documented C13 exception.
const maxV2ViewFilterNodes = 32

// maxV2CustomOrderValues bounds one sort's customOrder — the maxItems the
// served schema always advertised (M6: advertised = enforced).
const maxV2CustomOrderValues = 128

// v2ViewFieldKinds maps each authorable §6.2 view-level field to its value
// kind. object_orders is output-only editor state (§4a) and id is immutable —
// both get targeted rejections; anything else unknown gets the allowed-field
// listing. groups, the kanban column order, is authored by option NAME and
// resolved after the whole merge (viewgroups.go), since group_by may be set
// by the same op.
var v2ViewFieldKinds = map[string]string{
	"name":                "name",
	"type":                "viewType",
	"group_by":            "propertyKey",
	"cover_property":      "propertyKey",
	"end_property":        "propertyKey",
	"hide_icon":           "bool",
	"card_size":           "cardSize",
	"cover_fit":           "bool",
	"colored_groups":      "bool",
	"page_size":           "int",
	"default_template_id": "id",
	"default_type_id":     "id",
	"wrap_content":        "bool",
	"list_size":           "listSize",
	"alternate_rows":      "bool",
	"sorts":               "sorts",
	"filters":             "filters",
	"filter":              "filterString",
	"groups":              "groups",
}

// v2ViewSetFieldList renders the allowed `set` fields for error text, in a
// stable order.
func v2ViewSetFieldList() string {
	fields := make([]string, 0, len(v2ViewFieldKinds))
	for f := range v2ViewFieldKinds {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	return strings.Join(fields, ", ")
}

// v2ColumnFields is the column-patch vocabulary (§6.2 Column, minus the
// output-only/derived pieces).
var v2ColumnFields = map[string]bool{
	"hidden": true, "width": true, "align": true, "aggregation": true,
}

// viewKeyUse records one property key an update_view references, with the
// issue path a rejection should carry.
type viewKeyUse struct {
	key  string
	path string
}

func (a *v2StateApplier) applyUpdateView(op opUpdateView, opPath string) error {
	if len(op.Set) == 0 && len(op.Columns) == 0 {
		return v2model.ValidationFailed("update_view needs set and/or columns",
			v2model.Issue{Path: opPath, Message: "set (view-level fields) and columns (per-column patches) are both empty"}.Hintf("%s for the op's schema and example", v2model.RefGetOpSchema("update_view")))
	}
	doc, err := a.doc()
	if err != nil {
		return err
	}
	idx, err := a.resolveDataviewBlock(doc, op.Block, opPath)
	if err != nil {
		return err
	}
	fullId := blockId(doc.blocks[idx])

	// operate on a private deep copy: every validation below may bail, and a
	// failing op must leave the applier's document view untouched
	edited, err := deepCopyBlock(doc.blocks[idx])
	if err != nil {
		return err
	}
	delete(edited, "indent")
	defer a.bindViewDocSpellings(edited)()
	views, _ := edited["views"].([]any)
	vi, err := resolveViewIndex(views, op.View, opPath)
	if err != nil {
		return err
	}
	view, ok := views[vi].(map[string]any)
	if !ok {
		return fmt.Errorf("block %s: view %d is not an object", fullId, vi)
	}

	var issues []v2model.Issue
	var keyUses []viewKeyUse
	// membership is captured BEFORE the merges: a key the op itself just
	// introduced must not vouch for its own existence
	preKnown := dataviewMembership(edited)
	groupByBefore, _ := view["group_by"].(string)

	if err := a.applyViewSet(op.Set, edited, view, opPath, false, &issues, &keyUses); err != nil {
		return err
	}
	if err := a.applyViewColumns(op.Columns, view, opPath, &issues, &keyUses); err != nil {
		return err
	}

	// referenced property keys must resolve — in the dataview itself or in the
	// space (did-you-mean otherwise); resolvable keys missing from the
	// dataview's properties list are appended so the codec can rehydrate their
	// formats (sorts/filters carry no cached format, SPEC §6.2)
	a.validateViewKeys(edited, preKnown, keyUses, &issues)
	// the kanban column order, against the view as the merge left it
	if err := a.settleViewGroups(op.Set, view, groupByBefore, opPath, &issues); err != nil {
		return err
	}

	if len(issues) > 0 {
		return v2model.ValidationFailed("update_view rejected", issues...)
	}

	views[vi] = view
	edited["views"] = views
	viewId, _ := view["id"].(string)
	return a.commitDataviewBlock(edited, fullId, opPath, viewCommitPlan{
		authored: map[string]viewAuthored{viewId: {
			restoreFrom: viewId,
			sorts:       setNames(op.Set, "sorts"),
			filters:     setNames(op.Set, "filters") || setNames(op.Set, "filter"),
		}},
	})
}

// setNames reports whether the set channel names a field (null included —
// a null clears the field, which is authoring it).
func setNames(set map[string]json.RawMessage, field string) bool {
	_, ok := set[field]
	return ok
}

// viewCommitPlan tells commitDataviewBlock which parts of the imported
// dataview the op actually AUTHORED. Everything else is restored from the
// live proto after the codec round-trip (§8.19-A): the JSON form carries
// option values as NAMES, so re-importing content the op never touched
// re-resolves name→id — a dangling reference round-trips into a freshly
// minted option, twins sharing a name repoint by store listing order, and
// the creates fire under the object lock past both halves of M5. Restoring
// unauthored content makes the codec round-trip a no-op for it.
type viewCommitPlan struct {
	// authored maps a view id to what the op wrote there. A view id absent
	// from the map was not touched at all: it is restored wholly (move_view
	// and delete_view author nothing; update_view and insert_view author one
	// view).
	authored map[string]viewAuthored
}

// viewAuthored describes the op's writes within one view. Fields the op did
// not author restore from the live view restoreFrom names — the view's own
// id normally, the copy_from source for a fresh copy, empty when there is no
// live source (a bare insert_view, whose constructed content carries no
// resolvable values).
type viewAuthored struct {
	restoreFrom string
	sorts       bool
	filters     bool
}

// commitDataviewBlock re-imports one edited dataview block through the
// format codec, restores everything the op did not author from the live
// proto, and lands the block in the state — the shared tail of every view
// op. The import runs with NO-CREATE option resolution (commitImportOptions):
// op-authored option names were resolved by the pre-lock prewarm, so a miss
// here is content the op has no business minting for — it passes through
// verbatim instead of creating under the lock (§8.19-A).
func (a *v2StateApplier) commitDataviewBlock(edited map[string]any, fullId, opPath string, plan viewCommitPlan) error {
	raw, err := json.Marshal(edited)
	if err != nil {
		return fmt.Errorf("encode edited dataview: %w", err)
	}
	blocks, err := anyblockjson.UnmarshalBlock(raw, fullId, a.commitImportOptions())
	if err != nil {
		// the op replaces the dataview block whole (see claimPayloadIds
		// below), so every member of the re-imported block is addressable
		// under the op — but the path has to be the request's dialect, not
		// the one-block scaffold UnmarshalBlock validates inside
		return invalidPayloadError(opPath, "/blocks/0", nil, err, blocksDoc(raw))
	}
	if len(blocks) > 0 {
		if dv := blocks[0].GetDataview(); dv != nil {
			a.restoreUnauthoredViews(dv, fullId, plan)
		}
	}
	// the op replaces the dataview block whole, so the ids it may reuse are
	// the block's own subtree AND the view ids that block currently holds —
	// collectSubtreeIds carries both since §8.31, which is what lets the
	// surviving views keep their identities through the re-import
	if err := a.claimPayloadIds(blocks, collectSubtreeIds(a.st, fullId), func(string) string { return opPath }); err != nil {
		return err
	}
	a.replaceLive(false, blocks)
	return nil
}

// restoreUnauthoredViews overwrites imported views (or their unauthored
// sorts/filters) with clones of the live proto content, per the plan.
func (a *v2StateApplier) restoreUnauthoredViews(dv *model.BlockContentDataview, fullId string, plan viewCommitPlan) {
	live := a.st.Pick(fullId)
	if live == nil {
		return
	}
	liveDv := live.Model().GetDataview()
	if liveDv == nil {
		return
	}
	liveById := make(map[string]*model.BlockContentDataviewView, len(liveDv.Views))
	for _, v := range liveDv.Views {
		if v != nil {
			liveById[v.Id] = v
		}
	}
	for i, v := range dv.Views {
		if v == nil {
			continue
		}
		auth, isAuthored := plan.authored[v.Id]
		if !isAuthored {
			if lv := liveById[v.Id]; lv != nil {
				dv.Views[i] = cloneDataviewView(lv)
			}
			continue
		}
		if auth.restoreFrom == "" {
			continue // no live source — everything is op-constructed
		}
		lv := liveById[auth.restoreFrom]
		if lv == nil {
			continue
		}
		if !auth.sorts {
			dv.Views[i].Sorts = cloneDataviewView(lv).Sorts
		}
		if !auth.filters {
			dv.Views[i].Filters = cloneDataviewView(lv).Filters
		}
	}
	restoreUnauthoredGroupOrders(dv, liveDv, plan)
}

// restoreUnauthoredGroupOrders keeps the stored kanban column order of every
// view the op did not author exactly as it is: the JSON round-trip keeps the
// order but renumbers the indexes, which would read as an edit of a board
// nobody touched. An authored view keeps what the import built from its
// edited JSON: its own groups, a copy's, or an empty order where it had one.
func restoreUnauthoredGroupOrders(dv, liveDv *model.BlockContentDataview, plan viewCommitPlan) {
	live := make(map[string]*model.BlockContentDataviewGroupOrder, len(liveDv.GroupOrders))
	for _, order := range liveDv.GroupOrders {
		if order != nil {
			live[order.ViewId] = order
		}
	}
	imported := make(map[string]*model.BlockContentDataviewGroupOrder, len(dv.GroupOrders))
	for _, order := range dv.GroupOrders {
		if order != nil {
			imported[order.ViewId] = order
		}
	}
	var orders []*model.BlockContentDataviewGroupOrder
	for _, view := range dv.Views {
		if view == nil {
			continue
		}
		if _, authored := plan.authored[view.Id]; authored {
			switch order := imported[view.Id]; {
			case order != nil:
				orders = append(orders, order)
			case live[view.Id] != nil:
				// the op cleared the view's order (groups:null, or a new
				// group_by): kept as an explicit empty order, because the
				// dataview diff and its replay carry a changed order, and a
				// removed one would leave every other device on the old
				// columns
				orders = append(orders, &model.BlockContentDataviewGroupOrder{ViewId: view.Id})
			}
			continue
		}
		if order := live[view.Id]; order != nil {
			orders = append(orders, cloneGroupOrder(order))
		}
	}
	dv.GroupOrders = orders
}

// cloneGroupOrder deep-copies one group order proto (cloneDataviewView's
// marshal/unmarshal pattern).
func cloneGroupOrder(in *model.BlockContentDataviewGroupOrder) *model.BlockContentDataviewGroupOrder {
	data, err := in.Marshal()
	if err != nil {
		return in
	}
	out := &model.BlockContentDataviewGroupOrder{}
	if err := out.Unmarshal(data); err != nil {
		return in
	}
	return out
}

// cloneDataviewView deep-copies one view proto (the pbtypes.CopyBlock
// marshal/unmarshal pattern).
func cloneDataviewView(in *model.BlockContentDataviewView) *model.BlockContentDataviewView {
	data, err := in.Marshal()
	if err != nil {
		return in
	}
	out := &model.BlockContentDataviewView{}
	if err := out.Unmarshal(data); err != nil {
		return in
	}
	return out
}

// applyViewSet validates and merges the view-level `set` channel into the
// view's JSON form. nameViaOp marks insert_view, whose name rides the op's
// required top-level field — set.name there would silently override it (or,
// as null, defeat the requirement), so it is rejected with the steer.
func (a *v2StateApplier) applyViewSet(set map[string]json.RawMessage, edited, view map[string]any, opPath string, nameViaOp bool, issues *[]v2model.Issue, keyUses *[]viewKeyUse) error {
	if len(set) == 0 {
		return nil
	}
	if _, hasString := set["filter"]; hasString {
		if _, hasStructured := set["filters"]; hasStructured {
			return v2model.AmbiguousInput("provide filter or filters, not both",
				v2model.Issue{Path: opPath + ".set.filter", Message: "conflicts with filters"},
				v2model.Issue{Path: opPath + ".set.filters", Message: "conflicts with filter"})
		}
	}
	for _, field := range sortedKeys(set) {
		path := opPath + ".set." + field
		raw := set[field]
		if nameViaOp && field == "name" {
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: "insert_view's name is the op's required top-level field — drop set.name"})
			continue
		}
		switch field {
		case "id":
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: "a view's id is immutable — address the view through the op's view field"})
			continue
		case "columns":
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: "columns are not set wholesale — use the op's columns channel, keyed by property key, so one change never rewrites the array"})
			continue
		case "object_orders":
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: fmt.Sprintf("%q is output-only editor state — export writes it, writes must not", field)})
			continue
		}
		kind, known := v2ViewFieldKinds[field]
		if !known {
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: fmt.Sprintf("unknown view field %q", field),
				Hint:    "allowed: " + v2ViewSetFieldList()})
			continue
		}
		if isJSONNull(raw) {
			if field == "filter" {
				*issues = append(*issues, v2model.Issue{Path: path,
					Message: "filter is the compact-string input form, not a stored field — to clear the view's filters set filters to null"})
				continue
			}
			delete(view, field)
			continue
		}
		if err := a.applyViewSetField(field, kind, raw, edited, view, path, issues, keyUses); err != nil {
			return err
		}
	}
	return nil
}

// canonicalViewKey maps an inbound property key to the spelling the VIEW
// DOCUMENT uses. The view ops merge into exported
// JSON, which spells slugs, so a key that arrives as a stored key — or as a
// folded spelling, or as a bundled slug — has to be translated once, on the
// way in, or it addresses a column that is not there and writes a filter on a key
// no relation owns.
//
// This closes the §8.22/§8.23 deferral ("key slots inside view-op set
// channels accept stored keys only"): every spelling the rest of the API
// accepts now works here too, and the one the listings advertise is the one
// the merge sees. Ambiguity returns candidates; a miss passes through
// verbatim so validateViewKeys owns the did-you-mean refusal in the caller's
// own spelling.
func (a *v2StateApplier) canonicalViewKey(input string) (string, []string) {
	if input == "" {
		return input, nil
	}
	// a spelling the render emitted for a removed property is that property
	// (its served spelling stays the document's spelling); the forgiving
	// chain below must not fold it onto a live property that shares its
	// display name
	if a.marshalOptions().Keys != nil && a.marshalKeys != nil {
		if _, emitted := a.marshalKeys.emittedCorpse(input); emitted {
			return input, nil
		}
	}
	entries, err := a.propEntries()
	if err != nil {
		return input, nil // the load error surfaces in validateViewKeys
	}
	entry, ok, ambiguous := a.s.resolvePropertyInputIn(input, entries, a.viewScope())
	if len(ambiguous) > 0 {
		return input, ambiguous
	}
	if !ok || entry.Key == "" {
		return input, nil
	}
	// the dataview under edit already names this property: the merge must
	// address it by THAT spelling. The served slug is not always it — the
	// format writes an internal key such as lastOpenedDate verbatim, since
	// its slug cannot be a legend value — and a column looked up by the slug
	// missed, so `hidden` landed on an appended duplicate while the shown
	// column stayed visible (the silent no-op of the eval).
	if spelled, ok := a.viewDocSpellings[entry.Key]; ok {
		return spelled, nil
	}
	keyTaken, slugHolders := servedPropertyKeySets(entries)
	return servedKey(entry.Key, entry.Slug, keyTaken, slugHolders), nil
}

// storedViewKey is the stored key a spelling in a dataview document stands
// for, "" when nothing resolves it.
func (a *v2StateApplier) storedViewKey(spelling string) string {
	if spelling == "" {
		return ""
	}
	if a.marshalOptions().Keys != nil && a.marshalKeys != nil {
		if stored, emitted := a.marshalKeys.emittedCorpse(spelling); emitted {
			return stored
		}
	}
	if entries, err := a.propEntries(); err == nil {
		entry, ok, ambiguous := a.s.resolvePropertyInputIn(spelling, entries, a.viewScope())
		if ok && len(ambiguous) == 0 && entry.Key != "" {
			return entry.Key
		}
	}
	if bundle.HasRelation(domain.RelationKey(spelling)) {
		return spelling
	}
	if key, ok := bundle.RelationKeyByApiSlug(spelling); ok {
		return string(key)
	}
	return ""
}

// bindViewDocSpellings records, for the op about to edit `edited`, the
// spelling the dataview uses for each stored key it names (its properties
// list and every view's columns), and returns the reset.
func (a *v2StateApplier) bindViewDocSpellings(edited map[string]any) func() {
	// the block under edit, for the scope its view slots resolve in
	a.viewEdited = edited
	spellings := map[string]string{}
	// document order, properties list first: of two spellings of one key the
	// first one written is the one a read shows
	for _, spelling := range dataviewSpellingsInOrder(edited) {
		if stored := a.storedViewKey(spelling); stored != "" {
			if _, taken := spellings[stored]; !taken {
				spellings[stored] = spelling
			}
		}
	}
	a.viewDocSpellings = spellings
	return func() { a.viewDocSpellings, a.viewEdited = nil, nil }
}

// dataviewSpellingsInOrder lists the property spellings a dataview block
// names — its properties list, then every view's columns — in document
// order, each once.
func dataviewSpellingsInOrder(edited map[string]any) []string {
	var out []string
	seen := map[string]bool{}
	add := func(raw any) {
		if m, ok := raw.(map[string]any); ok {
			if key, _ := m["property"].(string); key != "" && !seen[key] {
				seen[key] = true
				out = append(out, key)
			}
		}
	}
	props, _ := edited["properties"].([]any)
	for _, raw := range props {
		add(raw)
	}
	views, _ := edited["views"].([]any)
	for _, rawView := range views {
		view, _ := rawView.(map[string]any)
		cols, _ := view["columns"].([]any)
		for _, raw := range cols {
			add(raw)
		}
	}
	return out
}

// viewFormatName resolves a property's format name by any spelling a view
// slot may carry — the stored key, or the served spelling
// canonicalizeDecodedKeySlots just wrote there — through the same entries
// that canonicalization used.
func (a *v2StateApplier) viewFormatName() func(string) (string, bool) {
	base := a.s.formatNameResolver(a.spaceId)
	return func(key string) (string, bool) {
		// a property the batch would create has its planned format, which no
		// store holds yet
		if a.resolvers != nil && a.resolvers.dryRun {
			if def, planned := a.resolvers.plannedProps[key]; planned {
				return anyblockjson.FormatName(def.Format), true
			}
		}
		// a built-in's key the space's own property answers to (a dormant
		// built-in yields it) takes that property's format, not the
		// built-in's
		if bundle.HasRelation(domain.RelationKey(key)) {
			if entries, err := a.propEntries(); err == nil {
				entry, ok, ambiguous := a.s.resolvePropertyInputIn(key, entries, a.viewScope())
				if ok && len(ambiguous) == 0 && entry.Key != "" && entry.Key != key {
					return base(entry.Key)
				}
			}
		}
		if format, ok := base(key); ok {
			return format, true
		}
		// a spelling the render emitted for a REMOVED property IS that
		// property (canonicalViewKey keeps it), so its format is the stored
		// key's — never a live property that merely carries the spelling as
		// its display name, which would convert a value the filter does not
		// compare as a date (round-six review)
		if a.marshalOptions().Keys != nil && a.marshalKeys != nil {
			if stored, emitted := a.marshalKeys.emittedCorpse(key); emitted {
				return base(stored)
			}
		}
		entries, err := a.propEntries()
		if err != nil {
			return "", false
		}
		entry, ok, ambiguous := a.s.resolvePropertyInputIn(key, entries, a.viewScope())
		if !ok || len(ambiguous) > 0 || entry.Key == "" {
			return "", false
		}
		return base(entry.Key)
	}
}

// codecPropertyAmbiguity recognises the one codec refusal the view's scope
// may settle: a spelling several live properties share, which the codec
// decides by the document's type and a fragment has none.
func codecPropertyAmbiguity(err error) bool {
	return err != nil && strings.Contains(err.Error(), "live properties in this space and the declared")
}

// scopedCodecCandidate is the stored key of the ONE property, among those
// the codec's own vocabulary offers for spelling, that scope lists. ok is
// false when the vocabulary does not find the spelling ambiguous, or scope
// lists none or several of its candidates: nothing is resolved by a rule
// the codec does not have.
func scopedCodecCandidate(keys anyblockjson.KeyVocabulary, spelling string, entries []propertyEntry, scope map[string]bool) (string, bool) {
	scoped, ok := keys.(anyblockjson.ScopedKeyVocabulary)
	if !ok || spelling == "" || len(scope) == 0 || scoped.PropertyTermFacts(spelling).LiveStoredKey {
		return "", false
	}
	candidates := sortedDistinct(scoped.PropertyKeyCandidates(spelling))
	if len(candidates) < 2 {
		return "", false
	}
	var listed []string
	for _, e := range entries {
		if e.Id != "" && scope[e.Id] && slices.Contains(candidates, e.Key) {
			listed = append(listed, e.Key)
		}
	}
	if len(listed) != 1 {
		return "", false
	}
	return listed[0], true
}

// hasDuplicateMember reports a JSON value in which some object states one
// member twice: decoding it into a map would silently keep one of them.
func hasDuplicateMember(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	type frame struct {
		object bool
		key    bool
		seen   map[string]bool
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		top := (*frame)(nil)
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if top != nil && top.object {
					top.key = true
				}
				stack = append(stack, &frame{object: true, key: true, seen: map[string]bool{}})
			case '[':
				if top != nil && top.object {
					top.key = true
				}
				stack = append(stack, &frame{})
			default:
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if top == nil || !top.object {
			continue
		}
		if top.key {
			name, _ := tok.(string)
			if top.seen[name] {
				return true
			}
			top.seen[name] = true
			top.key = false
			continue
		}
		top.key = true
	}
}

// scopedKeySlots answers the codec's property-ambiguity refusal of a sorts
// or filters array: each `property` slot whose spelling the codec finds
// ambiguous is replaced by the stored key of the one candidate the view's
// scope lists. ok is false — and the codec's refusal stands — for any other
// codec error, for input a map decode would not keep whole, and when no slot
// is settled.
func (a *v2StateApplier) scopedKeySlots(raw json.RawMessage, codecErr error) (json.RawMessage, bool) {
	if !codecPropertyAmbiguity(codecErr) || hasDuplicateMember(raw) {
		return nil, false
	}
	entries, err := a.propEntries()
	if err != nil {
		return nil, false
	}
	var decoded []any
	if err := decodeJSONUseNumber(raw, &decoded); err != nil {
		return nil, false
	}
	keys, scope := a.marshalOptions().Keys, a.viewScope()
	settled := false
	var walk func(nodes []any)
	walk = func(nodes []any) {
		for _, node := range nodes {
			m, ok := node.(map[string]any)
			if !ok {
				continue
			}
			if nested, ok := m["filters"].([]any); ok {
				walk(nested)
				continue
			}
			spelling, _ := m["property"].(string)
			if key, ok := scopedCodecCandidate(keys, spelling, entries, scope); ok {
				m["property"] = key
				settled = true
			}
		}
	}
	walk(decoded)
	if !settled {
		return nil, false
	}
	scoped, err := json.Marshal(decoded)
	if err != nil {
		return nil, false
	}
	return scoped, true
}

// canonicalizeDecodedKeySlots rewrites every `property` slot in a decoded
// sorts/filters/columns array to the document spelling, recursively through
// filter groups. Ambiguous terms are left alone and reported.
func (a *v2StateApplier) canonicalizeDecodedKeySlots(nodes []any, path string, issues *[]v2model.Issue) {
	for i, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if nested, ok := node["filters"].([]any); ok {
			a.canonicalizeDecodedKeySlots(nested, fmt.Sprintf("%s[%d].filters", path, i), issues)
			continue
		}
		key, ok := node["property"].(string)
		if !ok || key == "" {
			continue
		}
		canonical, ambiguous := a.canonicalViewKey(key)
		if len(ambiguous) > 0 {
			*issues = append(*issues, v2model.Issue{Path: fmt.Sprintf("%s[%d].property", path, i),
				Message: fmt.Sprintf("%q matches %s", key, strings.Join(ambiguous, " and ")),
				Hint:    ambiguityHint(ambiguous)})
			continue
		}
		node["property"] = canonical
	}
}

// applyViewSetField validates one non-null `set` field per its kind and
// writes it into the view JSON. Kind failures append issues; only transport
// errors return.
func (a *v2StateApplier) applyViewSetField(field, kind string, raw json.RawMessage, edited, view map[string]any, path string, issues *[]v2model.Issue, keyUses *[]viewKeyUse) error {
	badType := func(want string) {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: fmt.Sprintf("%s takes %s", field, want)})
	}
	switch kind {
	case "name", "id", "propertyKey":
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			badType("a string")
			return nil
		}
		max := maxV2NameLength
		if kind != "name" {
			max = maxV2KeyLength
		}
		if length := utf8.RuneCountInString(s); length > max {
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: fmt.Sprintf("%d characters — the cap is %d (the advertised maxLength)", length, max)})
			return nil
		}
		if kind == "propertyKey" && !(field == "cover_property" && s == viewCoverFromObject) {
			canonical, ambiguous := a.canonicalViewKey(s)
			if len(ambiguous) > 0 {
				*issues = append(*issues, v2model.Issue{Path: path,
					Message: fmt.Sprintf("%q matches %s", s, strings.Join(ambiguous, " and ")),
					Hint:    ambiguityHint(ambiguous)})
				return nil
			}
			s = canonical
			*keyUses = append(*keyUses, viewKeyUse{key: s, path: path})
		}
		view[field] = s
	case "bool":
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			badType("a boolean")
			return nil
		}
		view[field] = b
	case "int":
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil || n != float64(int(n)) || n < 0 || n > maxV2ViewPageSize {
			badType(fmt.Sprintf("an integer between 0 and %d", maxV2ViewPageSize))
			return nil
		}
		view[field] = n
	case "viewType", "cardSize", "listSize":
		allowed := map[string][]string{
			"viewType": anyblockjson.ViewTypeNames(),
			"cardSize": anyblockjson.ViewCardSizeNames(),
			"listSize": anyblockjson.ViewListSizeNames(),
		}[kind]
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			badType("one of: " + strings.Join(allowed, ", "))
			return nil
		}
		if !slices.Contains(allowed, s) {
			noun := map[string]string{"viewType": "a view type", "cardSize": "a card size", "listSize": "a list size"}[kind]
			*issues = append(*issues, enumIssue(path, s, noun, allowed, v2model.Issue{Path: path,
				Message: fmt.Sprintf("%s takes one of: %s", field, strings.Join(allowed, ", "))}))
			return nil
		}
		view[field] = s
	case "sorts":
		return a.applyViewSorts(raw, view, path, issues, keyUses)
	case "filters":
		return a.applyViewFilters(raw, view, path, issues, keyUses)
	case "filterString":
		return a.applyViewFilterString(raw, edited, view, path, issues)
	case "groups":
		// resolved once the merge is complete (settleViewGroups): the names
		// are options of the view's group_by, which this same set may change
	}
	return nil
}

// applyViewSorts validates a §6.2 sorts array (vocabulary through the
// format's own fragment codec) and replaces the view's sorts.
func (a *v2StateApplier) applyViewSorts(raw json.RawMessage, view map[string]any, path string, issues *[]v2model.Issue, keyUses *[]viewKeyUse) error {
	var probes []sortProbe
	if err := json.Unmarshal(raw, &probes); err != nil {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: "sorts takes an array of sort objects: " + err.Error()})
		return nil
	}
	if len(probes) > maxV2QuerySorts {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: fmt.Sprintf("%d sorts — the cap is %d (the advertised maxItems)", len(probes), maxV2QuerySorts)})
		return nil
	}
	// the advertised custom_order bound, enforced (M6: advertised = enforced)
	for i, probe := range probes {
		if len(probe.CustomOrder) > maxV2CustomOrderValues {
			*issues = append(*issues, v2model.Issue{
				Path:    fmt.Sprintf("%s[%d].custom_order", path, i),
				Message: fmt.Sprintf("%d entries — the cap is %d (the advertised maxItems)", len(probe.CustomOrder), maxV2CustomOrderValues)})
			return nil
		}
	}
	// the codec's own vocabulary validation (direction, emptyPlacement, the
	// missing-property rule) — resolution is READ-ONLY here; the actual
	// import happens on the block re-import
	if _, err := anyblockjson.UnmarshalSorts(raw, a.marshalOptions()); err != nil {
		// as for filters: a shared spelling is the view scope's to settle
		accepted := false
		if scoped, ok := a.scopedKeySlots(raw, err); ok {
			if _, scopedErr := anyblockjson.UnmarshalSorts(scoped, a.marshalOptions()); scopedErr == nil {
				raw, accepted = scoped, true
			}
		}
		if !accepted {
			appendCodecIssues(issues, err, path, "/sorts", memberDoc("sorts", raw))
			return nil
		}
	}
	var decoded []any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("re-decode sorts: %w", err)
	}
	a.canonicalizeDecodedKeySlots(decoded, path, issues)
	for i, node := range decoded {
		m, _ := node.(map[string]any)
		if key, _ := m["property"].(string); key != "" {
			*keyUses = append(*keyUses, viewKeyUse{key: key, path: fmt.Sprintf("%s[%d].property", path, i)})
		}
	}
	view["sorts"] = decoded
	return nil
}

// applyViewFilters validates a §6.2 structured filters array — the M3 shape
// gate first (a set PERSISTS its filter, so a malformed shape is not a bad
// query but a view that quietly filters nothing, for good), then the
// codec's vocabulary and date-semantics checks — and replaces the view's
// filters. A codec finding such as an ignored date preset rides the C11 warnings
// channel, exactly as on document import.
func (a *v2StateApplier) applyViewFilters(raw json.RawMessage, view map[string]any, path string, issues *[]v2model.Issue, keyUses *[]viewKeyUse) error {
	nodes, err := decodeFilterNodes(raw, "") // the applier canonicalizes after this, so these leaves are as sent
	if err != nil {
		appendCodecIssues(issues, err, path, "", nil)
		return nil
	}
	// the advertised top-level node bound, enforced (M6); nesting is the
	// documented C13 recursion exception, so only the top level is counted
	if len(nodes) > maxV2ViewFilterNodes {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: fmt.Sprintf("%d top-level filter nodes — the cap is %d (the advertised maxItems); group conditions under and/or nodes", len(nodes), maxV2ViewFilterNodes)})
		return nil
	}
	opts := a.marshalOptions()
	opts.OnWarning = func(iss anyblockjson.Issue) {
		if readWarningIsNoise(iss) {
			return
		}
		a.warnings = append(a.warnings, v2model.Issue{
			Path:    rebaseSlashPath(path, strings.TrimPrefix(iss.Path, "/filters")),
			Message: iss.Message,
		})
	}
	if _, err := anyblockjson.UnmarshalFilters(raw, opts); err != nil {
		// the codec settles a spelling several properties share by the
		// document's type, and a fragment has none: the view's own scope
		// settles it (canonicalViewKey), so a refusal stands only if the
		// form that scope resolves is refused too
		accepted := false
		if scoped, ok := a.scopedKeySlots(raw, err); ok {
			if _, scopedErr := anyblockjson.UnmarshalFilters(scoped, opts); scopedErr == nil {
				// the rest of the op reads the settled form, so the commit
				// lands on the property the scope chose
				raw, accepted = scoped, true
			}
		}
		if !accepted {
			appendCodecIssues(issues, err, path, "/filters", memberDoc("filters", raw))
			return nil
		}
	}
	var decoded []any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("re-decode filters: %w", err)
	}
	// a date leaf stores unix seconds whatever spelling the caller sent
	// (R6-1: a string survived to the store and the view matched nothing);
	// before canonicalization, so a refusal names the property as sent
	*issues = append(*issues, convertDateFilterValues(decoded, path, opFilterPath, a.viewFormatName())...)
	a.canonicalizeDecodedKeySlots(decoded, path, issues)
	collectDecodedKeys(decoded, path, keyUses)
	// §11 canonical form: empty/notEmpty/exists leaves carry no value —
	// stripping it here keeps the in-lock import from resolving (and possibly
	// creating) an option the view never uses, exactly mirroring what the
	// prewarm pass skips (resolver.go prewarmViewOptionValues)
	stripValuelessConditionValues(decoded)
	view["filters"] = decoded
	return nil
}

// stripValuelessConditionValues removes `value` from empty/notEmpty/exists
// leaves, recursively (§11 canonical form).
func stripValuelessConditionValues(nodes []any) {
	for _, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if nested, ok := node["filters"].([]any); ok {
			stripValuelessConditionValues(nested)
			continue
		}
		if presenceCondition(node["condition"]) {
			delete(node, "value")
		}
	}
}

// applyViewFilterString parses the compact filter string (SPEC §6.2.1) into
// the structured array and stores it as the view's filters — the same split
// POST /queries makes. The parser's reference set is the WHOLE dataview's keys
// (properties list plus every view's columns — the same membership the
// structured channel validates against, so the two forms accept the same
// keys) plus the space's, so an existing column is always addressable even
// when the queried type does not recommend it.
func (a *v2StateApplier) applyViewFilterString(raw json.RawMessage, edited, view map[string]any, path string, issues *[]v2model.Issue) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		*issues = append(*issues, v2model.Issue{Path: path, Message: "filter takes a string in the compact filter syntax"}.
			Hintf("%s serves the grammar", v2model.RefGetSchema("filters")))
		return nil
	}
	if length := utf8.RuneCountInString(s); length > maxV2FilterLength {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: fmt.Sprintf("%d characters — the cap is %d (the advertised maxLength)", length, maxV2FilterLength)})
		return nil
	}
	// accepted: every spelling the channel resolves; advertised: the served
	// ones, which the compact grammar can spell (bare keys), so a refusal
	// never lists createdDate beside created_date
	refKeys := appendMissing(a.s.knownPropertyKeys(a.spaceId, errKeys{}), "name")
	refKeys = appendMissing(refKeys, servedBundledSpellings(v2SystemQueryKeys, errKeys{})...)
	for key := range dataviewMembership(edited) {
		refKeys = appendMissing(refKeys, key)
	}
	if a.resolvers != nil && a.resolvers.dryRun {
		// a property the batch would create, as the real run will know it
		for _, entry := range a.resolvers.plannedEntries() {
			refKeys = appendMissing(refKeys, entry.Key)
		}
	}
	sort.Strings(refKeys)
	acceptKeys := appendMissing(append([]string(nil), refKeys...), a.s.knownPropertyKeys(a.spaceId, a.v)...)
	acceptKeys = appendMissing(acceptKeys, v2SystemQueryKeys...)
	sort.Strings(acceptKeys)
	parsed, err := parseSearchFilter(s, filterstring.Options{
		KnownKeys: acceptKeys,
		// the SAME spellings KnownKeys accepts: a served slug must reach the
		// parser's date conversion too, or `last_modified_date >= "2026-07-01"`
		// parses to a string and the stored view compares it against int64
		// (round-six review, the compact half of R6-1)
		ResolveFormat: a.viewFormatName(),
	}, refKeys)
	if err != nil {
		fsErr := filterStringError(a.spaceId, err)
		var v2Err *v2model.Error
		if errors.As(fsErr, &v2Err) {
			for i := range v2Err.Issues {
				v2Err.Issues[i].Path = path
			}
			*issues = append(*issues, v2Err.Issues...)
			return nil
		}
		*issues = append(*issues, v2model.Issue{Path: path, Message: err.Error()})
		return nil
	}
	var decoded []any
	if err := json.Unmarshal(parsed, &decoded); err != nil {
		return fmt.Errorf("decode parsed filter: %w", err)
	}
	// the parser accepts the SERVED spellings (its KnownKeys are those), and
	// the compact string is fold-strict only in what it accepts — what it
	// EMITS still has to be the document's spelling, like every other channel
	a.canonicalizeDecodedKeySlots(decoded, path, issues)
	view["filters"] = decoded
	return nil
}

// applyViewColumns validates and merges the per-column channel.
func (a *v2StateApplier) applyViewColumns(patches map[string]json.RawMessage, view map[string]any, opPath string, issues *[]v2model.Issue, keyUses *[]viewKeyUse) error {
	if len(patches) == 0 {
		return nil
	}
	if len(patches) > maxV2ViewColumns {
		return v2model.ValidationFailed("too many columns in one update_view",
			v2model.Issue{Path: opPath + ".columns",
				Message: fmt.Sprintf("%d column patches — the cap is %d (the advertised maxProperties)", len(patches), maxV2ViewColumns)})
	}
	columns, _ := view["columns"].([]any)
	indexOf := func(key string) int {
		for i, raw := range columns {
			if col, ok := raw.(map[string]any); ok {
				if prop, _ := col["property"].(string); prop == key {
					return i
				}
			}
		}
		return -1
	}
	for _, rawKey := range sortedKeys(patches) {
		path := opPath + ".columns." + rawKey
		raw := patches[rawKey]
		key, ambiguous := a.canonicalViewKey(rawKey)
		if len(ambiguous) > 0 {
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: fmt.Sprintf("%q matches %s", rawKey, strings.Join(ambiguous, " and ")),
				Hint:    ambiguityHint(ambiguous)})
			continue
		}
		ci := indexOf(key)
		if isJSONNull(raw) {
			// remove the column; removing an absent one is a no-op (the unset
			// precedent) — a stale column for a deleted property must stay
			// removable, so removal is NOT key-validated against the space
			if ci >= 0 {
				columns = append(columns[:ci], columns[ci+1:]...)
			}
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: "a column patch is an object ({hidden, width, align, aggregation}) or null to remove the column"})
			continue
		}
		var col map[string]any
		if ci >= 0 {
			col, _ = columns[ci].(map[string]any)
		} else {
			// a new column references its property — validated with the rest
			col = map[string]any{"property": key}
			*keyUses = append(*keyUses, viewKeyUse{key: key, path: path})
		}
		if col == nil {
			return fmt.Errorf("column %d is not an object", ci)
		}
		ok := true
		for _, field := range sortedKeys(fields) {
			if !a.applyColumnField(col, field, fields[field], path+"."+field, issues) {
				ok = false
			}
		}
		if !ok {
			continue
		}
		if ci >= 0 {
			columns[ci] = col
		} else {
			columns = append(columns, col)
		}
	}
	if columns == nil {
		// a view with no columns key that only saw removal no-ops: writing an
		// explicit null would make the re-import reject the block
		delete(view, "columns")
	} else {
		view["columns"] = columns
	}
	return nil
}

// applyColumnField validates one column-patch field and merges it (explicit
// null clears the field back to its default). Returns false when the field
// was rejected.
func (a *v2StateApplier) applyColumnField(col map[string]any, field string, raw json.RawMessage, path string, issues *[]v2model.Issue) bool {
	reject := func(msg string) bool {
		*issues = append(*issues, v2model.Issue{Path: path, Message: msg})
		return false
	}
	if !v2ColumnFields[field] {
		return reject(fmt.Sprintf("unknown column field %q — allowed: hidden, width, align, aggregation", field))
	}
	if isJSONNull(raw) {
		delete(col, field)
		return true
	}
	switch field {
	case "hidden":
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return reject("hidden takes a boolean")
		}
		col[field] = b
	case "width":
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil || n != float64(int(n)) || n < 0 || n > maxV2ColumnWidth {
			return reject(fmt.Sprintf("width takes an integer between 0 and %d (pixels; omit it to let the client pick per format)", maxV2ColumnWidth))
		}
		col[field] = n
	case "align", "aggregation":
		allowed, noun := anyblockjson.ColumnAlignNames(), "an alignment"
		if field == "aggregation" {
			allowed, noun = anyblockjson.ColumnAggregationNames(), "an aggregation"
		}
		refusal := v2model.Issue{Path: path, Message: field + " takes one of: " + strings.Join(allowed, ", ")}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return reject(refusal.Message)
		}
		if !slices.Contains(allowed, s) {
			*issues = append(*issues, enumIssue(path, s, noun, allowed, refusal))
			return false
		}
		col[field] = s
	}
	return true
}

// dataviewMembership collects the property keys a dataview block already
// knows: its properties list plus every view's columns.
func dataviewMembership(edited map[string]any) map[string]bool {
	known := map[string]bool{}
	props, _ := edited["properties"].([]any)
	for _, raw := range props {
		if p, ok := raw.(map[string]any); ok {
			if key, _ := p["property"].(string); key != "" {
				known[key] = true
			}
		}
	}
	allViews, _ := edited["views"].([]any)
	for _, rawView := range allViews {
		view, ok := rawView.(map[string]any)
		if !ok {
			continue
		}
		cols, _ := view["columns"].([]any)
		for _, raw := range cols {
			if col, ok := raw.(map[string]any); ok {
				if key, _ := col["property"].(string); key != "" {
					known[key] = true
				}
			}
		}
	}
	return known
}

// validateViewKeys checks every referenced property key against the
// dataview's pre-merge membership and the space (did-you-mean otherwise),
// and appends resolvable keys missing from the dataview's properties list so
// formats rehydrate on import. Deliberately NOT tightened to the queried
// type's recommended keys (the POST /queries R9 rule): generated views already
// carry columns outside that set (backlinks, lastModifiedBy, …), and an edit
// of an existing surface must not reject what the surface already shows
// (§8.17).
func (a *v2StateApplier) validateViewKeys(edited map[string]any, preKnown map[string]bool, keyUses []viewKeyUse, issues *[]v2model.Issue) {
	if len(keyUses) == 0 {
		return
	}
	props, _ := edited["properties"].([]any)
	entries, err := a.propEntries() // primed once per PATCH (§7.5a-2)
	if err != nil {
		*issues = append(*issues, v2model.Issue{Message: err.Error()})
		return
	}
	var known []string
	seen := map[string]bool{}
	for _, use := range keyUses {
		if seen[use.key] {
			continue
		}
		seen[use.key] = true
		if preKnown[use.key] {
			continue
		}
		if propertyKeyExistsIn(entries, use.key) {
			if !propertyKeyInstalledIn(entries, use.key) {
				// the key exists only through the bundled table — the same
				// removal gate every other write channel runs (§8.41). Before
				// this, only the slug≠key bundled class was refused (as an
				// accidental unknown-key), while `tag`, `status` and the other
				// 41 keys whose derived slug equals the key sailed straight
				// into columns, groupBy, filters and sorts of a property the
				// user had deleted.
				refused, err := a.refusesRemovedBundled(entries, use.key)
				if err != nil {
					*issues = append(*issues, v2model.Issue{Path: use.path, Message: err.Error()})
					continue
				}
				if refused {
					*issues = append(*issues, removedPropertyIssue(a.spaceId, use.key, use.key, use.path, a.v))
					continue
				}
				// a built-in the space never had: a view does not take a
				// column, filter or sort on a property that is not here. One
				// the dataview already carries stays (preKnown).
				if absentBuiltInProperty(entries, use.key) {
					if known == nil {
						known = knownPropertyKeysIn(entries, a.v)
					}
					*issues = append(*issues, propertyRefusalIssue(entries, a.spaceId, use.key, use.path, a.v))
					continue
				}
			}
			props = append(props, map[string]any{
				"property": use.key,
				"format":   anyblockjson.FormatName(a.propertyFormat(use.key)),
			})
			continue
		}
		// a live property addressed by its SERVED spelling. The applier's
		// document is pinned to the slug vocabulary (marshalOptions), so this
		// is the spelling the read served and the one a caller has; the entry
		// is live by construction, so the removal gate above does not apply.
		// Its format comes off the entry rather than propertyFormat, which
		// resolves stored keys and would record a select column as text.
		if entry, served := servedPropertyEntry(entries, use.key); served {
			props = append(props, map[string]any{
				"property": use.key,
				"format":   anyblockjson.FormatName(entry.Format),
			})
			continue
		}
		// a bundled DERIVED slug that no longer resolves may be the removed
		// relation's view spelling — say "removed", not "unknown key" with a
		// did-you-mean pointing somewhere else (§8.41-10)
		if stored, ok := bundle.RelationKeyByApiSlug(use.key); ok {
			refused, err := a.refusesRemovedBundled(entries, string(stored))
			if err == nil && refused {
				*issues = append(*issues, removedPropertyIssue(a.spaceId, string(stored), use.key, use.path, a.v))
				continue
			}
		}
		if strings.Contains(use.path, ".columns.") {
			// a column key is most likely a misspelling of one of this
			// dataview's own columns — offer those first, in the spelling a
			// column patch takes
			columns := sortedKeys(preKnown)
			if tip := valueTip(use.key, columns); tip != "" {
				*issues = append(*issues, v2model.Issue{Path: use.path,
					Message: fmt.Sprintf("%q is neither a column of this dataview nor a property of the space: %s", use.key, tip),
					Hint:    "this dataview's columns: " + joinCapped(columns)})
				continue
			}
		}
		if known == nil {
			known = knownPropertyKeysIn(entries, a.v)
		}
		*issues = append(*issues, propertyRefusalIssue(entries, a.spaceId, use.key, use.path, a.v))
	}
	edited["properties"] = props
}

// resolveDataviewBlock resolves the op's dataview target: an explicit block
// reference (which must be a dataview), or — omitted — the object's only
// dataview block.
func (a *v2StateApplier) resolveDataviewBlock(doc *v2EditDoc, ref, opPath string) (int, error) {
	if ref != "" {
		idx, err := a.resolveRef(doc, ref, opPath+".block")
		if err != nil {
			return -1, err
		}
		if typ := blockType(doc.blocks[idx]); typ != "dataview" {
			return -1, v2model.ValidationFailed(
				fmt.Sprintf("block %q is a %q block, not a dataview", ref, typ),
				v2model.Issue{Path: opPath + ".block", Message: "update_view addresses a dataview block"})
		}
		return idx, nil
	}
	var found []int
	for i, b := range doc.blocks {
		if blockType(b) == "dataview" {
			found = append(found, i)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return -1, v2model.ValidationFailed("this object has no dataview block",
			v2model.Issue{Path: opPath,
				Message: "views live in dataview blocks — types, sets and collections carry one",
			}.Hintf("%s to inspect its blocks", v2model.RefGetObject(a.spaceId, a.objectId).With("outline", "true")))
	default:
		ids := make([]string, len(found))
		for i, bi := range found {
			ids[i] = blockId(doc.blocks[bi])
		}
		return -1, v2model.AmbiguousInput(
			fmt.Sprintf("this object has %d dataview blocks — name one with the op's block field: %s", len(found), strings.Join(ids, ", ")),
			v2model.Issue{Path: opPath + ".block", Message: "block is required when the object has more than one dataview"})
	}
}

// viewIdList extracts view ids and the `id ("name")` listing every view
// error carries, so a repair needs no second read.
func viewIdList(views []any) (ids, listed []string) {
	ids = make([]string, len(views))
	listed = make([]string, len(views))
	for i, raw := range views {
		view, _ := raw.(map[string]any)
		id, _ := view["id"].(string)
		name, _ := view["name"].(string)
		ids[i] = id
		listed[i] = fmt.Sprintf("%s (%q)", id, name)
	}
	return ids, listed
}

// matchViewRef resolves a NON-EMPTY view reference by full id or unique
// suffix (resolveViewRef's rule on the read surface). path names the field
// the reference came from.
func matchViewRef(views []any, ref, path string) (int, error) {
	ids, listed := viewIdList(views)
	idx, matches := matchBlockRef(ids, ref)
	switch {
	case matches == 1:
		return idx, nil
	case matches > 1:
		return -1, v2model.AmbiguousInput(
			fmt.Sprintf("view reference %q matches more than one view — use the full view id", ref),
			v2model.Issue{Path: path, Message: "the reference is a suffix of several view ids"})
	default:
		// "views: viewAll1 (\"All\")" reads as though the name were an
		// address too. It is not — matchBlockRef resolves ids only, by full
		// value or unique suffix — so a caller who reads the name back out of
		// this list and sends it lands here a second time.
		return -1, v2model.NotFound(
			fmt.Sprintf("view %q not found — send a view id: %s", ref, strings.Join(listed, ", ")))
	}
}

// resolveViewIndex resolves the op's view target within one dataview's
// views: an explicit id (full or unique suffix), or — omitted — the
// dataview's only view.
func resolveViewIndex(views []any, ref, opPath string) (int, error) {
	if len(views) == 0 {
		return -1, v2model.NotFound("this dataview has no views")
	}
	if ref == "" {
		if len(views) == 1 {
			return 0, nil
		}
		_, listed := viewIdList(views)
		return -1, v2model.AmbiguousInput(
			fmt.Sprintf("this dataview has %d views — name one with the op's view field: %s", len(views), strings.Join(listed, ", ")),
			v2model.Issue{Path: opPath + ".view", Message: "view is required when the dataview has more than one view"})
	}
	return matchViewRef(views, ref, opPath+".view")
}

// resolveViewListTarget maps the after/before/position targeting vocabulary
// to an insertion index in the views list. Views are a flat ordered list —
// there is no `inside` — and the FIRST view is the client's default tab, so
// position "first" is the "make this the default" verb. Omitting all three
// appends (the move_block root-append precedent).
func (a *v2StateApplier) resolveViewListTarget(views []any, after, before, position, opPath string) (int, error) {
	var fields []string
	if after != "" {
		fields = append(fields, "after")
	}
	if before != "" {
		fields = append(fields, "before")
	}
	if position != "" {
		fields = append(fields, "position")
	}
	if len(fields) > 1 {
		return -1, v2model.AmbiguousInput("at most one of after, before, position is allowed",
			v2model.Issue{Path: opPath, Message: fmt.Sprintf("got %d targeting fields (%s)", len(fields), strings.Join(fields, ", "))})
	}
	switch {
	case after != "":
		idx, err := matchViewRef(views, after, opPath+".after")
		if err != nil {
			return -1, err
		}
		return idx + 1, nil
	case before != "":
		idx, err := matchViewRef(views, before, opPath+".before")
		if err != nil {
			return -1, err
		}
		return idx, nil
	case position == "first":
		return 0, nil
	case position == "last", position == "":
		return len(views), nil
	default:
		return -1, v2model.ValidationFailed("invalid position",
			positionIssue(opPath+".position", position,
				v2model.Issue{Path: opPath + ".position", Message: fmt.Sprintf("unknown position %q", position), Hint: "allowed: first, last"}))
	}
}

// collectNodeKeys walks a filter tree for leaf property keys.
// collectDecodedKeys is collectNodeKeys over the DECODED (and by then
// canonicalized) filter array — the keys the merge will actually write.
func collectDecodedKeys(nodes []any, path string, keyUses *[]viewKeyUse) {
	for i, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		nodePath := fmt.Sprintf("%s[%d]", path, i)
		if nested, ok := node["filters"].([]any); ok {
			collectDecodedKeys(nested, nodePath+".filters", keyUses)
			continue
		}
		if key, _ := node["property"].(string); key != "" {
			*keyUses = append(*keyUses, viewKeyUse{key: key, path: nodePath + ".property"})
		}
	}
}

func collectNodeKeys(nodes []searchFilterNode, path string, keyUses *[]viewKeyUse) {
	for i, node := range nodes {
		nodePath := fmt.Sprintf("%s[%d]", path, i)
		if node.isGroup() {
			collectNodeKeys(node.Filters, nodePath+".filters", keyUses)
			continue
		}
		if node.Property != "" {
			*keyUses = append(*keyUses, viewKeyUse{key: node.Property, path: nodePath + ".property"})
		}
	}
}

// appendCodecIssues rebases a codec/gate error's issues onto the op's field
// path and appends them. stripPrefix removes the codec's own root segment
// ("/filters", "/sorts") before rebasing.
func appendCodecIssues(issues *[]v2model.Issue, err error, base, stripPrefix string, doc validatedDoc) {
	var v2Err *v2model.Error
	if errors.As(err, &v2Err) {
		for _, iss := range v2Err.Issues {
			iss.Path = rebaseSlashPath(base, strings.TrimPrefix(iss.Path, stripPrefix))
			*issues = append(*issues, iss)
		}
		return
	}
	var ve *anyblockjson.ValidationError
	if errors.As(err, &ve) {
		for _, iss := range ve.Issues {
			// the did-you-mean reads the refused value back at the codec's
			// own path, so it runs before the rebase
			tipped := enumTipIssue(v2model.Issue{Path: iss.Path, Message: iss.Message}, doc)
			tipped.Path = rebaseSlashPath(base, strings.TrimPrefix(iss.Path, stripPrefix))
			*issues = append(*issues, tipped)
		}
		return
	}
	*issues = append(*issues, v2model.Issue{Path: base, Message: err.Error()})
}

// rebaseSlashPath maps a slash-addressed sub-path ("/0/condition") onto an
// op-style base ("ops[2].set.filters" → "ops[2].set.filters[0].condition").
// Numeric segments become indexes, the rest dots.
func rebaseSlashPath(base, path string) string {
	out := base
	for _, seg := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if seg == "" {
			continue
		}
		if isAllDigits(seg) {
			out += "[" + seg + "]"
		} else {
			out += "." + seg
		}
	}
	return out
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// deepCopyBlock deep-copies one view-doc block through JSON.
func deepCopyBlock(block map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(block)
	if err != nil {
		return nil, fmt.Errorf("copy block: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("copy block: %w", err)
	}
	return out, nil
}

// isJSONNull reports an explicit JSON null.
func isJSONNull(raw json.RawMessage) bool {
	return string(raw) == "null"
}

//
// ---- insert_view / move_view / delete_view (§8.18) ----
//

func (a *v2StateApplier) applyInsertView(op opInsertView, opPath string) error {
	if op.Name == "" {
		return v2model.ValidationFailed("a view needs a name",
			v2model.Issue{Path: opPath + ".name", Message: "name is required — a view is a named tab"}.Hintf("%s for the op's schema and example", v2model.RefGetOpSchema("insert_view")))
	}
	if length := utf8.RuneCountInString(op.Name); length > maxV2NameLength {
		return v2model.ValidationFailed("name is too long",
			v2model.Issue{Path: opPath + ".name",
				Message: fmt.Sprintf("%d characters — the cap is %d (the advertised maxLength)", length, maxV2NameLength)})
	}
	doc, err := a.doc()
	if err != nil {
		return err
	}
	idx, err := a.resolveDataviewBlock(doc, op.Block, opPath)
	if err != nil {
		return err
	}
	fullId := blockId(doc.blocks[idx])
	edited, err := deepCopyBlock(doc.blocks[idx])
	if err != nil {
		return err
	}
	delete(edited, "indent")
	defer a.bindViewDocSpellings(edited)()
	views, _ := edited["views"].([]any)
	insertAt, err := a.resolveViewListTarget(views, op.After, op.Before, op.Position, opPath)
	if err != nil {
		return err
	}

	var issues []v2model.Issue
	var keyUses []viewKeyUse
	preKnown := dataviewMembership(edited)

	var view map[string]any
	var copySourceId string
	if op.CopyFrom != "" {
		si, err := matchViewRef(views, op.CopyFrom, opPath+".copy_from")
		if err != nil {
			return err
		}
		src, ok := views[si].(map[string]any)
		if !ok {
			return fmt.Errorf("block %s: view %d is not an object", fullId, si)
		}
		copySourceId, _ = src["id"].(string)
		// duplicate everything but the identity: columns, sorts, filters,
		// type, groupBy, card options, even the per-view editor state — the
		// §6.2 form nests groups/objectOrders per view, so they re-key to the
		// new view id on import
		if view, err = deepCopyBlock(src); err != nil {
			return err
		}
		delete(view, "id")
	} else {
		// the bare default: a column per property the dataview lists, the
		// name and the object's own fields VISIBLE (the GO-5969 lesson — the
		// native CreateView default hides everything but name) and the app's
		// bookkeeping columns hidden (viewdefaults.go), ordered latest-first
		// like the native default sort. The columns channel below merges on
		// top. last_modified_date is bundled and rides NO keyUse: the
		// properties-list top-up would make the bare default self-modifying (a
		// second bare insert in the same batch would grow an extra column),
		// and the sort's format resolves from the store/bundle without a list
		// entry.
		view = map[string]any{
			"columns": a.bareViewColumns(edited),
			// the document vocabulary is slugs (§7.5a) — this literal is
			// written straight into the view JSON, so it is spelled the way
			// the export spells it
			"sorts": []any{map[string]any{"property": bundle.ApiSlug(bundle.RelationKeyLastModifiedDate.String()), "direction": "desc"}},
		}
	}
	view["name"] = op.Name
	groupByBefore, _ := view["group_by"].(string) // a copy's; "" for a bare insert

	// set/columns merge on top of the base — update_view's exact channels, so
	// create is "update_view aimed at a fresh view" (name rides the op's own
	// required field, so set.name is rejected — nameViaOp)
	if err := a.applyViewSet(op.Set, edited, view, opPath, true, &issues, &keyUses); err != nil {
		return err
	}
	if err := a.applyViewColumns(op.Columns, view, opPath, &issues, &keyUses); err != nil {
		return err
	}
	a.validateViewKeys(edited, preKnown, keyUses, &issues)
	if err := a.settleViewGroups(op.Set, view, groupByBefore, opPath, &issues); err != nil {
		return err
	}
	if len(issues) > 0 {
		return v2model.ValidationFailed("insert_view rejected", issues...)
	}

	newId := a.mintViewId(views)
	view["id"] = newId
	views = slices.Insert(views, insertAt, any(view))
	edited["views"] = views
	if err := a.commitDataviewBlock(edited, fullId, opPath, viewCommitPlan{
		authored: map[string]viewAuthored{newId: {
			restoreFrom: copySourceId, // "" for a bare insert — nothing live to restore
			sorts:       setNames(op.Set, "sorts") || copySourceId == "",
			filters:     setNames(op.Set, "filters") || setNames(op.Set, "filter") || copySourceId == "",
		}},
	}); err != nil {
		return err
	}
	a.createdViews[opPath] = newId
	return nil
}

func (a *v2StateApplier) applyMoveView(op opMoveView, opPath string) error {
	if op.View == "" {
		return v2model.ValidationFailed("view is required",
			v2model.Issue{Path: opPath + ".view", Message: "move_view moves one view — name it by id (full or unique suffix)"})
	}
	doc, err := a.doc()
	if err != nil {
		return err
	}
	idx, err := a.resolveDataviewBlock(doc, op.Block, opPath)
	if err != nil {
		return err
	}
	fullId := blockId(doc.blocks[idx])
	edited, err := deepCopyBlock(doc.blocks[idx])
	if err != nil {
		return err
	}
	delete(edited, "indent")
	views, _ := edited["views"].([]any)
	mi, err := matchViewRef(views, op.View, opPath+".view")
	if err != nil {
		return err
	}
	// a destination is required (unlike insert_view's append default and
	// move_block's end default): the end of the views list has no special
	// meaning while its FRONT is the default tab, so a target-less move_view
	// is far more likely a forgotten field than an intent — and it would
	// silently change which view a fresh client opens (§8.19)
	if op.After == "" && op.Before == "" && op.Position == "" {
		return v2model.ValidationFailed("move_view needs a destination",
			v2model.Issue{Path: opPath,
				Message: "give one of after, before, position",
				Hint:    `position "first" makes the view the default tab; "last" moves it to the end`})
	}
	target, err := a.resolveViewListTarget(views, op.After, op.Before, op.Position, opPath)
	if err != nil {
		return err
	}
	moved := views[mi]
	views = slices.Delete(views, mi, mi+1)
	if target > mi {
		target--
	}
	views = slices.Insert(views, target, moved)
	edited["views"] = views
	// move_view authors nothing inside any view — every view is restored from
	// the live proto; only the ORDER comes from the splice
	return a.commitDataviewBlock(edited, fullId, opPath, viewCommitPlan{})
}

func (a *v2StateApplier) applyDeleteView(op opDeleteView, opPath string) error {
	if op.View == "" {
		return v2model.ValidationFailed("view is required",
			v2model.Issue{Path: opPath + ".view", Message: "delete_view deletes one view — name it by id (full or unique suffix)"})
	}
	doc, err := a.doc()
	if err != nil {
		return err
	}
	idx, err := a.resolveDataviewBlock(doc, op.Block, opPath)
	if err != nil {
		return err
	}
	fullId := blockId(doc.blocks[idx])
	edited, err := deepCopyBlock(doc.blocks[idx])
	if err != nil {
		return err
	}
	delete(edited, "indent")
	views, _ := edited["views"].([]any)
	vi, err := matchViewRef(views, op.View, opPath+".view")
	if err != nil {
		return err
	}
	// the native DeleteView guard, as a clean C6 refusal: a dataview with
	// zero views is a corrupt surface (the editor would regenerate a default
	// on open, sync permitting — do not rely on it)
	if len(views) <= 1 {
		return v2model.ValidationFailed("cannot delete the last view",
			v2model.Issue{Path: opPath + ".view",
				Message: "a dataview needs at least one view",
				Hint:    "insert_view a replacement first, or update_view to fix this one in place"})
	}
	// per-view editor state (groups, objectOrders) nests inside the view in
	// the §6.2 form, so it vanishes with it — no orphaned group orders. A
	// client whose locally stored active view this was falls back to the
	// first view (activeView is local UI state, §6.2).
	views = slices.Delete(views, vi, vi+1)
	edited["views"] = views
	// delete_view authors nothing inside the surviving views — all restored
	// from the live proto; only the membership comes from the splice
	return a.commitDataviewBlock(edited, fullId, opPath, viewCommitPlan{})
}

// mintViewId mints a view id unused by the state, this PATCH, and the given
// views list.
func (a *v2StateApplier) mintViewId(views []any) string {
	ids, _ := viewIdList(views)
	existing := make(map[string]bool, len(ids))
	for _, id := range ids {
		existing[id] = true
	}
	for {
		id := a.mintBlockId()
		if !existing[id] {
			return id
		}
	}
}

// viewScope is the property scope of a view slot: the type the set queries,
// when it queries exactly one (resolvePropertyInputIn).
func (a *v2StateApplier) viewScope() map[string]bool {
	host := a.hostViewScope()
	if a.viewEdited == nil {
		return host
	}
	// the dataview a view op edits may name its own source (a Sprint view on
	// a Backlog page): that source's type decides, before the host's
	return a.s.newBlockKeys(a.spaceId, nil, host).dataviewScope(a.viewEdited)
}

// hostViewScope is the scope of a dataview that names no source of its own:
// the type the host object queries, or with no query source the type the
// object has at this op.
func (a *v2StateApplier) hostViewScope() map[string]bool {
	setOf := a.st.Details().GetStringList(bundle.RelationKeySetOf)
	if len(setOf) == 0 && a.resolvers != nil {
		return a.resolvers.scope
	}
	if len(setOf) != 1 {
		return nil
	}
	return a.s.typePropertyScope(a.spaceId, setOf[0])
}
