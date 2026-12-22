package stext

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// A text edit is answered before it is applied: it waits in a buffer for the next ones.
// The space is asked before an edit is taken into the buffer, and nobody asks when the
// buffer is applied: an edit that was acknowledged is not lost to a refusal that arrives
// before the flush.
func TestTextImpl_SetTextInAGrantLockedSpace(t *testing.T) {
	const spaceId = "space1"
	refuse := func(grants *syncgrantstest.Fixture) {
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)
		grants.SetRefused(authproto.Permission_SyncWrite, spaceId, true)
	}
	// the space of the object is a member's: its gate follows the grants
	newText := func(t *testing.T, grants *syncgrantstest.Fixture) (*textImpl, *smarttest.SmartTest) {
		sb := smarttest.New("test")
		sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"1", "2"}})).
			AddBlock(newTextBlock("1", " ")).
			AddBlock(newTextBlock("2", " "))
		spc := smartblock.NewMockSpace(t)
		spc.EXPECT().WriteGate().RunAndReturn(grants.WriteGate(spaceId)).Maybe()
		sb.SetSpace(spc)
		sender := mock_event.NewMockSender(t)
		sender.EXPECT().BroadcastToOtherSessions(mock.Anything, mock.Anything).Return().Maybe()
		return NewText(sb, nil, sender).(*textImpl), sb
	}
	textOf := func(sb *smarttest.SmartTest, id string) string {
		return sb.NewState().Pick(id).Model().GetText().Text
	}
	edit := func(tb *textImpl, text string) error {
		return setText(tb, session.NewContext(), pb.RpcBlockTextSetTextRequest{BlockId: "1", Text: text})
	}

	t.Run("locked: the edit is refused at once and nothing waits in the buffer", func(t *testing.T) {
		// given
		grants := syncgrantstest.New(t)
		refuse(grants)
		tb, sb := newText(t, grants)

		// when
		err := edit(tb, "1")

		// then
		require.ErrorIs(t, err, syncgrants.ErrWriteGrantRequired)
		assert.Nil(t, tb.lastSetTextState)
		assert.Empty(t, sb.Results.Applies)
	})

	t.Run("the refusal arrives before the flush: the acknowledged edit is applied", func(t *testing.T) {
		// given
		grants := syncgrantstest.New(t)
		tb, sb := newText(t, grants)
		require.NoError(t, edit(tb, "1"))

		// when
		refuse(grants)
		tb.Lock()
		require.NoError(t, tb.flushSetTextState(smartblock.ApplyInfo{}))
		tb.Unlock()

		// then
		assert.Equal(t, "1", textOf(sb, "1"))
		assert.Len(t, sb.Results.Applies, 1)
	})

	t.Run("an edit refused after an acknowledged one does not drop it", func(t *testing.T) {
		// given
		grants := syncgrantstest.New(t)
		tb, sb := newText(t, grants)
		require.NoError(t, edit(tb, "1"))

		// when
		refuse(grants)
		require.ErrorIs(t, edit(tb, "12"), syncgrants.ErrWriteGrantRequired)
		tb.Lock()
		require.NoError(t, tb.flushSetTextState(smartblock.ApplyInfo{}))
		tb.Unlock()

		// then: the first edit, and not the refused one
		assert.Equal(t, "1", textOf(sb, "1"))
	})

	t.Run("a lapsed receipt: the edit is taken", func(t *testing.T) {
		// given: nothing is writable and nothing is refused
		grants := syncgrantstest.New(t)
		grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)
		tb, sb := newText(t, grants)

		// when
		require.NoError(t, edit(tb, "1"))
		tb.Lock()
		require.NoError(t, tb.flushSetTextState(smartblock.ApplyInfo{}))
		tb.Unlock()

		// then
		assert.Equal(t, "1", textOf(sb, "1"))
	})
}
