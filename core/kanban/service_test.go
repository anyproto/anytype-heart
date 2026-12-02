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

// Test_GrouperStatusOrder: a select board with no stored group order shows its
// columns in option order — by orderId, options without one after, then by
// name — with the no-value column first. The store lists options in no
// defined order, so without the sort the columns came in whatever order the
// index returned them.
func Test_GrouperStatusOrder(t *testing.T) {
	const spaceId = "space1"
	a := new(app.App)
	tp := mock_typeprovider.NewMockSmartBlockTypeProvider(t)
	tp.EXPECT().Name().Return("typeprovider")
	tp.EXPECT().Init(a).Return(nil)
	objectStore := objectstore.NewStoreFixture(t)
	kanbanSrv := New()
	require.NoError(t, a.Register(objectStore).Register(kanbanSrv).Register(tp).Start(context.Background()))

	// given: a status declared Suggested, Upcoming, Watched (orderIds a, b,
	// c, added to the store out of that order), an option the app created
	// without an orderId, and a later twin of "Upcoming"
	store := objectStore.SpaceIndex(spaceId)
	require.NoError(t, store.UpdateObjectDetails(context.Background(), "rel-stage", domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyId:             domain.String("rel-stage"),
		bundle.RelationKeyUniqueKey:      domain.String("rel-stage"),
		bundle.RelationKeyRelationKey:    domain.String("stage"),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		bundle.RelationKeyType:           domain.String(bundle.TypeKeyRelation.URL()),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
	})))
	for _, option := range []struct{ id, name, orderId string }{
		{"opt-watched", "Watched", "c"},
		{"opt-dropped", "Dropped", ""},
		{"opt-upcoming-twin", "Upcoming", "d"},
		{"opt-suggested", "Suggested", "a"},
		{"opt-upcoming", "Upcoming", "b"},
	} {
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
		require.NoError(t, store.UpdateObjectDetails(context.Background(), option.id, domain.NewDetailsFromMap(details)))
	}

	// when
	grouper, err := kanbanSrv.Grouper(spaceId, "stage")
	require.NoError(t, err)
	require.NoError(t, grouper.InitGroups(spaceId, nil))
	groups, err := grouper.MakeDataViewGroups()
	require.NoError(t, err)

	// then: the twin's name is one column, carried by the first in option order
	require.Equal(t, []string{"empty", "opt-suggested", "opt-upcoming", "opt-watched", "opt-dropped"}, GroupsToStrSlice(groups))

	t.Run("a reorder in the app moves the column", func(t *testing.T) {
		details, err := store.GetDetails("opt-watched")
		require.NoError(t, err)
		details.SetString(bundle.RelationKeyOrderId, "0")
		require.NoError(t, store.UpdateObjectDetails(context.Background(), "opt-watched", details))

		require.NoError(t, grouper.InitGroups(spaceId, nil))
		groups, err := grouper.MakeDataViewGroups()
		require.NoError(t, err)
		require.Equal(t, []string{"empty", "opt-watched", "opt-suggested", "opt-upcoming", "opt-dropped"}, GroupsToStrSlice(groups))
	})
}
