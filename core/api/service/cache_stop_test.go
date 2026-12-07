package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apimodel "github.com/anyproto/anytype-heart/core/api/model"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/pb"
)

var cacheKinds = []string{"participants", "properties", "tags", "types"}

// idLog records subscription ids, safe for the goroutines Stop starts.
type idLog struct {
	mu  sync.Mutex
	ids []string
}

func (l *idLog) add(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ids = append(l.ids, id)
}

func (l *idLog) sorted() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	ids := append([]string(nil), l.ids...)
	sort.Strings(ids)
	return ids
}

// subscribeHook runs inside every Subscribe before it answers; nil answers at
// once.
type subscribeHook func(req subscription.SubscribeRequest) error

func expectCacheSubscriptions(fx *fixture, hook subscribeHook) (subscribed, unsubscribed *idLog) {
	subscribed, unsubscribed = &idLog{}, &idLog{}
	fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).
		RunAndReturn(func(req subscription.SubscribeRequest, _ crossspacesub.Predicate) (*subscription.SubscribeResponse, error) {
			if hook != nil {
				if err := hook(req); err != nil {
					return nil, err
				}
			}
			subscribed.add(req.SubId)
			return &subscription.SubscribeResponse{SubId: req.SubId}, nil
		}).Maybe()
	fx.crossSpaceSubService.EXPECT().Unsubscribe(mock.Anything).
		RunAndReturn(func(subId string) error {
			unsubscribed.add(subId)
			return nil
		}).Maybe()
	return subscribed, unsubscribed
}

// blockFirstSubscribe makes the first Subscribe wait for release.
func blockFirstSubscribe() (hook subscribeHook, entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	return func(subscription.SubscribeRequest) error {
		once.Do(func() {
			close(entered)
			<-release
		})
		return nil
	}, entered, release
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting: %s", what)
	}
}

func TestStopAndCacheInitialization(t *testing.T) {
	t.Run("stop unsubscribes every cache subscription", func(t *testing.T) {
		// given
		fx := newFixture(t)
		subscribed, unsubscribed := expectCacheSubscriptions(fx, nil)
		require.NoError(t, fx.service.InitializeAllCaches())
		require.Len(t, subscribed.sorted(), len(cacheKinds))

		// when
		fx.service.Stop()

		// then
		assert.Equal(t, subscribed.sorted(), unsubscribed.sorted())
	})

	t.Run("subscription ids are unique to the service", func(t *testing.T) {
		// given: two services, as an old server and its replacement have
		first, second := newFixture(t), newFixture(t)
		firstIds, _ := expectCacheSubscriptions(first, nil)
		secondIds, _ := expectCacheSubscriptions(second, nil)
		t.Cleanup(first.service.Stop)
		t.Cleanup(second.service.Stop)

		// when
		require.NoError(t, first.service.InitializeAllCaches())
		require.NoError(t, second.service.InitializeAllCaches())

		// then
		for i, kind := range cacheKinds {
			assert.True(t, strings.HasPrefix(firstIds.sorted()[i], "api."+kind+".crossspace."), firstIds.sorted()[i])
		}
		for _, id := range firstIds.sorted() {
			assert.NotContains(t, secondIds.sorted(), id)
		}
	})

	t.Run("a second stop does nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		subscribed, unsubscribed := expectCacheSubscriptions(fx, nil)
		require.NoError(t, fx.service.InitializeAllCaches())
		fx.service.Stop()

		// when
		fx.service.Stop()

		// then: each subscription was removed once
		assert.Equal(t, subscribed.sorted(), unsubscribed.sorted())
	})

	t.Run("an initialization after stop subscribes nothing", func(t *testing.T) {
		// given: a request on a replaced server reaches the cache middleware
		// late; the strict mock fails on any Subscribe
		fx := newFixture(t)
		fx.service.Stop()

		// when
		err := fx.service.InitializeAllCaches()

		// then
		require.NoError(t, err)
	})

	t.Run("stop waits for an initialization in flight and removes what it made", func(t *testing.T) {
		// given
		fx := newFixture(t)
		hook, entered, release := blockFirstSubscribe()
		subscribed, unsubscribed := expectCacheSubscriptions(fx, hook)
		initialized := make(chan error, 1)
		go func() { initialized <- fx.service.InitializeAllCaches() }()
		waitClosed(t, entered, "the first subscribe")

		// when
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			fx.service.Stop()
		}()

		// then: stop does not return before the initialization ends, the
		// initialization starts nothing after the subscribe in flight, and
		// stop removes that one
		select {
		case <-stopped:
			close(release)
			t.Fatal("stop returned while an initialization was still subscribing")
		case <-time.After(50 * time.Millisecond):
		}
		close(release)
		require.NoError(t, <-initialized)
		waitClosed(t, stopped, "stop")
		require.Len(t, subscribed.sorted(), 1)
		assert.Equal(t, subscribed.sorted(), unsubscribed.sorted())
	})

	t.Run("stop stops waiting for a stuck initialization, which then starts nothing more", func(t *testing.T) {
		// given: the properties subscribe hangs
		wait := stopWait
		stopWait = 20 * time.Millisecond
		t.Cleanup(func() { stopWait = wait })
		fx := newFixture(t)
		hook, entered, release := blockFirstSubscribe()
		subscribed, unsubscribed := expectCacheSubscriptions(fx, hook)
		initialized := make(chan error, 1)
		go func() { initialized <- fx.service.InitializeAllCaches() }()
		waitClosed(t, entered, "the first subscribe")

		// when
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			fx.service.Stop()
		}()

		// then: stop returns while the initialization is still stuck, well
		// before the production wait; a second stop returns at once
		select {
		case <-stopped:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("stop kept waiting for a stuck initialization")
		}
		fx.service.Stop()
		assert.Empty(t, unsubscribed.sorted())

		// and once the subscribe returns, the initialization starts no other
		// cache, and the one it made is removed
		close(release)
		require.NoError(t, <-initialized)
		require.Eventually(t, func() bool {
			return len(unsubscribed.sorted()) == 1
		}, 5*time.Second, 5*time.Millisecond)
		require.Len(t, subscribed.sorted(), 1)
		assert.True(t, strings.HasPrefix(subscribed.sorted()[0], "api.properties.crossspace."))
		assert.Equal(t, subscribed.sorted(), unsubscribed.sorted())
	})

	t.Run("after a partial initialization stop removes what was made and closes the queues", func(t *testing.T) {
		// given: properties subscribe, types fail, so tags and participants
		// are never tried
		fx := newFixture(t)
		var queueOpenAtUnsubscribe error
		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).
			RunAndReturn(func(req subscription.SubscribeRequest, _ crossspacesub.Predicate) (*subscription.SubscribeResponse, error) {
				if strings.HasPrefix(req.SubId, "api.types.") {
					return nil, errors.New("space index unavailable")
				}
				return &subscription.SubscribeResponse{SubId: req.SubId}, nil
			}).Times(2)
		fx.crossSpaceSubService.EXPECT().Unsubscribe(fx.service.cacheSubId("properties")).
			RunAndReturn(func(string) error {
				// the producer is removed before its queue is closed
				queueOpenAtUnsubscribe = fx.service.subscriptions.properties.queue.Add(context.Background(), &pb.EventMessage{})
				return nil
			}).Once()
		require.Error(t, fx.service.InitializeAllCaches())
		propertiesQueue := fx.service.subscriptions.properties.queue
		typesQueue := fx.service.subscriptions.types.queue
		require.NotNil(t, propertiesQueue)
		require.NotNil(t, typesQueue)

		// when
		fx.service.Stop()

		// then
		assert.NoError(t, queueOpenAtUnsubscribe)
		assert.Error(t, propertiesQueue.Add(context.Background(), &pb.EventMessage{}), "the properties queue must be closed")
		assert.Error(t, typesQueue.Add(context.Background(), &pb.EventMessage{}), "the queue of the failed subscribe must be closed")
	})

	t.Run("a stopped service keeps its caches for the requests still running", func(t *testing.T) {
		// given: a request still running on a stopped server checks and
		// writes the caches (a property rename checks its new key there)
		fx := newFixture(t)
		fx.service.cache.cacheProperty("space1", &apimodel.Property{Id: "prop1", Key: "key1", RelationKey: "rk1"})
		fx.service.cache.cacheType("space1", &apimodel.Type{Id: "type1", Key: "page"})
		fx.service.cache.cacheTag("space1", &apimodel.Tag{Id: "tag1", Key: "tagkey1"})
		fx.service.cache.cacheParticipant("space1", &participantEntry{Id: "participant1", Identity: "identity1"})

		// when
		fx.service.Stop()

		// then
		assert.NotEmpty(t, fx.service.cache.getProperties("space1"))
		assert.NotEmpty(t, fx.service.cache.getTypes("space1"))
		assert.NotEmpty(t, fx.service.cache.getTags("space1"))
		assert.NotNil(t, fx.service.cache.getParticipantByIdentity("space1", "identity1"))
		assert.NotPanics(t, func() {
			fx.service.cache.cacheProperty("space2", &apimodel.Property{Id: "prop2", Key: "key2"})
			fx.service.cache.cacheType("space2", &apimodel.Type{Id: "type2", Key: "task"})
			fx.service.cache.cacheTag("space2", &apimodel.Tag{Id: "tag2", Key: "tagkey2"})
			fx.service.cache.cacheParticipant("space2", &participantEntry{Id: "participant2", Identity: "identity2"})
		})
	})
}
