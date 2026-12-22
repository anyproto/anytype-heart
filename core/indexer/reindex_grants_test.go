package indexer

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/pkg/lib/threads"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

// syncDetails is the three sync relations of a stored object; a zero field is an absent relation.
type syncDetails struct {
	hasStatus, hasError, hasDate bool
	status                       domain.ObjectSyncStatus
	syncError                    domain.SyncError
}

// flippingGrants calls flip once the space was asked about after times.
type flippingGrants struct {
	syncgrants.Service
	after, asked int
	flip         func()
}

func (f *flippingGrants) CanWrite(perm authproto.Permission, spaceId string) bool {
	if f.asked == f.after {
		f.flip()
	}
	f.asked++
	return f.Service.CanWrite(perm, spaceId)
}

func TestReindex_addSyncRelationsWithGrants(t *testing.T) {
	const spaceId1 = "spaceId1"

	newSpace := func(t *testing.T) *mock_clientspace.MockSpace {
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().DerivedIDs().Return(threads.DerivedSmartblockIds{}).Maybe()
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().StoredIds().Return([]string{}).Maybe()
		space1.EXPECT().FilterNotExists(mock.Anything).
			RunAndReturn(func(ids []string) []string { return ids }).Maybe()
		// nothing is in the cache: a record is written under its lock
		space1.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).
			RunAndReturn(func(_ string, proc func() error) error { return proc() }).Maybe()
		return space1
	}
	// newGrantsFixture is an indexer of a network account, with the real syncgrants service
	newGrantsFixture := func(t *testing.T) (*fixture, *syncgrantstest.Fixture) {
		fx := newFixture(t)
		fx.config.NetworkMode = pb.RpcAccount_DefaultConfig
		grants := syncgrantstest.New(t)
		fx.grants = grants.Service
		return fx, grants
	}
	page := func(id string, extra objectstore.TestObject) objectstore.TestObject {
		obj := objectstore.TestObject{
			bundle.RelationKeyId:             domain.String(id),
			bundle.RelationKeyName:           domain.String(id),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
		}
		for key, value := range extra {
			obj[key] = value
		}
		return obj
	}
	stored := func(t *testing.T, fx *fixture, id string) syncDetails {
		got, err := fx.objectStore.GetDetails(spaceId1, id)
		require.NoError(t, err)
		return syncDetails{
			hasStatus: got.Has(bundle.RelationKeySyncStatus),
			hasError:  got.Has(bundle.RelationKeySyncError),
			hasDate:   got.Has(bundle.RelationKeySyncDate),
			status:    domain.ObjectSyncStatus(got.GetInt64(bundle.RelationKeySyncStatus)),
			syncError: domain.SyncError(got.GetInt64(bundle.RelationKeySyncError)),
		}
	}
	localOnlyStatus := syncDetails{hasStatus: true, hasError: true, hasDate: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNetworkError}
	// loaded is a page in the object cache, with the status it had when it was loaded
	loaded := func(id string, status *syncDetails) *smarttest.SmartTest {
		sb := smarttest.New(id)
		st := sb.Doc.(*state.State)
		st.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_basic)))
		if status != nil {
			st.SetDetailAndBundledRelation(bundle.RelationKeySyncStatus, domain.Int64(int64(status.status)))
			st.SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(status.syncError)))
			st.SetDetailAndBundledRelation(bundle.RelationKeySyncDate, domain.Int64(777))
		}
		return sb
	}
	loadedStatus := func(sb *smarttest.SmartTest) syncDetails {
		got := sb.Doc.LocalDetails()
		return syncDetails{
			hasStatus: got.Has(bundle.RelationKeySyncStatus),
			hasError:  got.Has(bundle.RelationKeySyncError),
			hasDate:   got.Has(bundle.RelationKeySyncDate),
			status:    domain.ObjectSyncStatus(got.GetInt64(bundle.RelationKeySyncStatus)),
			syncError: domain.SyncError(got.GetInt64(bundle.RelationKeySyncError)),
		}
	}
	// inCache makes sb an object of the cache of space1: nothing is done behind its
	// back, and it is handed over without a load. A load would be a call the mock does
	// not expect.
	inCache := func(space1 *mock_clientspace.MockSpace, sb *smarttest.SmartTest) {
		space1.EXPECT().DoLockedIfNotExists(sb.Id(), mock.Anything).Return(ocache.ErrExists).Once()
		space1.EXPECT().DoIfLoaded(mock.Anything, sb.Id(), mock.Anything).RunAndReturn(
			func(_ context.Context, _ string, apply func(smartblock.SmartBlock) error) (bool, error) {
				return true, apply(sb)
			}).Once()
	}
	// notInCache lets the record of the object be written under the lock of the cache
	notInCache := func(space1 *mock_clientspace.MockSpace, id string) {
		space1.EXPECT().DoLockedIfNotExists(id, mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
			return proc()
		}).Once()
	}
	// cachedSpace is a space whose object sb is in the cache throughout
	cachedSpace := func(t *testing.T, sb *smarttest.SmartTest) *mock_clientspace.MockSpace {
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil)
		inCache(space1, sb)
		return space1
	}
	// loadingSpace is a space whose object sb is not in the cache when the store pass
	// filters its batch, and is when the pass is over
	loadingSpace := func(t *testing.T, sb *smarttest.SmartTest) *mock_clientspace.MockSpace {
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).RunAndReturn(func(ids []string) []string { return ids }).Once()
		// the look at the cache after the store pass, which a refused space takes
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil).Maybe()
		inCache(space1, sb)
		return space1
	}
	grantRequired := syncDetails{hasStatus: true, hasError: true, hasDate: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorGrantRequired}
	synced := syncDetails{hasStatus: true, hasError: true, hasDate: true, status: domain.ObjectSyncStatusSynced, syncError: domain.SyncErrorNull}

	t.Run("refused space: an object without sync details is backfilled GrantRequired", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", nil)})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, grantRequired, stored(t, fx, "1"))
	})
	t.Run("refused space: a record missing only syncError keeps its status and gets today's fill", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusSynced)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, synced, stored(t, fx, "1"))
	})
	t.Run("refused space: missing only syncStatus: Error and GrantRequired together", func(t *testing.T) {
		// given: the present syncError is overwritten, so the pair is whole
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", objectstore.TestObject{
			bundle.RelationKeySyncError: domain.Int64(int64(domain.SyncErrorNull)),
			bundle.RelationKeySyncDate:  domain.Int64(777),
		})})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, grantRequired, stored(t, fx, "1"))
	})
	t.Run("refused space: missing only the date: today's fill", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusSynced)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorNull)),
		})})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, synced, stored(t, fx, "1"))
	})
	t.Run("refused space: a tag without sync details gets today's fill", func(t *testing.T) {
		// given: the details updater never writes the status of this layout
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", objectstore.TestObject{
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_tag)),
		})})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, synced, stored(t, fx, "1"))
	})
	t.Run("refused space: an object Synced by a node's delivery is left alone", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusSynced)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorNull)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, synced, stored(t, fx, "1"))
	})
	t.Run("writable space: Synced as today", func(t *testing.T) {
		// given: another space is refused
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, "otherSpace", false)
		grants.SetWritable(authproto.Permission_FileWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", nil)})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, synced, stored(t, fx, "1"))
	})
	t.Run("local-only start resets a GrantRequired mark", func(t *testing.T) {
		// given: the default fixture config is local-only
		fx := newFixture(t)
		localOnly := syncDetails{hasStatus: true, hasError: true, hasDate: true, status: domain.ObjectSyncStatusError, syncError: domain.SyncErrorNetworkError}
		archived := page("archivedWithheld", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
			bundle.RelationKeyIsArchived: domain.Bool(true),
		})
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			page("withheld", objectstore.TestObject{
				bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
				bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
				bundle.RelationKeySyncDate:   domain.Int64(777),
			}),
			archived,
			page("synced", objectstore.TestObject{
				bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusSynced)),
				bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorNull)),
				bundle.RelationKeySyncDate:   domain.Int64(777),
			}),
			page("oversized", objectstore.TestObject{
				bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
				bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorOversized)),
				bundle.RelationKeySyncDate:   domain.Int64(777),
			}),
		})

		// when
		fx.addSyncDetails(newSpace(t))

		// then: other stored statuses are left as today
		assert.Equal(t, localOnly, stored(t, fx, "withheld"))
		assert.Equal(t, localOnly, stored(t, fx, "archivedWithheld"))
		assert.Equal(t, synced, stored(t, fx, "synced"))
		assert.Equal(t, int64(domain.SyncErrorOversized), int64(stored(t, fx, "oversized").syncError))
	})
	t.Run("a grant that arrives within a batch: the objects written after it are Synced", func(t *testing.T) {
		// given: three objects in one batch, and the space takes writes again once the
		// first of them is written
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		flip := &flippingGrants{Service: grants.Service, after: 1, flip: func() {
			grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, true)
		}}
		fx.grants = flip
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", nil), page("2", nil), page("3", nil)})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).RunAndReturn(func(ids []string) []string { return ids }).Once()

		// when
		fx.addSyncDetails(space1)

		// then: each object got the status of the moment it was written
		got := []syncDetails{stored(t, fx, "1"), stored(t, fx, "2"), stored(t, fx, "3")}
		assert.ElementsMatch(t, []syncDetails{grantRequired, synced, synced}, got)
	})
	t.Run("local-only start resets the GrantRequired mark of an object that is in the cache", func(t *testing.T) {
		// given: the store pass leaves a cached object to the cache
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})
		sb := smarttest.New("cached")
		st := sb.Doc.(*state.State)
		st.SetDetailAndBundledRelation(bundle.RelationKeySyncStatus, domain.Int64(int64(domain.ObjectSyncStatusError)))
		st.SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(domain.SyncErrorGrantRequired)))
		space1 := cachedSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then: written through the object. The object of the test indexes nothing, as
		// an Apply whose index write fails: the record is made to agree with it.
		details := sb.Doc.LocalDetails()
		assert.Equal(t, int64(domain.ObjectSyncStatusError), details.GetInt64(bundle.RelationKeySyncStatus))
		assert.Equal(t, int64(domain.SyncErrorNetworkError), details.GetInt64(bundle.RelationKeySyncError))
		assert.Equal(t, localOnlyStatus, stored(t, fx, "cached"))
	})
	t.Run("local-only start looks only for the loaded objects that are marked", func(t *testing.T) {
		// given: two objects in the cache, one of them without the mark; the mock
		// expects no look for that one
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{
			page("cached", objectstore.TestObject{
				bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
				bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			}),
			page("unmarked", nil),
		})
		sb := loaded("cached", &grantRequired)
		space1 := cachedSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, localOnlyStatus, loadedStatus(sb))
	})
	t.Run("local-only start resets a cached object that carries the error without a status", func(t *testing.T) {
		// given: the query selects it by the error alone
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", objectstore.TestObject{
			bundle.RelationKeySyncError: domain.Int64(int64(domain.SyncErrorGrantRequired)),
		})})
		sb := loaded("cached", nil)
		sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(domain.SyncErrorGrantRequired)))
		space1 := cachedSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then: the object and its record, which the object of the test does not index
		got := loadedStatus(sb)
		assert.Equal(t, domain.ObjectSyncStatusError, got.status)
		assert.Equal(t, domain.SyncErrorNetworkError, got.syncError)
		assert.True(t, got.hasStatus)
		assert.Equal(t, localOnlyStatus, stored(t, fx, "cached"))
	})
	t.Run("local-only start resets a mark that an object, loaded and gone again during the pass, wrote back over the reset", func(t *testing.T) {
		// given: not in the cache at any look. While the store pass ran it was loaded
		// with its old details, wrote them back after the commit, and was evicted.
		fx := newFixture(t)
		marked := objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		}
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("revived", marked)})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).RunAndReturn(func(ids []string) []string { return ids }).Once()
		space1.EXPECT().DoLockedIfNotExists("revived", mock.Anything).RunAndReturn(func(_ string, proc func() error) error {
			// what the object did between the commit and now
			fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("revived", marked)})
			return proc()
		}).Once()

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, localOnlyStatus, stored(t, fx, "revived"))
	})
	t.Run("local-only start takes a bare GrantRequired error off a cached object whose status is not maintained, and off its record", func(t *testing.T) {
		for name, prepare := range map[string]func(sb *smarttest.SmartTest, obj objectstore.TestObject){
			"a tag": func(sb *smarttest.SmartTest, obj objectstore.TestObject) {
				sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_tag)))
				obj[bundle.RelationKeyResolvedLayout] = domain.Int64(int64(model.ObjectType_tag))
			},
			"a widget": func(sb *smarttest.SmartTest, _ objectstore.TestObject) { sb.SetType(coresb.SmartBlockTypeWidget) },
		} {
			t.Run(name, func(t *testing.T) {
				// given: the error without a status, on the object and in its record
				fx := newFixture(t)
				obj := page("cached", objectstore.TestObject{
					bundle.RelationKeySyncError: domain.Int64(int64(domain.SyncErrorGrantRequired)),
				})
				sb := loaded("cached", nil)
				sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(domain.SyncErrorGrantRequired)))
				prepare(sb, obj)
				fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{obj})
				space1 := cachedSpace(t, sb)

				// when
				fx.addSyncDetails(space1)

				// then
				assert.False(t, sb.Doc.LocalDetails().Has(bundle.RelationKeySyncError))
				got := stored(t, fx, "cached")
				assert.False(t, got.hasError)
				assert.False(t, got.hasStatus)
			})
		}
	})
	t.Run("local-only start keeps the status a cached object has by now", func(t *testing.T) {
		// given: the store still holds the mark, the loaded object no longer does
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})
		sb := smarttest.New("cached")
		st := sb.Doc.(*state.State)
		st.SetDetailAndBundledRelation(bundle.RelationKeySyncStatus, domain.Int64(int64(domain.ObjectSyncStatusSynced)))
		st.SetDetailAndBundledRelation(bundle.RelationKeySyncError, domain.Int64(int64(domain.SyncErrorNull)))
		space1 := cachedSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, int64(domain.ObjectSyncStatusSynced), sb.Doc.LocalDetails().GetInt64(bundle.RelationKeySyncStatus))
	})
	t.Run("local-only start leaves a cached object without the mark to the cache", func(t *testing.T) {
		// given: an object in the cache that misses its sync details; no DoCtx is expected
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", nil)})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil)

		// when
		fx.addSyncDetails(space1)

		// then
		assert.False(t, stored(t, fx, "cached").hasStatus)
	})
	t.Run("local-only start resets a cached object whose marked record also misses a sync relation", func(t *testing.T) {
		// given: the record misses only its date, so it is also among the objects to fill
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
		})})
		sb := loaded("cached", &grantRequired)
		space1 := cachedSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, localOnlyStatus, loadedStatus(sb))
	})
	t.Run("local-only start resets an object that is loaded between the filter and the commit", func(t *testing.T) {
		// given: the store pass writes the record of an object that is not in the cache;
		// when the pass is over the object is loaded, with the mark it read before
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("loading", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})
		sb := loaded("loading", &grantRequired)
		space1 := loadingSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then: the store and the loaded object agree
		assert.Equal(t, localOnlyStatus, loadedStatus(sb))
		assert.Equal(t, int64(domain.SyncErrorNetworkError), int64(stored(t, fx, "loading").syncError))
	})
	// evictedSpace is a space whose object is in the cache when the store pass filters
	// its batch, so the pass skips it, and no longer when the pass is over. The object is
	// not loaded again: its record is written.
	evictedSpace := func(t *testing.T) *mock_clientspace.MockSpace {
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil).Once()
		// the look at the cache after the store pass, which a refused space takes
		space1.EXPECT().FilterNotExists(mock.Anything).RunAndReturn(func(ids []string) []string { return ids }).Maybe()
		notInCache(space1, "evicted")
		return space1
	}
	t.Run("local-only start resets an object that leaves the cache during the pass in the store, without loading it", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("evicted", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})

		// when
		fx.addSyncDetails(evictedSpace(t))

		// then
		assert.Equal(t, localOnlyStatus, stored(t, fx, "evicted"))
	})
	t.Run("refused space: an object that leaves the cache during the pass is marked in the store, without loading it", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("evicted", nil)})

		// when
		fx.addSyncDetails(evictedSpace(t))

		// then
		assert.Equal(t, grantRequired, stored(t, fx, "evicted"))
	})
	t.Run("refused space: an object the store pass has written and that is still not loaded is left alone by the cached pass", func(t *testing.T) {
		// given: the record gets its status in the store pass; a second write would
		// give it another date
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", nil)})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		calls := 0
		space1.EXPECT().FilterNotExists(mock.Anything).RunAndReturn(func(ids []string) []string {
			calls++
			if calls == 2 {
				// between the two passes
				require.NoError(t, fx.objectStore.SpaceIndex(spaceId1).ModifyObjectDetails("1", func(details *domain.Details) (*domain.Details, bool, error) {
					details.Delete(bundle.RelationKeySyncStatus)
					return details, true, nil
				}, true))
			}
			return ids
		}).Times(2)

		// when
		fx.addSyncDetails(space1)

		// then: not written a second time
		assert.False(t, stored(t, fx, "1").hasStatus)
	})
	t.Run("the pass over loaded objects ends with the indexer: no further object is looked for, and the one that is held is left alone", func(t *testing.T) {
		// given: two loaded objects, and the indexer closes while the first is waited for
		fx, grants := newGrantsFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		fx.runCtx = ctx
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", nil), page("2", nil)})
		sb := loaded("held", nil)
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil)
		space1.EXPECT().DoLockedIfNotExists(mock.Anything, mock.Anything).Return(ocache.ErrExists).Once()
		var passed context.Context
		space1.EXPECT().DoIfLoaded(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(ctx context.Context, _ string, apply func(smartblock.SmartBlock) error) (bool, error) {
				passed = ctx
				cancel()
				return true, apply(sb)
			}).Once()

		// when
		fx.addSyncDetails(space1)

		// then: the object was waited for with the context that ends with the indexer
		require.NotNil(t, passed)
		assert.ErrorIs(t, passed.Err(), context.Canceled)
		assert.Equal(t, syncDetails{}, loadedStatus(sb))
	})
	t.Run("the pass over loaded objects of an indexer that has closed looks at no cache", func(t *testing.T) {
		// given: the store pass asks the cache once, and the indexer closes then
		fx, grants := newGrantsFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		fx.runCtx = ctx
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("1", nil)})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).RunAndReturn(func([]string) []string {
			cancel()
			return nil
		}).Once()

		// when / then: no second look at the cache, no object looked for
		fx.addSyncDetails(space1)
	})
	t.Run("local-only start: an object that leaves the cache after the last look at it is not loaded again: its record is reset", func(t *testing.T) {
		// given: in the cache at both looks, gone when the writer takes the cache lock
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("evicted", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil)
		notInCache(space1, "evicted")

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, localOnlyStatus, stored(t, fx, "evicted"))
	})
	t.Run("local-only start: an object whose load fails while the pass waits for it: its record is reset", func(t *testing.T) {
		// given: both looks see the entry of the load; the load fails and the entry goes
		fx := newFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("loading", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil)
		space1.EXPECT().DoLockedIfNotExists("loading", mock.Anything).Return(ocache.ErrExists).Once()
		space1.EXPECT().DoIfLoaded(mock.Anything, "loading", mock.Anything).Return(false, errors.New("load failed")).Once()
		notInCache(space1, "loading")

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, localOnlyStatus, stored(t, fx, "loading"))
	})
	t.Run("refused space: an object that leaves the cache after the last look at it is marked in its record", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("evicted", nil)})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil)
		notInCache(space1, "evicted")

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, grantRequired, stored(t, fx, "evicted"))
	})
	t.Run("refused space: a chat that is not loaded is marked in its record and not loaded for it", func(t *testing.T) {
		// given: the store pass left it to the cache, which no longer holds it
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("evicted", objectstore.TestObject{
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_chatDerived)),
		})})

		// when
		fx.addSyncDetails(evictedSpace(t))

		// then
		assert.Equal(t, grantRequired, stored(t, fx, "evicted"))
	})
	deletedPage := func(id string) objectstore.TestObject {
		return objectstore.TestObject{
			bundle.RelationKeyId:        domain.String(id),
			bundle.RelationKeyIsDeleted: domain.Bool(true),
		}
	}
	t.Run("refused space: a deleted object is not marked: it gets today's fill", func(t *testing.T) {
		// given: a tombstone has no layout, which reads as a page, and no sync details
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{deletedPage("deleted")})

		// when: the start of the refused space
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, synced, stored(t, fx, "deleted"))
	})
	t.Run("refused space: a deleted object the store pass left to the cache is not marked either", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{deletedPage("evicted")})

		// when
		fx.addSyncDetails(evictedSpace(t))

		// then
		assert.False(t, stored(t, fx, "evicted").hasStatus)
	})
	t.Run("refused space: a cached object without a status is marked through the object", func(t *testing.T) {
		// given: a reindex opened the page before the backfill
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", nil)})
		sb := loaded("cached", nil)
		space1 := cachedSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then: through the object, and its record agrees also when the object's own
		// index write does not happen
		assert.Equal(t, grantRequired, loadedStatus(sb))
		assert.Equal(t, grantRequired, stored(t, fx, "cached"))
	})
	t.Run("refused space: an object that is loaded between the filter and the commit is marked through the object too", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("loading", nil)})
		sb := loaded("loading", nil)
		space1 := loadingSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, grantRequired, loadedStatus(sb))
		assert.Equal(t, grantRequired, stored(t, fx, "loading"))
	})
	t.Run("refused space: a cached object keeps the status it has by now", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", nil)})
		sb := loaded("cached", &synced)
		space1 := cachedSpace(t, sb)

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, synced, loadedStatus(sb))
	})
	t.Run("refused space: a cached object is left alone when the grant returns before it is held", func(t *testing.T) {
		// given
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", nil)})
		sb := loaded("cached", nil)
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil)
		space1.EXPECT().DoLockedIfNotExists("cached", mock.Anything).Return(ocache.ErrExists).Once()
		space1.EXPECT().DoIfLoaded(mock.Anything, "cached", mock.Anything).RunAndReturn(
			func(_ context.Context, _ string, apply func(smartblock.SmartBlock) error) (bool, error) {
				grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, true)
				return true, apply(sb)
			}).Once()

		// when
		fx.addSyncDetails(space1)

		// then
		assert.Equal(t, syncDetails{}, loadedStatus(sb))
	})
	t.Run("refused space: a cached object whose status the details updater does not maintain is left alone", func(t *testing.T) {
		for name, prepare := range map[string]func(sb *smarttest.SmartTest){
			"a tag": func(sb *smarttest.SmartTest) {
				sb.Doc.(*state.State).SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_tag)))
			},
			"a widget": func(sb *smarttest.SmartTest) { sb.SetType(coresb.SmartBlockTypeWidget) },
		} {
			t.Run(name, func(t *testing.T) {
				// given
				fx, grants := newGrantsFixture(t)
				grants.SetWritable(authproto.Permission_SyncWrite, spaceId1, false)
				fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", nil)})
				sb := loaded("cached", nil)
				prepare(sb)
				space1 := cachedSpace(t, sb)

				// when
				fx.addSyncDetails(space1)

				// then
				assert.Equal(t, syncDetails{}, loadedStatus(sb))
			})
		}
	})
	t.Run("writable space: a cached object without a status is left to the cache", func(t *testing.T) {
		// given: no DoCtx and no second look at the cache is expected
		fx, grants := newGrantsFixture(t)
		grants.SetWritable(authproto.Permission_SyncWrite, "otherSpace", false)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("cached", nil)})
		space1 := mock_clientspace.NewMockSpace(t)
		space1.EXPECT().Id().Return(spaceId1)
		space1.EXPECT().FilterNotExists(mock.Anything).Return(nil).Once()

		// when
		fx.addSyncDetails(space1)

		// then
		assert.False(t, stored(t, fx, "cached").hasStatus)
	})
	t.Run("a network start fills what a GrantRequired mark misses and keeps the mark", func(t *testing.T) {
		// given
		fx, _ := newGrantsFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("withheld", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
		})})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, grantRequired, stored(t, fx, "withheld"))
	})
	t.Run("a network start leaves a GrantRequired mark alone", func(t *testing.T) {
		// given
		fx, _ := newGrantsFixture(t)
		fx.objectStore.AddObjects(t, spaceId1, []objectstore.TestObject{page("withheld", objectstore.TestObject{
			bundle.RelationKeySyncStatus: domain.Int64(int64(domain.ObjectSyncStatusError)),
			bundle.RelationKeySyncError:  domain.Int64(int64(domain.SyncErrorGrantRequired)),
			bundle.RelationKeySyncDate:   domain.Int64(777),
		})})

		// when
		fx.addSyncDetails(newSpace(t))

		// then
		assert.Equal(t, grantRequired, stored(t, fx, "withheld"))
	})
}
