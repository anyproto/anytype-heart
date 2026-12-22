package chats

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/cache/mock_cache"
	"github.com/anyproto/anytype-heart/core/block/chats/chatmodel"
	"github.com/anyproto/anytype-heart/core/block/chats/chatpush"
	"github.com/anyproto/anytype-heart/core/block/chats/chatrepository"
	"github.com/anyproto/anytype-heart/core/block/chats/chatsubscription"
	"github.com/anyproto/anytype-heart/core/block/chats/chatsubscription/mock_chatsubscription"
	"github.com/anyproto/anytype-heart/core/block/detailservice/mock_detailservice"
	"github.com/anyproto/anytype-heart/core/block/editor/chatobject/mock_chatobject"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver/mock_idresolver"
	"github.com/anyproto/anytype-heart/core/block/objectgc"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub/mock_crossspacesub"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/ftsearch"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/ftsearch/mock_ftsearch"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

type pushServiceDummy struct {
}

func (s *pushServiceDummy) Notify(ctx context.Context, spaceId, groupId string, topic []string, payload []byte) (err error) {
	return nil
}

func (s *pushServiceDummy) NotifyRead(ctx context.Context, spaceId, groupId string) (err error) {
	return nil
}

func (s *pushServiceDummy) Name() string { return "pushServiceDummy" }

func (s *pushServiceDummy) Init(a *app.App) error { return nil }

type accountServiceDummy struct {
}

func (s *accountServiceDummy) AccountID() string {
	return "testAccountId"
}

func (s *accountServiceDummy) Name() string {
	return "accountServiceDummy"
}

func (s *accountServiceDummy) Init(a *app.App) error {
	return nil
}

type chatRepoServiceDummy struct {
	repo chatrepository.Repository
	// repos, when set, routes by chatObjectId and fails on unknown chats —
	// multi-chat search tests use it to assert which chats are hydrated
	repos map[string]chatrepository.Repository
}

func (s *chatRepoServiceDummy) Name() string                    { return "chatRepoServiceDummy" }
func (s *chatRepoServiceDummy) Init(a *app.App) error           { return nil }
func (s *chatRepoServiceDummy) Run(ctx context.Context) error   { return nil }
func (s *chatRepoServiceDummy) Close(ctx context.Context) error { return nil }
func (s *chatRepoServiceDummy) Repository(spaceId, chatObjectId string) (chatrepository.Repository, error) {
	if s.repos != nil {
		repo, ok := s.repos[chatObjectId]
		if !ok {
			return nil, fmt.Errorf("unexpected chat %s", chatObjectId)
		}
		return repo, nil
	}
	return s.repo, nil
}

// fakeChatRepository is a minimal repository stub for service-level read tests. Only the methods
// the tests exercise are implemented; the embedded interface leaves the rest as compile-time
// stubs (calling an unimplemented one panics, surfacing accidental coverage gaps).
type fakeChatRepository struct {
	chatrepository.Repository
	pinned          []*chatmodel.Message
	messagesByIds   []*chatmodel.Message
	messagesByIdsFn func(messageIds []string) ([]*chatmodel.Message, error)
	lastMessages    []*chatmodel.Message
}

func (f *fakeChatRepository) GetPinnedMessages(ctx context.Context) ([]*chatmodel.Message, error) {
	return f.pinned, nil
}

func (f *fakeChatRepository) GetMessagesByIds(ctx context.Context, messageIds []string) ([]*chatmodel.Message, error) {
	if f.messagesByIdsFn != nil {
		return f.messagesByIdsFn(messageIds)
	}
	return f.messagesByIds, nil
}

func (f *fakeChatRepository) GetLastMessages(ctx context.Context, limit uint) ([]*chatmodel.Message, error) {
	if int(limit) < len(f.lastMessages) {
		return f.lastMessages[:limit], nil
	}
	return f.lastMessages, nil
}

// GetLastLiveMessages mirrors the repository: lastMessages without tombstones.
func (f *fakeChatRepository) GetLastLiveMessages(ctx context.Context, limit uint) ([]*chatmodel.Message, error) {
	live := make([]*chatmodel.Message, 0, len(f.lastMessages))
	for _, message := range f.lastMessages {
		if !message.Deleted {
			live = append(live, message)
		}
	}
	if int(limit) < len(live) {
		return live[:limit], nil
	}
	return live, nil
}

// GetLastMessagesByCreators mirrors the repository: live messages only.
func (f *fakeChatRepository) GetLastMessagesByCreators(ctx context.Context, creators []string, limit uint) ([]*chatmodel.Message, error) {
	filtered := make([]*chatmodel.Message, 0, len(f.lastMessages))
	for _, message := range f.lastMessages {
		if message.Deleted {
			continue
		}
		for _, creator := range creators {
			if message.Creator == creator {
				filtered = append(filtered, message)
				break
			}
		}
	}
	if int(limit) < len(filtered) {
		return filtered[:limit], nil
	}
	return filtered, nil
}

type fileGCDummy struct{}

func (s *fileGCDummy) Name() string                    { return "fileGCDummy" }
func (s *fileGCDummy) Init(a *app.App) error           { return nil }
func (s *fileGCDummy) Run(ctx context.Context) error   { return nil }
func (s *fileGCDummy) Close(ctx context.Context) error { return nil }
func (s *fileGCDummy) ArchiveOrphansOnLinksRemoval(spaceId, contextId string, removedLinks []string, skipBin bool, onlyBlockIds []string) (objectgc.OrphanCandidates, error) {
	return objectgc.OrphanCandidates{}, nil
}
func (s *fileGCDummy) CheckObjectsOnObjectArchived(spaceId, objectId string, isArchived bool) (objectgc.OrphanCandidates, error) {
	return objectgc.OrphanCandidates{}, nil
}
func (s *fileGCDummy) RestoreOrphansOnLinksAdded(spaceId, contextId string, addedLinks []string) ([]string, error) {
	return nil, nil
}

func (s *fileGCDummy) ListOrphans(spaceId string) ([]objectgc.OrphanItem, error) {
	return nil, nil
}

type actionType int

const (
	actionTypeSubscribe = actionType(iota + 1)
	actionTypeUnsubscribe
)

type recordedAction struct {
	actionType actionType
	subId      string
}

type fixture struct {
	*service

	objectGetter         *mock_cache.MockObjectWaitGetterComponent
	subscriptionService  *mock_chatsubscription.MockService
	app                  *app.App
	crossSpaceSubService *mock_crossspacesub.MockService
	ftSearch             *mock_ftsearch.MockFTSearch
	objectStore          *objectstore.StoreFixture
	chatRepoService      *chatRepoServiceDummy

	lock sync.Mutex
	// recorded actions (subscribe/unsubscribe) per chat object, in temporal order
	actions map[string][]recordedAction
	// broadcasts captured from the event sender
	broadcasts []*pb.Event
	// when true, SubscribeLastMessages returns no messages (simulates a chat
	// whose message store is not loaded yet). Set before start().
	subscribeReturnsNoMessages bool
}

// waitForBroadcasts polls until pred reports satisfied for the captured
// broadcasts, returning the snapshot it matched on. Fails on timeout.
func (fx *fixture) waitForBroadcasts(t *testing.T, pred func([]*pb.Event) bool) []*pb.Event {
	timer := time.NewTimer(time.Second)
	ticker := time.NewTicker(2 * time.Millisecond)
	for {
		select {
		case <-timer.C:
			fx.lock.Lock()
			snapshot := append([]*pb.Event(nil), fx.broadcasts...)
			fx.lock.Unlock()
			t.Fatalf("wait for broadcasts: timeout, got %d events: %v", len(snapshot), snapshot)
			return nil
		case <-ticker.C:
		}
		fx.lock.Lock()
		snapshot := append([]*pb.Event(nil), fx.broadcasts...)
		fx.lock.Unlock()
		if pred(snapshot) {
			return snapshot
		}
	}
}

func (fx *fixture) recordAction(chatObjectId string, a recordedAction) {
	fx.lock.Lock()
	defer fx.lock.Unlock()

	fx.actions[chatObjectId] = append(fx.actions[chatObjectId], a)
}

func (fx *fixture) waitForActions(t *testing.T, want map[string][]recordedAction) {
	timer := time.NewTimer(time.Second)
	ticker := time.NewTicker(2 * time.Millisecond)

	for {
		select {
		case <-timer.C:
			t.Fatal("wait for actions: timeout")
		case <-ticker.C:
		}

		fx.lock.Lock()
		if reflect.DeepEqual(want, fx.actions) {
			fx.lock.Unlock()
			return
		}
		fx.lock.Unlock()
	}
}

func newFixture(t *testing.T) *fixture {
	objectStore := objectstore.NewStoreFixture(t)
	objectGetter := mock_cache.NewMockObjectWaitGetterComponent(t)
	crossSpaceSubService := mock_crossspacesub.NewMockService(t)
	subscriptionService := mock_chatsubscription.NewMockService(t)
	idResolver := mock_idresolver.NewMockResolver(t)
	idResolver.EXPECT().ResolveSpaceID(mock.Anything).Return("", nil).Maybe()
	eventSender := mock_event.NewMockSender(t)
	detailService := mock_detailservice.NewMockService(t)
	ftSearch := mock_ftsearch.NewMockFTSearch(t)
	chatRepoService := &chatRepoServiceDummy{}

	fx := &fixture{
		service:              New().(*service),
		crossSpaceSubService: crossSpaceSubService,
		subscriptionService:  subscriptionService,
		objectGetter:         objectGetter,
		ftSearch:             ftSearch,
		objectStore:          objectStore,
		chatRepoService:      chatRepoService,
		actions:              map[string][]recordedAction{},
	}
	eventSender.EXPECT().Broadcast(mock.Anything).Run(func(e *pb.Event) {
		fx.lock.Lock()
		fx.broadcasts = append(fx.broadcasts, e)
		fx.lock.Unlock()
	}).Maybe()

	ctx := context.Background()
	a := new(app.App)
	a.Register(objectStore)
	a.Register(testutil.PrepareMock(ctx, a, objectGetter))
	a.Register(testutil.PrepareMock(ctx, a, crossSpaceSubService))
	a.Register(testutil.PrepareMock(ctx, a, subscriptionService))
	a.Register(testutil.PrepareMock(ctx, a, idResolver))
	a.Register(testutil.PrepareMock(ctx, a, eventSender))
	a.Register(testutil.PrepareMock(ctx, a, ftSearch))
	a.Register(&pushServiceDummy{})
	a.Register(&accountServiceDummy{})
	a.Register(testutil.PrepareMock(ctx, a, detailService))
	a.Register(&fileGCDummy{})
	a.Register(chatRepoService)
	a.Register(fx)

	fx.app = a

	fx.expectSubscribe(t)
	return fx
}

func (fx *fixture) start(t *testing.T) {
	err := fx.app.Start(context.Background())
	require.NoError(t, err)
}

func givenLastMessages() []*chatmodel.Message {
	return []*chatmodel.Message{
		{
			ChatMessage: &model.ChatMessage{
				Id: "messageId1",
			},
		},
	}
}

func givenLastState() *model.ChatState {
	return &model.ChatState{
		Messages: &model.ChatStateUnreadState{
			Counter:       2,
			OldestOrderId: "abc",
		},
		Mentions: &model.ChatStateUnreadState{
			Counter:       1,
			OldestOrderId: "aaa",
		},
	}
}

func givenDependencies() map[string][]*domain.Details {
	return map[string][]*domain.Details{
		"messageId1": {
			domain.NewDetails().SetString(bundle.RelationKeyId, "depId1"),
		},
	}
}

func (fx *fixture) expectSubscribe(t *testing.T) {
	fx.subscriptionService.EXPECT().SubscribeLastMessages(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req chatsubscription.SubscribeLastMessagesRequest) (*chatsubscription.SubscribeLastMessagesResponse, error) {
		fx.recordAction(req.ChatObjectId, recordedAction{
			actionType: actionTypeSubscribe,
			subId:      req.SubId,
		})
		if fx.subscribeReturnsNoMessages {
			// Message store not loaded yet: no messages available.
			return &chatsubscription.SubscribeLastMessagesResponse{
				Messages:     nil,
				ChatState:    givenLastState(),
				Dependencies: nil,
			}, nil
		}
		return &chatsubscription.SubscribeLastMessagesResponse{
			Messages:     givenLastMessages(),
			ChatState:    givenLastState(),
			Dependencies: givenDependencies(),
		}, nil
	}).Maybe()

	fx.subscriptionService.EXPECT().Unsubscribe(mock.Anything, mock.Anything).RunAndReturn(func(chatObjectId string, subId string) error {
		fx.recordAction(chatObjectId, recordedAction{
			actionType: actionTypeUnsubscribe,
			subId:      subId,
		})
		return nil
	}).Maybe()
}

func (fx *fixture) assertSendEvents(t *testing.T, chatIds []string) {
	manager := mock_chatsubscription.NewMockManager(t)
	manager.EXPECT().Lock().Return()
	manager.EXPECT().GetChatState().Return(&model.ChatState{}).Maybe()
	manager.EXPECT().Unlock().Return()

	for _, chatId := range chatIds {
		fx.subscriptionService.EXPECT().GetManager(mock.Anything, chatId).Return(manager, nil)
	}
}

func TestSubscribeToMessagePreviews(t *testing.T) {
	t.Run("subscribe to all existing chats", func(t *testing.T) {
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{
				domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
					bundle.RelationKeyId:      domain.String("chat1"),
					bundle.RelationKeySpaceId: domain.String("space1"),
				}),
				domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
					bundle.RelationKeyId:      domain.String("chat2"),
					bundle.RelationKeySpaceId: domain.String("space2"),
				}),
			},
		}, nil).Maybe()

		fx.start(t)

		resp, err := fx.SubscribeToMessagePreviews(ctx, "previewSub1")
		require.NoError(t, err)

		wantPreviews := []*ChatPreview{
			{
				SpaceId:      "space1",
				ChatObjectId: "chat1",
				State:        givenLastState(),
				Message:      givenLastMessages()[0],
				Dependencies: givenDependencies()["messageId1"],
			},
			{
				SpaceId:      "space2",
				ChatObjectId: "chat2",
				State:        givenLastState(),
				Message:      givenLastMessages()[0],
				Dependencies: givenDependencies()["messageId1"],
			},
		}
		assert.ElementsMatch(t, wantPreviews, resp.Previews)

		fx.waitForActions(t, map[string][]recordedAction{
			"chat1": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
			},
			"chat2": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
			},
		})
	})

	t.Run("chats are added via subscription", func(t *testing.T) {
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.assertSendEvents(t, []string{"chat1", "chat2"})

		fx.start(t)

		fx.chatObjectsSubQueue.Add(ctx, &pb.EventMessage{
			SpaceId: "space1",
			Value: &pb.EventMessageValueOfSubscriptionAdd{
				SubscriptionAdd: &pb.EventObjectSubscriptionAdd{
					Id: "chat1",
				},
			},
		})
		fx.chatObjectsSubQueue.Add(ctx, &pb.EventMessage{
			SpaceId: "space2",
			Value: &pb.EventMessageValueOfSubscriptionAdd{
				SubscriptionAdd: &pb.EventObjectSubscriptionAdd{
					Id: "chat2",
				},
			},
		})

		resp, err := fx.SubscribeToMessagePreviews(ctx, "previewSub1")
		require.NoError(t, err)
		assert.NotNil(t, resp)

		fx.waitForActions(t, map[string][]recordedAction{
			"chat1": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
			},
			"chat2": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
			},
		})
	})

	t.Run("chats removed via subscription", func(t *testing.T) {
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{
				domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
					bundle.RelationKeyId:      domain.String("chat1"),
					bundle.RelationKeySpaceId: domain.String("space1"),
				}),
				domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
					bundle.RelationKeyId:      domain.String("chat2"),
					bundle.RelationKeySpaceId: domain.String("space2"),
				}),
			},
		}, nil).Maybe()

		fx.start(t)

		fx.chatObjectsSubQueue.Add(ctx, &pb.EventMessage{
			SpaceId: "space1",
			Value: &pb.EventMessageValueOfSubscriptionRemove{
				SubscriptionRemove: &pb.EventObjectSubscriptionRemove{
					Id: "chat1",
				},
			},
		})

		resp, err := fx.SubscribeToMessagePreviews(ctx, "previewSub1")
		require.NoError(t, err)
		assert.NotNil(t, resp)

		fx.waitForActions(t, map[string][]recordedAction{
			"chat1": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
				{
					actionType: actionTypeUnsubscribe,
					subId:      "previewSub1",
				},
			},
			"chat2": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
			},
		})
	})

	t.Run("subscribe to all existing chats multiple times", func(t *testing.T) {
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{
				domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
					bundle.RelationKeyId:      domain.String("chat1"),
					bundle.RelationKeySpaceId: domain.String("space1"),
				}),
				domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
					bundle.RelationKeyId:      domain.String("chat2"),
					bundle.RelationKeySpaceId: domain.String("space2"),
				}),
			},
		}, nil).Maybe()

		fx.start(t)

		resp, err := fx.SubscribeToMessagePreviews(ctx, "previewSub1")
		require.NoError(t, err)
		assert.NotNil(t, resp)
		resp, err = fx.SubscribeToMessagePreviews(ctx, "previewSub2")
		require.NoError(t, err)
		assert.NotNil(t, resp)

		fx.waitForActions(t, map[string][]recordedAction{
			"chat1": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub2",
				},
			},
			"chat2": {
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub1",
				},
				{
					actionType: actionTypeSubscribe,
					subId:      "previewSub2",
				},
			},
		})
	})
}

// TestSubscribeToMessagePreviews_ChatAddedAfterSubscribe reproduces the
// "onChatAdded hook" deficiency on develop.
//
// A chat object that appears AFTER SubscribeToMessagePreviews is backfilled via
// the onChatAddedAsync hook (monitorMessagePreviews.OnAdd). The initial RPC
// response delivers a full ChatPreview that includes the message Dependencies
// (creator/attachments). The async hook must deliver an equivalent preview, but
// it broadcasts an EventChatAdd with Dependencies left nil — so a late-joining
// chat's preview arrives without its sender/attachment metadata.
func TestSubscribeToMessagePreviews_ChatAddedAfterSubscribe(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()

	// No chats exist at subscription time.
	fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
		Records: []*domain.Details{},
	}, nil).Maybe()

	// onChatAddedAsync needs a manager for the late chat.
	fx.assertSendEvents(t, []string{"chat1"})

	fx.start(t)

	// Subscribe first: previews is empty.
	resp, err := fx.SubscribeToMessagePreviews(ctx, "previewSub1")
	require.NoError(t, err)
	require.Empty(t, resp.Previews)

	// Now a chat appears (cross-space sub OnAdd, forwarded to the internal queue).
	err = fx.chatObjectsSubQueue.Add(ctx, &pb.EventMessage{
		SpaceId: "space1",
		Value: &pb.EventMessageValueOfSubscriptionAdd{
			SubscriptionAdd: &pb.EventObjectSubscriptionAdd{
				Id: "chat1",
			},
		},
	})
	require.NoError(t, err)

	// The hook fires: SubscribeLastMessages is invoked for chat1 under previewSub1.
	fx.waitForActions(t, map[string][]recordedAction{
		"chat1": {{actionType: actionTypeSubscribe, subId: "previewSub1"}},
	})

	// The client receives an EventChatAdd carrying the last message...
	events := fx.waitForBroadcasts(t, func(evs []*pb.Event) bool {
		for _, e := range evs {
			for _, m := range e.Messages {
				if m.GetChatAdd() != nil {
					return true
				}
			}
		}
		return false
	})

	var chatAdd *pb.EventChatAdd
	for _, e := range events {
		for _, m := range e.Messages {
			if ca := m.GetChatAdd(); ca != nil {
				chatAdd = ca
			}
		}
	}
	require.NotNil(t, chatAdd, "client must receive a ChatAdd for the late-added chat")
	require.Equal(t, "messageId1", chatAdd.Id)

	// ...but, unlike the initial ChatPreview response, the message Dependencies
	// (creator/attachments) are dropped on the async backfill path.
	// givenDependencies() returns one dep (depId1) for messageId1.
	require.NotEmpty(t, chatAdd.Dependencies,
		"late-added chat preview must carry message dependencies, like the initial SubscribeToMessagePreviews response")
}

// TestSubscribeToMessagePreviews_ChatAddedAfterSubscribe_StoreNotReady documents
// the reactive contract for a chat backfilled while its message store is not
// loaded yet.
//
// onChatAddedAsync has no last message to send immediately, but it still
// registers subId on the chat's subscription manager via SubscribeLastMessages.
// The actual message is then delivered reactively, not by polling: once the chat
// object finishes loading it calls subscription.Flush, and the manager emits the
// last message (with dependencies) to subId. So the chats service's only
// obligation here is to establish that subscription, which it must do even when
// no message is available yet.
func TestSubscribeToMessagePreviews_ChatAddedAfterSubscribe_StoreNotReady(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()

	// The late chat's message store is not loaded yet: no message available.
	fx.subscribeReturnsNoMessages = true

	// No chats exist at subscription time.
	fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
		Records: []*domain.Details{},
	}, nil).Maybe()

	// onChatAddedAsync needs a manager for the late chat.
	fx.assertSendEvents(t, []string{"chat1"})

	fx.start(t)

	resp, err := fx.SubscribeToMessagePreviews(ctx, "previewSub1")
	require.NoError(t, err)
	require.Empty(t, resp.Previews)

	// A chat appears after subscribe; its message store is not ready yet.
	err = fx.chatObjectsSubQueue.Add(ctx, &pb.EventMessage{
		SpaceId: "space1",
		Value: &pb.EventMessageValueOfSubscriptionAdd{
			SubscriptionAdd: &pb.EventObjectSubscriptionAdd{
				Id: "chat1",
			},
		},
	})
	require.NoError(t, err)

	// The chat's message subscription must still be registered (so the reactive
	// Flush can deliver the message once the store loads), even though there is
	// no message to send right now.
	fx.waitForActions(t, map[string][]recordedAction{
		"chat1": {{actionType: actionTypeSubscribe, subId: "previewSub1"}},
	})

	// The hook completes by broadcasting a ChatStateUpdate; the last message
	// itself arrives later via the reactive Flush path (not exercised here, as
	// the manager is mocked).
	fx.waitForBroadcasts(t, func(evs []*pb.Event) bool {
		for _, e := range evs {
			for _, m := range e.Messages {
				if m.GetChatStateUpdate() != nil {
					return true
				}
			}
		}
		return false
	})
}

func TestApplyEmojiMarks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		text  string
		marks []*model.BlockContentTextMark
		want  string
	}{
		{
			name:  "empty text",
			text:  "",
			marks: []*model.BlockContentTextMark{},
			want:  "",
		},
		{
			name:  "no marks",
			text:  "hello",
			marks: []*model.BlockContentTextMark{},
			want:  "hello",
		},
		{
			name: "invalid range",
			text: "hello",
			marks: []*model.BlockContentTextMark{
				{
					Type: model.BlockContentTextMark_Emoji,
					Range: &model.Range{
						From: 100,
						To:   101,
					},
					Param: "👍",
				},
			},
			want: "hello",
		},
		{
			name: "only emoji",
			text: " ",
			marks: []*model.BlockContentTextMark{
				{
					Type: model.BlockContentTextMark_Emoji,
					Range: &model.Range{
						From: 0,
						To:   1,
					},
					Param: "👍",
				},
			},
			want: "👍",
		},
		{
			name: "with cyrillic symbol",
			text: "ц ",
			marks: []*model.BlockContentTextMark{
				{
					Type: model.BlockContentTextMark_Emoji,
					Range: &model.Range{
						From: 1,
						To:   2,
					},
					Param: "👍",
				},
			},
			want: "ц👍",
		},
		{
			name: "multiple marks",
			text: " a b ",
			marks: []*model.BlockContentTextMark{
				{
					Type: model.BlockContentTextMark_Emoji,
					Range: &model.Range{
						From: 0,
						To:   1,
					},
					Param: "👍",
				},
				{
					Type: model.BlockContentTextMark_Emoji,
					Range: &model.Range{
						From: 2,
						To:   3,
					},
					Param: "👌",
				},
				{
					Type: model.BlockContentTextMark_Emoji,
					Range: &model.Range{
						From: 4,
						To:   5,
					},
					Param: "😀",
				},
			},
			want: "👍a👌b😀",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := applyEmojiMarks(tc.text, tc.marks)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestBuildPushPayload(t *testing.T) {
	t.Run("basic message with space and sender names", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		spaceId := "space1"
		spaceName := "My Workspace"
		senderName := "John Doe"
		participantId := domain.NewParticipantId(spaceId, "testAccountId")

		// Set up space name and ux type
		fx.objectStore.AddObjects(t, objectstore.TestTechSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String("spaceView1"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeyTargetSpaceId:  domain.String(spaceId),
				bundle.RelationKeyName:           domain.String(spaceName),
				bundle.RelationKeySpaceUxType:    domain.Int64(int64(model.SpaceUxType_Chat)),
			},
		})

		// Set up sender name (participant)
		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:   domain.String(participantId),
				bundle.RelationKeyName: domain.String(senderName),
			},
		})

		fx.start(t)

		req := pushNotificationRequest{
			spaceId:      spaceId,
			chatObjectId: "chat1",
			chatName:     "General",
			messageId:    "msg1",
			message: &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Message: &model.ChatMessageMessageContent{
						Text: "Hello world",
					},
				},
			},
		}
		want := &chatpush.Payload{
			SpaceId:     spaceId,
			SpaceUxType: int(model.SpaceUxType_Chat),
			SenderId:    "testAccountId",
			Type:        chatpush.ChatMessage,
			NewMessagePayload: &chatpush.NewMessagePayload{
				ChatId:         "chat1",
				MsgId:          "msg1",
				SpaceName:      spaceName,
				ChatName:       "General",
				SenderName:     senderName,
				Text:           "Hello world",
				HasAttachments: false,
				Attachments:    nil,
			},
		}

		// when
		got, err := fx.buildPushPayload(req)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("message with attachments", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		spaceId := "space1"

		// Set up attachment details
		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String("file1"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_file)),
			},
		})

		fx.start(t)

		req := pushNotificationRequest{
			spaceId:      spaceId,
			chatObjectId: "chat1",
			chatName:     "Team Chat",
			messageId:    "msg1",
			message: &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Message: &model.ChatMessageMessageContent{
						Text: "Check this file",
					},
					Attachments: []*model.ChatMessageAttachment{
						{Target: "file1"},
					},
				},
			},
		}
		want := &chatpush.Payload{
			SpaceId:  spaceId,
			SenderId: "testAccountId",
			Type:     chatpush.ChatMessage,
			NewMessagePayload: &chatpush.NewMessagePayload{
				ChatId:         "chat1",
				MsgId:          "msg1",
				SpaceName:      "",
				ChatName:       "Team Chat",
				SenderName:     "",
				Text:           "Check this file",
				HasAttachments: true,
				Attachments: []*chatpush.Attachment{
					{Layout: int(model.ObjectType_file)},
				},
			},
		}

		// when
		got, err := fx.buildPushPayload(req)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("message with emoji marks", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()
		fx.start(t)

		req := pushNotificationRequest{
			spaceId:      "space1",
			chatObjectId: "chat1",
			chatName:     "Fun Chat",
			messageId:    "msg1",
			message: &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Message: &model.ChatMessageMessageContent{
						Text: "Great  ",
						Marks: []*model.BlockContentTextMark{
							{
								Type:  model.BlockContentTextMark_Emoji,
								Range: &model.Range{From: 6, To: 7},
								Param: "👍",
							},
						},
					},
				},
			},
		}
		want := &chatpush.Payload{
			SpaceId:  "space1",
			SenderId: "testAccountId",
			Type:     chatpush.ChatMessage,
			NewMessagePayload: &chatpush.NewMessagePayload{
				ChatId:         "chat1",
				MsgId:          "msg1",
				SpaceName:      "",
				ChatName:       "Fun Chat",
				SenderName:     "",
				Text:           "Great 👍",
				HasAttachments: false,
				Attachments:    nil,
			},
		}

		// when
		got, err := fx.buildPushPayload(req)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("empty chat name", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()
		fx.start(t)

		req := pushNotificationRequest{
			spaceId:      "space1",
			chatObjectId: "chat1",
			chatName:     "",
			messageId:    "msg1",
			message: &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Message: &model.ChatMessageMessageContent{
						Text: "Hello",
					},
				},
			},
		}
		want := &chatpush.Payload{
			SpaceId:  "space1",
			SenderId: "testAccountId",
			Type:     chatpush.ChatMessage,
			NewMessagePayload: &chatpush.NewMessagePayload{
				ChatId:         "chat1",
				MsgId:          "msg1",
				SpaceName:      "",
				ChatName:       "",
				SenderName:     "",
				Text:           "Hello",
				HasAttachments: false,
				Attachments:    nil,
			},
		}

		// when
		got, err := fx.buildPushPayload(req)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("one-to-one space", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		spaceId := "space1"
		spaceName := "Direct Chat"
		participantId := domain.NewParticipantId(spaceId, "testAccountId")

		// Set up space view with OneToOne ux type
		fx.objectStore.AddObjects(t, objectstore.TestTechSpaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:             domain.String("spaceView1"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_spaceView)),
				bundle.RelationKeyTargetSpaceId:  domain.String(spaceId),
				bundle.RelationKeyName:           domain.String(spaceName),
				bundle.RelationKeySpaceUxType:    domain.Int64(int64(model.SpaceUxType_OneToOne)),
			},
		})

		// Set up sender name
		fx.objectStore.AddObjects(t, spaceId, []objectstore.TestObject{
			{
				bundle.RelationKeyId:   domain.String(participantId),
				bundle.RelationKeyName: domain.String("Alice"),
			},
		})

		fx.start(t)

		req := pushNotificationRequest{
			spaceId:      spaceId,
			chatObjectId: "chat1",
			chatName:     "Direct",
			messageId:    "msg1",
			message: &chatmodel.Message{
				ChatMessage: &model.ChatMessage{
					Message: &model.ChatMessageMessageContent{
						Text: "Hey there",
					},
				},
			},
		}
		want := &chatpush.Payload{
			SpaceId:     spaceId,
			SpaceUxType: int(model.SpaceUxType_OneToOne),
			SenderId:    "testAccountId",
			Type:        chatpush.ChatMessage,
			NewMessagePayload: &chatpush.NewMessagePayload{
				ChatId:         "chat1",
				MsgId:          "msg1",
				SpaceName:      spaceName,
				ChatName:       "Direct",
				SenderName:     "Alice",
				Text:           "Hey there",
				HasAttachments: false,
				Attachments:    nil,
			},
		}

		// when
		got, err := fx.buildPushPayload(req)

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

func TestService_Search(t *testing.T) {
	chatId := "chat1"
	spaceId := "space1"
	t.Run("success", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "file", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 11.11,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{5, 9}, {33, 37}},
						Text:   "This file is called profile.yaml",
					},
				},
			},
			{
				Score: 3.14,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg2").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{3, 7}},
						Text:   "QA filed the issue",
					},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			assert.Len(t, ids, 2)
			assert.Contains(t, ids, "msg1")
			assert.Contains(t, ids, "msg2")
			return []*chatmodel.Message{
				{ChatMessage: &model.ChatMessage{Id: "msg1"}},
				{ChatMessage: &model.ChatMessage{Id: "msg2"}},
			}, nil
		}}

		fx.start(t)

		// when
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "file",
			Limit:    10,
			Offset:   0,
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 2)
	})

	t.Run("with limit - returns only limited results", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "test", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 10.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 4}},
						Text:   "test message 1",
					},
				},
			},
			{
				Score: 9.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg2").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 4}},
						Text:   "test message 2",
					},
				},
			},
			{
				Score: 8.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg3").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 4}},
						Text:   "test message 3",
					},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{Id: id}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "test",
			Limit:    2, // limit to 2 results
			Offset:   0,
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 2)
	})

	t.Run("with offset - skips first results", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "query", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 10.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 5}},
						Text:   "query result 1",
					},
				},
			},
			{
				Score: 9.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg2").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 5}},
						Text:   "query result 2",
					},
				},
			},
			{
				Score: 8.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg3").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 5}},
						Text:   "query result 3",
					},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{Id: id}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "query",
			Limit:    10,
			Offset:   1, // skip first result
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 2) // should return 2 results (msg2 and msg3)
	})

	t.Run("with limit and offset - pagination", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		ftResults := make([]*ftsearch.DocumentMatch, 0)
		for i := 1; i <= 10; i++ {
			ftResults = append(ftResults, &ftsearch.DocumentMatch{
				Score: float64(11 - i), // descending scores
				ID:    domain.NewObjectPathWithMessage(chatId, fmt.Sprintf("msg%d", i)).String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 4}},
						Text:   fmt.Sprintf("text message %d", i),
					},
				},
			})
		}
		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "text", mock.Anything, mock.Anything).Return(ftResults, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{Id: id}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when - get second page with 3 items per page
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "text",
			Limit:    3,
			Offset:   3, // skip first 3 results
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 3)
		assert.Equal(t, "msg4", results[0].Message.Id)
		assert.Equal(t, "msg5", results[1].Message.Id)
		assert.Equal(t, "msg6", results[2].Message.Id)
	})

	t.Run("with sort by score desc", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "search", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 5.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 6}},
						Text:   "search result low score",
					},
				},
			},
			{
				Score: 10.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg2").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 6}},
						Text:   "search result high score",
					},
				},
			},
			{
				Score: 7.5,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg3").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {
						Ranges: [][]int{{0, 6}},
						Text:   "search result medium score",
					},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{Id: id}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when - sort by score descending
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "search",
			Sorts: []*model.SearchMessageSort{
				{
					Key:  model.SearchMessageSort_SCORE,
					Type: model.SearchMessageSort_Desc,
				},
			},
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 3)
		// verify descending score order
		assert.Equal(t, "msg2", results[0].Message.Id) // score 10.0
		assert.Equal(t, "msg3", results[1].Message.Id) // score 7.5
		assert.Equal(t, "msg1", results[2].Message.Id) // score 5.0
	})

	t.Run("with sort by order_id asc", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "msg", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 5.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 3}}, Text: "msg content 1"},
				},
			},
			{
				Score: 6.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg2").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 3}}, Text: "msg content 2"},
				},
			},
			{
				Score: 7.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg3").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 3}}, Text: "msg content 3"},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{
					Id:      id,
					OrderId: fmt.Sprintf("order_%s", id), // order_msg1, order_msg2, order_msg3
				}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when - sort by orderId ascending
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "msg",
			Sorts: []*model.SearchMessageSort{
				{
					Key:  model.SearchMessageSort_ORDER_ID,
					Type: model.SearchMessageSort_Asc,
				},
			},
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 3)
		// verify ascending orderId order
		assert.Equal(t, "msg1", results[0].Message.Id)
		assert.Equal(t, "msg2", results[1].Message.Id)
		assert.Equal(t, "msg3", results[2].Message.Id)
	})

	t.Run("with sort by created_at desc", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "text", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 5.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 4}}, Text: "text old"},
				},
			},
			{
				Score: 6.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg2").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 4}}, Text: "text new"},
				},
			},
			{
				Score: 7.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg3").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 4}}, Text: "text middle"},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				timestamp := int64(1000 + i) // msg1=1000, msg2=1001, msg3=1002
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{
					Id:        id,
					CreatedAt: timestamp,
				}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when - sort by createdAt descending (newest first)
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "text",
			Sorts: []*model.SearchMessageSort{
				{
					Key:  model.SearchMessageSort_CREATED_AT,
					Type: model.SearchMessageSort_Desc,
				},
			},
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 3)
		// verify descending createdAt order (newest first)
		assert.Equal(t, "msg3", results[0].Message.Id) // timestamp 1002
		assert.Equal(t, "msg2", results[1].Message.Id) // timestamp 1001
		assert.Equal(t, "msg1", results[2].Message.Id) // timestamp 1000
	})

	t.Run("with multiple sorts - primary and secondary", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "test", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 5.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 4}}, Text: "test a"},
				},
			},
			{
				Score: 5.0, // same score as msg1
				ID:    domain.NewObjectPathWithMessage(chatId, "msg2").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 4}}, Text: "test b"},
				},
			},
			{
				Score: 7.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg3").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 4}}, Text: "test c"},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			orderMap := map[string]string{
				"msg1": "order_002",
				"msg2": "order_001",
				"msg3": "order_003",
			}
			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{
					Id:      id,
					OrderId: orderMap[id],
				}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when - sort by score desc, then by orderId asc
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "test",
			Sorts: []*model.SearchMessageSort{
				{
					Key:  model.SearchMessageSort_SCORE,
					Type: model.SearchMessageSort_Desc,
				},
				{
					Key:  model.SearchMessageSort_ORDER_ID,
					Type: model.SearchMessageSort_Asc,
				},
			},
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 3)
		// verify: first by score desc, then by orderId asc
		assert.Equal(t, "msg3", results[0].Message.Id) // score 7.0
		assert.Equal(t, "msg2", results[1].Message.Id) // score 5.0, orderId order_001
		assert.Equal(t, "msg1", results[2].Message.Id) // score 5.0, orderId order_002
	})

	t.Run("filters by chat id - excludes other chats", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		// FTSearch returns results from multiple chats
		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "query", mock.Anything, mock.Anything).Return([]*ftsearch.DocumentMatch{
			{
				Score: 10.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg1").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 5}}, Text: "query in chat1"},
				},
			},
			{
				Score: 9.0,
				ID:    domain.NewObjectPathWithMessage("chat2", "msg2").String(), // different chat
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 5}}, Text: "query in chat2"},
				},
			},
			{
				Score: 8.0,
				ID:    domain.NewObjectPathWithMessage(chatId, "msg3").String(),
				Fragments: map[string]*ftsearch.Highlight{
					"Text": {Ranges: [][]int{{0, 5}}, Text: "query in chat1 again"},
				},
			},
		}, nil)

		fx.chatRepoService.repo = &fakeChatRepository{messagesByIdsFn: func(ids []string) ([]*chatmodel.Message, error) {
			// Should only receive msg1 and msg3, not msg2 (different chat)
			assert.Len(t, ids, 2)
			assert.Contains(t, ids, "msg1")
			assert.Contains(t, ids, "msg3")
			assert.NotContains(t, ids, "msg2")

			messages := make([]*chatmodel.Message, len(ids))
			for i, id := range ids {
				messages[i] = &chatmodel.Message{ChatMessage: &model.ChatMessage{Id: id}}
			}
			return messages, nil
		}}

		fx.start(t)

		// when
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "query",
		})

		// then
		assert.NoError(t, err)
		assert.Len(t, results, 2) // only messages from chat1
	})

	t.Run("returns error when ft search fails", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.ftSearch.EXPECT().SearchChat(spaceId, chatId, "error", mock.Anything, mock.Anything).Return(nil, fmt.Errorf("search index error"))

		fx.start(t)

		// when
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "error",
		})

		// then
		assert.Error(t, err)
		assert.Nil(t, results)
		assert.Contains(t, err.Error(), "search ft")
	})

	t.Run("empty query browses the chat's last messages, no FT involved", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		// no ftSearch expectation: browse must not query the index
		fx.chatRepoService.repo = &fakeChatRepository{lastMessages: []*chatmodel.Message{
			{ChatMessage: &model.ChatMessage{Id: "msgNew", CreatedAt: 300}},
			{ChatMessage: &model.ChatMessage{Id: "msgMid", CreatedAt: 200}},
			{ChatMessage: &model.ChatMessage{Id: "msgOld", CreatedAt: 100}},
		}}

		fx.start(t)

		// when
		results, err := fx.Search(ctx, &pb.RpcChatSearchRequest{
			SpaceId:  spaceId,
			ChatId:   chatId,
			FullText: "",
		})

		// then
		assert.NoError(t, err)
		require.Len(t, results, 3)
		got := []string{results[0].MessageId, results[1].MessageId, results[2].MessageId}
		// default browse order: CREATED_AT desc
		assert.Equal(t, []string{"msgNew", "msgMid", "msgOld"}, got)
		assert.Equal(t, chatId, results[0].ChatId)
		assert.Equal(t, spaceId, results[0].SpaceId)
	})
}

func TestService_PinMessages(t *testing.T) {
	t.Run("pin single message successfully", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()
		chatObjectId := "chatId1"
		messageIds := []string{"msg1"}

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		mockChat := mock_chatobject.NewMockStoreObject(t)
		mockChat.EXPECT().Space().Return(openChatSpace(t))
		mockChat.EXPECT().Lock().Return()
		mockChat.EXPECT().Unlock().Return()
		mockChat.EXPECT().SetMessagesPinned(mock.Anything, []string{"msg1"}, true).Return(nil)

		fx.objectGetter.EXPECT().WaitAndGetObject(mock.Anything, chatObjectId).Return(mockChat, nil)

		fx.start(t)

		// when
		err := fx.PinMessages(ctx, chatObjectId, messageIds, true)

		// then
		require.NoError(t, err)
	})

	t.Run("pin multiple messages", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()
		chatObjectId := "chatId1"
		messageIds := []string{"msg1", "msg2", "msg3"}

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		mockChat := mock_chatobject.NewMockStoreObject(t)
		mockChat.EXPECT().Space().Return(openChatSpace(t))
		mockChat.EXPECT().Lock().Return()
		mockChat.EXPECT().Unlock().Return()
		mockChat.EXPECT().SetMessagesPinned(mock.Anything, []string{"msg1", "msg2", "msg3"}, true).Return(nil)

		fx.objectGetter.EXPECT().WaitAndGetObject(mock.Anything, chatObjectId).Return(mockChat, nil)

		fx.start(t)

		// when
		err := fx.PinMessages(ctx, chatObjectId, messageIds, true)

		// then
		require.NoError(t, err)
	})

	t.Run("pin message returns error on failure", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()
		chatObjectId := "chatId1"
		messageIds := []string{"msg1"}

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		mockChat := mock_chatobject.NewMockStoreObject(t)
		mockChat.EXPECT().Space().Return(openChatSpace(t))
		mockChat.EXPECT().Lock().Return()
		mockChat.EXPECT().Unlock().Return()
		mockChat.EXPECT().SetMessagesPinned(mock.Anything, []string{"msg1"}, true).Return(fmt.Errorf("message not found"))

		fx.objectGetter.EXPECT().WaitAndGetObject(mock.Anything, chatObjectId).Return(mockChat, nil)

		fx.start(t)

		// when
		err := fx.PinMessages(ctx, chatObjectId, messageIds, true)

		// then
		require.Error(t, err)
	})
}

func TestService_UnpinMessages(t *testing.T) {
	t.Run("unpin single message successfully", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()
		chatObjectId := "chatId1"
		messageIds := []string{"msg2"}

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		mockChat := mock_chatobject.NewMockStoreObject(t)
		mockChat.EXPECT().Space().Return(openChatSpace(t))
		mockChat.EXPECT().Lock().Return()
		mockChat.EXPECT().Unlock().Return()
		mockChat.EXPECT().SetMessagesPinned(mock.Anything, []string{"msg2"}, false).Return(nil)

		fx.objectGetter.EXPECT().WaitAndGetObject(mock.Anything, chatObjectId).Return(mockChat, nil)

		fx.start(t)

		// when
		err := fx.PinMessages(ctx, chatObjectId, messageIds, false)

		// then
		require.NoError(t, err)
	})
}

func TestService_GetPinnedMessages(t *testing.T) {
	t.Run("get pinned messages successfully", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()
		chatObjectId := "chatId1"

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		want := []*chatmodel.Message{
			{
				ChatMessage: &model.ChatMessage{
					Id:      "msg1",
					OrderId: "order1",
					Pinned:  true,
					Message: &model.ChatMessageMessageContent{
						Text: "First message",
					},
				},
			},
			{
				ChatMessage: &model.ChatMessage{
					Id:      "msg2",
					OrderId: "order2",
					Pinned:  true,
					Message: &model.ChatMessageMessageContent{
						Text: "Second message",
					},
				},
			},
		}

		// Pinned messages are served straight from the anystore repository — no smartblock /
		// change-tree build (GO-7340).
		fx.chatRepoService.repo = &fakeChatRepository{pinned: want}

		fx.start(t)

		// when
		got, err := fx.GetPinnedMessages(ctx, chatObjectId)

		// then
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "msg1", got[0].Id)
		assert.Equal(t, "msg2", got[1].Id)
	})

	t.Run("get pinned messages with no pinned messages", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()
		chatObjectId := "chatId1"

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		fx.chatRepoService.repo = &fakeChatRepository{pinned: nil}

		fx.start(t)

		// when
		got, err := fx.GetPinnedMessages(ctx, chatObjectId)

		// then
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func TestService_GetMessagesByIds(t *testing.T) {
	t.Run("returns messages from repository without building the tree", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ctx := context.Background()
		chatObjectId := "chatId1"

		fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
			Records: []*domain.Details{},
		}, nil).Maybe()

		want := []*chatmodel.Message{
			{ChatMessage: &model.ChatMessage{Id: "msg1", OrderId: "order1"}},
			{ChatMessage: &model.ChatMessage{Id: "msg2", OrderId: "order2"}},
		}

		// Served straight from the anystore repository — no smartblock / change-tree build (GO-7340).
		// No WaitAndGetObject expectation is set, so any attempt to build the tree fails the test.
		fx.chatRepoService.repo = &fakeChatRepository{messagesByIds: want}

		fx.start(t)

		// when
		got, err := fx.GetMessagesByIds(ctx, chatObjectId, []string{"msg1", "msg2"})

		// then
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "msg1", got[0].Id)
		assert.Equal(t, "msg2", got[1].Id)
	})
}

// openChatSpace is the space of a chat that asks for no write grant.
func openChatSpace(t *testing.T) smartblock.Space {
	spc := smartblock.NewMockSpace(t)
	spc.EXPECT().WriteGate().Return(nil)
	return spc
}
