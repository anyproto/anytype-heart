package v2service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	codec "github.com/anyproto/any-block/codec/anyblockjson"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/object/objectlink"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// TestV2CrossSpaceObjectLinksExpandShortSpaceRefs: the API serves space ids
// short (§8.35) and accepts the short form anywhere a space id is accepted
// — a cross-space object link a caller writes with a served reference must
// reach the store with the full id, or the client cannot open it.
func TestV2CrossSpaceObjectLinksExpandShortSpaceRefs(t *testing.T) {
	// a fixture whose visible spaces are the real-shaped ids, so a short
	// reference resolves exactly as it does in production
	census := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		for i, id := range realSpaceIds() {
			fx.registerSpaceView(t, id, "Space "+string(rune('A'+i)), "")
		}
		return fx
	}
	link := func(space string) string {
		return "anytype://object?objectId=bafyreiobj&spaceId=" + space
	}

	t.Run("the spaceId parameter is rewritten, everything else kept", func(t *testing.T) {
		fx := census(t)
		e := fx.newSpaceLinkExpander(context.Background())

		assert.Equal(t, link(realSpaceEval), e.destination(link("hxwz2i")))
		assert.Empty(t, e.Warnings("/blocks"))
	})

	t.Run("a full id, a same-space link and an ordinary URL pass untouched", func(t *testing.T) {
		fx := census(t)
		e := fx.newSpaceLinkExpander(context.Background())

		for _, dest := range []string{
			link(realSpaceEval),
			"anytype://object?objectId=bafyreiobj",
			"https://example.com/?spaceId=hxwz2i",
			"anytype://object?objectId=bafyreiobj&spaceId=hxwz2i&spaceId=hxwz2i",
			"https://example.com/anytype://object?objectId=x&spaceId=hxwz2i",
		} {
			assert.Equal(t, dest, e.destination(dest), dest)
		}
		assert.Empty(t, e.Warnings("/blocks"), "nothing above is an unresolvable reference")
	})

	t.Run("only Link marks on text blocks are rewritten", func(t *testing.T) {
		fx := census(t)
		e := fx.newSpaceLinkExpander(context.Background())
		linkMark := &model.BlockContentTextMark{Type: model.BlockContentTextMark_Link, Param: link("hxwz2i")}
		object := &model.BlockContentTextMark{Type: model.BlockContentTextMark_Object, Param: "hxwz2i"}
		mention := &model.BlockContentTextMark{Type: model.BlockContentTextMark_Mention, Param: "hxwz2i"}
		blocks := []*model.Block{
			{Id: "root", Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}},
			{Id: "p", Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "see", Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{linkMark, object, mention}}}}},
		}

		require.NoError(t, e.Blocks("/blocks", blocks))

		assert.Equal(t, link(realSpaceEval), linkMark.Param)
		assert.Equal(t, "hxwz2i", object.Param, "an Object mark's param is an object id, never a space")
		assert.Equal(t, "hxwz2i", mention.Param)
	})

	t.Run("a reference is resolved once, not once per link", func(t *testing.T) {
		// the census is a store read, and a document can carry hundreds of
		// links. Proving the memo needs the store to CHANGE under it: a
		// second space whose tail collides would make a fresh resolution
		// ambiguous, so an unchanged answer is the cache answering.
		fx := newV2Fixture(t)
		fx.registerSpaceView(t, realSpacePersonal, "Space A", "")
		e := fx.newSpaceLinkExpander(context.Background())
		first := e.destination(link(realSpacePersonalShort))
		require.Equal(t, link(realSpacePersonal), first, "resolved against the one visible space")

		fx.registerSpaceView(t, twinPersonal, "Space B", "")

		assert.Equal(t, first, e.destination(link(realSpacePersonalShort)), "the memo answered, not a second census read")
		assert.Empty(t, e.Warnings("/blocks"), "and so no ambiguity was reported")
		// a DIFFERENT reference does read the census, and now sees the twin
		fresh := fx.newSpaceLinkExpander(context.Background())
		assert.Equal(t, link(realSpacePersonalShort), fresh.destination(link(realSpacePersonalShort)))
		assert.Len(t, fresh.Warnings("/blocks"), 1, "a fresh expander sees the collision")
	})

	t.Run("a reference that names no visible space keeps the link and warns once", func(t *testing.T) {
		fx := census(t)
		e := fx.newSpaceLinkExpander(context.Background())

		assert.Equal(t, link("nosuch"), e.destination(link("nosuch")))
		assert.Equal(t, link("nosuch"), e.destination(link("nosuch")))

		warnings := e.Warnings("/blocks")
		require.Len(t, warnings, 1, "one warning per reference, not per link")
		assert.Equal(t, "/blocks", warnings[0].Path)
		assert.Contains(t, warnings[0].Message, `"nosuch"`)
		assert.Contains(t, warnings[0].Message, "will not open")
		assert.Equal(t, []v2model.Ref{v2model.RefListSpaces()}, warnings[0].SeeAlso)
	})

	t.Run("an ambiguous reference keeps the link and carries the candidates", func(t *testing.T) {
		fx := newV2Fixture(t)
		// two visible spaces whose tails collide, so the suffix is ambiguous
		fx.registerSpaceView(t, realSpacePersonal, "Space A", "")
		fx.registerSpaceView(t, twinPersonal, "Space B", "")
		e := fx.newSpaceLinkExpander(context.Background())

		assert.Equal(t, link(realSpacePersonalShort), e.destination(link(realSpacePersonalShort)))

		warnings := e.Warnings("/blocks")
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "ambiguous")
		assert.Contains(t, warnings[0].Message, "candidates:")
	})

	t.Run("expansion never pushes a destination past what the renderer can write", func(t *testing.T) {
		// the fixture must be UNDER the bound as sent — otherwise the codec
		// would not have parsed it and a check that only refused
		// already-overlong destinations would pass this test
		fx := census(t)
		e := fx.newSpaceLinkExpander(context.Background())
		grows := len(realSpaceEval) - len("hxwz2i")
		base := "anytype://object?objectId=bafyreiobj&spaceId=hxwz2i&pad="
		pad := maxCrossSpaceLinkDest - 8 - spelledDestLen(base)
		long := base + strings.Repeat("a", pad)
		require.Less(t, spelledDestLen(long), maxCrossSpaceLinkDest, "parses as sent")
		require.Greater(t, spelledDestLen(long)+grows, maxCrossSpaceLinkDest, "but cannot survive the full id")

		got := e.destination(long)

		assert.Equal(t, long, got, "kept as sent rather than stored unwritable")
		warnings := e.Warnings("/blocks")
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "too long to write back")

		// the control: short enough to survive the full id, and it expands.
		// The query comes back in url.Values order, so compare the parameter
		// rather than the spelling.
		shorter := base + strings.Repeat("a", pad-grows)
		expanded := e.destination(shorter)
		require.NotEqual(t, shorter, expanded, "short enough to expand")
		u, err := url.Parse(expanded)
		require.NoError(t, err)
		assert.Equal(t, realSpaceEval, u.Query().Get("spaceId"))
	})

	t.Run("a created document's link carries the full id", func(t *testing.T) {
		fx := census(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"see [the deal](`+link("hxwz2i")+`)"}]}`), false, true)

		require.NoError(t, err)
		marks := (*captured).Blocks[1].GetText().GetMarks().GetMarks()
		require.Len(t, marks, 1)
		assert.Equal(t, model.BlockContentTextMark_Link, marks[0].Type)
		assert.Equal(t, link(realSpaceEval), marks[0].Param)
		assert.Empty(t, result.Warnings, "a resolved link says nothing")
	})

	t.Run("a created document whose link cannot resolve carries the warning", func(t *testing.T) {
		fx := census(t)
		fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"see [the deal](`+link("nosuch")+`)"}]}`), false, true)

		require.NoError(t, err)
		require.Len(t, result.Warnings, 1)
		assert.Equal(t, "/blocks", result.Warnings[0].Path)
		assert.Contains(t, result.Warnings[0].Message, `"nosuch"`)
	})

	t.Run("every write path that turns caller text into marks expands", func(t *testing.T) {
		// the list is the claim in APIV2.md §8.35: documents, block ops,
		// replace_text, chat messages. The request space is testSpaceId, so
		// every link below points into ANOTHER space and stays a Link (a
		// link into the request's own space is the next test's subject).
		for _, tc := range []struct {
			name string
			run  func(t *testing.T, fx *v2Fixture) []*model.BlockContentTextMark
		}{
			{"insert_blocks", func(t *testing.T, fx *v2Fixture) []*model.BlockContentTextMark {
				committed := fx.expectMutateState(editRead(t, editBaseDoc), nil)
				_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
					patchBody(`{"op":"insert_blocks","blocks":[{"type":"paragraph","text":"see [d](`+link("hxwz2i")+`)"}]}`), "", false, true)
				require.NoError(t, err)
				return marksOfText(t, *committed, "see d")
			}},
			{"update_block set text", func(t *testing.T, fx *v2Fixture) []*model.BlockContentTextMark {
				committed := fx.expectMutateState(editRead(t, editBaseDoc), nil)
				_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
					patchBody(`{"op":"update_block","id":"blockParent1","set":{"text":"see [d](`+link("hxwz2i")+`)"}}`), "", false, true)
				require.NoError(t, err)
				return marksOfText(t, *committed, "see d")
			}},
			{"replace_text", func(t *testing.T, fx *v2Fixture) []*model.BlockContentTextMark {
				read := editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc"},"blocks":[{"id":"blockParent1","type":"paragraph","text":"keep [d](`+link("hxwz2i")+`) tail"}]}`)
				committed := fx.expectMutateState(read, nil)
				_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
					patchBody(`{"op":"replace_text","find":"tail","replace":"end"}`), "", false, true)
				require.NoError(t, err)
				return marksOfText(t, *committed, "keep d end")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fx := census(t)
				marks := tc.run(t, fx)
				require.NotEmpty(t, marks, "the link mark survived the op")
				var links int
				for _, mark := range marks {
					if mark.Type == model.BlockContentTextMark_Link {
						links++
						assert.Equal(t, link(realSpaceEval), mark.Param)
					}
				}
				assert.Equal(t, 1, links)
			})
		}
	})

	t.Run("a chat message's link is expanded, and an unresolved one is reported", func(t *testing.T) {
		fx := census(t)
		fx.addChat(t, testChatId, "Team chat", 1000)
		var sent []*model.BlockContentTextMark
		fx.mwMock.EXPECT().ChatAddMessage(mock.Anything, mock.MatchedBy(func(req *pb.RpcChatAddMessageRequest) bool {
			sent = req.Message.Message.Marks
			return true
		})).Return(&pb.RpcChatAddMessageResponse{MessageId: "msgNew"}).Twice()

		got, err := fx.AddChatMessage(context.Background(), testSpaceId, testChatId,
			v2model.AddChatMessageRequest{Text: "see [d](" + link("hxwz2i") + ")"}, false)

		require.NoError(t, err)
		require.Len(t, sent, 1)
		assert.Equal(t, link(realSpaceEval), sent[0].Param)
		assert.Empty(t, got.Warnings)

		got, err = fx.AddChatMessage(context.Background(), testSpaceId, testChatId,
			v2model.AddChatMessageRequest{Text: "see [d](" + link("nosuch") + ")"}, false)

		require.NoError(t, err)
		require.Len(t, got.Warnings, 1)
		assert.Equal(t, "/text", got.Warnings[0].Path)
	})
}

// TestV2SameSpaceObjectLinksAreStoredAsObjectMarks: in text the caller
// writes (creates, the markdown channel and op payloads), the platform's
// two-parameter deep link into the space being written is stored as the
// Object mark the editor makes, which is the mark that feeds the object's
// links and the target's backlinks, however the caller spelled the space.
// Every other shape keeps the Link it had, and an op that re-imports a live
// block never changes a mark the caller did not write (APIV2.md §1.4).
func TestV2SameSpaceObjectLinksAreStoredAsObjectMarks(t *testing.T) {
	const (
		target    = "bafyreitarget"
		evalShort = "hxwz2i" // realSpaceEval's served short reference
	)
	ctx := context.Background()
	// the write paths run in realSpaceEval, a real-shaped id, so a short
	// reference resolves to the request's own space exactly as in production
	census := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		for i, id := range realSpaceIds() {
			fx.registerSpaceView(t, id, "Space "+string(rune('A'+i)), "")
		}
		return fx
	}
	deepLink := func(objectId, space string) string {
		return "anytype://object?objectId=" + objectId + "&spaceId=" + space
	}
	authored := func(fx *v2Fixture) *spaceLinkExpander {
		return fx.newSpaceLinkExpander(ctx).within(realSpaceEval, anyblockjson.Options{SpaceId: realSpaceEval})
	}
	// linkBlock is a text block whose whole text "d" is one Link to dest
	linkBlock := func(id, dest string) *model.Block {
		return &model.Block{Id: id, Content: &model.BlockContentOfText{Text: &model.BlockContentText{
			Text: "d", Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
				{Type: model.BlockContentTextMark_Link, Param: dest, Range: &model.Range{From: 0, To: 1}},
			}},
		}}}
	}
	onlyMark := func(t *testing.T, marks []*model.BlockContentTextMark) *model.BlockContentTextMark {
		t.Helper()
		require.Len(t, marks, 1)
		return marks[0]
	}
	kindsOf := func(marks []*model.BlockContentTextMark) map[string]model.BlockContentTextMarkType {
		out := map[string]model.BlockContentTextMarkType{}
		for _, m := range marks {
			out[m.Param] = m.Type
		}
		return out
	}

	t.Run("a deep link into the space being written becomes an Object mark, short, full or reversed", func(t *testing.T) {
		for _, dest := range []string{
			deepLink(target, evalShort),
			deepLink(target, realSpaceEval),
			"anytype://object?spaceId=" + evalShort + "&objectId=" + target,
			"anytype://object?spaceId=" + realSpaceEval + "&objectId=" + target,
		} {
			// given
			fx := census(t)
			e := authored(fx)
			block := linkBlock("p", dest)

			// when
			require.NoError(t, e.Blocks("/blocks", []*model.Block{block}))

			// then
			m := onlyMark(t, block.GetText().Marks.Marks)
			assert.Equal(t, model.BlockContentTextMark_Object, m.Type, dest)
			assert.Equal(t, target, m.Param, dest)
			assert.Empty(t, e.Warnings("/blocks"), "the request's own space is no reference to report")
		}
	})

	t.Run("every other shape stays a Link", func(t *testing.T) {
		own := deepLink(target, realSpaceEval)
		farId := strings.Repeat("界", 230) // fits as sent; percent-encoded as an Object mark it would not
		for _, tc := range []struct{ name, sent, stored string }{
			{"another space, short: expanded, still a Link", deepLink(target, realSpacePersonalShort), deepLink(target, realSpacePersonal)},
			{"another space, full", deepLink(target, realSpacePersonal), deepLink(target, realSpacePersonal)},
			{"a message link names more than an object", own + "&messageId=m1", own + "&messageId=m1"},
			{"an invite link names more than an object", own + "&cid=c&key=k", own + "&cid=c&key=k"},
			{"a repeated objectId", own + "&objectId=other", own + "&objectId=other"},
			{"a repeated spaceId equal to the request space", own + "&spaceId=" + realSpaceEval, own + "&spaceId=" + realSpaceEval},
			{"an extra key", own + "&view=v1", own + "&view=v1"},
			{"a path", "anytype://object/?objectId=" + target + "&spaceId=" + realSpaceEval, "anytype://object/?objectId=" + target + "&spaceId=" + realSpaceEval},
			{"userinfo", "anytype://me@object?objectId=" + target + "&spaceId=" + realSpaceEval, "anytype://me@object?objectId=" + target + "&spaceId=" + realSpaceEval},
			{"a fragment", own + "#top", own + "#top"},
			{"an empty fragment", own + "#", own + "#"},
			{"a leading &", "anytype://object?&objectId=" + target + "&spaceId=" + realSpaceEval, "anytype://object?&objectId=" + target + "&spaceId=" + realSpaceEval},
			{"a doubled &", "anytype://object?objectId=" + target + "&&spaceId=" + realSpaceEval, "anytype://object?objectId=" + target + "&&spaceId=" + realSpaceEval},
			{"a trailing &", own + "&", own + "&"},
			{"a doubled & before a short reference", "anytype://object?objectId=" + target + "&&spaceId=" + evalShort, deepLink(target, realSpaceEval)},
			{"malformed escaping", deepLink(target+"%zz", realSpaceEval), deepLink(target+"%zz", realSpaceEval)},
			{"a destination that does not parse as a URL", deepLink("bafy\tobj", realSpaceEval), deepLink("bafy\tobj", realSpaceEval)},
			{"an empty spaceId", deepLink(target, ""), deepLink(target, "")},
			{"an object id that is not UTF-8", deepLink("bafy%FF", realSpaceEval), deepLink("bafy%FF", realSpaceEval)},
			{"an empty object id", deepLink("", realSpaceEval), deepLink("", realSpaceEval)},
			{"an object id the Object mark could not write back", deepLink(farId, realSpaceEval), deepLink(farId, realSpaceEval)},
			{"a reference no visible space answers to", deepLink(target, "nosuch"), deepLink(target, "nosuch")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				fx := census(t)
				block := linkBlock("p", tc.sent)

				// when
				require.NoError(t, authored(fx).Blocks("/blocks", []*model.Block{block}))

				// then
				m := onlyMark(t, block.GetText().Marks.Marks)
				assert.Equal(t, model.BlockContentTextMark_Link, m.Type)
				assert.Equal(t, tc.stored, m.Param)
			})
		}
	})

	t.Run("a reference both the request space and another visible space end with stays a Link and is reported", func(t *testing.T) {
		// given: realSpacePersonal and its twin share the tail q3oake
		fx := newV2Fixture(t)
		fx.registerSpaceView(t, realSpacePersonal, "Space A", "")
		fx.registerSpaceView(t, twinPersonal, "Space B", "")
		e := fx.newSpaceLinkExpander(ctx).within(realSpacePersonal, anyblockjson.Options{SpaceId: realSpacePersonal})
		block := linkBlock("p", deepLink(target, realSpacePersonalShort))

		// when
		require.NoError(t, e.Blocks("/blocks", []*model.Block{block}))

		// then
		m := onlyMark(t, block.GetText().Marks.Marks)
		assert.Equal(t, model.BlockContentTextMark_Link, m.Type)
		require.Len(t, e.Warnings("/blocks"), 1)
		assert.Contains(t, e.Warnings("/blocks")[0].Message, "ambiguous")
	})

	t.Run("without within, as chat runs it, a link only expands", func(t *testing.T) {
		// given
		fx := census(t)
		block := linkBlock("p", deepLink(target, evalShort))

		// when
		require.NoError(t, fx.newSpaceLinkExpander(ctx).Blocks("/blocks", []*model.Block{block}))

		// then
		m := onlyMark(t, block.GetText().Marks.Marks)
		assert.Equal(t, model.BlockContentTextMark_Link, m.Type)
		assert.Equal(t, deepLink(target, realSpaceEval), m.Param)
	})

	t.Run("the target goes through the importer's reference rebuilding, as a one-parameter link does", func(t *testing.T) {
		// given: a folded participant reference, the spelling every read serves
		_, pub, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		identity := pub.Account()
		stored := domain.NewParticipantId(realSpaceEval, identity)
		require.Equal(t, codec.ParticipantRefPrefix+identity, codec.FoldParticipantId(realSpaceEval, stored), "the fixture identity is a real one")
		fx := census(t)
		block := linkBlock("p", deepLink(codec.ParticipantRefPrefix+identity, evalShort))

		// when
		require.NoError(t, authored(fx).Blocks("/blocks", []*model.Block{block}))

		// then: the stored id the backlink index knows, not the folded spelling
		m := onlyMark(t, block.GetText().Marks.Marks)
		assert.Equal(t, model.BlockContentTextMark_Object, m.Type)
		assert.Equal(t, stored, m.Param)
	})

	t.Run("a link nested in another object link keeps both targets", func(t *testing.T) {
		// given: an outer one-parameter object link around an inner deep link
		fx := census(t)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")

		// when
		_, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"type":"page","name":"Doc","markdown":"[out [in](`+
			deepLink("bafyreiinner", evalShort)+`) end](anytype://object?objectId=bafyreiouter)"}`), false, true)

		// then: two Object marks would overlap and the codec would keep one,
		// so the inner one stays a Link, and the next read serves both
		require.NoError(t, err)
		got := kindsOf(marksOfSnapshotText(t, *captured, "out in end"))
		assert.Equal(t, model.BlockContentTextMark_Object, got["bafyreiouter"])
		assert.Equal(t, model.BlockContentTextMark_Link, got[deepLink("bafyreiinner", realSpaceEval)])
		doc, err := anyblockjson.Marshal(model.SmartBlockType_Page, *captured, anyblockjson.Options{})
		require.NoError(t, err)
		assert.Contains(t, string(doc), "bafyreiinner")
		assert.Contains(t, string(doc), "bafyreiouter")
	})

	t.Run("a link whose Object mark could not be written back stays a readable Link", func(t *testing.T) {
		// given: 230 CJK characters fit the destination bound as sent; the
		// Object mark's percent-encoded spelling would not
		fx := census(t)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")
		farId := strings.Repeat("界", 230)

		// when
		result, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"type":"page","name":"Doc","markdown":"see [d](`+deepLink(farId, realSpaceEval)+`)"}`), false, true)

		// then: the create stores what the next read can render, and says
		// the backlink was not made
		require.NoError(t, err)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, "adds no backlink")
		m := onlyMark(t, marksOfSnapshotText(t, *captured, "see d"))
		assert.Equal(t, model.BlockContentTextMark_Link, m.Type)
		_, err = anyblockjson.Marshal(model.SmartBlockType_Page, *captured, anyblockjson.Options{})
		assert.NoError(t, err)
	})

	t.Run("create: the markdown shortcut and the document form convert, short and full", func(t *testing.T) {
		for _, space := range []string{evalShort, realSpaceEval} {
			for _, body := range []string{
				`{"type":"page","name":"Doc","markdown":"see [d](` + deepLink(target, space) + `)"}`,
				`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"see [d](` + deepLink(target, space) + `)"}]}`,
			} {
				// given
				fx := census(t)
				captured := fx.expectCreateIn(realSpaceEval, "newObj")

				// when
				result, err := fx.CreateObject(ctx, realSpaceEval, []byte(body), false, true)

				// then
				require.NoError(t, err)
				m := onlyMark(t, marksOfSnapshotText(t, *captured, "see d"))
				assert.Equal(t, model.BlockContentTextMark_Object, m.Type, body)
				assert.Equal(t, target, m.Param, body)
				assert.Empty(t, result.Warnings)
			}
		}
	})

	t.Run("create: a read posted back stores its same-space URL marks as object links, and the copy gains the backlink", func(t *testing.T) {
		// given: a live page with a same-space URL mark, read in the export shape
		fx := census(t)
		live := `{"formatVersion":"2.0","id":"src1","type":"page","properties":{"name":"Source"},"blocks":[` +
			`{"id":"blockParent1","type":"paragraph","text":"see [d](` + deepLink(target, realSpaceEval) + `)"}]}`
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "src1").Return(editRead(t, live), nil)
		read, _, err := fx.GetObject(ctx, realSpaceEval, "src1", ObjectQuery{Ids: V2IdsFull})
		require.NoError(t, err)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")

		// when: the untouched read is the create body
		_, err = fx.CreateObject(ctx, realSpaceEval, read, false, true)

		// then: decided for T1, the copy is not a byte-faithful clone of the
		// source's mark kinds; it links the target its URL mark named
		require.NoError(t, err)
		m := onlyMark(t, marksOfSnapshotText(t, *captured, "see d"))
		assert.Equal(t, model.BlockContentTextMark_Object, m.Type)
		assert.Equal(t, target, m.Param)
		root := (*captured).GetBlocks()[0]
		st, err := state.NewDocFromSnapshot(root.Id, &pb.ChangeSnapshot{Data: *captured})
		require.NoError(t, err)
		links := objectlink.DependentObjectIDs(st, nil, nil, objectlink.Flags{Blocks: true, DataviewBlockOnlyTarget: true})
		assert.Equal(t, []string{target}, links)
		index := fx.objectStore.SpaceIndex(realSpaceEval)
		require.NoError(t, index.UpdateObjectLinks(ctx, "newObj", links))
		backlinks, err := index.GetInboundLinksById(target)
		require.NoError(t, err)
		assert.Equal(t, []string{"newObj"}, backlinks, "the target gains a backlink its source never gave it")
	})

	t.Run("insert_blocks, markdown and blocks", func(t *testing.T) {
		for _, op := range []string{
			`{"op":"insert_blocks","markdown":"see [d](` + deepLink(target, evalShort) + `)"}`,
			`{"op":"insert_blocks","blocks":[{"type":"paragraph","text":"see [d](` + deepLink(target, realSpaceEval) + `)"}]}`,
		} {
			// given
			fx := census(t)
			committed := fx.expectMutateIn(realSpaceEval, editRead(t, editBaseDoc))

			// when
			_, err := fx.PatchObject(ctx, realSpaceEval, "obj1", patchBody(op), "", false, true)

			// then
			require.NoError(t, err, op)
			m := onlyMark(t, marksOfText(t, *committed, "see d"))
			assert.Equal(t, model.BlockContentTextMark_Object, m.Type, op)
			assert.Equal(t, target, m.Param, op)
		}
	})

	// liveDoc's paragraph carries a URL mark into realSpaceEval: what the
	// desktop's "paste as link" makes, and what every write stored before;
	// its child carries one to another object
	liveDoc := `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc"},"blocks":[` +
		`{"id":"blockParent1","type":"paragraph","text":"keep [d](` + deepLink(target, realSpaceEval) + `) tail"},` +
		`{"indent":1,"id":"blockChild1","type":"paragraph","text":"child [c](` + deepLink("bafyreichild", realSpaceEval) + `)"}]}`

	t.Run("update_block that leaves the text alone keeps the live marks", func(t *testing.T) {
		// given
		fx := census(t)
		committed := fx.expectMutateIn(realSpaceEval, editRead(t, liveDoc))

		// when
		_, err := fx.PatchObject(ctx, realSpaceEval, "obj1", patchBody(
			`{"op":"update_block","id":"blockParent1","set":{"color":"red"}}`), "", false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, model.BlockContentTextMark_Link, onlyMark(t, marksOfText(t, *committed, "keep d tail")).Type)
	})

	t.Run("replace_text keeps the live marks, and its replacement stays literal prose", func(t *testing.T) {
		// given: a label no destination spells, so a find can edit it
		fx := census(t)
		committed := fx.expectMutateIn(realSpaceEval, editRead(t, `{"formatVersion":"2.0","id":"obj1","type":"page","properties":{"name":"Doc"},"blocks":[`+
			`{"id":"blockParent1","type":"paragraph","text":"keep [doc](`+deepLink(target, realSpaceEval)+`) tail"}]}`))
		replacement := "[e](" + deepLink("bafyreiother", evalShort) + ")"

		// when: one edit beside the link, one inside its label
		_, err := fx.PatchObject(ctx, realSpaceEval, "obj1", patchBody(
			`{"op":"replace_text","find":"tail","replace":"`+replacement+`"}`,
			`{"op":"replace_text","find":"doc","replace":"docs"}`), "", false, true)

		// then
		require.NoError(t, err)
		m := onlyMark(t, marksOfText(t, *committed, "keep docs "+replacement))
		assert.Equal(t, model.BlockContentTextMark_Link, m.Type)
		assert.Equal(t, deepLink(target, realSpaceEval), m.Param)
	})

	t.Run("chat and discussion messages only expand a short same-space reference", func(t *testing.T) {
		// given: a space chat and a discussion in realSpaceEval itself
		fx := census(t)
		fx.objectStore.AddObjects(t, realSpaceEval, []objectstore.TestObject{
			{bundle.RelationKeyId: domain.String("chatE"), bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_chatDerived))},
			{bundle.RelationKeyId: domain.String("discE"), bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_discussion))},
		})
		var added []*model.ChatMessage
		fx.mwMock.EXPECT().ChatAddMessage(mock.Anything, mock.MatchedBy(func(req *pb.RpcChatAddMessageRequest) bool {
			added = append(added, req.Message)
			return true
		})).Return(&pb.RpcChatAddMessageResponse{MessageId: "msgNew"}).Twice()
		fx.mwMock.EXPECT().ChatGetMessagesByIds(mock.Anything, mock.Anything).
			Return(&pb.RpcChatGetMessagesByIdsResponse{Messages: []*model.ChatMessage{chatProtoMessage()}})
		var editedAll []*model.ChatMessage
		fx.mwMock.EXPECT().ChatEditMessageContent(mock.Anything, mock.MatchedBy(func(req *pb.RpcChatEditMessageContentRequest) bool {
			editedAll = append(editedAll, req.EditedMessage)
			return true
		})).Return(&pb.RpcChatEditMessageContentResponse{})
		text := "see [d](" + deepLink(target, evalShort) + ")"

		// when
		_, err := fx.AddChatMessage(ctx, realSpaceEval, "chatE", v2model.AddChatMessageRequest{Text: text}, false)
		require.NoError(t, err)
		_, err = fx.AddChatMessage(ctx, realSpaceEval, "discE", v2model.AddChatMessageRequest{Text: text}, false)
		require.NoError(t, err)
		_, err = fx.EditChatMessage(ctx, realSpaceEval, "chatE", "msg1", v2model.EditChatMessageRequest{Text: text}, false)
		require.NoError(t, err)
		_, err = fx.EditChatMessage(ctx, realSpaceEval, "discE", "msg1", v2model.EditChatMessageRequest{Text: text}, false)
		require.NoError(t, err)

		// then: every message carries a Link with the full destination
		require.Len(t, added, 2)
		require.Len(t, editedAll, 2)
		blockMarks := func(m *model.ChatMessage) []*model.BlockContentTextMark {
			var out []*model.BlockContentTextMark
			for _, block := range m.Blocks {
				out = append(out, block.GetText().GetMarks()...)
			}
			return out
		}
		for name, marks := range map[string][]*model.BlockContentTextMark{
			"chat add": added[0].Message.Marks, "discussion add": blockMarks(added[1]),
			"chat edit": editedAll[0].Message.Marks, "discussion edit": blockMarks(editedAll[1]),
		} {
			m := onlyMark(t, marks)
			assert.Equal(t, model.BlockContentTextMark_Link, m.Type, name)
			assert.Equal(t, deepLink(target, realSpaceEval), m.Param, name)
		}
	})

	t.Run("an overlap with an object link to the same target keeps the Link, with a warning", func(t *testing.T) {
		// given
		fx := census(t)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")

		// when
		result, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"type":"page","name":"Doc","markdown":"[out [in](`+
			deepLink(target, evalShort)+`) end](anytype://object?objectId=`+target+`)"}`), false, true)

		// then
		require.NoError(t, err)
		marks := marksOfSnapshotText(t, *captured, "out in end")
		require.Len(t, marks, 2)
		assert.Equal(t, model.BlockContentTextMark_Object, kindsOf(marks)[target])
		assert.Equal(t, model.BlockContentTextMark_Link, kindsOf(marks)[deepLink(target, realSpaceEval)])
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, "adds no backlink")
	})

	t.Run("a link that fits neither as an Object mark nor as a Link is refused", func(t *testing.T) {
		// given: balanced parentheses fit as sent; the codec escapes each one
		// on the way out, and percent-encodes each in an Object mark
		fx := census(t)
		id := strings.Repeat("()", 600)

		// when
		_, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"see [d](`+
			deepLink(id, realSpaceEval)+`)"}]}`), false, true)

		// then
		e := v2Err(t, err)
		require.Len(t, e.Issues, 1)
		assert.Equal(t, "/blocks", e.Issues[0].Path)
		assert.Contains(t, e.Issues[0].Message, "cannot be stored")
	})

	t.Run("a type link goes through the write's own type resolution, on create and on insert_blocks", func(t *testing.T) {
		// given: a type whose stored id is not its derived one
		setup := func(t *testing.T) *v2Fixture {
			fx := census(t)
			fx.addType(t, realSpaceEval, objectstore.TestObject{
				bundle.RelationKeyId:        domain.String("bafyreirecipetype"),
				bundle.RelationKeyUniqueKey: domain.String("ot-recipe"),
				bundle.RelationKeyName:      domain.String("Recipe"),
			})
			return fx
		}
		text := "[a](anytype://object?objectId=type-recipe) [b](" + deepLink("type-recipe", evalShort) + ")"
		check := func(t *testing.T, marks []*model.BlockContentTextMark) {
			t.Helper()
			require.Len(t, marks, 2)
			for _, m := range marks {
				assert.Equal(t, model.BlockContentTextMark_Object, m.Type)
			}
			assert.Equal(t, marks[0].Param, marks[1].Param, "the two-parameter link lands where the one-parameter control does")
			assert.Equal(t, "bafyreirecipetype", marks[1].Param)
		}

		t.Run("create", func(t *testing.T) {
			fx := setup(t)
			captured := fx.expectCreateIn(realSpaceEval, "newObj")
			_, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"type":"page","name":"Doc","markdown":"`+text+`"}`), false, true)
			require.NoError(t, err)
			check(t, marksOfSnapshotText(t, *captured, "a b"))
		})
		t.Run("insert_blocks", func(t *testing.T) {
			fx := setup(t)
			committed := fx.expectMutateIn(realSpaceEval, editRead(t, editBaseDoc))
			_, err := fx.PatchObject(ctx, realSpaceEval, "obj1", patchBody(`{"op":"insert_blocks","markdown":"`+text+`"}`), "", false, true)
			require.NoError(t, err)
			check(t, marksOfText(t, *committed, "a b"))
		})
	})

	t.Run("edits of existing blocks expand a same-space link and keep it a Link, as before", func(t *testing.T) {
		// the conversion is for new content; the eval runs wrote these links
		// only in creates and inserted runs
		table := `{"formatVersion":"2.0","id":"obj1","type":"page","blocks":[{"id":"tblOne1","type":"table",` +
			`"columns":[{"id":"colA"},{"id":"colB"}],"rows":[{"id":"rowH","is_header":true,"cells":["Name","Status"]},{"id":"rowB","cells":["Export"]}]}]}`
		for _, tc := range []struct{ name, doc, op string }{
			{"update_block", editBaseDoc, `{"op":"update_block","id":"blockParent1","set":{"text":"see [d](` + deepLink(target, evalShort) + `)"}}`},
			{"set_cell", table, `{"op":"set_cell","table_id":"tblOne1","row":"rowB","col":"colB","value":"see [d](` + deepLink(target, evalShort) + `)"}`},
			{"replace_subtree", editBaseDoc, `{"op":"replace_subtree","id":"blockParent1","blocks":[{"type":"paragraph","text":"see [d](` + deepLink(target, evalShort) + `)"}]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				fx := census(t)
				committed := fx.expectMutateIn(realSpaceEval, editRead(t, tc.doc))

				// when
				_, err := fx.PatchObject(ctx, realSpaceEval, "obj1", patchBody(tc.op), "", false, true)

				// then
				require.NoError(t, err)
				m := onlyMark(t, marksOfText(t, *committed, "see d"))
				assert.Equal(t, model.BlockContentTextMark_Link, m.Type)
				assert.Equal(t, deepLink(target, realSpaceEval), m.Param)
			})
		}
	})

	t.Run("one request resolves a space reference once", func(t *testing.T) {
		// given: the request has already resolved the short reference
		fx := census(t)
		e := authored(fx)
		require.NoError(t, e.Blocks("/blocks", []*model.Block{linkBlock("n", deepLink("bafyreinew", evalShort))}))
		// a space that shares the tail appears: a second census would call
		// the reference ambiguous
		evalTwin := strings.Replace(realSpaceEval, "blvphxwz2i", "blvqhxwz2i", 1)
		require.NotEqual(t, realSpaceEval, evalTwin)
		fx.registerSpaceView(t, evalTwin, "Twin", "")
		block := linkBlock("p", deepLink(target, evalShort))

		// when
		require.NoError(t, e.Blocks("/blocks", []*model.Block{block}))

		// then
		m := onlyMark(t, block.GetText().Marks.Marks)
		assert.Equal(t, model.BlockContentTextMark_Object, m.Type, "the request's one answer")
		assert.Empty(t, e.Warnings("/blocks"), "no second census, so no ambiguity")
	})

	t.Run("a short reference whose expansion cannot fit, to an id neither form can hold, is refused", func(t *testing.T) {
		// given: expansion keeps the short reference it cannot fit; the link
		// is still this space's, and neither form renders back
		fx := census(t)

		// when
		_, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"see [d](`+
			deepLink(strings.Repeat("()", 600), evalShort)+`)"}]}`), false, true)

		// then
		e := v2Err(t, err)
		require.Len(t, e.Issues, 1)
		assert.Contains(t, e.Issues[0].Message, "cannot be stored")
	})

	t.Run("a Link kept for an overlap must render too: at the bound, its escaped & does not fit", func(t *testing.T) {
		// given: an inner same-space link of exactly 2048 characters inside
		// an object link; as an Object mark it would fit, but it overlaps
		fx := census(t)
		pad := 2048 - len(deepLink("", realSpaceEval))
		inner := deepLink(strings.Repeat("a", pad), realSpaceEval)
		require.Len(t, inner, 2048)

		// when
		_, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"[out [in](`+
			inner+`) end](anytype://object?objectId=bafyreiouter)"}]}`), false, true)

		// then
		e := v2Err(t, err)
		require.Len(t, e.Issues, 1)
		assert.Contains(t, e.Issues[0].Message, "cannot be stored")
	})

	t.Run("an angle-wrapped link that fits only as a Link stays one, exactly, with a warning", func(t *testing.T) {
		// given: CJK and spaces percent-encode past the bound as an Object
		// mark; the codec writes the Link angle-wrapped, which fits
		fx := census(t)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")
		id := strings.Repeat("界", 230) + strings.Repeat(" ", 650)
		dest := deepLink(id, realSpaceEval)

		// when
		result, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"type":"page","name":"Doc","markdown":"see [d](<`+dest+`>)"}`), false, true)

		// then
		require.NoError(t, err)
		m := onlyMark(t, marksOfSnapshotText(t, *captured, "see d"))
		assert.Equal(t, model.BlockContentTextMark_Link, m.Type)
		assert.Equal(t, dest, m.Param)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, "adds no backlink")
		_, err = anyblockjson.Marshal(model.SmartBlockType_Page, *captured, anyblockjson.Options{})
		assert.NoError(t, err, "the next read renders it")
	})

	t.Run("a refused create mints no option and creates no object", func(t *testing.T) {
		// given: a new select option the create may mint, and a link that fits
		// neither form; no option-create or object-create expectation is
		// wired, so either call fails the test
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)

		// when
		_, err := fx.CreateObject(ctx, testSpaceId, []byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc","severity":"Brand new"},"blocks":[{"type":"paragraph","text":"see [d](`+
			deepLink(strings.Repeat("()", 600), testSpaceId)+`)"}]}`), false, true)

		// then
		e := v2Err(t, err)
		require.Len(t, e.Issues, 1)
		assert.Contains(t, e.Issues[0].Message, "cannot be stored")
	})

	t.Run("the stored marks feed the page's links and the target's backlinks", func(t *testing.T) {
		// given: a body with a same-space link, a cross-space link and a URL
		fx := census(t)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")
		const foreign = "bafyreiforeign"
		body := `{"type":"page","name":"Home","markdown":"[t](` + deepLink(target, evalShort) +
			`) [f](` + deepLink(foreign, realSpacePersonalShort) + `) [w](https://example.com)"}`

		// when
		_, err := fx.CreateObject(ctx, realSpaceEval, []byte(body), false, true)
		require.NoError(t, err)

		// then: the editor's own link collection (smartblock injectLinksDetails)
		// over the stored state lists the target and nothing else. The
		// indexer's handoff to the store is covered live, in
		// cmd/apiv2eval's livesmoke TestLiveSameSpaceLinks.
		root := (*captured).GetBlocks()[0]
		require.NotNil(t, root.GetSmartblock(), "the snapshot's first block is its root")
		st, err := state.NewDocFromSnapshot(root.Id, &pb.ChangeSnapshot{Data: *captured})
		require.NoError(t, err)
		links := objectlink.DependentObjectIDs(st, nil, nil, objectlink.Flags{Blocks: true, DataviewBlockOnlyTarget: true})
		assert.Equal(t, []string{target}, links)
		// and the index that serves backlinks, fed those links as the
		// indexer feeds it, answers the target's backlinks with the page
		index := fx.objectStore.SpaceIndex(realSpaceEval)
		require.NoError(t, index.UpdateObjectLinks(ctx, "newObj", links))
		backlinks, err := index.GetInboundLinksById(target)
		require.NoError(t, err)
		assert.Equal(t, []string{"newObj"}, backlinks)
		foreignBacklinks, err := index.GetInboundLinksById(foreign)
		require.NoError(t, err)
		assert.Empty(t, foreignBacklinks, "a cross-space link stays a Link and links nothing here")
	})
}

// expectCreateIn is expectCreate plus expectEtagRead for a create in space.
func (fx *v2Fixture) expectCreateIn(space, id string) **model.SmartBlockSnapshotBase {
	var captured *model.SmartBlockSnapshotBase
	fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, space, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ string, snapshot *model.SmartBlockSnapshotBase, _ string) (apicore.CreateOutcome, error) {
			captured = snapshot
			return apicore.CreateOutcome{Id: id}, nil
		})
	fx.readerMock.EXPECT().ReadObject(mock.Anything, space, id).Return(apicore.ObjectRead{Heads: []string{"headX"}}, nil)
	return &captured
}

// expectMutateIn is expectMutateState for obj1 in space.
func (fx *v2Fixture) expectMutateIn(space string, read apicore.ObjectRead) **state.State {
	var captured *state.State
	fx.readerMock.EXPECT().ReadObject(mock.Anything, space, "obj1").Return(read, nil).Maybe()
	fx.mutatorMock.EXPECT().MutateObject(mock.Anything, space, "obj1", mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _, objectId string, _ apicore.EditNeeds, apply func(apicore.ObjectEdit) error) ([]string, error) {
			st, err := state.NewDocFromSnapshot(objectId, &pb.ChangeSnapshot{Data: read.Snapshot})
			if err != nil {
				return nil, err
			}
			if err := apply(apicore.ObjectEdit{SbType: read.SbType, Heads: read.Heads, State: st}); err != nil {
				return nil, err
			}
			captured = st
			return nil, nil
		})
	return &captured
}

// marksOfSnapshotText is marksOfText over a create snapshot.
func marksOfSnapshotText(t *testing.T, snapshot *model.SmartBlockSnapshotBase, want string) []*model.BlockContentTextMark {
	t.Helper()
	for _, block := range snapshot.GetBlocks() {
		if text := block.GetText(); text != nil && text.Text == want {
			return text.GetMarks().GetMarks()
		}
	}
	t.Fatalf("no block with text %q; blocks: %s", want, blockTextDump(snapshot.GetBlocks()))
	return nil
}

// marksOfText returns the marks of the committed block whose plain text
// matches want.
func marksOfText(t *testing.T, st interface {
	Blocks() []*model.Block
}, want string) []*model.BlockContentTextMark {
	t.Helper()
	for _, block := range st.Blocks() {
		text := block.GetText()
		if text == nil || text.Text != want {
			continue
		}
		return text.GetMarks().GetMarks()
	}
	t.Fatalf("no block with text %q; blocks: %s", want, blockTextDump(st.Blocks()))
	return nil
}

func blockTextDump(blocks []*model.Block) string {
	var out []string
	for _, block := range blocks {
		if text := block.GetText(); text != nil {
			out = append(out, fmt.Sprintf("%q", text.Text))
		}
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}
