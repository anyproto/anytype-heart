package v2service

// list_read.go implements the queries/collections read path:
//
//	GET /v2/spaces/{space_id}/queries/{query_id}/objects?view=&fields=
//	GET /v2/spaces/{space_id}/queries/{query_id}/views
//	GET /v2/spaces/{space_id}/collections/{collection_id}/objects?view=&fields=
//	GET /v2/spaces/{space_id}/collections/{collection_id}/views
//
// One implementation branches on layout exactly as v1's GetObjectsInList
// does — but a query addressed through the collections route (or vice versa)
// is a 400 naming the other route. Execution is the direct store-query path
// (database.Query over the query's source / the collection's store slice) —
// explicitly NOT v1's shared-subId ObjectSearchSubscribe hack, whose
// constant subId is racy under concurrent requests. Stored-view execution
// substitutes the SPEC §6.2 dynamic placeholders server-side; any
// placeholder that cannot resolve degrades to a C6 warning, never a silent
// no-match (v1's silent-empty-result bug).

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/gogo/protobuf/types"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/api/pagination"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson/storeresolver"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// listKind names which route addressed the object.
type listKind int

const (
	listKindQuery listKind = iota
	listKindCollection
)

// storeSliceKey is the collection membership key in the object's store.
const storeSliceKey = "objects"

// filterTemplateHost and filterTemplateUser are the SPEC §6.2 dynamic
// placeholders with defined substitutions: the object hosting the view and
// the current user.
const (
	filterTemplateHost = "_filter_template_1_"
	filterTemplateUser = "_filter_template_2_"
)

// listTarget is one resolved query/collection read target.
type listTarget struct {
	read     apicore.ObjectRead
	dataview *model.BlockContentDataview // nil when the object has none
}

// GetQueryViews implements GET /v2/spaces/{space_id}/queries/{query_id}/views.
func (s *Service) GetQueryViews(ctx context.Context, spaceId, queryId string, offset, limit int) ([]json.RawMessage, int, bool, error) {
	return s.listViews(ctx, spaceId, queryId, listKindQuery, offset, limit)
}

// GetCollectionViews implements GET /v2/spaces/{space_id}/collections/{collection_id}/views.
func (s *Service) GetCollectionViews(ctx context.Context, spaceId, collectionId string, offset, limit int) ([]json.RawMessage, int, bool, error) {
	return s.listViews(ctx, spaceId, collectionId, listKindCollection, offset, limit)
}

// GetQueryObjects implements GET /v2/spaces/{space_id}/queries/{query_id}/objects.
func (s *Service) GetQueryObjects(ctx context.Context, spaceId, queryId, viewRef string, fields []string, offset, limit int) ([]v2model.ObjectRow, int, bool, []v2model.Issue, error) {
	return s.listObjects(ctx, spaceId, queryId, listKindQuery, viewRef, fields, offset, limit)
}

// GetCollectionObjects implements GET /v2/spaces/{space_id}/collections/{collection_id}/objects.
func (s *Service) GetCollectionObjects(ctx context.Context, spaceId, collectionId, viewRef string, fields []string, offset, limit int) ([]v2model.ObjectRow, int, bool, []v2model.Issue, error) {
	return s.listObjects(ctx, spaceId, collectionId, listKindCollection, viewRef, fields, offset, limit)
}

// readListTarget reads the addressed object live and enforces the layout ↔
// route contract: the queries route requires a query, the collections route a
// collection, and a wrong-layout target is a 400 naming the other route.
func (s *Service) readListTarget(ctx context.Context, spaceId, listId string, want listKind) (listTarget, error) {
	if err := s.ensureSpaceRead(ctx, spaceId); err != nil {
		return listTarget{}, err
	}
	read, err := s.readAddressed(ctx, spaceId, listId)
	if err != nil {
		return listTarget{}, err
	}

	layout := model.ObjectTypeLayout(-1)
	if read.Snapshot != nil && read.Snapshot.Details != nil {
		if v, ok := read.Snapshot.Details.Fields[bundle.RelationKeyResolvedLayout.String()]; ok {
			layout = model.ObjectTypeLayout(v.GetNumberValue())
		}
	}
	// the REST noun is Query, but the stored layout keeps its original
	// internal name (ObjectType_set) — only the surface was renamed
	isQuery := layout == model.ObjectType_set
	isCollection := layout == model.ObjectType_collection
	param := "query_id"
	if want == listKindCollection {
		param = "collection_id"
	}
	switch {
	case want == listKindQuery && isCollection:
		return listTarget{}, v2model.ValidationFailed(
			fmt.Sprintf("object %q is a collection, not a query", listId),
			v2model.Issue{Path: param, Message: "collections are read through their own operation"}.
				Hintf("use %s", v2model.RefGetCollectionObjects(spaceId, listId)))
	case want == listKindCollection && isQuery:
		return listTarget{}, v2model.ValidationFailed(
			fmt.Sprintf("object %q is a query, not a collection", listId),
			v2model.Issue{Path: param, Message: "queries are read through their own operation"}.
				Hintf("use %s", v2model.RefGetQueryObjects(spaceId, listId)))
	case !isQuery && !isCollection:
		return listTarget{}, v2model.ValidationFailed(
			fmt.Sprintf("object %q is neither a query nor a collection", listId),
			v2model.Issue{Path: param, Message: "only queries and collections list objects"}.
				Hintf("queries read via %s, collections via %s",
					v2model.NewRef(v2model.OpGetQueryObjects, "space_id", spaceId),
					v2model.NewRef(v2model.OpGetCollectionObjects, "space_id", spaceId)))
	}

	target := listTarget{read: read}
	// prefer the canonical "dataview" block id; fall back to the first
	// dataview-content block (legacy objects)
	var fallback *model.BlockContentDataview
	for _, block := range read.Snapshot.Blocks {
		dv := block.GetDataview()
		if dv == nil {
			continue
		}
		if block.Id == dataviewBlockId {
			target.dataview = dv
			break
		}
		if fallback == nil {
			fallback = dv
		}
	}
	if target.dataview == nil {
		target.dataview = fallback
	}
	return target, nil
}

// listViews returns the object's views as raw §6.2 view objects — the same
// shape the AnyBlock document carries them in (C2: one vocabulary), with
// option names resolved and object refs full.
func (s *Service) listViews(ctx context.Context, spaceId, listId string, want listKind, offset, limit int) ([]json.RawMessage, int, bool, error) {
	target, err := s.readListTarget(ctx, spaceId, listId, want)
	if err != nil {
		return nil, 0, false, err
	}
	if target.dataview == nil {
		page, hasMore := pagination.Paginate([]json.RawMessage{}, offset, limit)
		return page, 0, hasMore, nil
	}

	// Render through the format's own §6.2 serialization. View IDs use
	// document-local labels by default; object references remain full.
	dvBlock := &model.Block{
		Id:      dataviewBlockId,
		Content: &model.BlockContentOfDataview{Dataview: target.dataview},
	}
	fragOpts := apiRefSpelling(storeresolver.New(s.store.SpaceIndex(spaceId)).Options())
	if !nameKeysRequested(ctx) {
		fragOpts.Keys = s.apiKeys(spaceId, fragOpts.Keys)
	}
	raw, err := anyblockjson.MarshalBlockSubtree([]*model.Block{dvBlock}, fragOpts)
	if err != nil {
		return nil, 0, false, fmt.Errorf("marshal dataview of %s: %w", listId, err)
	}
	// a fragment is an ENVELOPE now, not a bare blocks array: it carries the
	// §9a typed legends beside its blocks. This surface serves views only —
	// each view's option values are already the names the legend would map,
	// so the legends are read past rather than forwarded.
	var fragment struct {
		Blocks []struct {
			Views []json.RawMessage `json:"views"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &fragment); err != nil {
		return nil, 0, false, fmt.Errorf("decode dataview of %s: %w", listId, err)
	}
	var views []json.RawMessage
	if len(fragment.Blocks) > 0 {
		views = fragment.Blocks[0].Views
	}
	// a select board's column order in the names update_view takes back
	// (the document form spells option ids); before the relabel below,
	// which rewrites the full view ids nameViewGroups matches on
	if views, err = s.nameViewGroups(spaceId, target.dataview, views); err != nil {
		return nil, 0, false, fmt.Errorf("name view groups of %s: %w", listId, err)
	}
	if !fullIdsRequested(ctx) {
		// Fragments preserve full IDs. Ask AnyBlock for the entire object's
		// label plan so collisions outside this dataview are respected too.
		labelOpts := fragOpts
		labelOpts.CompactBlockLabels = true
		labels, err := anyblockjson.WidgetViewIDs(target.read.SbType, target.read.Snapshot, labelOpts)
		if err != nil {
			return nil, 0, false, fmt.Errorf("resolve view labels of %s: %w", listId, err)
		}
		for i, view := range views {
			if len(labels) == 0 {
				break
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(view, &fields); err != nil {
				return nil, 0, false, fmt.Errorf("decode view of %s: %w", listId, err)
			}
			var id string
			if _, ok := fields["id"]; !ok {
				continue
			}
			if err := json.Unmarshal(fields["id"], &id); err != nil {
				return nil, 0, false, fmt.Errorf("decode view id of %s: %w", listId, err)
			}
			if label, ok := labels[id]; ok && label != id {
				fields["id"], _ = json.Marshal(label)
				views[i], err = json.Marshal(fields)
				if err != nil {
					return nil, 0, false, fmt.Errorf("encode view of %s: %w", listId, err)
				}
			}
		}
	}
	total := len(views)
	page, hasMore := pagination.Paginate(views, offset, limit)
	return page, total, hasMore, nil
}

// listObjects executes the query / collection membership through the stored
// view selectView picks: the requested one, a query's first view, or none.
func (s *Service) listObjects(ctx context.Context, spaceId, listId string, want listKind, viewRef string, fields []string, offset, limit int) ([]v2model.ObjectRow, int, bool, []v2model.Issue, error) {
	target, err := s.readListTarget(ctx, spaceId, listId, want)
	if err != nil {
		return nil, 0, false, nil, err
	}
	if err := s.validateListFields(spaceId, fields, errKeysFor(ctx)); err != nil {
		return nil, 0, false, nil, err
	}

	var (
		filters  []database.FilterRequest
		sorts    []database.SortRequest
		warnings []v2model.Issue
	)
	view, viewIssues, err := s.selectView(target.dataview, want, viewRef, listId)
	if err != nil {
		return nil, 0, false, nil, err
	}
	warnings = append(warnings, viewIssues...)
	if view != nil {
		viewFilters, viewWarnings := s.substitutePlaceholders(spaceId, listId, view.Filters)
		warnings = append(warnings, viewWarnings...)
		filters = append(filters, database.FiltersFromProto(viewFilters)...)
		sorts = database.SortsFromProto(view.Sorts)
	}

	var members []string // collection membership, in store-slice order
	switch want {
	case listKindQuery:
		sourceFilters, err := s.querySourceFilters(spaceId, listId, target.read)
		if err != nil {
			return nil, 0, false, nil, err
		}
		filters = append(filters, sourceFilters...)
	case listKindCollection:
		members = storeSlice(target.read.Snapshot)
		if len(members) == 0 {
			return []v2model.ObjectRow{}, 0, false, warnings, nil
		}
		filters = append(filters, database.FilterRequest{
			RelationKey: bundle.RelationKeyId,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.StringList(members),
		})
	}

	index := s.store.SpaceIndex(spaceId)
	var (
		records []database.Record
		total   int
	)
	defaultedView := view
	if viewRef != "" {
		defaultedView = nil // the caller chose this view; it is not a surprise
	}
	if want == listKindCollection && len(sorts) == 0 {
		// no stored sort: a collection reads in its curated store-slice
		// order, so the matching members are fetched in full and reordered
		all, err := index.Query(database.Query{Filters: filters})
		if err != nil {
			return nil, 0, false, nil, fmt.Errorf("query collection %s: %w", listId, err)
		}
		orderByMembership(all, members)
		total = len(all)
		records = pageRecords(all, offset, limit)
	} else {
		if len(sorts) == 0 {
			sorts = []database.SortRequest{{
				RelationKey: bundle.RelationKeyLastModifiedDate,
				Type:        model.BlockContentDataviewSort_Desc,
				IncludeTime: true,
			}}
		}
		records, total, err = index.QueryAndCount(database.Query{
			Filters: filters,
			// a stored view cannot tell an omitted date precision from
			// false: keep the one the store implies, as the app does
			Sorts:  database.WithIdTieBreak(database.ImplyIncludeTime(index, sorts)),
			Offset: offset,
			Limit:  limit,
		})
		if err != nil {
			return nil, 0, false, nil, fmt.Errorf("query list %s: %w", listId, err)
		}
	}

	builder, err := s.newObjectRowBuilder(spaceId, fields)
	if err != nil {
		return nil, 0, false, nil, err
	}
	rows := make([]v2model.ObjectRow, 0, len(records))
	for _, record := range records {
		rows = append(rows, builder.row(record))
	}
	// Checked here, not before the query, and only for a view the caller did
	// not choose: the harm is an empty page nobody asked for. A view that
	// returns rows is doing its job whatever its filters name, and warning
	// then would fire on every ordinary read whose filter keys the live set
	// happens not to list.
	if total == 0 && defaultedView != nil {
		warnings = append(warnings, s.danglingFilterWarnings(ctx, spaceId, defaultedView, len(target.dataview.Views) > 1)...)
	}
	return rows, total, offset+len(records) < total, warnings, nil
}

// validateListFields runs the search surface's rule-1 key check over the
// ?fields= query param: a typoed key must 400 with did-you-mean exactly like
// POST search's /fields/i does — a 200 whose rows silently carry no
// properties is indistinguishable from "no object has a value". The
// reference set is the space's property keys plus the system allowlist (a
// query/collection read has no top-level type to narrow by).
func (s *Service) validateListFields(spaceId string, fields []string, v errKeys) error {
	if len(fields) == 0 {
		return nil
	}
	// stored keys and served spellings both accepted (the row builder
	// canonicalizes for the read — review cause 3); candidate lists speak
	// the served spelling only
	kc, err := s.newKeyCanon(spaceId)
	if err != nil {
		return err
	}
	stored := make([]string, 0, len(kc.entries))
	for _, entry := range kc.entries {
		stored = append(stored, entry.Key)
	}
	acceptKeys := appendMissing(kc.withServedSpellings(sortedDistinct(stored)), "id", "name", "type")
	acceptKeys = appendMissing(acceptKeys, kc.withServedSpellings(v2SystemQueryKeys)...)
	// accepted, never listed (v2BundledQueryKeys)
	acceptKeys = appendMissing(acceptKeys, kc.withServedSpellings(v2BundledQueryKeys)...)
	refKeys := appendMissing(kc.referenceSpellings(sortedDistinct(stored), v), "id", "name", "type")
	refKeys = appendMissing(refKeys, servedBundledSpellings(v2SystemQueryKeys, v)...)
	// the file aliases are valid ?fields= keys when active (per space — a
	// real property claiming the spelling wins instead)
	for alias := range kc.aliases {
		acceptKeys = appendMissing(acceptKeys, alias)
		refKeys = appendMissing(refKeys, alias)
	}
	sort.Strings(refKeys)
	allowed := map[string]bool{}
	for _, key := range acceptKeys {
		allowed[key] = true
	}
	listHint := v2model.Hintf("list keys with %s", v2model.RefListProperties(spaceId))
	var issues []v2model.Issue
	for _, field := range fields {
		if canonical, ambiguous := kc.canon(field); len(ambiguous) > 0 {
			issues = append(issues, ambiguousInputIssue(v.propertyWord(), field, "fields", ambiguous))
		} else if !allowed[field] && !allowed[canonical] {
			issues = append(issues, unknownPropertyIssue(field, "fields", refKeys, listHint, v))
		}
	}
	if len(issues) > 0 {
		return v2model.ValidationFailed(fmt.Sprintf("unknown %s", v.propertiesWord()), issues...)
	}
	return nil
}

// selectView decides which stored view, if any, shapes the read. An explicit
// viewRef always wins, for both kinds. Without one the two kinds deliberately
// differ, and the asymmetry is a product decision, not an accident:
//
//   - a QUERY is its views: its source names a population and the view is
//     what turns that into the rows a user sees. So an omitted view means
//     "the view this query has" — position 0, which is the client's default
//     tab — never "no view". Before this, the benchmark's Autumn-harvest
//     query returned all five plants with a confident total and no signal.
//     With several views the choice is stated in an informational issue that
//     names the applied view and the others, so a caller can re-request; a
//     refusal would break every caller who never passes view.
//   - a COLLECTION is its membership: a caller asking for a collection's
//     objects means the set, not one filtered tab. So no view applies by
//     default, even when the collection has exactly one, and a filtering
//     view is only noted so the caller knows it exists.
//
// The issues carry the full stored view ids: resolveViewRef accepts an exact
// id, so they always round-trip, whichever id form the views listing served.
func (s *Service) selectView(dv *model.BlockContentDataview, want listKind, viewRef, listId string) (*model.BlockContentDataviewView, []v2model.Issue, error) {
	if viewRef != "" {
		view, err := resolveViewRef(dv, viewRef, listId)
		if err != nil {
			return nil, nil, err
		}
		return view, nil, nil
	}
	if dv == nil || len(dv.Views) == 0 {
		return nil, nil, nil
	}
	switch want {
	case listKindQuery:
		chosen := dv.Views[0]
		if len(dv.Views) == 1 {
			return chosen, nil, nil
		}
		others := make([]string, 0, len(dv.Views)-1)
		for _, other := range dv.Views[1:] {
			others = append(others, describeView(other))
		}
		return chosen, []v2model.Issue{v2model.Issue{
			Path: "view",
			Message: fmt.Sprintf("query %q has %d views and none was requested, so its first view %s was applied; the others are %s",
				listId, len(dv.Views), describeView(chosen), strings.Join(others, ", ")),
		}.Hintf("pass %s to read through another view", v2model.Resend("view", "<view_id>"))}, nil
	case listKindCollection:
		var filtering []string
		for _, view := range dv.Views {
			if len(view.Filters) > 0 {
				filtering = append(filtering, describeView(view))
			}
		}
		if len(filtering) == 0 {
			return nil, nil, nil
		}
		noun := "view"
		if len(filtering) > 1 {
			noun = "views"
		}
		return nil, []v2model.Issue{v2model.Issue{
			Path:    "view",
			Message: fmt.Sprintf("the filtering %s %s did not apply; a collection reads the members it holds, not a view's selection", noun, strings.Join(filtering, ", ")),
		}.Hintf("pass %s to read through a view", v2model.Resend("view", "<view_id>"))}, nil
	}
	return nil, nil, nil
}

// describeView renders one stored view as `"Name" (id)` for an issue; a view
// without a name is its id alone.
func describeView(view *model.BlockContentDataviewView) string {
	if view.Name == "" {
		return view.Id
	}
	return fmt.Sprintf("%q (%s)", view.Name, view.Id)
}

// resolveViewRef picks a stored view by exact id or unique suffix (the C4
// leniency block refs get).
func resolveViewRef(dv *model.BlockContentDataview, viewRef, listId string) (*model.BlockContentDataviewView, error) {
	if dv == nil || len(dv.Views) == 0 {
		return nil, v2model.NotFound(fmt.Sprintf("view %q not found — object %q has no views", viewRef, listId))
	}
	ids := make([]string, len(dv.Views))
	for i, view := range dv.Views {
		ids[i] = view.Id
	}
	idx, matches := matchBlockRef(ids, viewRef)
	switch {
	case matches == 1:
		return dv.Views[idx], nil
	case matches > 1:
		return nil, v2model.AmbiguousInput(
			fmt.Sprintf("view reference %q matches more than one view — use the full view id", viewRef),
			v2model.Issue{Path: "view", Message: "the reference is a suffix of several view ids"})
	default:
		return nil, v2model.NotFound(
			fmt.Sprintf("view %q not found in object %q — view ids: %s", viewRef, listId, strings.Join(ids, ", ")))
	}
}

// querySourceFilters resolves the query's source (setOf — the stored
// property keeps its internal name) into store filters: object-type sources
// become `type In […]`, relation sources become `key NotEmpty`, OR-combined —
// the dataview resolution order, without v1's silent degradation to an
// unscoped query.
func (s *Service) querySourceFilters(spaceId, queryId string, read apicore.ObjectRead) ([]database.FilterRequest, error) {
	var sources []string
	if read.Snapshot != nil && read.Snapshot.Details != nil {
		if v, ok := read.Snapshot.Details.Fields[bundle.RelationKeySetOf.String()]; ok {
			for _, entry := range v.GetListValue().GetValues() {
				if id := entry.GetStringValue(); id != "" {
					sources = append(sources, id)
				}
			}
		}
	}
	if len(sources) == 0 {
		return nil, v2model.ValidationFailed(
			fmt.Sprintf("query %q matches nothing — its source (setOf) is empty", queryId))
	}

	index := s.store.SpaceIndex(spaceId)
	var typeIds []string
	var relationKeys []string
	for _, entry := range sources {
		if uk, err := domain.UnmarshalUniqueKey(entry); err == nil {
			switch uk.SmartblockType() {
			case coresb.SmartBlockTypeObjectType:
				if details, err := index.GetObjectByUniqueKey(uk); err == nil {
					typeIds = append(typeIds, details.GetString(bundle.RelationKeyId))
					continue
				}
			case coresb.SmartBlockTypeRelation:
				relationKeys = append(relationKeys, uk.InternalKey())
				continue
			}
		}
		if _, err := index.GetObjectType(entry); err == nil {
			typeIds = append(typeIds, entry)
			continue
		}
		if relation, err := index.GetRelationById(entry); err == nil {
			relationKeys = append(relationKeys, relation.Key)
			continue
		}
		// the entry is an internal id (an ot-… unique key, a relation id) of
		// a type or property that is gone: describe it, never quote it
		return nil, v2model.ValidationFailed(
			fmt.Sprintf("query %q reads from a type or property that no longer exists, so it has no rows to list", queryId))
	}

	var alternatives []database.FilterRequest
	if len(typeIds) > 0 {
		alternatives = append(alternatives, database.FilterRequest{
			RelationKey: bundle.RelationKeyType,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.StringList(typeIds),
		})
	}
	for _, key := range relationKeys {
		// Exists, not NotEmpty: a property source matches every object that
		// CARRIES the property, whatever its value — the format states it
		// ("presence, not a non-empty value, so an object holding it empty
		// belongs to the set", §6.2), and the subscription service, which is
		// what v1 and the desktop client both run, says the same in code.
		// NotEmpty here also starves a view whose own filter is
		// `Property → is empty`: the source has already excluded every row
		// such a view could show. That is GO-7404, re-derived here five
		// weeks after it was fixed there.
		alternatives = append(alternatives, database.FilterRequest{
			RelationKey: domain.RelationKey(key),
			Condition:   model.BlockContentDataviewFilter_Exists,
		})
	}
	if len(alternatives) == 1 {
		return alternatives, nil
	}
	return []database.FilterRequest{{
		Operator:      model.BlockContentDataviewFilter_Or,
		NestedFilters: alternatives,
	}}, nil
}

// storeSlice reads the collection membership ids from the snapshot's store.
func storeSlice(snapshot *model.SmartBlockSnapshotBase) []string {
	if snapshot == nil || snapshot.Collections == nil {
		return nil
	}
	v, ok := snapshot.Collections.Fields[storeSliceKey]
	if !ok {
		return nil
	}
	var out []string
	for _, entry := range v.GetListValue().GetValues() {
		if id := entry.GetStringValue(); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// orderByMembership reorders records to the collection's store-slice order.
// The input is the collection's WHOLE matching membership (the honest total
// requires materializing it), not one page, so the sort is O(n log n) with
// exactly one details read per record — the store returns essentially a
// random permutation of the curated order, which made a comparison-time
// details-reading insertion sort O(n²) on every unpaginated read.
func orderByMembership(records []database.Record, members []string) {
	position := make(map[string]int, len(members))
	for i, id := range members {
		position[id] = i
	}
	keys := make([]int, len(records))
	for i, record := range records {
		keys[i] = position[record.Details.GetString(bundle.RelationKeyId)]
	}
	sort.Sort(&byPrecomputedKey{records: records, keys: keys})
}

// byPrecomputedKey sorts records by a parallel precomputed key slice.
type byPrecomputedKey struct {
	records []database.Record
	keys    []int
}

func (b *byPrecomputedKey) Len() int           { return len(b.records) }
func (b *byPrecomputedKey) Less(i, j int) bool { return b.keys[i] < b.keys[j] }
func (b *byPrecomputedKey) Swap(i, j int) {
	b.records[i], b.records[j] = b.records[j], b.records[i]
	b.keys[i], b.keys[j] = b.keys[j], b.keys[i]
}

// danglingFilterWarnings reports the view filters keyed on a property the
// space cannot serve. The page is empty and a stored view now applies by
// default, so without this the caller sees no rows and no reason. The warning
// names the unavailable properties and says nothing about what the filters do.
//
// A key is available when a live relation row holds it, or when it is a
// bundled property the store supplies without a row (done, isFavorite, dueDate
// and the system keys); a bundled key is unavailable only when this space
// explicitly removed it, the same verdict the write channels use. A nested path
// such as `type.uniqueKey` is judged by its first component. The label of each
// key is the one the views read emits for it, in the request's vocabulary. The
// store is consulted only when a view actually carries filters.
func (s *Service) danglingFilterWarnings(ctx context.Context, spaceId string, view *model.BlockContentDataviewView, otherViews bool) []v2model.Issue {
	if len(view.Filters) == 0 {
		return nil
	}
	keys := map[string]bool{}
	var walk func(nodes []*model.BlockContentDataviewFilter)
	walk = func(nodes []*model.BlockContentDataviewFilter) {
		for _, node := range nodes {
			if node == nil {
				continue
			}
			if node.RelationKey != "" {
				keys[strings.SplitN(node.RelationKey, ".", 2)[0]] = true
			}
			walk(node.NestedFilters)
		}
	}
	walk(view.Filters)
	if len(keys) == 0 {
		return nil
	}
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return nil // a store hiccup must not fail the read; the rows still stand
	}
	removedSet, err := s.bundledRemovalSet(spaceId)
	if err != nil {
		return nil
	}
	var unavailable []string
	for key := range keys {
		if propertyKeyInstalledIn(entries, key) {
			continue
		}
		if bundle.HasRelation(domain.RelationKey(key)) {
			removed, err := s.bundledPropertyRemoved(ctx, spaceId, entries, removedSet, key)
			if err != nil || !removed {
				continue
			}
		}
		unavailable = append(unavailable, key)
	}
	if len(unavailable) == 0 {
		return nil
	}
	vocab := storeresolver.New(s.store.SpaceIndex(spaceId)).Options().Keys
	if !nameKeysRequested(ctx) {
		vocab = s.apiKeys(spaceId, vocab)
	}
	labels := make([]string, 0, len(unavailable))
	for _, key := range unavailable {
		labels = append(labels, strconv.Quote(vocab.PropertySlug(key)))
	}
	sort.Strings(labels)
	issue := v2model.Issue{
		Path: "view",
		Message: fmt.Sprintf("view %s returned no rows. Its filters reference unavailable properties (%s)",
			describeView(view), strings.Join(labels, ", ")),
	}
	if otherViews {
		return []v2model.Issue{issue.Hintf("edit the view's filters, or pass %s to read through another view", v2model.Resend("view", "<view_id>"))}
	}
	return []v2model.Issue{issue.Hintf("the properties were probably deleted; edit the view's filters")}
}

// substitutePlaceholders resolves the SPEC §6.2 dynamic placeholders in a
// stored view's filters before execution: `_filter_template_2_` → the
// caller's participant id, `_filter_template_1_` → the hosting object id. It
// substitutes into every string-valued leaf, whatever the property's format
// (direct search compares the token as a literal instead).
// Any other placeholder — or the user placeholder when no account identity
// is wired — drops its leaf and degrades to a C6 warning, never a silent
// comparison against the literal token (v1's silent-empty-result bug). The
// snapshot is a per-read copy, so substitution never touches live state.
func (s *Service) substitutePlaceholders(spaceId, hostId string, filters []*model.BlockContentDataviewFilter) ([]*model.BlockContentDataviewFilter, []v2model.Issue) {
	var warnings []v2model.Issue
	substitute := func(value string) (string, bool) {
		switch value {
		case filterTemplateHost:
			return hostId, true
		case filterTemplateUser:
			if s.accountId == "" {
				warnings = append(warnings, v2model.Issue{
					Path:    "view",
					Message: fmt.Sprintf("the current-user placeholder %q could not be resolved — the filter carrying it was ignored", value),
				})
				return "", false
			}
			return domain.NewParticipantId(spaceId, s.accountId), true
		default:
			if strings.HasPrefix(value, "_filter_template_") {
				warnings = append(warnings, v2model.Issue{
					Path:    "view",
					Message: fmt.Sprintf("%q is an unresolvable placeholder — the filter carrying it was ignored", value),
				})
				return "", false
			}
			return value, true
		}
	}

	var walk func(nodes []*model.BlockContentDataviewFilter) []*model.BlockContentDataviewFilter
	walk = func(nodes []*model.BlockContentDataviewFilter) []*model.BlockContentDataviewFilter {
		out := make([]*model.BlockContentDataviewFilter, 0, len(nodes))
		for _, node := range nodes {
			if node == nil {
				continue
			}
			if len(node.NestedFilters) > 0 {
				node.NestedFilters = walk(node.NestedFilters)
				if len(node.NestedFilters) == 0 {
					continue // a group whose children all dropped is a no-op
				}
				out = append(out, node)
				continue
			}
			if node.Value == nil {
				out = append(out, node)
				continue
			}
			keep := true
			switch kind := node.Value.GetKind().(type) {
			case *types.Value_StringValue:
				resolved, ok := substitute(kind.StringValue)
				if !ok {
					keep = false
					break
				}
				node.Value = &types.Value{Kind: &types.Value_StringValue{StringValue: resolved}}
			case *types.Value_ListValue:
				for i, entry := range kind.ListValue.Values {
					value := entry.GetStringValue()
					if value == "" {
						continue
					}
					resolved, ok := substitute(value)
					if !ok {
						keep = false
						break
					}
					kind.ListValue.Values[i] = &types.Value{Kind: &types.Value_StringValue{StringValue: resolved}}
				}
			}
			if keep {
				out = append(out, node)
			}
		}
		return out
	}
	return walk(filters), warnings
}
