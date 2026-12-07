package v2service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/ftsearch"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// groceryTypeRow is the type row the grocery fixture's type is served as.
var groceryTypeRow = v2model.ObjectRow{
	Id:         "type-grocery",
	Name:       "Grocery Item",
	Kind:       typeRowKind,
	Key:        "grocery_item",
	PluralName: "Grocery Items",
}

// indexTitle full-text indexes one name or plural name the way the indexer
// does: as the title of the object's relation doc.
func (fx *v2Fixture) indexTitle(t *testing.T, spaceId, objectId string, key domain.RelationKey, title string) {
	t.Helper()
	require.NoError(t, fx.objectStore.FullText.Index(ftsearch.SearchDoc{
		Id:      domain.NewObjectPathWithRelation(objectId, key.String()).String(),
		SpaceId: spaceId,
		Title:   title,
	}))
}

// indexText full-text indexes a body text of an object (a description, a
// block), as the indexer does: text, not title.
func (fx *v2Fixture) indexText(t *testing.T, spaceId, docId, text string) {
	t.Helper()
	require.NoError(t, fx.objectStore.FullText.Index(ftsearch.SearchDoc{Id: docId, SpaceId: spaceId, Text: text}))
}

// addSearchType registers a space-minted type, served by its slug, and full-
// text indexes its name and plural name.
func (fx *v2Fixture) addSearchType(t *testing.T, spaceId, id, uniqueKey, slug, name, plural string, extra objectstore.TestObject) {
	t.Helper()
	obj := objectstore.TestObject{
		bundle.RelationKeyId:             domain.String(id),
		bundle.RelationKeyName:           domain.String(name),
		bundle.RelationKeyUniqueKey:      domain.String(uniqueKey),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
	}
	if slug != "" {
		obj[bundle.RelationKeyApiObjectKey] = domain.String(slug)
	}
	if plural != "" {
		obj[bundle.RelationKeyPluralName] = domain.String(plural)
	}
	for k, v := range extra {
		obj[k] = v
	}
	fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{obj})
	fx.indexTitle(t, spaceId, id, bundle.RelationKeyName, name)
	if plural != "" {
		fx.indexTitle(t, spaceId, id, bundle.RelationKeyPluralName, plural)
	}
}

// addSearchObject registers an object and full-text indexes its name.
func (fx *v2Fixture) addSearchObject(t *testing.T, spaceId, id, name, typeId string, modified int64) {
	t.Helper()
	fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{{
		bundle.RelationKeyId:               domain.String(id),
		bundle.RelationKeyName:             domain.String(name),
		bundle.RelationKeyType:             domain.String(typeId),
		bundle.RelationKeyResolvedLayout:   domain.Int64(int64(model.ObjectType_basic)),
		bundle.RelationKeyLastModifiedDate: domain.Int64(modified),
	}})
	fx.indexTitle(t, spaceId, id, bundle.RelationKeyName, name)
}

// addGroceryType registers the eval's household space in spaceId: a
// space-minted Grocery Item type whose objects are named Milk and Bread, so
// no object name says "grocery" (T11).
func (fx *v2Fixture) addGroceryType(t *testing.T, spaceId string) {
	fx.addSearchType(t, spaceId, "type-grocery", "ot-6650aa0c7e1f4b2d9c3e5a71", "grocery_item", "Grocery Item", "Grocery Items", nil)
	fx.addSearchObject(t, spaceId, "milk", "Milk", "type-grocery", 4000)
	fx.addSearchObject(t, spaceId, "bread", "Bread", "type-grocery", 5000)
}

// typeRowsOfRows keeps the rows that are types.
func typeRowsOfRows(rows []v2model.ObjectRow) []v2model.ObjectRow {
	var out []v2model.ObjectRow
	for _, row := range rows {
		if row.Kind == typeRowKind {
			out = append(out, row)
		}
	}
	return out
}

// rowIdsOrNil is rowIds with nil for no rows, to compare with a nil list.
func rowIdsOrNil(rows []v2model.ObjectRow) []string {
	if len(rows) == 0 {
		return nil
	}
	return rowIds(rows)
}

// typeLookupLog records what the type lookup asked of the store: its name
// searches (by scope) with the hits they returned, and its reads of type
// records with the records they returned.
type typeLookupLog struct {
	mu           sync.Mutex
	nameSearches []string
	nameHits     int
	typeReads    int
	recordsRead  int
}

func (l *typeLookupLog) search(scope string, hits int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nameSearches = append(l.nameSearches, scope)
	l.nameHits += hits
}

func (l *typeLookupLog) read(records int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.typeReads++
	l.recordsRead += records
}

// typeLookupStore records the type lookup's store calls. A read of the type
// records of failTypesIn fails (the space index) or skips that space (the
// cross-space read, which then reports a partial result), and
// afterNameSearch runs between the name search and the record reads.
type typeLookupStore struct {
	objectstore.ObjectStore
	log             *typeLookupLog
	failTypesIn     string
	afterNameSearch func()
	// failClaimantsIn skips that space in the cross-space read of the types
	// that could claim a found type's key spelling, and only in that read
	failClaimantsIn string
}

func (s typeLookupStore) FulltextNameHits(ctx context.Context, scope, query string) ([]*ftsearch.DocumentMatch, error) {
	hits, err := s.ObjectStore.FulltextNameHits(ctx, scope, query)
	s.log.search(scope, len(hits))
	if s.afterNameSearch != nil {
		s.afterNameSearch()
	}
	return hits, err
}

func (s typeLookupStore) QueryCrossSpaceNoWait(ctx context.Context, q database.Query) ([]database.Record, bool, error) {
	if !isTypeLookupRead(q) {
		return s.ObjectStore.QueryCrossSpaceNoWait(ctx, q)
	}
	skipped := false
	for _, fail := range []string{s.failTypesIn, map[bool]string{true: s.failClaimantsIn}[isClaimantRead(q)]} {
		if fail != "" && slices.Contains(q.SpaceIds, fail) {
			q.SpaceIds = slices.DeleteFunc(slices.Clone(q.SpaceIds), func(id string) bool { return id == fail })
			skipped = true
		}
	}
	records, allLoaded, err := s.ObjectStore.QueryCrossSpaceNoWait(ctx, q)
	s.log.read(len(records))
	return records, allLoaded && !skipped, err
}

func (s typeLookupStore) SpaceIndex(spaceId string) spaceindex.Store {
	return typeLookupIndex{Store: s.ObjectStore.SpaceIndex(spaceId), fail: spaceId == s.failTypesIn, log: s.log}
}

// errTypeRead is the failure a type read of failTypesIn's index returns.
var errTypeRead = errors.New("injected type read fault")

// typeLookupIndex records (or fails) the type lookup's reads of one space.
type typeLookupIndex struct {
	spaceindex.Store
	fail bool
	log  *typeLookupLog
}

func (i typeLookupIndex) Query(q database.Query) ([]database.Record, error) {
	if !isTypeLookupRead(q) {
		return i.Store.Query(q)
	}
	if i.fail {
		return nil, errTypeRead
	}
	records, err := i.Store.Query(q)
	i.log.read(len(records))
	return records, err
}

// isTypeLookupRead tells the type lookup's record reads from every other
// read of types: live types narrowed by id or by a match group.
func isTypeLookupRead(q database.Query) bool {
	live, narrowed := false, false
	for _, f := range q.Filters {
		switch {
		case f.RelationKey == bundle.RelationKeyIsUninstalled:
			live = true
		case f.RelationKey == bundle.RelationKeyId, len(f.NestedFilters) > 0:
			narrowed = true
		}
	}
	return live && narrowed
}

// isClaimantRead tells the read of the types that could claim a key
// spelling (by unique key or slug) from the lookup's other reads.
func isClaimantRead(q database.Query) bool {
	for _, f := range q.Filters {
		if len(f.NestedFilters) > 0 && f.NestedFilters[0].RelationKey == bundle.RelationKeyUniqueKey {
			return true
		}
	}
	return false
}

// recordTypeLookups makes the type lookup's store calls observable.
func (fx *v2Fixture) recordTypeLookups(failTypesIn string) *typeLookupLog {
	log := &typeLookupLog{}
	fx.Service.store = typeLookupStore{ObjectStore: fx.Service.store, log: log, failTypesIn: failTypesIn}
	return log
}

// A text query finds the types whose name or plural name it matches and
// serves them as rows marked kind type, ahead of the objects: the grocery
// case of T11, where no object name says "grocery".
func TestV2SearchServesMatchingTypes(t *testing.T) {
	ctx := context.Background()

	for _, query := range []string{"grocery", "Grocery Item", "groceries", "Grocery Items", "groc", "grocery list"} {
		t.Run("the type is found by "+query, func(t *testing.T) {
			// given
			fx := searchSetup(t)
			fx.addGroceryType(t, testSpaceId)

			// when
			rows, total, hasMore, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: query}, 0, 25)

			// then
			require.NoError(t, err)
			require.NotEmpty(t, rows)
			assert.Equal(t, groceryTypeRow, rows[0])
			assert.Equal(t, len(rows), total)
			assert.False(t, hasMore)
		})
	}

	t.Run("a plural sharing no word with the name finds the type", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addSearchType(t, testSpaceId, "type-pantry", "ot-6650aa0c7e1f4b2d9c3e5a80", "pantry_entry", "Pantry Entry", "Groceries", nil)
		want := v2model.ObjectRow{Id: "type-pantry", Name: "Pantry Entry", Kind: typeRowKind, Key: "pantry_entry", PluralName: "Groceries"}
		wantGlobal := want
		wantGlobal.SpaceId = testSpaceId

		for _, query := range []string{"groceries", "grocery", "pantry"} {
			// when
			spaceRows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: query}, 0, 25)
			require.NoError(t, err)
			globalRows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: query}, 0, 25)
			require.NoError(t, err)

			// then
			assert.Equal(t, []v2model.ObjectRow{want}, spaceRows, query)
			assert.Equal(t, []v2model.ObjectRow{wantGlobal}, globalRows, query)
		}
	})

	t.Run("the key lists the type's objects through the type channel", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "groceries"}, 0, 25)
		require.NoError(t, err)
		require.NotEmpty(t, rows)

		// when
		listed, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Type: rows[0].Key}, 0, 25)

		// then
		require.NoError(t, err)
		assert.Equal(t, []string{"bread", "milk"}, rowIds(listed))
	})

	t.Run("a query no type name matches serves no type row", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)

		// when
		rows, total, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "milk"}, 0, 25)

		// then
		require.NoError(t, err)
		assert.Equal(t, []string{"milk"}, rowIds(rows))
		assert.Equal(t, 1, total)
	})

	t.Run("fields project the object rows and leave the type row as it is", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:               domain.String("grocery-chore"),
			bundle.RelationKeyName:             domain.String("Grocery run"),
			bundle.RelationKeyType:             domain.String("type-chore"),
			domain.RelationKey("severity"):     domain.StringList([]string{"opt-high"}),
			bundle.RelationKeyResolvedLayout:   domain.Int64(int64(model.ObjectType_basic)),
			bundle.RelationKeyLastModifiedDate: domain.Int64(6000),
		}})
		fx.indexTitle(t, testSpaceId, "grocery-chore", bundle.RelationKeyName, "Grocery run")

		// when
		rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "grocery", Fields: []string{"severity"}}, 0, 25)

		// then
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		data, err := json.Marshal(rows[0])
		require.NoError(t, err)
		assert.JSONEq(t, `{"id":"type-grocery","name":"Grocery Item","kind":"type","key":"grocery_item","plural_name":"Grocery Items"}`, string(data))
		var chore []v2model.ObjectRow
		for _, row := range rows {
			if row.Id == "grocery-chore" {
				chore = append(chore, row)
			}
		}
		require.Len(t, chore, 1, "the object row is served")
		assert.Contains(t, chore[0].Properties, "severity", "with its field")
	})
}

// preTypeRowsObjectRow is ObjectRow as it was before type rows existed: the
// object row's wire bytes must not change.
type preTypeRowsObjectRow struct {
	Id         string         `json:"id"`
	Name       string         `json:"name"`
	Type       string         `json:"type"`
	SpaceId    string         `json:"space_id,omitempty"`
	Discussion string         `json:"discussion,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

// The row contract on the wire: a type row always carries kind, key and
// plural_name (empty when the type has none) and no type; an object row is
// the row served before, type included even when empty.
func TestV2SearchRowWireShape(t *testing.T) {
	ctx := context.Background()

	t.Run("a type row with no plural carries an empty plural_name", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addSearchType(t, testSpaceId, "type-errand", "ot-6650aa0c7e1f4b2d9c3e5a81", "errand", "Errand", "", nil)

		// when
		rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "errand"}, 0, 25)
		require.NoError(t, err)
		globalRows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "errand"}, 0, 25)
		require.NoError(t, err)

		// then
		data, err := json.Marshal(rows)
		require.NoError(t, err)
		assert.JSONEq(t, `[{"id":"type-errand","name":"Errand","kind":"type","key":"errand","plural_name":""}]`, string(data))
		data, err = json.Marshal(globalRows)
		require.NoError(t, err)
		assert.JSONEq(t, `[{"id":"type-errand","name":"Errand","kind":"type","key":"errand","plural_name":"","space_id":"space1"}]`, string(data))
	})

	t.Run("an object whose type is a bare tombstone keeps an empty type", func(t *testing.T) {
		// given: the tombstone an older build left has no unique key, so the
		// row has nothing to spell (keys_output_test pins the row builder)
		fx := slugSpaceFixture(t)
		fx.addTombstone(t, "type-corpse")
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:               domain.String("note1"),
			bundle.RelationKeyName:             domain.String("Standup"),
			bundle.RelationKeyType:             domain.String("type-corpse"),
			bundle.RelationKeyResolvedLayout:   domain.Int64(int64(model.ObjectType_basic)),
			bundle.RelationKeyLastModifiedDate: domain.Int64(1000),
		}})

		// when
		rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{}, 0, 25)
		require.NoError(t, err)

		// then: the bytes the row had before type rows existed
		require.Len(t, rows, 1)
		data, err := json.Marshal(rows[0])
		require.NoError(t, err)
		before, err := json.Marshal(preTypeRowsObjectRow{Id: "note1", Name: "Standup"})
		require.NoError(t, err)
		assert.Equal(t, `{"id":"note1","name":"Standup","type":""}`, string(data))
		assert.Equal(t, string(before), string(data))
	})

	t.Run("an object row keeps its bytes, member order included", func(t *testing.T) {
		row := v2model.ObjectRow{Id: "o1", Name: "Milk", Type: "grocery_item", SpaceId: "s1", Discussion: "d1",
			Properties: map[string]any{"aisle": "Dairy", "bought": false}}
		data, err := json.Marshal(row)
		require.NoError(t, err)
		before, err := json.Marshal(preTypeRowsObjectRow{Id: row.Id, Name: row.Name, Type: row.Type, SpaceId: row.SpaceId,
			Discussion: row.Discussion, Properties: row.Properties})
		require.NoError(t, err)
		assert.Equal(t, `{"id":"o1","name":"Milk","type":"grocery_item","space_id":"s1","discussion":"d1","properties":{"aisle":"Dairy","bought":false}}`, string(data))
		assert.Equal(t, string(before), string(data))
	})
}

// A type matches on its name or plural name only, and only when the space
// shows it: live (installed, bundled ones included) and visible.
func TestV2SearchTypeRowsMatchNamesOfVisibleTypes(t *testing.T) {
	ctx := context.Background()
	cases := map[string]domain.RelationKey{
		"an uninstalled type": bundle.RelationKeyIsUninstalled,
		"an archived type":    bundle.RelationKeyIsArchived,
		"a deleted type":      bundle.RelationKeyIsDeleted,
		"a hidden type":       bundle.RelationKeyIsHidden,
	}
	for name, flag := range cases {
		t.Run(name+" never matches", func(t *testing.T) {
			// given
			fx := searchSetup(t)
			fx.addSearchType(t, testSpaceId, "type-removed", "ot-6650aa0c7e1f4b2d9c3e5a73", "grocery_item", "Grocery Item", "Grocery Items",
				objectstore.TestObject{flag: domain.Bool(true)})

			// when
			rows, total, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "grocery"}, 0, 25)
			require.NoError(t, err)
			globalRows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "grocery"}, 0, 25)
			require.NoError(t, err)

			// then
			assert.Empty(t, rows)
			assert.Zero(t, total)
			assert.Empty(t, globalRows)
		})
	}

	t.Run("a bundled type installed in the space matches", func(t *testing.T) {
		// given: the fixture's installed Page type
		fx := searchSetup(t)
		fx.indexTitle(t, testSpaceId, "type-page", bundle.RelationKeyName, "Page")

		// when
		rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "page"}, 0, 25)

		// then
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		assert.Equal(t, v2model.ObjectRow{Id: "type-page", Name: "Page", Kind: typeRowKind, Key: "page"}, rows[0])
	})

	scopes := map[string]func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error){
		"space search": func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: query}, 0, 25)
			return rows, err
		},
		"global search": func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: query}, 0, 25)
			return rows, err
		},
	}
	for scope, search := range scopes {
		t.Run(scope+": a type only its description or a block matches is no match", func(t *testing.T) {
			// given
			fx := searchSetup(t)
			fx.addGroceryType(t, testSpaceId)
			fx.indexText(t, testSpaceId, domain.NewObjectPathWithRelation("type-grocery", bundle.RelationKeyDescription.String()).String(),
				"things to buy on the weekly shopping trip")
			fx.indexText(t, testSpaceId, domain.NewObjectPathWithBlock("type-grocery", "blk1").String(), "supermarket aisles")

			for _, query := range []string{"shopping", "supermarket"} {
				// when
				rows, err := search(fx, query)

				// then
				require.NoError(t, err)
				assert.Empty(t, typeRowsOfRows(rows), query)
			}
		})

		t.Run(scope+": a stronger description hit does not hide the name hit", func(t *testing.T) {
			// given: the name matches one word of the query, the description
			// the whole phrase; only the name decides
			fx := searchSetup(t)
			fx.addSearchType(t, testSpaceId, "type-grocery", "ot-6650aa0c7e1f4b2d9c3e5a71", "grocery_item", "Grocery Item", "", nil)
			fx.indexText(t, testSpaceId, domain.NewObjectPathWithRelation("type-grocery", bundle.RelationKeyDescription.String()).String(),
				"grocery shopping list")

			// when
			rows, err := search(fx, "grocery shopping list")

			// then
			require.NoError(t, err)
			assert.Equal(t, []string{"type-grocery"}, rowIds(typeRowsOfRows(rows)))
		})

		t.Run(scope+": without an index hit, a name or plural containing the query matches", func(t *testing.T) {
			// given: types the index has not caught up with (nothing indexed),
			// one of them holding the query only in its snippet
			fx := searchSetup(t)
			fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
				{
					bundle.RelationKeyId:             domain.String("type-grocery"),
					bundle.RelationKeyName:           domain.String("Grocery Item"),
					bundle.RelationKeyUniqueKey:      domain.String("ot-6650aa0c7e1f4b2d9c3e5a71"),
					bundle.RelationKeyApiObjectKey:   domain.String("grocery_item"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
				},
				{
					bundle.RelationKeyId:             domain.String("type-pantry"),
					bundle.RelationKeyName:           domain.String("Pantry Entry"),
					bundle.RelationKeyPluralName:     domain.String("Pantry Groceries"),
					bundle.RelationKeyUniqueKey:      domain.String("ot-6650aa0c7e1f4b2d9c3e5a80"),
					bundle.RelationKeyApiObjectKey:   domain.String("pantry_entry"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
				},
				{
					bundle.RelationKeyId:             domain.String("type-errand"),
					bundle.RelationKeyName:           domain.String("Errand"),
					bundle.RelationKeySnippet:        domain.String("supermarket grocery run"),
					bundle.RelationKeyUniqueKey:      domain.String("ot-6650aa0c7e1f4b2d9c3e5a81"),
					bundle.RelationKeyApiObjectKey:   domain.String("errand"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
				},
			})

			// when: infixes no index word starts with
			rows, err := search(fx, "rocer")
			require.NoError(t, err)
			snippetRows, err := search(fx, "permar")
			require.NoError(t, err)

			// then: the name and the plural match, the snippet does not
			assert.Equal(t, []string{"type-grocery", "type-pantry"}, rowIds(typeRowsOfRows(rows)))
			assert.Empty(t, typeRowsOfRows(snippetRows))
		})
	}
}

// A search that narrows by type or by property filters asks for objects:
// types carry none of those properties, so no type row is served. Neither
// does a search with no text query; a blank query is none.
func TestV2SearchNarrowedServesNoTypes(t *testing.T) {
	ctx := context.Background()
	cases := map[string]v2model.SearchRequest{
		"a type":              {Query: "grocery", Type: "grocery_item"},
		"a compact filter":    {Query: "grocery", Filter: `severity = "High"`},
		"a structured filter": {Query: "grocery", Filters: json.RawMessage(`[{"property":"severity","condition":"equal","value":"High"}]`)},
		"no query":            {},
		"a blank query":       {Query: "   "},
	}
	for name, req := range cases {
		t.Run("space search with "+name, func(t *testing.T) {
			// given
			fx := searchSetup(t)
			fx.addGroceryType(t, testSpaceId)
			calls := fx.recordTypeLookups("")

			// when
			rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, req, 0, 25)

			// then
			require.NoError(t, err)
			assert.Empty(t, typeRowsOfRows(rows))
			assert.Empty(t, calls.nameSearches, "no type lookup runs")
			assert.Zero(t, calls.typeReads)
		})
		t.Run("global search with "+name, func(t *testing.T) {
			// given
			fx := searchSetup(t)
			fx.addGroceryType(t, testSpaceId)
			calls := fx.recordTypeLookups("")

			// when
			rows, _, _, _, err := fx.GlobalSearchObjects(ctx, req, 0, 25)

			// then
			require.NoError(t, err)
			assert.Empty(t, typeRowsOfRows(rows))
			assert.Empty(t, calls.nameSearches, "no type lookup runs")
			assert.Zero(t, calls.typeReads)
		})
	}
}

// pagedSearch is one page request and what it must serve.
type pagedSearch struct {
	name          string
	offset, limit int
	ids           []string
	total         int
	hasMore       bool
}

// typePagingSetup registers two matching types of distinct relevance
// ("Grocery" scores above "Grocery Store Visit", though its id sorts after
// it and its modification date before it): the strong one in strongSpace,
// the weak one in weakSpace. Three matching pages live in the test space.
func typePagingSetup(t *testing.T, strongSpace, weakSpace string) *v2Fixture {
	fx := searchSetup(t)
	for _, space := range []string{strongSpace, weakSpace} {
		if space != testSpaceId {
			fx.registerSpace(t, space)
		}
	}
	fx.addSearchType(t, strongSpace, "type-z-grocery", "ot-6650aa0c7e1f4b2d9c3e5a90", "grocery", "Grocery", "",
		objectstore.TestObject{bundle.RelationKeyLastModifiedDate: domain.Int64(9000)})
	fx.addSearchType(t, weakSpace, "type-a-visit", "ot-6650aa0c7e1f4b2d9c3e5a91", "grocery_store_visit", "Grocery Store Visit", "",
		objectstore.TestObject{bundle.RelationKeyLastModifiedDate: domain.Int64(1000)})
	fx.addSearchObject(t, testSpaceId, "run", "Grocery run", "type-page", 6000)
	fx.addSearchObject(t, testSpaceId, "budget", "Grocery budget", "type-page", 7000)
	fx.addSearchObject(t, testSpaceId, "list", "Grocery list", "type-page", 8000)
	return fx
}

// Type rows lead the result and count toward total, offset and limit like
// any row: the result is one list, the type rows (most relevant first), then
// the object rows as before. Each page is pinned: ids, total (a lower bound
// on a clipped full-text page of the space search) and has_more.
func TestV2SearchTypeRowsOrderAndPaging(t *testing.T) {
	ctx := context.Background()
	req := v2model.SearchRequest{Query: "grocery"}
	z, a := "type-z-grocery", "type-a-visit"

	t.Run("space search pages the one list", func(t *testing.T) {
		// given: the objects' order, as the object query alone serves it
		fx := typePagingSetup(t, testSpaceId, testSpaceId)
		plan, err := fx.planSpaceSearch(ctx, testSpaceId, req)
		require.NoError(t, err)
		records, _, err := fx.runSearchQuery(testSpaceId, plan, 0, 25)
		require.NoError(t, err)
		var o []string
		for _, record := range records {
			o = append(o, record.Details.GetString(bundle.RelationKeyId))
		}
		require.ElementsMatch(t, []string{"run", "budget", "list"}, o)

		for _, page := range []pagedSearch{
			{"the whole list", 0, 25, []string{z, a, o[0], o[1], o[2]}, 5, false},
			// the type rows fill the page; the object query's one-row
			// lookahead makes the total a lower bound
			{"a page of types", 0, 2, []string{z, a}, 3, true},
			{"an offset inside the type prefix, a mixed page", 1, 2, []string{a, o[0]}, 4, true},
			{"the first object-only page", 2, 2, []string{o[0], o[1]}, 5, true},
			{"the last page", 4, 2, []string{o[2]}, 5, false},
			{"the empty page at the end", 5, 2, nil, 5, false},
		} {
			// when
			rows, total, hasMore, _, err := fx.SearchObjects(ctx, testSpaceId, req, page.offset, page.limit)

			// then
			require.NoError(t, err, page.name)
			assert.Equal(t, page.ids, rowIdsOrNil(rows), page.name)
			assert.Equal(t, page.total, total, page.name)
			assert.Equal(t, page.hasMore, hasMore, page.name)
		}
	})

	t.Run("global search pages the one list across spaces", func(t *testing.T) {
		// given: the strong type in another space, the weak one beside the
		// objects; the types order by relevance, not by space or id
		fx := typePagingSetup(t, realSpaceTracker, testSpaceId)
		all, total, hasMore, _, err := fx.GlobalSearchObjects(ctx, req, 0, 25)
		require.NoError(t, err)
		require.Len(t, all, 5)
		assert.Equal(t, 5, total)
		assert.False(t, hasMore)
		assert.Equal(t, []string{z, a}, rowIds(all[:2]))
		assert.Equal(t, "bugaxa", all[0].SpaceId, "the short reference of a shaped id")
		assert.Equal(t, testSpaceId, all[1].SpaceId)
		o := rowIds(all[2:])
		require.ElementsMatch(t, []string{"run", "budget", "list"}, o)

		for _, page := range []pagedSearch{
			{"a page of types", 0, 2, []string{z, a}, 5, true},
			{"an offset inside the type prefix, a mixed page", 1, 2, []string{a, o[0]}, 5, true},
			{"the first object-only page", 2, 2, []string{o[0], o[1]}, 5, true},
			{"the last page", 4, 2, []string{o[2]}, 5, false},
			{"the empty page at the end", 5, 2, nil, 5, false},
		} {
			// when
			rows, total, hasMore, _, err := fx.GlobalSearchObjects(ctx, req, page.offset, page.limit)

			// then
			require.NoError(t, err, page.name)
			assert.Equal(t, page.ids, rowIdsOrNil(rows), page.name)
			assert.Equal(t, page.total, total, page.name)
			assert.Equal(t, page.hasMore, hasMore, page.name)
		}

		// and under ?ids=full the type row spells its space in full
		full, _, _, _, err := fx.GlobalSearchObjects(CtxWithFullIds(ctx), req, 0, 1)
		require.NoError(t, err)
		require.Len(t, full, 1)
		assert.Equal(t, realSpaceTracker, full[0].SpaceId)
	})

	t.Run("an explicit object sort orders the objects, never the types", func(t *testing.T) {
		// given: ascending modification would put the weak type (1000) before
		// the strong one (9000) if it applied to them
		fx := typePagingSetup(t, testSpaceId, testSpaceId)
		sorted := v2model.SearchRequest{Query: "grocery", Sorts: json.RawMessage(`[{"property":"lastModifiedDate","direction":"asc"}]`)}

		// when
		rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, sorted, 0, 25)
		require.NoError(t, err)
		globalRows, _, _, _, err := fx.GlobalSearchObjects(ctx, sorted, 0, 25)
		require.NoError(t, err)

		// then: run (6000), budget (7000), list (8000)
		want := []string{z, a, "run", "budget", "list"}
		assert.Equal(t, want, rowIds(rows))
		assert.Equal(t, want, rowIds(globalRows))
	})

	t.Run("an offset of MaxInt serves an empty page", func(t *testing.T) {
		// given
		fx := typePagingSetup(t, testSpaceId, testSpaceId)

		// when
		rows, _, hasMore, _, err := fx.SearchObjects(ctx, testSpaceId, req, math.MaxInt, 1)

		// then
		require.NoError(t, err)
		assert.Empty(t, rows)
		assert.False(t, hasMore)
	})
}

func TestTypeRowsPage(t *testing.T) {
	types := []v2model.ObjectRow{{Id: "t1"}, {Id: "t2"}}
	for _, c := range []struct {
		name                      string
		rows                      []v2model.ObjectRow
		offset, limit             int
		page                      []string
		objectOffset, objectLimit int
	}{
		{"no type rows", nil, 3, 5, nil, 3, 5},
		{"the types fill the page", types, 0, 2, []string{"t1", "t2"}, 0, 0},
		{"a mixed page", types, 1, 3, []string{"t2"}, 0, 2},
		{"past the types", types, 5, 3, nil, 3, 3},
		{"an offset of MaxInt", types, math.MaxInt, 1, nil, math.MaxInt - 2, 1},
		{"a limit of MaxInt", types, 1, math.MaxInt, []string{"t2"}, 0, math.MaxInt - 1},
	} {
		page, objectOffset, objectLimit := typeRowsPage(c.rows, c.offset, c.limit)
		assert.Equal(t, c.page, rowIdsOrNil(page), c.name)
		assert.Equal(t, c.objectOffset, objectOffset, c.name)
		assert.Equal(t, c.objectLimit, objectLimit, c.name)
	}
	assert.Equal(t, math.MaxInt, saturatingAdd(math.MaxInt-1, 2))
	assert.Equal(t, 5, saturatingAdd(2, 3))
}

// The lookup scores every visible type's names, so no candidate window cuts
// the types off: not a hundred types in one space, nor stronger hits in
// another space.
func TestV2SearchTypeLookupHasNoCandidateWindow(t *testing.T) {
	ctx := context.Background()

	t.Run("every one of 105 matching types in one space is served", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		for i := 0; i < 105; i++ {
			fx.addSearchType(t, testSpaceId, fmt.Sprintf("type-project-%03d", i), fmt.Sprintf("ot-6650aa0c7e1f4b2d9c3e%04d", i),
				fmt.Sprintf("project_%03d", i), fmt.Sprintf("Project %03d", i), "", nil)
		}

		// when
		rows, total, hasMore, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "project"}, 0, 1000)

		// then
		require.NoError(t, err)
		assert.Len(t, typeRowsOfRows(rows), 105)
		assert.Equal(t, 105, total)
		assert.False(t, hasMore)
	})

	t.Run("a weak type match survives 120 stronger hits in another space", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.registerSpace(t, realSpaceTracker)
		fx.addSearchType(t, testSpaceId, "type-visit", "ot-6650aa0c7e1f4b2d9c3e5a91", "grocery_store_visit", "Grocery Store Visit", "", nil)
		for i := 0; i < 120; i++ {
			fx.addSearchObject(t, realSpaceTracker, fmt.Sprintf("g%03d", i), "Grocery", "type-page", int64(10000+i))
		}

		// when
		rows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "grocery"}, 0, 1)

		// then
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, "type-visit", rows[0].Id)
	})
}

// The lookup's work follows the hits: one name search per search, over the
// one space or every space, then reads of the hit records only.
func TestV2SearchTypeLookupQueries(t *testing.T) {
	ctx := context.Background()

	t.Run("space search runs one name search in that space", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		calls := fx.recordTypeLookups("")

		// when
		rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "grocery"}, 0, 25)

		// then: the type and nothing more is read, besides the types that
		// could claim its key's spelling (here itself)
		require.NoError(t, err)
		assert.Equal(t, groceryTypeRow, rows[0])
		assert.Equal(t, []string{testSpaceId}, calls.nameSearches)
		assert.LessOrEqual(t, calls.recordsRead, 2)
	})

	t.Run("global search runs one name search over every space", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.registerSpace(t, realSpaceTracker)
		fx.addGroceryType(t, realSpaceTracker)
		calls := fx.recordTypeLookups("")
		want := groceryTypeRow
		want.SpaceId = "bugaxa"

		// when
		rows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "grocery"}, 0, 25)

		// then
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		assert.Equal(t, want, rows[0])
		assert.Equal(t, []string{""}, calls.nameSearches, "one search spans the spaces")
	})

	for scope, search := range map[string]func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error){
		"space search": func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: query}, 0, 1)
			return rows, err
		},
		"global search": func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: query}, 0, 1)
			return rows, err
		},
	} {
		t.Run(scope+": a miss reads no type, however many there are", func(t *testing.T) {
			// given: 120 unrelated types across the spaces
			fx := searchSetup(t)
			fx.registerSpace(t, realSpaceTracker)
			for i := 0; i < 120; i++ {
				space := testSpaceId
				if i%2 == 1 {
					space = realSpaceTracker
				}
				fx.addSearchType(t, space, fmt.Sprintf("type-unrelated-%03d", i), fmt.Sprintf("ot-6650aa0c7e1f4b2d9c3f%04d", i),
					fmt.Sprintf("unrelated_%03d", i), fmt.Sprintf("Unrelated %03d", i), fmt.Sprintf("Unrelated %03ds", i), nil)
			}
			fx.addGroceryType(t, testSpaceId)
			calls := fx.recordTypeLookups("")

			// when: a miss
			rows, err := search(fx, "zqxv")

			// then: one name search, no hit, and the fallback read returned
			// nothing
			require.NoError(t, err)
			assert.Empty(t, rows)
			assert.Len(t, calls.nameSearches, 1)
			assert.Zero(t, calls.nameHits)
			assert.Zero(t, calls.recordsRead)

			// and a hit reads its type, not the space's 120 others
			calls = fx.recordTypeLookups("")
			rows, err = search(fx, "grocery")
			require.NoError(t, err)
			require.NotEmpty(t, rows)
			assert.Equal(t, "type-grocery", rows[0].Id)
			assert.LessOrEqual(t, calls.recordsRead, 2)
		})
	}

	t.Run("a space whose types cannot be read is reported once on global search", func(t *testing.T) {
		// given: the shaped space's type read fails; an unloaded space warns
		// the same way
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		fx.registerSpace(t, realSpaceTracker)
		fx.addSearchType(t, realSpaceTracker, "type-store", "ot-6650aa0c7e1f4b2d9c3e5a72", "grocery_store", "Grocery Store", "", nil)
		fx.registerSpace(t, "unloaded")
		fx.recordTypeLookups(realSpaceTracker)

		// when
		rows, _, _, warnings, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "grocery"}, 0, 25)

		// then: the readable space's type is served, and the result says it
		// is incomplete exactly once
		require.NoError(t, err)
		assert.Equal(t, []string{"type-grocery"}, rowIds(typeRowsOfRows(rows)))
		incomplete := 0
		for _, warning := range warnings {
			if warning.Message == incompleteSearchIssue().Message {
				incomplete++
			}
		}
		assert.Equal(t, 1, incomplete)
	})

	t.Run("a type read failure alone warns on global search", func(t *testing.T) {
		// given: every store is loaded; only the type read fails
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		fx.registerSpace(t, realSpaceTracker)
		fx.addSearchType(t, realSpaceTracker, "type-store", "ot-6650aa0c7e1f4b2d9c3e5a72", "grocery_store", "Grocery Store", "", nil)
		fx.recordTypeLookups(realSpaceTracker)

		// when
		rows, _, _, warnings, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "grocery"}, 0, 25)

		// then
		require.NoError(t, err)
		assert.Equal(t, []string{"type-grocery"}, rowIds(typeRowsOfRows(rows)))
		assert.Equal(t, []v2model.Issue{incompleteSearchIssue()}, warnings)
	})

	t.Run("a space offloaded between the search's start and the type read is not reopened", func(t *testing.T) {
		// given: the offload lands after the search collected its spaces,
		// between the name search and the record reads
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		fx.registerSpace(t, realSpaceTracker)
		fx.addSearchType(t, realSpaceTracker, "type-store", "ot-6650aa0c7e1f4b2d9c3e5a72", "grocery_store", "Grocery Store", "", nil)
		log := &typeLookupLog{}
		fx.Service.store = typeLookupStore{ObjectStore: fx.Service.store, log: log, afterNameSearch: func() {
			require.NoError(t, fx.objectStore.DeleteSpaceIndex(realSpaceTracker))
		}}

		// when
		rows, _, _, warnings, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "grocery"}, 0, 25)

		// then: the offloaded space is not reopened, its type is not served,
		// and the result says it is incomplete
		require.NoError(t, err)
		assert.NotContains(t, fx.objectStore.OpenedSpaceIds(), realSpaceTracker, "no index recreated")
		assert.Equal(t, []string{"type-grocery"}, rowIds(typeRowsOfRows(rows)))
		assert.Contains(t, warnings, incompleteSearchIssue())
	})

	t.Run("a space search whose types cannot be read fails", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		fx.recordTypeLookups(testSpaceId)

		// when
		_, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "grocery"}, 0, 25)

		// then
		require.ErrorIs(t, err, errTypeRead)
	})

	t.Run("a cancelled search stops the lookup", func(t *testing.T) {
		// given
		fx := searchSetup(t)
		fx.addGroceryType(t, testSpaceId)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()

		// when
		_, _, _, _, err := fx.GlobalSearchObjects(cancelled, v2model.SearchRequest{Query: "grocery"}, 0, 25)

		// then
		require.ErrorIs(t, err, context.Canceled)
	})
}

// weakNameHits answers every name search with one more hit: a doc the index
// does not hold, scoring under the store's floor, with highlight ranges only
// when highlighted is set (as SearchDocs would read them).
type weakNameHits struct {
	ftsearch.FTSearch
	doc         *ftsearch.DocumentMatch
	highlighted bool
}

func (w weakNameHits) SearchNames(spaceId, query string, limit int) ([]*ftsearch.DocumentMatch, error) {
	docs, err := w.FTSearch.SearchNames(spaceId, query, limit)
	weak := *w.doc
	return append(docs, &weak), err
}

func (w weakNameHits) SearchDocs(spaceId, query string, docIds []string) ([]*ftsearch.DocumentMatch, error) {
	docs, err := w.FTSearch.SearchDocs(spaceId, query, docIds)
	if w.highlighted && slices.Contains(docIds, w.doc.ID) {
		lit := *w.doc
		lit.Fragments = map[string]*ftsearch.Highlight{"Text": {Text: "errand", Ranges: [][]int{{0, 6}}}}
		docs = append(docs, &lit)
	}
	return docs, err
}

// A name hit under the store's near-zero score floor counts only with
// highlight ranges, as for object names; one that does not count neither
// serves its type nor suppresses the substring fallback.
func TestV2SearchTypeNameHitsPassTheScoreGate(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, highlighted bool) *v2Fixture {
		fx := searchSetup(t)
		// Weekly plan: its plural gets the weak hit
		fx.addSearchType(t, testSpaceId, "type-weekly", "ot-6650aa0c7e1f4b2d9c3e5a82", "weekly_plan", "Weekly plan", "Weekly plans", nil)
		// Errand list: named with the query, not indexed yet
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("type-errand"),
			bundle.RelationKeyName:           domain.String("Errand list"),
			bundle.RelationKeyUniqueKey:      domain.String("ot-6650aa0c7e1f4b2d9c3e5a83"),
			bundle.RelationKeyApiObjectKey:   domain.String("errand_list"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
		}})
		doc := &ftsearch.DocumentMatch{
			ID:      domain.NewObjectPathWithRelation("type-weekly", bundle.RelationKeyPluralName.String()).String(),
			SpaceId: testSpaceId,
			Score:   0.01,
		}
		fx.objectStore.WrapFullText(func(engine ftsearch.FTSearch) ftsearch.FTSearch {
			return weakNameHits{FTSearch: engine, doc: doc, highlighted: highlighted}
		})
		return fx
	}
	scopes := map[string]func(fx *v2Fixture) ([]v2model.ObjectRow, error){
		"space search": func(fx *v2Fixture) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "errand"}, 0, 25)
			return rows, err
		},
		"global search": func(fx *v2Fixture) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "errand"}, 0, 25)
			return rows, err
		},
	}
	for scope, search := range scopes {
		t.Run(scope+": a weak hit without highlights is no hit, and the name substring is found", func(t *testing.T) {
			// given
			fx := setup(t, false)

			// when
			rows, err := search(fx)

			// then
			require.NoError(t, err)
			assert.Equal(t, []string{"type-errand"}, rowIds(typeRowsOfRows(rows)))
		})

		t.Run(scope+": a weak hit with highlight ranges counts", func(t *testing.T) {
			// given
			fx := setup(t, true)

			// when
			rows, err := search(fx)

			// then: the hit serves its type, so no fallback runs
			require.NoError(t, err)
			assert.Equal(t, []string{"type-weekly"}, rowIds(typeRowsOfRows(rows)))
		})
	}
}

// The substring fallback is the store's own case-insensitive matcher, which
// folds Unicode case: a final sigma matches a capital one.
func TestV2SearchTypeFallbackFoldsUnicodeCase(t *testing.T) {
	ctx := context.Background()
	scopes := map[string]func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error){
		"space search": func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: query}, 0, 25)
			return rows, err
		},
		"global search": func(fx *v2Fixture, query string) ([]v2model.ObjectRow, error) {
			rows, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: query}, 0, 25)
			return rows, err
		},
	}
	for scope, search := range scopes {
		t.Run(scope, func(t *testing.T) {
			// given: two types the index has not caught up with
			fx := searchSetup(t)
			fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
				{
					bundle.RelationKeyId:             domain.String("type-a-typos"),
					bundle.RelationKeyName:           domain.String("Τύπος"),
					bundle.RelationKeyUniqueKey:      domain.String("ot-6650aa0c7e1f4b2d9c3e5a84"),
					bundle.RelationKeyApiObjectKey:   domain.String("typos"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
				},
				{
					bundle.RelationKeyId:             domain.String("type-b-kosmos"),
					bundle.RelationKeyName:           domain.String("ΚΟΣΜΟΣ"),
					bundle.RelationKeyUniqueKey:      domain.String("ot-6650aa0c7e1f4b2d9c3e5a85"),
					bundle.RelationKeyApiObjectKey:   domain.String("kosmos"),
					bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
				},
			})

			// when
			capital, err := search(fx, "ΟΣ")
			require.NoError(t, err)
			final, err := search(fx, "μος")
			require.NoError(t, err)

			// then
			assert.Equal(t, []string{"type-a-typos", "type-b-kosmos"}, rowIds(typeRowsOfRows(capital)))
			assert.Equal(t, []string{"type-b-kosmos"}, rowIds(typeRowsOfRows(final)))
		})
	}
}

// The name search reads its doc budget in rounds; a result larger than the
// first round is read in full, and pages as one list.
func TestV2SearchTypeRowsAcrossNameSearchRounds(t *testing.T) {
	ctx := context.Background()
	n := objectstore.NameHitsFirstBudget + 1

	// given: more matching types than the first round reads, no matching
	// object
	fx := searchSetup(t)
	objects := make([]objectstore.TestObject, 0, n)
	batcher := fx.objectStore.FullText.NewAutoBatcher()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("type-project-%04d", i)
		objects = append(objects, objectstore.TestObject{
			bundle.RelationKeyId:             domain.String(id),
			bundle.RelationKeyName:           domain.String(fmt.Sprintf("Project %04d", i)),
			bundle.RelationKeyUniqueKey:      domain.String(fmt.Sprintf("ot-6650aa0c7e1f4b2d9c%06d", i)),
			bundle.RelationKeyApiObjectKey:   domain.String(fmt.Sprintf("project_%04d", i)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
		})
		require.NoError(t, batcher.UpsertDoc(ftsearch.SearchDoc{
			Id:      domain.NewObjectPathWithRelation(id, bundle.RelationKeyName.String()).String(),
			SpaceId: testSpaceId,
			Title:   fmt.Sprintf("Project %04d", i),
		}))
	}
	_, err := batcher.Finish()
	require.NoError(t, err)
	fx.objectStore.AddObjects(t, testSpaceId, objects)
	limit := objectstore.NameHitsFirstBudget

	for scope, search := range map[string]func(offset int) ([]v2model.ObjectRow, int, bool, error){
		"space search": func(offset int) ([]v2model.ObjectRow, int, bool, error) {
			rows, total, hasMore, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "project"}, offset, limit)
			return rows, total, hasMore, err
		},
		"global search": func(offset int) ([]v2model.ObjectRow, int, bool, error) {
			rows, total, hasMore, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: "project"}, offset, limit)
			return rows, total, hasMore, err
		},
	} {
		// when
		first, firstTotal, firstMore, err := search(0)
		require.NoError(t, err, scope)
		second, secondTotal, secondMore, err := search(limit)
		require.NoError(t, err, scope)

		// then
		assert.Len(t, first, limit, scope)
		assert.Len(t, second, 1, scope)
		assert.Equal(t, n, firstTotal, scope)
		assert.Equal(t, n, secondTotal, scope)
		assert.True(t, firstMore, scope)
		assert.False(t, secondMore, scope)
		seen := map[string]bool{}
		for _, row := range append(first, second...) {
			assert.Equal(t, typeRowKind, row.Kind, scope)
			seen[row.Id] = true
		}
		assert.Len(t, seen, n, scope)
	}
}

// A page with no matching type at an offset near MaxInt asks the store for
// a saturated object limit, never a wrapped one.
func TestV2SpaceSearchSaturatesObjectLookahead(t *testing.T) {
	ctx := context.Background()
	for _, offset := range []int{math.MaxInt - 1, math.MaxInt} {
		// given: matching objects, no matching type
		fx := searchSetup(t)
		fx.addSearchObject(t, testSpaceId, "run", "Grocery run", "type-page", 6000)
		log := fx.recordQueries()

		// when
		rows, _, hasMore, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "grocery"}, offset, 1)

		// then
		require.NoError(t, err)
		assert.Empty(t, rows)
		assert.False(t, hasMore)
		var limits []int
		for _, q := range log.queries {
			if q.TextQuery != "" {
				limits = append(limits, q.Limit)
			}
		}
		assert.Equal(t, []int{math.MaxInt}, limits, "offset %d", offset)
	}
}

// A type row's key is the one spelling that selects that type: the search
// type channel lists its objects, and a create with it makes one, even
// where the display name would select another type (a key wins over a
// name) or several (two types share a name).
func TestV2SearchTypeRowKeySelectsTheType(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) *v2Fixture {
		fx := searchSetup(t)
		// the built-in Task, installed
		fx.addSearchType(t, testSpaceId, "type-task", "ot-task", "", "Task", "Tasks", nil)
		// a custom type NAMED task, keyed otherwise
		fx.addSearchType(t, testSpaceId, "type-shopping", "ot-6650aa0c7e1f4b2d9c3e5a74", "shopping_task", "task", "Shopping tasks", nil)
		// two custom types sharing a display name
		fx.addSearchType(t, testSpaceId, "type-errand-home", "ot-6650aa0c7e1f4b2d9c3e5a75", "errand_home", "Errand", "", nil)
		fx.addSearchType(t, testSpaceId, "type-errand-work", "ot-6650aa0c7e1f4b2d9c3e5a76", "errand_work", "Errand", "", nil)
		fx.addSearchObject(t, testSpaceId, "buy-milk", "Buy milk", "type-shopping", 1000)
		fx.addSearchObject(t, testSpaceId, "fix-door", "Fix door", "type-errand-home", 1000)
		fx.addSearchObject(t, testSpaceId, "file-taxes", "File taxes", "type-errand-work", 1000)
		return fx
	}
	keyOf := func(t *testing.T, rows []v2model.ObjectRow, id string) string {
		t.Helper()
		for _, row := range typeRowsOfRows(rows) {
			if row.Id == id {
				return row.Key
			}
		}
		require.Failf(t, "no type row", "%s", id)
		return ""
	}

	for _, c := range []struct {
		query, typeId, key, uniqueKey, objectId string
	}{
		{"task", "type-shopping", "shopping_task", "ot-6650aa0c7e1f4b2d9c3e5a74", "buy-milk"},
		{"errand", "type-errand-home", "errand_home", "ot-6650aa0c7e1f4b2d9c3e5a75", "fix-door"},
		{"errand", "type-errand-work", "errand_work", "ot-6650aa0c7e1f4b2d9c3e5a76", "file-taxes"},
	} {
		t.Run(c.typeId, func(t *testing.T) {
			// given
			fx := setup(t)
			rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: c.query}, 0, 25)
			require.NoError(t, err)
			key := keyOf(t, rows, c.typeId)
			require.Equal(t, c.key, key)
			captured := fx.expectCreate("newObj")
			fx.expectEtagRead("newObj")

			// when
			listed, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Type: key}, 0, 25)
			require.NoError(t, err)
			_, err = fx.CreateObject(ctx, testSpaceId, []byte(`{"type":"`+key+`","name":"New"}`), false, false)
			require.NoError(t, err)

			// then
			assert.Equal(t, []string{c.objectId}, rowIds(listed))
			require.NotNil(t, *captured)
			assert.Equal(t, []string{c.uniqueKey}, (*captured).ObjectTypes)
		})
	}

	t.Run("the display name task would select the built-in Task instead", func(t *testing.T) {
		// given
		fx := setup(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		_, err := fx.CreateObject(ctx, testSpaceId, []byte(`{"type":"task","name":"New"}`), false, false)

		// then
		require.NoError(t, err)
		require.NotNil(t, *captured)
		assert.Equal(t, []string{"ot-task"}, (*captured).ObjectTypes)
	})
}

// A legacy type whose slug equals another live type's stored key serves its
// own stored key instead (the stored key wins the spelling), and that key
// lists and creates the legacy type, not the other.
func TestV2SearchTypeRowKeyWhenSlugShadowsStoredKey(t *testing.T) {
	ctx := context.Background()

	// given
	fx := searchSetup(t)
	fx.addSearchType(t, testSpaceId, "type-other", "ot-errand", "", "Other", "", nil)
	fx.addSearchType(t, testSpaceId, "type-legacy", "ot-6650aa0c7e1f4b2d9c3e5a77", "errand", "Chore list", "", nil)
	fx.addSearchObject(t, testSpaceId, "legacy-obj", "Sweep", "type-legacy", 1000)
	fx.addSearchObject(t, testSpaceId, "other-obj", "Paint", "type-other", 1000)

	// when
	rows, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: "chore list"}, 0, 25)
	require.NoError(t, err)
	var key string
	for _, row := range typeRowsOfRows(rows) {
		if row.Id == "type-legacy" {
			key = row.Key
		}
	}
	require.Equal(t, "6650aa0c7e1f4b2d9c3e5a77", key, "the slug errand is the other type's stored key")
	captured := fx.expectCreate("newObj")
	fx.expectEtagRead("newObj")
	listed, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Type: key}, 0, 25)
	require.NoError(t, err)
	_, err = fx.CreateObject(ctx, testSpaceId, []byte(`{"type":"`+key+`","name":"New"}`), false, false)
	require.NoError(t, err)

	// then
	assert.Equal(t, []string{"legacy-obj"}, rowIds(listed))
	require.NotNil(t, *captured)
	assert.Equal(t, []string{"ot-6650aa0c7e1f4b2d9c3e5a77"}, (*captured).ObjectTypes)
}

// A key decided from a partial collision set could name another type, so a
// space whose collision read was skipped serves none of its types, and the
// result says it is incomplete.
func TestV2GlobalSearchOmitsTypesWhoseKeyCannotBeVerified(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) *v2Fixture {
		// the legacy type's slug errand is the other type's stored key
		fx := searchSetup(t)
		fx.registerSpace(t, realSpaceTracker)
		fx.addSearchType(t, realSpaceTracker, "type-other", "ot-errand", "", "Other", "", nil)
		fx.addSearchType(t, realSpaceTracker, "type-legacy", "ot-6650aa0c7e1f4b2d9c3e5a77", "errand", "Chore list", "", nil)
		fx.addSearchType(t, testSpaceId, "type-chart", "ot-6650aa0c7e1f4b2d9c3e5a78", "chore_chart", "Chore chart", "", nil)
		return fx
	}
	req := v2model.SearchRequest{Query: "chore list"}

	t.Run("with its collision read the legacy type serves its stored key", func(t *testing.T) {
		// given
		fx := setup(t)

		// when
		rows, _, _, warnings, err := fx.GlobalSearchObjects(ctx, req, 0, 25)

		// then
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, typeRowsOfRows(rows), v2model.ObjectRow{Id: "type-legacy", Name: "Chore list", Kind: typeRowKind,
			Key: "6650aa0c7e1f4b2d9c3e5a77", SpaceId: "bugaxa"})
	})

	t.Run("without it, the space's types are left out and the result is incomplete", func(t *testing.T) {
		// given
		fx := setup(t)
		fx.Service.store = typeLookupStore{ObjectStore: fx.Service.store, log: &typeLookupLog{}, failClaimantsIn: realSpaceTracker}

		// when
		rows, _, _, warnings, err := fx.GlobalSearchObjects(ctx, req, 0, 25)

		// then: the other space's type is served, the legacy type is not
		// served under errand or at all
		require.NoError(t, err)
		assert.Equal(t, []string{"type-chart"}, rowIds(typeRowsOfRows(rows)))
		assert.Equal(t, []v2model.Issue{incompleteSearchIssue()}, warnings)
	})
}

// A search cancelled while its name search runs starts no further store
// read: neither the hit records, nor the substring fallback, nor the
// collision read.
func TestV2SearchTypeLookupStopsWhenCancelled(t *testing.T) {
	for scope, search := range map[string]func(fx *v2Fixture, ctx context.Context, query string) error{
		"space search": func(fx *v2Fixture, ctx context.Context, query string) error {
			_, _, _, _, err := fx.SearchObjects(ctx, testSpaceId, v2model.SearchRequest{Query: query}, 0, 25)
			return err
		},
		"global search": func(fx *v2Fixture, ctx context.Context, query string) error {
			_, _, _, _, err := fx.GlobalSearchObjects(ctx, v2model.SearchRequest{Query: query}, 0, 25)
			return err
		},
	} {
		for _, query := range []string{"grocery", "zqxv"} {
			t.Run(scope+": "+query, func(t *testing.T) {
				// given: a hit (grocery) or a miss that would fall back (zqxv)
				fx := searchSetup(t)
				fx.addGroceryType(t, testSpaceId)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				log := &typeLookupLog{}
				fx.Service.store = typeLookupStore{ObjectStore: fx.Service.store, log: log, afterNameSearch: cancel}

				// when
				err := search(fx, ctx, query)

				// then
				require.ErrorIs(t, err, context.Canceled)
				assert.Len(t, log.nameSearches, 1)
				assert.Zero(t, log.typeReads, "no type record read starts")
			})
		}
	}
}
