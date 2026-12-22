package participants

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const testSpaceId = "space1"

func participantDetails(t *testing.T, store *objectstore.StoreFixture, id string) *domain.Details {
	details, err := store.SpaceIndex(testSpaceId).GetDetails(id)
	require.NoError(t, err)
	return details
}

func fulltextQueueIds(t *testing.T, store *objectstore.StoreFixture) []string {
	queued, err := store.ListIdsFromFullTextQueue([]string{testSpaceId}, 100)
	require.NoError(t, err)
	ids := make([]string, 0, len(queued))
	for _, obj := range queued {
		ids = append(ids, obj.ObjectId)
	}
	return ids
}

func addParticipantRecord(t *testing.T, store *objectstore.StoreFixture, id string) {
	store.AddObjects(t, testSpaceId, []objectstore.TestObject{{
		bundle.RelationKeyId:                     domain.String(id),
		bundle.RelationKeySpaceId:                domain.String(testSpaceId),
		bundle.RelationKeyResolvedLayout:         domain.Int64(model.ObjectType_participant),
		bundle.RelationKeyParticipantPermissions: domain.Int64(model.ParticipantPermissions_Writer),
	}})
}

func TestModifyDetails(t *testing.T) {
	t.Run("identity profile merges into existing record and enqueues fulltext", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		id := domain.NewParticipantId(testSpaceId, "identity1")
		addParticipantRecord(t, store, id)

		// when
		err := ModifyDetails(context.Background(), store, testSpaceId, id, nil, BuildIdentityDetails(&model.IdentityProfile{
			Identity:    "identity1",
			Name:        "John",
			Description: "description",
			IconCid:     "icon",
			GlobalName:  "john.any",
		}))

		// then
		require.NoError(t, err)
		details := participantDetails(t, store, id)
		assert.Equal(t, "John", details.GetString(bundle.RelationKeyName))
		assert.Equal(t, "description", details.GetString(bundle.RelationKeyDescription))
		assert.Equal(t, "icon", details.GetString(bundle.RelationKeyIconImage))
		assert.Equal(t, "john.any", details.GetString(bundle.RelationKeyGlobalName))
		// existing details are preserved by the merge
		assert.Equal(t, int64(model.ParticipantPermissions_Writer), details.GetInt64(bundle.RelationKeyParticipantPermissions))
		assert.Equal(t, []string{id}, fulltextQueueIds(t, store))
	})

	t.Run("update-only call leaves missing record absent", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		id := domain.NewParticipantId(testSpaceId, "identity1")

		// when
		err := ModifyDetails(context.Background(), store, testSpaceId, id, nil, BuildIdentityDetails(&model.IdentityProfile{
			Identity: "identity1",
			Name:     "John",
		}))

		// then
		require.NoError(t, err)
		assert.Zero(t, participantDetails(t, store, id).Len())
		assert.Empty(t, fulltextQueueIds(t, store))
	})

	t.Run("missing record is created from base details", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		id := domain.NewParticipantId(testSpaceId, "identity1")
		base := domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:             domain.String(id),
			bundle.RelationKeySpaceId:        domain.String(testSpaceId),
			bundle.RelationKeyResolvedLayout: domain.Int64(model.ObjectType_participant),
		})
		newDetails := domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyName: domain.String("John"),
		})

		// when
		err := ModifyDetails(context.Background(), store, testSpaceId, id, base, newDetails)

		// then
		require.NoError(t, err)
		details := participantDetails(t, store, id)
		assert.Equal(t, "John", details.GetString(bundle.RelationKeyName))
		assert.Equal(t, int64(model.ObjectType_participant), details.GetInt64(bundle.RelationKeyResolvedLayout))
		assert.Equal(t, []string{id}, fulltextQueueIds(t, store))
		boundSpaceId, err := store.GetSpaceId(id)
		require.NoError(t, err)
		assert.Equal(t, testSpaceId, boundSpaceId)
	})

	t.Run("existing record gets the base keys it lacks and keeps its own values", func(t *testing.T) {
		// given: a record written before a key was added to the base details
		store := objectstore.NewStoreFixture(t)
		id := domain.NewParticipantId(testSpaceId, "identity1")
		addParticipantRecord(t, store, id)
		base := domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:                     domain.String(id),
			bundle.RelationKeySpaceId:                domain.String("otherSpace"),
			bundle.RelationKeyLayout:                 domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyResolvedLayout:         domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyParticipantPermissions: domain.Int64(model.ParticipantPermissions_Reader),
		})
		want := domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
			bundle.RelationKeyId:                     domain.String(id),
			bundle.RelationKeySpaceId:                domain.String(testSpaceId),
			bundle.RelationKeyLayout:                 domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyResolvedLayout:         domain.Int64(model.ObjectType_participant),
			bundle.RelationKeyParticipantPermissions: domain.Int64(model.ParticipantPermissions_Writer),
		})

		// when
		err := ModifyDetails(context.Background(), store, testSpaceId, id, base, domain.NewDetails())

		// then: only the missing layout is added; name and description are unchanged, so no fulltext
		require.NoError(t, err)
		assert.Equal(t, want, participantDetails(t, store, id))
		assert.Empty(t, fulltextQueueIds(t, store))
	})

	t.Run("global name only change does not enqueue fulltext", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		id := domain.NewParticipantId(testSpaceId, "identity1")
		addParticipantRecord(t, store, id)
		profile := &model.IdentityProfile{Identity: "identity1", Name: "John", GlobalName: "john.any"}
		require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, id, nil, BuildIdentityDetails(profile)))
		require.NoError(t, store.ClearFullTextQueue(nil))
		profile.GlobalName = "johnny.any"

		// when
		err := ModifyDetails(context.Background(), store, testSpaceId, id, nil, BuildIdentityDetails(profile))

		// then
		require.NoError(t, err)
		assert.Equal(t, "johnny.any", participantDetails(t, store, id).GetString(bundle.RelationKeyGlobalName))
		assert.Empty(t, fulltextQueueIds(t, store))
	})

	t.Run("identical update is a no-op", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		id := domain.NewParticipantId(testSpaceId, "identity1")
		addParticipantRecord(t, store, id)
		details := BuildIdentityDetails(&model.IdentityProfile{Identity: "identity1", Name: "John"})
		require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, id, nil, details))
		require.NoError(t, store.ClearFullTextQueue(nil))

		// when
		err := ModifyDetails(context.Background(), store, testSpaceId, id, nil, details)

		// then
		require.NoError(t, err)
		assert.Empty(t, fulltextQueueIds(t, store))
	})
}

// The flag of the account's own participant: set on its record while this device makes no
// changes in the space until the account has a write grant, and taken off again, so that
// a record that was never flagged, and one that no longer is, are as they always were.
func TestWriteGrantRequired(t *testing.T) {
	const own, other = "_participant_space1_own", "_participant_space1_other"
	// set writes the flag and returns what the record says afterwards
	set := func(t *testing.T, store *objectstore.StoreFixture, required bool) bool {
		require.NoError(t, SetWriteGrantRequired(store.SpaceIndex(testSpaceId), own, required))
		return participantDetails(t, store, own).GetBool(bundle.RelationKeyParticipantWriteGrantRequired)
	}
	withRole := func(role model.ParticipantPermissions) *domain.Details {
		details := domain.NewDetails()
		details.SetInt64(bundle.RelationKeyParticipantPermissions, int64(role))
		return details
	}
	countWrites := func(store *objectstore.StoreFixture) *int {
		writes := new(int)
		store.SpaceIndex(testSpaceId).SubscribeForAll(func(database.Record) { *writes++ })
		return writes
	}

	t.Run("it is set on the record and taken off again, and no other key is touched", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		addParticipantRecord(t, store, own)
		addParticipantRecord(t, store, other)
		before := participantDetails(t, store, own)

		// when
		flagged := set(t, store, true)

		// then: on that record only
		assert.True(t, flagged)
		assert.True(t, participantDetails(t, store, own).GetBool(bundle.RelationKeyParticipantWriteGrantRequired))
		assert.Equal(t, int64(model.ParticipantPermissions_Writer), participantDetails(t, store, own).GetInt64(bundle.RelationKeyParticipantPermissions))
		assert.False(t, participantDetails(t, store, other).Has(bundle.RelationKeyParticipantWriteGrantRequired))

		// when
		flagged = set(t, store, false)

		// then: the record is what it was before it was ever flagged
		assert.False(t, flagged)
		assert.True(t, before.Equal(participantDetails(t, store, own)))
	})

	t.Run("set twice: one write of the record", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		addParticipantRecord(t, store, own)
		writes := countWrites(store)

		// when
		first := set(t, store, true)
		second := set(t, store, true)

		// then
		assert.True(t, first)
		assert.True(t, second)
		assert.Equal(t, 1, *writes)
	})

	t.Run("a record that was never flagged is not written when the flag is taken off", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		addParticipantRecord(t, store, own)
		writes := countWrites(store)

		// when
		flagged := set(t, store, false)

		// then
		assert.False(t, flagged)
		assert.Zero(t, *writes)
		assert.False(t, participantDetails(t, store, own).Has(bundle.RelationKeyParticipantWriteGrantRequired))
	})

	t.Run("a record that is not there is not made: the ACL of its space was not processed yet", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)

		// when
		flagged := set(t, store, true)

		// then
		assert.False(t, flagged)
		ids, err := store.SpaceIndex(testSpaceId).ListIds()
		require.NoError(t, err)
		assert.Empty(t, ids)
	})

	for _, role := range []model.ParticipantPermissions{
		model.ParticipantPermissions_Reader,
		model.ParticipantPermissions_Owner,
		model.ParticipantPermissions_NoPermissions,
	} {
		t.Run("never set on a record whose role is "+role.String(), func(t *testing.T) {
			// given: the verdict was taken while the account was a writer, and the role
			// has changed before it is written
			store := objectstore.NewStoreFixture(t)
			addParticipantRecord(t, store, own)
			require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, own, nil, withRole(role)))
			writes := countWrites(store)

			// when
			flagged := set(t, store, true)

			// then
			assert.False(t, flagged)
			assert.Zero(t, *writes)
			assert.False(t, participantDetails(t, store, own).Has(bundle.RelationKeyParticipantWriteGrantRequired))
		})

		t.Run("the write of the role "+role.String()+" takes the flag off with it", func(t *testing.T) {
			// given: a flagged record
			store := objectstore.NewStoreFixture(t)
			addParticipantRecord(t, store, own)
			require.True(t, set(t, store, true))
			base := domain.NewDetails()
			base.SetString(bundle.RelationKeyId, own)

			// when: with base details, as the ACL writes
			require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, own, base, withRole(role)))

			// then
			got := participantDetails(t, store, own)
			assert.False(t, got.Has(bundle.RelationKeyParticipantWriteGrantRequired))
			assert.Equal(t, int64(role), got.GetInt64(bundle.RelationKeyParticipantPermissions))
		})
	}

	t.Run("an admin is flagged like a writer, and a write of the ACL or of the identity keeps the flag", func(t *testing.T) {
		// given
		store := objectstore.NewStoreFixture(t)
		addParticipantRecord(t, store, own)
		base := domain.NewDetails()
		base.SetString(bundle.RelationKeyId, own)
		require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, own, base, withRole(model.ParticipantPermissions_Admin)))
		require.True(t, set(t, store, true))

		// when: with base details, as the ACL writes; and update-only, as the identity does
		require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, own, base, withRole(model.ParticipantPermissions_Writer)))
		require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, own, nil, BuildIdentityDetails(&model.IdentityProfile{Name: "Name"})))

		// then
		got := participantDetails(t, store, own)
		assert.True(t, got.GetBool(bundle.RelationKeyParticipantWriteGrantRequired))
		assert.Equal(t, "Name", got.GetString(bundle.RelationKeyName))
	})

	t.Run("a record that cannot be read is an error, not a record without a flag", func(t *testing.T) {
		// given
		closed := errors.New("index is closed")

		// when
		for _, required := range []bool{true, false} {
			err := SetWriteGrantRequired(spaceindex.NewInvalidStore(closed), own, required)

			// then
			require.ErrorIs(t, err, closed)
		}
	})

	t.Run("the account is demoted between the read of the record and its write: the reader's record gets no flag", func(t *testing.T) {
		// given: a writer's record, and an index in which the ACL writes the demotion
		// after the record was read for the flag and before the write of the flag begins
		store := objectstore.NewStoreFixture(t)
		addParticipantRecord(t, store, own)
		demoted := false
		index := &betweenReadAndWrite{Store: store.SpaceIndex(testSpaceId), before: func() {
			demoted = true
			require.NoError(t, ModifyDetails(context.Background(), store, testSpaceId, own, nil, withRole(model.ParticipantPermissions_Reader)))
		}}

		// when
		require.NoError(t, SetWriteGrantRequired(index, own, true))

		// then
		require.True(t, demoted)
		got := participantDetails(t, store, own)
		assert.False(t, got.Has(bundle.RelationKeyParticipantWriteGrantRequired))
		assert.Equal(t, int64(model.ParticipantPermissions_Reader), got.GetInt64(bundle.RelationKeyParticipantPermissions))
	})
}

// betweenReadAndWrite is an index in which something else is written after a record was
// read and before the write that followed the read begins.
type betweenReadAndWrite struct {
	spaceindex.Store
	before func()
}

func (s *betweenReadAndWrite) ModifyObjectDetails(id string, proc func(details *domain.Details) (*domain.Details, bool, error), createIfMissing bool) error {
	s.before()
	return s.Store.ModifyObjectDetails(id, proc, createIfMissing)
}
