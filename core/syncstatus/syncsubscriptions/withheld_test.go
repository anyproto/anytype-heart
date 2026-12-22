package syncsubscriptions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
)

func statusObject(id string, status domain.ObjectSyncStatus, syncError domain.SyncError) objectstore.TestObject {
	return objectstore.TestObject{
		bundle.RelationKeyId:         domain.String(id),
		bundle.RelationKeyName:       domain.String(id),
		bundle.RelationKeySyncStatus: domain.Int64(status),
		bundle.RelationKeySyncError:  domain.Int64(syncError),
	}
}

// closeAll closes the subscriptions and then the subscription service under them,
// whose worker of the space would run on otherwise.
func (fx *fixture) closeAll(t *testing.T) {
	require.NoError(t, fx.Close(fx.ctx))
	require.NoError(t, fx.subService.Service.Close(fx.ctx))
}

func subscribedIds(sub SyncSubscription) []string {
	var ids []string
	sub.GetObjectSubscription().Iterate(func(id string, _ struct{}) bool {
		ids = append(ids, id)
		return true
	})
	slices.Sort(ids)
	return ids
}

func TestWithheldObjects(t *testing.T) {
	newSubscription := func(t *testing.T, objects ...objectstore.TestObject) (*fixture, SyncSubscription) {
		fx := newFixture(t)
		fx.subService.AddObjects(t, testSpaceId, objects)
		require.NoError(t, fx.Run(fx.ctx))
		sub, err := fx.GetSubscription(testSpaceId)
		require.NoError(t, err)
		t.Cleanup(func() { fx.closeAll(t) })
		return fx, sub
	}
	archived := statusObject("archivedWithheld", domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired)
	archived[bundle.RelationKeyIsArchived] = domain.Bool(true)
	objects := []objectstore.TestObject{
		statusObject("syncing", domain.ObjectSyncStatusSyncing, domain.SyncErrorNull),
		statusObject("queued", domain.ObjectSyncStatusQueued, domain.SyncErrorNull),
		statusObject("failed", domain.ObjectSyncStatusError, domain.SyncErrorNetworkError),
		statusObject("oversized", domain.ObjectSyncStatusError, domain.SyncErrorOversized),
		statusObject("withheld", domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired),
		statusObject("synced", domain.ObjectSyncStatusSynced, domain.SyncErrorNull),
		archived,
	}

	t.Run("a withheld object is not among the syncing objects and is not counted", func(t *testing.T) {
		// given
		_, sub := newSubscription(t, objects...)
		want := []string{"failed", "queued", "syncing"}

		// then
		assert.Equal(t, want, subscribedIds(sub))
		assert.Equal(t, 3, sub.SyncingObjectsCount(nil))
	})
	t.Run("the withheld ids are the GrantRequired objects, archived or not", func(t *testing.T) {
		// given
		_, sub := newSubscription(t, objects...)
		want := []string{"archivedWithheld", "withheld"}

		// when
		got := sub.WithheldIds()
		slices.Sort(got)

		// then
		assert.Equal(t, want, got)
	})
	t.Run("an object that becomes withheld moves from one set to the other", func(t *testing.T) {
		// given
		fx, sub := newSubscription(t, statusObject("object1", domain.ObjectSyncStatusSyncing, domain.SyncErrorNull))
		require.Equal(t, []string{"object1"}, subscribedIds(sub))
		require.Empty(t, sub.WithheldIds())

		// when
		fx.subService.AddObjects(t, testSpaceId, []objectstore.TestObject{
			statusObject("object1", domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired),
		})

		// then
		require.Eventually(t, func() bool {
			return len(subscribedIds(sub)) == 0 && slices.Equal(sub.WithheldIds(), []string{"object1"})
		}, 5*time.Second, 10*time.Millisecond)
	})
	t.Run("the pending objects are the syncing and the withheld ones, each with its rule for archived ones", func(t *testing.T) {
		// given
		archivedSyncing := statusObject("archivedSyncing", domain.ObjectSyncStatusSyncing, domain.SyncErrorNull)
		archivedSyncing[bundle.RelationKeyIsArchived] = domain.Bool(true)
		_, sub := newSubscription(t, append(slices.Clone(objects), archivedSyncing)...)

		// when
		count, ok := sub.PendingObjectsCount([]string{"withheld", "notDownloaded"})

		// then: failed, queued, syncing, both withheld, and the missing one not among them
		require.True(t, ok)
		assert.Equal(t, 6, count)
	})
	t.Run("an object that turns from withheld to syncing stays pending", func(t *testing.T) {
		// given
		fx, sub := newSubscription(t, statusObject("object1", domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired))
		count, ok := sub.PendingObjectsCount(nil)
		require.True(t, ok)
		require.Equal(t, 1, count)

		// when
		fx.subService.AddObjects(t, testSpaceId, []objectstore.TestObject{
			statusObject("object1", domain.ObjectSyncStatusSyncing, domain.SyncErrorNull),
		})

		// then
		require.Eventually(t, func() bool { return len(subscribedIds(sub)) == 1 }, 5*time.Second, 10*time.Millisecond)
		count, _ = sub.PendingObjectsCount(nil)
		assert.Equal(t, 1, count)
	})
	t.Run("the filters of the syncing objects leave out both kinds of permanent error", func(t *testing.T) {
		// given
		want := domain.Int64List([]int64{int64(domain.SyncErrorOversized), int64(domain.SyncErrorGrantRequired)})

		// when
		filters := SyncingObjectsFilters()

		// then
		require.Len(t, filters, 2)
		assert.Equal(t, bundle.RelationKeySyncError, filters[1].RelationKey)
		assert.Equal(t, want, filters[1].Value)
	})
}

// failingSearch is a subscription service whose search of the withheld objects fails
// while failures is positive.
type failingSearch struct {
	subscription.Service
	// prefix of the failing subscription ids; the withheld ones if empty
	prefix   string
	failures atomic.Int32
	searches atomic.Int32
}

func (f *failingSearch) Search(req subscription.SubscribeRequest) (*subscription.SubscribeResponse, error) {
	prefix := f.prefix
	if prefix == "" {
		prefix = "spacestatus.withheld."
	}
	if strings.HasPrefix(req.SubId, prefix) {
		f.searches.Add(1)
		if f.failures.Add(-1) >= 0 {
			return nil, errors.New("index is not ready")
		}
	}
	return f.Service.Search(req)
}

func TestWithheldObjects_SubscriptionFailure(t *testing.T) {
	newFailing := func(t *testing.T, failures int32) (*fixture, *failingSearch) {
		fx := newFixture(t)
		failing := &failingSearch{Service: fx.subService}
		failing.failures.Store(failures)
		fx.SyncSubscriptions.(*syncSubscriptions).subscriptionService = failing
		fx.subService.AddObjects(t, testSpaceId, []objectstore.TestObject{
			statusObject("syncing", domain.ObjectSyncStatusSyncing, domain.SyncErrorNull),
			statusObject("withheld", domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired),
		})
		require.NoError(t, fx.Run(fx.ctx))
		t.Cleanup(func() { fx.closeAll(t) })
		return fx, failing
	}
	t.Run("a failed withheld subscription leaves the other three as they were", func(t *testing.T) {
		// given
		fx, _ := newFailing(t, 1000)

		// when
		sub, err := fx.GetSubscription(testSpaceId)

		// then: the space still counts what is syncing
		require.NoError(t, err)
		assert.Equal(t, []string{"syncing"}, subscribedIds(sub))
		assert.Equal(t, 1, sub.SyncingObjectsCount(nil))
		assert.Empty(t, sub.WithheldIds())
	})
	t.Run("the withheld subscription is tried again on its own", func(t *testing.T) {
		// given: the first search fails
		fx, failing := newFailing(t, 1)
		sub, err := fx.GetSubscription(testSpaceId)
		require.NoError(t, err)

		// when
		got := sub.WithheldIds()
		again := sub.WithheldIds()

		// then: one more search, and no further one once it runs
		assert.Equal(t, []string{"withheld"}, got)
		assert.Equal(t, []string{"withheld"}, again)
		assert.Equal(t, int32(2), failing.searches.Load())
	})
	for _, failed := range []string{"spacestatus.notSyncedFiles.", "spacestatus.uploadingFiles."} {
		t.Run("a failure of one of the three closes and unregisters the ones that ran: "+failed, func(t *testing.T) {
			// given: one of the subscriptions cannot start
			service := subscription.NewInternalTestService(t)
			t.Cleanup(func() { require.NoError(t, service.Service.Close(context.Background())) })
			failing := &failingSearch{Service: service, prefix: failed}
			failing.failures.Store(1000)
			objects := newSyncingObjects(testSpaceId, failing, testParticipantId)

			// when
			err := objects.Run()

			// then: no reader runs and the service holds no registration of it
			require.Error(t, err)
			assert.ErrorContains(t, objects.objectSubscription.Run(), "already closed")
			assert.Empty(t, service.SubscriptionIDs())
			assert.Nil(t, objects.withheldSubscription)
		})
	}
	t.Run("a start that succeeds keeps its four registrations", func(t *testing.T) {
		// given
		service := subscription.NewInternalTestService(t)
		t.Cleanup(func() { require.NoError(t, service.Service.Close(context.Background())) })
		objects := newSyncingObjects(testSpaceId, service, testParticipantId)
		t.Cleanup(objects.Close)

		// when
		err := objects.Run()

		// then
		require.NoError(t, err)
		assert.Len(t, service.SubscriptionIDs(), 4)
	})
	t.Run("a pending subscription that cannot start is reported, and tried again", func(t *testing.T) {
		// given
		fx := newFixture(t)
		failing := &failingSearch{Service: fx.subService, prefix: "spacestatus.pending."}
		failing.failures.Store(1)
		fx.SyncSubscriptions.(*syncSubscriptions).subscriptionService = failing
		fx.subService.AddObjects(t, testSpaceId, []objectstore.TestObject{
			statusObject("withheld", domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired),
		})
		require.NoError(t, fx.Run(fx.ctx))
		t.Cleanup(func() { fx.closeAll(t) })
		sub, err := fx.GetSubscription(testSpaceId)
		require.NoError(t, err)

		// when
		_, first := sub.PendingObjectsCount(nil)
		count, second := sub.PendingObjectsCount(nil)

		// then: a failed read is no count of zero
		assert.False(t, first)
		assert.True(t, second)
		assert.Equal(t, 1, count)
	})
	t.Run("the pending objects get a subscription once one is withheld, and not before", func(t *testing.T) {
		// given
		service := subscription.NewInternalTestService(t)
		t.Cleanup(func() { require.NoError(t, service.Service.Close(context.Background())) })
		objects := newSyncingObjects(testSpaceId, service, testParticipantId)
		t.Cleanup(objects.Close)
		require.NoError(t, objects.Run())

		// when: nothing is withheld
		count, ok := objects.PendingObjectsCount(nil)

		// then: the syncing objects are counted, and no subscription is added
		require.True(t, ok)
		assert.Zero(t, count)
		assert.Len(t, service.SubscriptionIDs(), 4)

		// when: an object is withheld, and the refused space is counted
		service.AddObjects(t, testSpaceId, []objectstore.TestObject{
			statusObject("withheld", domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired),
		})
		require.Eventually(t, func() bool { return len(objects.WithheldIds()) == 1 }, 5*time.Second, 10*time.Millisecond)
		objects.SyncingObjectsCount(nil)

		// then: its subscription runs by the grant
		assert.Len(t, service.SubscriptionIDs(), 5)
	})
	t.Run("a closed subscription does not start the withheld one", func(t *testing.T) {
		// given
		fx, failing := newFailing(t, 1000)
		sub, err := fx.GetSubscription(testSpaceId)
		require.NoError(t, err)
		before := failing.searches.Load()

		// when
		sub.Close()

		// then
		assert.Empty(t, sub.WithheldIds())
		assert.Equal(t, before, failing.searches.Load())
	})
}
