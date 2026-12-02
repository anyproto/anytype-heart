package v2service

// searchtypes.go serves, beside a text search's objects, the types whose
// name or plural name the query matches (eval trap T11: a space with a
// Grocery Item type whose objects are named Milk and Bread answered
// "grocery" with nothing). They lead the result as rows marked kind type,
// and the result is one list: type rows, then object rows, paged together.

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// typeRowKind is the Kind of a search row that is a type, not an object.
const typeRowKind = v2model.RowKindType

// servesTypeRows reports whether a search serves, beside its objects, the
// types whose name or plural name matches its text query. Only a text query
// does (a blank one is none), and only when it narrows by neither `type`
// nor property filters: a type carries none of the properties a filter
// tests, and a narrowed search asks for objects. Sorts and fields narrow
// nothing, so they keep the type rows, which carry no properties and lead
// whatever order the objects take.
func servesTypeRows(req v2model.SearchRequest) bool {
	return strings.TrimSpace(req.Query) != "" && req.Type == "" && req.Filter == "" && len(req.Filters) == 0
}

// typeRowsPage cuts one page out of the list a search serves: all its type
// rows first, then its object rows. Type rows count toward total, offset
// and limit like any row. A page takes the type rows its window covers, and
// the object query fills the rest: objectOffset skips the objects earlier
// pages served, and objectLimit is what the page has left for objects (0
// when the type rows fill it). Without type rows they are the request's own
// offset and limit. No sum is formed, so no offset can overflow it.
func typeRowsPage(typeRows []v2model.ObjectRow, offset, limit int) (page []v2model.ObjectRow, objectOffset, objectLimit int) {
	n := len(typeRows)
	if n == 0 {
		return nil, offset, limit
	}
	start := min(offset, n)
	page = typeRows[start : start+min(limit, n-start)]
	return page, offset - start, limit - len(page)
}

// saturatingAdd adds two non-negative ints, capped at MaxInt.
func saturatingAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// visibleTypeFilters scope a read to the types a space shows: live
// (installed, bundled ones included; uninstalled, archived and deleted types
// are not) and not hidden, the set list_types serves.
func visibleTypeFilters() []database.FilterRequest {
	return append(liveTypeFilters(), database.FilterRequest{
		RelationKey: bundle.RelationKeyIsHidden,
		Condition:   model.BlockContentDataviewFilter_NotEqual,
		Value:       domain.Bool(true),
	})
}

// isNameField reports whether a full-text doc of an object is its name or
// plural name.
func isNameField(key string) bool {
	return key == bundle.RelationKeyName.String() || key == bundle.RelationKeyPluralName.String()
}

// matchingTypeRows lists the visible types whose name or plural name
// matches query, in the searched spaces, as type rows, most relevant first.
// Its work follows the hits, not the number of types:
//
//  1. One full-text query over the index's name and plural-name docs
//     (ObjectStore.FulltextNameHits): the match object names get, every hit
//     counted (a description or block never competes), behind the store's
//     near-zero score gate.
//  2. The hit objects are read, and those that are visible types of the
//     searched spaces kept. With no name hit at all, the store's own
//     fallback applies instead: a case-insensitive substring of the name or
//     plural name, as one store query over type objects.
//  3. The served key of each found type, the spelling list_types serves and
//     the type channels resolve, is decided against the live types that
//     could claim its spelling, read by key and slug.
//
// Types order by score, then space and id. scope is the one space searched,
// or "" for every space in spaces, whose rows then carry the space's served
// space_id. A one-space search reads its space index (it is open, and a
// failure is the search's); across spaces the reads go through the store's
// cross-space read, which never reopens an offloaded space, and a space it
// could not read makes the result incomplete.
func (s *Service) matchingTypeRows(ctx context.Context, query, scope string, spaces []spaceRef) (rows []v2model.ObjectRow, incomplete bool, err error) {
	query = strings.TrimSpace(query)
	served := make(map[string]string, len(spaces))
	for _, space := range spaces {
		served[space.id] = space.short
	}

	hits, err := s.store.FulltextNameHits(ctx, scope, query)
	if err != nil {
		return nil, false, fmt.Errorf("search type names: %w", err)
	}
	scores := map[string]map[string]float64{}
	for _, hit := range hits {
		path, err := domain.NewFromPath(hit.ID)
		if err != nil || !isNameField(path.RelationKey) {
			continue
		}
		spaceId := hit.SpaceId
		if scope != "" {
			spaceId = scope
		}
		if _, ok := served[spaceId]; !ok {
			continue
		}
		if scores[spaceId] == nil {
			scores[spaceId] = map[string]float64{}
		}
		if best, seen := scores[spaceId][path.ObjectId]; !seen || hit.Score > best {
			scores[spaceId][path.ObjectId] = hit.Score
		}
	}

	filters := visibleTypeFilters()
	var readSpaces []string
	if len(scores) > 0 {
		var ids []string
		for spaceId, byId := range scores {
			readSpaces = append(readSpaces, spaceId)
			for id := range byId {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		filters = append(filters, database.FilterRequest{
			RelationKey: bundle.RelationKeyId,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.StringList(ids),
		})
	} else {
		for spaceId := range served {
			readSpaces = append(readSpaces, spaceId)
		}
		filters = append(filters, database.FilterRequest{
			Operator: model.BlockContentDataviewFilter_Or,
			NestedFilters: []database.FilterRequest{
				{RelationKey: bundle.RelationKeyName, Condition: model.BlockContentDataviewFilter_Like, Value: domain.String(query)},
				{RelationKey: bundle.RelationKeyPluralName, Condition: model.BlockContentDataviewFilter_Like, Value: domain.String(query)},
			},
		})
	}
	slices.Sort(readSpaces)
	// a canceled search starts no further store read: neither the hit
	// records nor the substring fallback
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	found, incomplete, err := s.readTypes(ctx, scope, readSpaces, filters)
	if err != nil {
		return nil, false, err
	}
	if len(found) == 0 {
		return nil, incomplete, nil
	}

	keys, keysIncomplete, err := s.servedTypeKeys(ctx, scope, found)
	if err != nil {
		return nil, false, err
	}
	incomplete = incomplete || keysIncomplete

	type foundType struct {
		spaceId string
		record  database.Record
		entry   typeEntry
		score   float64
	}
	var types []foundType
	for spaceId, records := range found {
		if _, verified := keys[spaceId]; !verified {
			continue // its keys could not be decided (servedTypeKeys)
		}
		for i, entry := range typeEntriesOf(records) {
			types = append(types, foundType{spaceId: spaceId, record: records[i], entry: entry, score: scores[spaceId][entry.Id]})
		}
	}
	slices.SortFunc(types, func(a, b foundType) int {
		return cmp.Or(cmp.Compare(b.score, a.score), strings.Compare(a.spaceId, b.spaceId), strings.Compare(a.entry.Id, b.entry.Id))
	})
	rows = make([]v2model.ObjectRow, 0, len(types))
	for _, t := range types {
		row := v2model.ObjectRow{
			Id:         t.entry.Id,
			Name:       t.entry.Name,
			Kind:       typeRowKind,
			Key:        keys[t.spaceId][t.entry.Id],
			PluralName: t.record.Details.GetString(bundle.RelationKeyPluralName),
		}
		if scope == "" {
			row.SpaceId = served[t.spaceId]
		}
		rows = append(rows, row)
	}
	return rows, incomplete, nil
}

// readTypes reads the type records filters select in spaceIds, by space;
// a record without a type unique key is no type and is left out. scope is
// the one space of a space search, read through its index; across spaces
// the store's cross-space read serves them, which reads only the stores
// open at that moment and never reopens one, and a space it could not read
// (its store failed or is gone, offloaded since the search began) makes the
// result incomplete.
func (s *Service) readTypes(ctx context.Context, scope string, spaceIds []string, filters []database.FilterRequest) (map[string][]database.Record, bool, error) {
	out := map[string][]database.Record{}
	keep := func(spaceId string, record database.Record) {
		if _, err := domain.GetTypeKeyFromRawUniqueKey(record.Details.GetString(bundle.RelationKeyUniqueKey)); err == nil {
			out[spaceId] = append(out[spaceId], record)
		}
	}
	if scope != "" {
		records, err := s.store.SpaceIndex(scope).Query(database.Query{Filters: filters})
		if err != nil {
			return nil, false, fmt.Errorf("query types of space %s: %w", scope, err)
		}
		for _, record := range records {
			keep(scope, record)
		}
		return out, false, nil
	}
	if len(spaceIds) == 0 {
		return out, false, nil
	}
	records, allLoaded, err := s.store.QueryCrossSpaceNoWait(ctx, database.Query{SpaceIds: spaceIds, Filters: filters})
	if err != nil {
		return nil, false, fmt.Errorf("query types across spaces: %w", err)
	}
	for _, record := range records {
		keep(record.Details.GetString(bundle.RelationKeySpaceId), record)
	}
	// a store gone since the search collected its spaces answers nothing
	// and says nothing: it is no longer among the opened ones
	incomplete := !allLoaded
	opened := s.store.OpenedSpaceIds()
	for _, spaceId := range spaceIds {
		if !slices.Contains(opened, spaceId) {
			incomplete = true
		}
	}
	return out, incomplete, nil
}

// servedTypeKeys decides the served key of each found type, by space and
// id: servedTypeKeyOf, whose collision sets need only the live types that
// could claim a found type's spelling. Those are read by key and slug (a
// type keyed with the spelling, or a visible one holding it as its slug),
// so the work follows the found types, not the space's. A key decided from
// a partial set could name another type, so a space whose read was skipped
// (across spaces: its store failed or is gone, or the store warm-up had not
// finished, which the cross-space read cannot tell apart) gets no keys at
// all, and the result is incomplete; its types are not served.
func (s *Service) servedTypeKeys(ctx context.Context, scope string, found map[string][]database.Record) (map[string]map[string]string, bool, error) {
	spaceIds := make([]string, 0, len(found))
	for spaceId := range found {
		spaceIds = append(spaceIds, spaceId)
	}
	slices.Sort(spaceIds)
	keys := make(map[string]map[string]string, len(found))
	incomplete := false
	for _, spaceId := range spaceIds {
		records := found[spaceId]
		var uniqueKeys, spellings []string
		for _, entry := range typeEntriesOf(records) {
			candidates := []string{entry.Slug}
			if bundle.HasObjectTypeByKey(domain.TypeKey(entry.Key)) {
				candidates = append(candidates, bundle.TypeApiSlug(entry.Key))
			}
			for _, spelling := range candidates {
				if spelling == "" || slices.Contains(spellings, spelling) {
					continue
				}
				spellings = append(spellings, spelling)
				if uk, err := domain.NewUniqueKey(coresb.SmartBlockTypeObjectType, spelling); err == nil {
					uniqueKeys = append(uniqueKeys, uk.Marshal())
				}
			}
		}
		var claimants []database.Record
		if len(spellings) > 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			slices.Sort(spellings)
			slices.Sort(uniqueKeys)
			read, skipped, err := s.readTypes(ctx, scope, []string{spaceId}, append(liveTypeFilters(), database.FilterRequest{
				Operator: model.BlockContentDataviewFilter_Or,
				NestedFilters: []database.FilterRequest{
					{RelationKey: bundle.RelationKeyUniqueKey, Condition: model.BlockContentDataviewFilter_In, Value: domain.StringList(uniqueKeys)},
					{RelationKey: bundle.RelationKeyApiObjectKey, Condition: model.BlockContentDataviewFilter_In, Value: domain.StringList(spellings)},
				},
			}))
			if err != nil {
				return nil, false, err
			}
			if skipped {
				incomplete = true
				continue
			}
			claimants = read[spaceId]
		}
		// the found types themselves are live: their own slugs count too
		keyTaken, slugHolders := servedTypeKeySets(typeEntriesOf(append(slices.Clone(claimants), records...)))
		keys[spaceId] = map[string]string{}
		for _, entry := range typeEntriesOf(records) {
			keys[spaceId][entry.Id] = servedTypeKeyOf(entry.Key, entry.Slug, keyTaken, slugHolders)
		}
	}
	return keys, incomplete, nil
}
