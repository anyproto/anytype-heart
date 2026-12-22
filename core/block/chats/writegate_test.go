package chats

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/chats/chatmodel"
	"github.com/anyproto/anytype-heart/core/block/editor/chatobject/mock_chatobject"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver/mock_idresolver"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const (
	gateChatId  = "chatId1"
	gateSpaceId = "space1"
)

// countingPush counts the push notifications of the chats.
type countingPush struct {
	pushServiceDummy
	notified atomic.Int64
}

func (p *countingPush) Notify(context.Context, string, string, []string, []byte) error {
	p.notified.Add(1)
	return nil
}

// chatWrites are the requests that change a chat: each asks the space of the chat before
// it touches the chat.
var chatWrites = map[string]func(ctx context.Context, s *service) error{
	"AddMessage": func(ctx context.Context, s *service) error {
		_, err := s.AddMessage(ctx, nil, gateChatId, &chatmodel.Message{ChatMessage: &model.ChatMessage{
			Message:     &model.ChatMessageMessageContent{Text: "hello"},
			Attachments: []*model.ChatMessageAttachment{{Target: "file1", Type: model.ChatMessageAttachment_FILE}},
		}})
		return err
	},
	"EditMessage": func(ctx context.Context, s *service) error {
		return s.EditMessage(ctx, gateChatId, "msg1", &chatmodel.Message{ChatMessage: &model.ChatMessage{}})
	},
	"ToggleMessageReaction": func(ctx context.Context, s *service) error {
		_, err := s.ToggleMessageReaction(ctx, gateChatId, "msg1", "👍")
		return err
	},
	"DeleteMessage": func(ctx context.Context, s *service) error {
		return s.DeleteMessage(ctx, gateChatId, "msg1")
	},
	"PinMessages": func(ctx context.Context, s *service) error {
		return s.PinMessages(ctx, gateChatId, []string{"msg1"}, true)
	},
}

// newGatedChat is a chat service over one chat whose space follows the grants. The chat
// takes no call that changes it unless a test expects one.
func newGatedChat(t *testing.T, grants *syncgrantstest.Fixture) (*fixture, *mock_chatobject.MockStoreObject, *countingPush) {
	fx := newFixture(t)
	fx.crossSpaceSubService.EXPECT().Subscribe(mock.Anything, mock.Anything).Return(&subscription.SubscribeResponse{
		Records: []*domain.Details{},
	}, nil).Maybe()
	spc := smartblock.NewMockSpace(t)
	spc.EXPECT().WriteGate().RunAndReturn(grants.WriteGate(gateSpaceId)).Maybe()
	chat := mock_chatobject.NewMockStoreObject(t)
	chat.EXPECT().Lock().Return().Maybe()
	chat.EXPECT().Unlock().Return().Maybe()
	chat.EXPECT().Space().Return(spc).Maybe()
	chat.EXPECT().SpaceID().Return(gateSpaceId).Maybe()
	fx.objectGetter.EXPECT().WaitAndGetObject(mock.Anything, gateChatId).Return(chat, nil).Maybe()
	fx.start(t)
	push := &countingPush{}
	fx.pushService = push
	// a deletion reads the message first, from a repository this fixture has none of:
	// the read fails and the deletion goes on, as it does when the message is not found
	resolver := mock_idresolver.NewMockResolver(t)
	resolver.EXPECT().ResolveSpaceID(mock.Anything).Return("", errors.New("no repository in this test")).Maybe()
	fx.spaceIdResolver = resolver
	return fx, chat, push
}

func TestService_ChatWritesInAGrantLockedSpace(t *testing.T) {
	for name, write := range chatWrites {
		t.Run("refused by the coordinator: the chat is not touched: "+name, func(t *testing.T) {
			// given: a chat that takes no change, and a message with an attachment
			grants := syncgrantstest.New(t)
			grants.SetWritable(authproto.Permission_SyncWrite, gateSpaceId, false)
			grants.SetRefused(authproto.Permission_SyncWrite, gateSpaceId, true)
			fx, _, push := newGatedChat(t, grants)

			// when
			err := write(context.Background(), fx.service)

			// then: nothing is stored, no attachment is touched and nobody is notified
			require.ErrorIs(t, err, syncgrants.ErrWriteGrantRequired)
			assert.Zero(t, push.notified.Load())
		})
	}

	for state, prepare := range map[string]func(grants *syncgrantstest.Fixture){
		"not enforced": func(*syncgrantstest.Fixture) {},
		"a lapsed receipt": func(grants *syncgrantstest.Fixture) {
			grants.SetWritable(authproto.Permission_SyncWrite, gateSpaceId, false)
		},
	} {
		t.Run("nothing refused: the chat is changed: "+state, func(t *testing.T) {
			// given
			grants := syncgrantstest.New(t)
			prepare(grants)
			fx, chat, _ := newGatedChat(t, grants)
			chat.EXPECT().EditMessage(mock.Anything, "msg1", mock.Anything).Return(nil).Once()
			chat.EXPECT().ToggleMessageReaction(mock.Anything, "msg1", "👍").Return(true, nil).Once()
			chat.EXPECT().SetMessagesPinned(mock.Anything, []string{"msg1"}, true).Return(nil).Once()
			chat.EXPECT().DeleteMessage(mock.Anything, "msg1").Return(nil).Once()
			chat.EXPECT().AddMessage(mock.Anything, mock.Anything, mock.Anything).Return("msg2", nil).Once()
			chat.EXPECT().Details().Return(domain.NewDetails()).Maybe()
			chat.EXPECT().Type().Return(coresb.SmartBlockTypeChatDerivedObject).Maybe()

			// when / then: each request reaches the chat and is answered
			for _, name := range []string{"EditMessage", "ToggleMessageReaction", "PinMessages", "DeleteMessage"} {
				require.NoError(t, chatWrites[name](context.Background(), fx.service), name)
			}
			messageId, err := fx.AddMessage(context.Background(), nil, gateChatId, &chatmodel.Message{ChatMessage: &model.ChatMessage{
				Message: &model.ChatMessageMessageContent{Text: "hello"},
			}})
			require.NoError(t, err)
			assert.Equal(t, "msg2", messageId)
		})
	}

	// A request of the local API is asked once, at its route, and let in as a whole: the
	// chat does not ask again for the space the route decided for, so a refusal that arrives
	// while the chat is opened does not stop a request that was let in.
	t.Run("refused after the route let the request in: the chat is changed", func(t *testing.T) {
		// given
		grants := syncgrantstest.New(t)
		grants.SetWritable(authproto.Permission_SyncWrite, gateSpaceId, false)
		grants.SetRefused(authproto.Permission_SyncWrite, gateSpaceId, true)
		fx, chat, _ := newGatedChat(t, grants)
		chat.EXPECT().EditMessage(mock.Anything, "msg1", mock.Anything).Return(nil).Once()
		chat.EXPECT().ToggleMessageReaction(mock.Anything, "msg1", "👍").Return(true, nil).Once()
		chat.EXPECT().SetMessagesPinned(mock.Anything, []string{"msg1"}, true).Return(nil).Once()
		chat.EXPECT().DeleteMessage(mock.Anything, "msg1").Return(nil).Once()
		letIn := domain.CtxWithEntryDecided(context.Background(), gateSpaceId)

		// when / then
		for _, name := range []string{"EditMessage", "ToggleMessageReaction", "PinMessages", "DeleteMessage"} {
			require.NoError(t, chatWrites[name](letIn, fx.service), name)
		}
	})

	t.Run("refused, and the route decided for another space: the chat is not touched", func(t *testing.T) {
		// given
		grants := syncgrantstest.New(t)
		grants.SetWritable(authproto.Permission_SyncWrite, gateSpaceId, false)
		grants.SetRefused(authproto.Permission_SyncWrite, gateSpaceId, true)
		fx, _, _ := newGatedChat(t, grants)
		other := domain.CtxWithEntryDecided(context.Background(), "another.space")

		// when / then
		for name, write := range chatWrites {
			require.ErrorIs(t, write(other, fx.service), syncgrants.ErrWriteGrantRequired, name)
		}
	})
}
