package accountobject

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-store/v2/anyenc"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/globalsign/mgo/bson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/editor/storestate"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/block/source"
	"github.com/anyproto/anytype-heart/core/block/source/mock_source"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/util/metricsid"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

var ctx = context.Background()

type fixture struct {
	*accountObject
	source  *mock_source.MockStore
	storeFx *objectstore.StoreFixture
	db      anystore.DB
	// pushed counts the changes the account Object pushed
	pushed int
}

func newFixture(t *testing.T, isNewAccount bool, prepareDb func(db anystore.DB)) *fixture {
	return newFixtureWithConfig(t, isNewAccount, prepareDb, nil)
}

// newFixtureWithConfig lets a test prepare the config for the account the
// fixture makes, before the account Object is initialized.
func newFixtureWithConfig(t *testing.T, isNewAccount bool, prepareDb func(db anystore.DB), prepareConfig func(cfg *config.Config, accountId string)) *fixture {
	ctx := context.Background()
	cfg := config.New(config.WithNewAccount(isNewAccount))
	db, err := anystore.Open(ctx, filepath.Join(t.TempDir(), "crdt.db"), nil)
	require.NoError(t, err)
	if prepareDb != nil {
		prepareDb(db)
	}
	t.Cleanup(func() {
		err := db.Close()
		require.NoError(t, err)
	})
	sb := smarttest.New("accountId1")
	indexStore := objectstore.NewStoreFixture(t).SpaceIndex("spaceId")
	keys, err := accountdata.NewRandom()
	require.NoError(t, err)
	if prepareConfig != nil {
		prepareConfig(cfg, keys.SignKey.GetPublic().Account())
	}
	object := New(sb, keys, indexStore, nil, nil, db, cfg)
	fx := &fixture{
		storeFx:       objectstore.NewStoreFixture(t),
		db:            db,
		accountObject: object.(*accountObject),
	}
	source := mock_source.NewMockStore(t)
	source.EXPECT().ReadStoreDoc(ctx, mock.Anything, mock.Anything).Return(nil)
	source.EXPECT().PushStoreChange(mock.Anything, mock.Anything).RunAndReturn(fx.applyToStore).Maybe()
	source.EXPECT().SetPushChangeHook(mock.Anything)
	fx.source = source

	err = object.Init(&smartblock.InitContext{
		Ctx:    ctx,
		Source: source,
		Doc:    state.NewDoc("accountId1", nil),
	})
	require.NoError(t, err)

	return fx
}

func (fx *fixture) applyToStore(ctx context.Context, params source.PushStoreChangeParams) (string, error) {
	changeId := bson.NewObjectId().Hex()
	tx, err := params.State.NewTx(ctx)
	if err != nil {
		return "", fmt.Errorf("new tx: %w", err)
	}
	order := storestate.LexId.Next("")
	err = tx.ApplyChangeSet(storestate.ChangeSet{
		Id:        changeId,
		Order:     order,
		Changes:   params.Changes,
		Creator:   "creator",
		Timestamp: params.Time.Unix(),
	})
	if err != nil {
		return "", errors.Join(tx.Rollback(), fmt.Errorf("apply change set: %w", err))
	}
	err = tx.Commit()
	if err != nil {
		return "", err
	}
	fx.pushed++
	fx.onUpdate()
	return changeId, nil
}

func assertBlock(t *testing.T, st state.Doc, id string) {
	found := false
	st.Iterate(func(b simple.Block) (isContinue bool) {
		if b.Model().Id == id {
			found = true
			return false
		}
		return true
	})
	require.True(t, found)
}

func makeStoreContent(m map[string]any) source.PushChangeParams {
	changes := make([]*pb.ChangeContent, 0, len(m))
	for k, v := range m {
		changes = append(changes, &pb.ChangeContent{
			&pb.ChangeContentValueOfDetailsSet{DetailsSet: &pb.ChangeDetailsSet{
				Key:   k,
				Value: pbtypes.InterfaceToValue(v),
			},
			},
		})
	}
	return source.PushChangeParams{Changes: changes}
}

func (fx *fixture) assertStateValue(t *testing.T, val any, extract func(str *domain.Details) any) {
	require.Equal(t, val, extract(fx.SmartBlock.NewState().CombinedDetails()))
}

func TestAccountNew(t *testing.T) {
	fx := newFixture(t, true, nil)
	expectedId, err := metricsid.DeriveMetricsId(fx.keys.SignKey)
	require.NoError(t, err)
	st := fx.SmartBlock.NewState()
	assertBlock(t, st, "accountId1")
	assertBlock(t, st, "title")
	assertBlock(t, st, "header")
	assertBlock(t, st, "identity")
	res, err := fx.IsIconMigrated()
	require.NoError(t, err)
	require.True(t, res)
	id, err := fx.GetAnalyticsId()
	require.NoError(t, err)
	fmt.Println(id)
	require.Equal(t, expectedId, id)
}

// A start that finishes an interrupted AccountCreate is not a new account
// for the config, and it is the one that has to write the first change: the
// creation marker is cleared right after it.
func TestResumedAccountCreatePushesTheInitialChange(t *testing.T) {
	markCreating := func(cfg *config.Config, accountId string) {
		require.NoError(t, cfg.SetAccountCreationInProgress(accountId, true))
	}
	type want struct {
		pushed      int
		analyticsId bool
	}
	for _, tc := range []struct {
		name          string
		prepareConfig func(cfg *config.Config, accountId string)
		prepareDb     func(db anystore.DB)
		want          want
	}{
		{
			name:          "the creation was interrupted before the Object was initialized",
			prepareConfig: markCreating,
			want:          want{pushed: 1, analyticsId: true},
		},
		{
			name:          "an earlier resume left a document with its id only",
			prepareConfig: markCreating,
			prepareDb: func(db anystore.DB) {
				tx, _ := db.WriteTx(ctx)
				coll, err := db.CreateCollection(tx.Context(), "accountId1"+collectionName)
				require.NoError(t, err)
				require.NoError(t, coll.Insert(tx.Context(), anyenc.MustParseJson(fmt.Sprintf(`{"id":"%s"}`, accountDocumentId))))
				require.NoError(t, tx.Commit())
			},
			want: want{pushed: 1, analyticsId: true},
		},
		{
			name: "an existing account without the marker pushes nothing",
			want: want{pushed: 0, analyticsId: false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given / when
			fx := newFixtureWithConfig(t, false, tc.prepareDb, tc.prepareConfig)

			// then
			analyticsId, err := fx.GetAnalyticsId()
			require.NoError(t, err)
			got := want{pushed: fx.pushed, analyticsId: analyticsId != ""}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAccountOldInitWithData(t *testing.T) {
	fx := newFixture(t, false, func(db anystore.DB) {
		tx, _ := db.WriteTx(ctx)
		coll, err := db.CreateCollection(tx.Context(), "accountId1"+collectionName)
		require.NoError(t, err)
		err = coll.Insert(tx.Context(), anyenc.MustParseJson(fmt.Sprintf(`{"id":"%s","analyticsId":"%s","%s":"true","name":"Anna","description":"Molly"}`, accountDocumentId, "analyticsId", iconMigrationKey)))
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
	})
	st := fx.SmartBlock.NewState()
	assertBlock(t, st, "accountId1")
	assertBlock(t, st, "title")
	assertBlock(t, st, "header")
	assertBlock(t, st, "identity")
	res, err := fx.IsIconMigrated()
	require.NoError(t, err)
	require.True(t, res)
	id, err := fx.GetAnalyticsId()
	require.NoError(t, err)
	require.Equal(t, "analyticsId", id)
	fx.assertStateValue(t, "Anna", func(str *domain.Details) any {
		return str.GetString("name")
	})
	fx.assertStateValue(t, "Molly", func(str *domain.Details) any {
		return str.GetString("description")
	})
	require.NotNil(t, fx)
}

func TestPushNewChanges(t *testing.T) {
	// this tests both cases when we get changes from somewhere or we push our own changes
	fx := newFixture(t, true, nil)
	_, err := fx.OnPushChange(makeStoreContent(map[string]any{"name": "Anna", "description": "Molly"}))
	require.NoError(t, err)
	fx.assertStateValue(t, "Anna", func(str *domain.Details) any {
		return str.GetString("name")
	})
	fx.assertStateValue(t, "Molly", func(str *domain.Details) any {
		return str.GetString("description")
	})
	require.NotNil(t, fx)
}

func TestIconMigrated(t *testing.T) {
	fx := newFixture(t, false, nil)
	err := fx.MigrateIconImage("image")
	require.NoError(t, err)
	res, err := fx.IsIconMigrated()
	require.NoError(t, err)
	require.True(t, res)
}

func TestSetSharedSpacesLimit(t *testing.T) {
	fx := newFixture(t, true, nil)
	err := fx.SetSharedSpacesLimit(10)
	require.NoError(t, err)
	res := fx.GetSharedSpacesLimit()
	require.Equal(t, 10, res)
}

func TestAnalyticsId(t *testing.T) {
	fx := newFixture(t, true, nil)
	err := fx.SetAnalyticsId("analyticsId")
	require.NoError(t, err)
	res, err := fx.GetAnalyticsId()
	require.NoError(t, err)
	require.Equal(t, "analyticsId", res)
}

func TestDeviceSettings(t *testing.T) {
	t.Run("no device document on a new account", func(t *testing.T) {
		// given
		fx := newFixture(t, true, nil)

		// when
		got, err := fx.DeviceSettings(ctx)

		// then
		require.NoError(t, err)
		assert.Empty(t, got)
	})
	t.Run("name and hidden flag are stored per device", func(t *testing.T) {
		// given
		fx := newFixture(t, true, nil)
		want := map[string]domain.DeviceSettings{
			"peer1": {Name: "Travel phone", Hidden: true},
			"peer2": {Name: "Work laptop"},
		}

		// when
		require.NoError(t, fx.SetDeviceName(ctx, "peer1", "Travel phone"))
		require.NoError(t, fx.SetDeviceHidden(ctx, "peer1", true))
		require.NoError(t, fx.SetDeviceName(ctx, "peer2", "Work laptop"))
		got, err := fx.DeviceSettings(ctx)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("name with quotes and backslashes", func(t *testing.T) {
		// given
		fx := newFixture(t, true, nil)
		name := `Sam's "work" phone \ C:\dev` + "\n\tend"
		want := map[string]domain.DeviceSettings{"peer1": {Name: name}}

		// when
		require.NoError(t, fx.SetDeviceName(ctx, "peer1", name))
		got, err := fx.DeviceSettings(ctx)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("empty name clears the nickname and hidden can be cleared", func(t *testing.T) {
		// given
		fx := newFixture(t, true, nil)
		require.NoError(t, fx.SetDeviceName(ctx, "peer1", "Travel phone"))
		require.NoError(t, fx.SetDeviceHidden(ctx, "peer1", true))
		want := map[string]domain.DeviceSettings{"peer1": {}}

		// when
		require.NoError(t, fx.SetDeviceName(ctx, "peer1", ""))
		require.NoError(t, fx.SetDeviceHidden(ctx, "peer1", false))
		got, err := fx.DeviceSettings(ctx)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
	t.Run("device documents leave the account document alone", func(t *testing.T) {
		// given
		fx := newFixture(t, true, nil)
		require.NoError(t, fx.SetAnalyticsId("analyticsId"))

		// when
		require.NoError(t, fx.SetDeviceName(ctx, "peer1", "Travel phone"))
		got, err := fx.GetAnalyticsId()

		// then
		require.NoError(t, err)
		assert.Equal(t, "analyticsId", got)
	})
	t.Run("empty device id is refused", func(t *testing.T) {
		// given
		fx := newFixture(t, true, nil)

		// when
		err := fx.SetDeviceName(ctx, "", "name")

		// then
		require.ErrorIs(t, err, ErrEmptyDeviceId)
	})
	t.Run("observer hears of a change and is gone after the close hook", func(t *testing.T) {
		// given
		fx := newFixture(t, true, nil)
		var calls int
		fx.SetDevicesObserver(func() { calls++ })

		// when
		require.NoError(t, fx.SetDeviceName(ctx, "peer1", "Travel phone"))
		afterSet := calls
		// the close hook, which the Object runs under its lock
		require.NoError(t, fx.onClose(smartblock.ApplyInfo{}))
		fx.onUpdate()

		// then
		assert.Equal(t, 1, afterSet)
		assert.Equal(t, 1, calls)
	})
}
