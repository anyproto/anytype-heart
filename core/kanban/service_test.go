package kanban

import (
	"context"
	"io/ioutil"
	"os"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/globalsign/mgo/bson"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spacecore/typeprovider/mock_typeprovider"
)

func Test_GrouperTags(t *testing.T) {
	const spaceId = "space1"
	tmpDir, _ := ioutil.TempDir("", "")
	defer os.RemoveAll(tmpDir)

	a := new(app.App)
	tp := mock_typeprovider.NewMockSmartBlockTypeProvider(t)
	tp.EXPECT().Name().Return("typeprovider")
	tp.EXPECT().Init(a).Return(nil)

	objectStore := objectstore.NewStoreFixture(t)

	objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
		{
			bundle.RelationKeyId:             domain.String("tag1"),
			bundle.RelationKeyUniqueKey:      domain.String("rel-tag"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
			bundle.RelationKeySpaceId:        domain.String(spaceId),
		},
	})

	kanbanSrv := New()
	err := a.Register(objectStore).
		Register(kanbanSrv).
		Register(tp).
		Start(context.Background())
	require.NoError(t, err)

	store := objectStore.SpaceIndex(spaceId)

	require.NoError(t, store.UpdateObjectDetails(context.Background(), "rel-tag", domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:             domain.String("rel-tag"),
		bundle.RelationKeyRelationKey:    domain.String("tag"),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
		bundle.RelationKeyType:           domain.String(bundle.TypeKeyRelation.URL()),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
	})))

	idTag1 := bson.NewObjectId().Hex()
	idTag2 := bson.NewObjectId().Hex()
	idTag3 := bson.NewObjectId().Hex()

	require.NoError(t, store.UpdateObjectDetails(context.Background(), idTag1, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:             domain.String(idTag1),
		bundle.RelationKeyRelationKey:    domain.String("tag"),
		bundle.RelationKeyType:           domain.String(bundle.TypeKeyRelationOption.URL()),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
	})))

	require.NoError(t, store.UpdateObjectDetails(context.Background(), idTag2, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:             domain.String(idTag2),
		bundle.RelationKeyRelationKey:    domain.String("tag"),
		bundle.RelationKeyType:           domain.String(bundle.TypeKeyRelationOption.URL()),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
	})))
	require.NoError(t, store.UpdateObjectDetails(context.Background(), idTag3, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:             domain.String(idTag3),
		bundle.RelationKeyRelationKey:    domain.String("tag"),
		bundle.RelationKeyType:           domain.String(bundle.TypeKeyRelationOption.URL()),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
	})))

	id1 := bson.NewObjectId().Hex()
	id2 := bson.NewObjectId().Hex()
	id3 := bson.NewObjectId().Hex()
	id4 := bson.NewObjectId().Hex()

	require.NoError(t, store.UpdateObjectDetails(context.Background(), id1, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{"name": domain.String("one")})))

	require.NoError(t, store.UpdateObjectDetails(context.Background(), id2, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		"name": domain.String("two"),
		"tag":  domain.StringList([]string{idTag1}),
	})))

	require.NoError(t, store.UpdateObjectDetails(context.Background(), id3, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		"name": domain.String("three"),
		"tag":  domain.StringList([]string{idTag1, idTag2, idTag3}),
	})))

	require.NoError(t, store.UpdateObjectDetails(context.Background(), id4, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		"name": domain.String("four"),
		"tag":  domain.StringList([]string{idTag1, idTag3}),
	})))

	grouper, err := kanbanSrv.Grouper(spaceId, "tag")
	require.NoError(t, err)
	err = grouper.InitGroups(spaceId, nil)
	require.NoError(t, err)
	groups, err := grouper.MakeDataViewGroups()
	require.NoError(t, err)
	require.Len(t, groups, 6)

	f := &database.Filters{FilterObj: database.FilterEq{Key: "name", Cond: 1, Value: domain.String("three")}}
	err = grouper.InitGroups(spaceId, f)
	require.NoError(t, err)
	groups, err = grouper.MakeDataViewGroups()
	require.NoError(t, err)
	require.Len(t, groups, 5)
}

type statusOption struct {
	id, name, orderId string
	created           int64
}

// newStatusBoard is a real kanban service over a store fixture holding a
// status property "stage" and the given options, added in the order given.
func newStatusBoard(t *testing.T, options []statusOption) (Service, *objectstore.StoreFixture) {
	const spaceId = "space1"
	a := new(app.App)
	tp := mock_typeprovider.NewMockSmartBlockTypeProvider(t)
	tp.EXPECT().Name().Return("typeprovider")
	tp.EXPECT().Init(a).Return(nil)
	objectStore := objectstore.NewStoreFixture(t)
	kanbanSrv := New()
	require.NoError(t, a.Register(objectStore).Register(kanbanSrv).Register(tp).Start(context.Background()))

	store := objectStore.SpaceIndex(spaceId)
	require.NoError(t, store.UpdateObjectDetails(context.Background(), "rel-stage", domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:             domain.String("rel-stage"),
		bundle.RelationKeyUniqueKey:      domain.String("rel-stage"),
		bundle.RelationKeyRelationKey:    domain.String("stage"),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		bundle.RelationKeyType:           domain.String(bundle.TypeKeyRelation.URL()),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
	})))
	for _, option := range options {
		details := map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:             domain.String(option.id),
			bundle.RelationKeyName:           domain.String(option.name),
			bundle.RelationKeyRelationKey:    domain.String("stage"),
			bundle.RelationKeyType:           domain.String(bundle.TypeKeyRelationOption.URL()),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
		}
		if option.orderId != "" {
			details[bundle.RelationKeyOrderId] = domain.String(option.orderId)
		}
		if option.created != 0 {
			details[bundle.RelationKeyCreatedDate] = domain.Int64(option.created)
		}
		require.NoError(t, store.UpdateObjectDetails(context.Background(), option.id, domain.NewDetailsFromMap(details)))
	}
	return kanbanSrv, objectStore
}

func statusColumns(t *testing.T, kanbanSrv Service) []string {
	t.Helper()
	ids, _ := statusColumnsAndFilters(t, kanbanSrv)
	return ids
}

// statusColumnsAndFilters is each column's group id and the option id its
// card filter takes (the status value), which must be the same option.
func statusColumnsAndFilters(t *testing.T, kanbanSrv Service) (ids, filters []string) {
	t.Helper()
	grouper, err := kanbanSrv.Grouper("space1", "stage")
	require.NoError(t, err)
	require.NoError(t, grouper.InitGroups("space1", nil))
	groups, err := grouper.MakeDataViewGroups()
	require.NoError(t, err)
	for _, group := range groups {
		ids = append(ids, group.Id)
		filters = append(filters, group.GetStatus().GetId())
	}
	return ids, filters
}

// Test_GrouperStatusOrder: a select board with no stored group order shows its
// ranked columns in option order (by orderId), the unranked ones after them,
// with the no-value column first.
func Test_GrouperStatusOrder(t *testing.T) {
	// given: a status declared Suggested, Upcoming, Watched (orderIds a, b,
	// c, added to the store out of that order), an option the app created
	// without an orderId, and a later twin of "Upcoming"
	kanbanSrv, objectStore := newStatusBoard(t, []statusOption{
		{id: "opt-watched", name: "Watched", orderId: "c"},
		{id: "opt-dropped", name: "Dropped"},
		{id: "opt-upcoming-twin", name: "Upcoming", orderId: "d"},
		{id: "opt-suggested", name: "Suggested", orderId: "a"},
		{id: "opt-upcoming", name: "Upcoming", orderId: "b"},
	})

	// then: the twin's name is one column
	require.Equal(t, []string{"empty", "opt-suggested", "opt-upcoming", "opt-watched", "opt-dropped"}, statusColumns(t, kanbanSrv))

	t.Run("a reorder in the app moves the column", func(t *testing.T) {
		store := objectStore.SpaceIndex("space1")
		details, err := store.GetDetails("opt-watched")
		require.NoError(t, err)
		details.SetString(bundle.RelationKeyOrderId, "0")
		require.NoError(t, store.UpdateObjectDetails(context.Background(), "opt-watched", details))

		require.Equal(t, []string{"empty", "opt-watched", "opt-suggested", "opt-upcoming", "opt-dropped"}, statusColumns(t, kanbanSrv))
	})
}

// Test_GrouperStatusUnrankedFollowsThePicker: columns of options nobody
// ranked come in the order the app's option picker lists them (newest
// first, then by id), not by name or by option id.
func Test_GrouperStatusUnrankedFollowsThePicker(t *testing.T) {
	kanbanSrv, _ := newStatusBoard(t, []statusOption{
		{id: "opt-c", name: "Alpha", created: 200},
		{id: "opt-a", name: "Zulu", created: 100},
		{id: "opt-b", name: "Mike", created: 300},
		{id: "opt-e", name: "Same time e", created: 50},
		{id: "opt-d", name: "Same time d", created: 50},
	})

	require.Equal(t, []string{"empty", "opt-b", "opt-c", "opt-a", "opt-d", "opt-e"}, statusColumns(t, kanbanSrv))
}

// Test_GrouperStatusTwinKeepsItsGroup: of two options sharing a name, the one
// that carried the column before still carries it after its twin is ranked
// ahead of it. The group id is the column's filter value and the key its
// hidden/color settings are stored under; display order must not move it.
func Test_GrouperStatusTwinKeepsItsGroup(t *testing.T) {
	kanbanSrv, objectStore := newStatusBoard(t, []statusOption{
		{id: "opt-done-a", name: "Done"},
		{id: "opt-doing", name: "Doing", orderId: "m"},
		{id: "opt-done-b", name: "Done"},
	})
	columnsAre := func(want ...string) {
		t.Helper()
		ids, filters := statusColumnsAndFilters(t, kanbanSrv)
		require.Equal(t, want, ids, "group ids")
		// the no-value column filters on no option; every other column on
		// the option its id names
		require.Equal(t, append([]string{""}, want[1:]...), filters, "card filters")
	}
	columnsAre("empty", "opt-doing", "opt-done-a")

	// when: the second "Done" is ranked first
	store := objectStore.SpaceIndex("space1")
	details, err := store.GetDetails("opt-done-b")
	require.NoError(t, err)
	details.SetString(bundle.RelationKeyOrderId, "a")
	require.NoError(t, store.UpdateObjectDetails(context.Background(), "opt-done-b", details))

	// then: the column moves to the twin's rank and keeps its group id and
	// its card filter
	columnsAre("empty", "opt-done-a", "opt-doing")

	t.Run("deleting the carrying twin hands the column to the other", func(t *testing.T) {
		require.NoError(t, store.DeleteDetails(context.Background(), []string{"opt-done-a"}))
		columnsAre("empty", "opt-done-b", "opt-doing")
	})
}

// Test_GrouperStatusRankTieBreak: options with the same orderId (two devices
// ranking at once) break the tie as the app's option picker does: newest
// first, then by id.
func Test_GrouperStatusRankTieBreak(t *testing.T) {
	kanbanSrv, _ := newStatusBoard(t, []statusOption{
		{id: "opt-1", name: "Old", orderId: "m", created: 100},
		{id: "opt-2", name: "New", orderId: "m", created: 200},
		{id: "opt-4", name: "Same time z", orderId: "m", created: 50},
		{id: "opt-3", name: "Same time y", orderId: "m", created: 50},
	})

	require.Equal(t, []string{"empty", "opt-2", "opt-1", "opt-3", "opt-4"}, statusColumns(t, kanbanSrv))
}
