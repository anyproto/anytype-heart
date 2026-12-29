package clipboard

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/gogo/protobuf/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/editor/template"
	"github.com/anyproto/anytype-heart/core/block/import/markdown/anymark"
	"github.com/anyproto/anytype-heart/core/block/restriction"
	"github.com/anyproto/anytype-heart/core/block/simple"
	_ "github.com/anyproto/anytype-heart/core/block/simple/base"
	_ "github.com/anyproto/anytype-heart/core/block/simple/file"
	"github.com/anyproto/anytype-heart/core/block/simple/text"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/fileobject/mock_fileobject"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/tests/blockbuilder"
	"github.com/anyproto/anytype-heart/tests/testutil"
	"github.com/anyproto/anytype-heart/util/pbtypes"
	textutil "github.com/anyproto/anytype-heart/util/text"
)

func TestCommonSmart_pasteHtml(t *testing.T) {
	t.Run("Simple: single p block", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "abcde", "55555"}, emptyMarks))
		pasteHtml(t, sb, "4", model.Range{From: 2, To: 4}, []string{}, "<p>000</p>")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "ab000e", "55555"})
	})

	t.Run("Simple: 2 p blocks", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "abcde", "55555"}, emptyMarks))
		pasteHtml(t, sb, "4", model.Range{From: 2, To: 4}, []string{}, "<p>lkjhg</p><p>hello</p>")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "ab", "lkjhg", "hello", "e", "55555"})
	})

	t.Run("Simple: 1 p 1 h2", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<h2>lorem</h2><p>ipsum</p>")
		checkBlockText(t, sb, []string{"lorem", "ipsum"})
	})

	t.Run("Simple: 1 p with markup", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<p>i<b>p</b>s <i>um</i> ololo</p>")
		checkBlockText(t, sb, []string{"ips um ololo"})
	})

	t.Run("Markup in header", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<h1>foo <em>bar</em> baz</h1>\n")
		checkBlockText(t, sb, []string{"foo bar baz"})
	})

	t.Run("Different headers", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<h3>foo</h3>\n<h2>foo</h2>\n<h1>foo</h1>\n")
		checkBlockText(t, sb, []string{"foo", "foo", "foo"})
	})

	t.Run("Code block -> header", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<pre><code># foo\n</code></pre>\n")
		checkBlockText(t, sb, []string{"# foo\n\n"})
	})

	t.Run("Link markup, auto paragraph", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<div><a href=\"bar\">foo</a></div>\n")
		checkBlockText(t, sb, []string{"foo"})
	})

	t.Run("Table block", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<table><tr><td>\nfoo\n</td></tr></table>\n")
		checkBlockText(t, sb, []string{"foo"})
	})

	t.Run("Link in paragraph", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<p><a href=\"url\">foo</a></p>\n")
		checkBlockText(t, sb, []string{"foo"})
	})

	t.Run("Nested tags: p inside quote && header with markup", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<h1><a href=\"/url\">Foo</a></h1>\n<blockquote>\n<p>bar</p>\n</blockquote>\n")
		checkBlockText(t, sb, []string{"Foo", "bar"})
	})

	t.Run("Nested tags: h1 && p inside quote", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "<blockquote>\n<h1>Foo</h1>\n<p>bar\nbaz</p>\n</blockquote>\n")
		checkBlockText(t, sb, []string{"Foo", "bar\nbaz"})
	})
}

func TestCommonSmart_pasteAny(t *testing.T) {
	t.Run("1. Cursor at the beginning, range == 0. Expected behavior: inserting blocks on top", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 0, To: 0}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa", "bbbbb", "qwerty", "55555"})
	})

	t.Run("2. Cursor in a middle, range == 0. Expected behaviour: split block top + bottom, insert in a middle", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 2, To: 2}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qw", "aaaaa", "bbbbb", "erty", "55555"})
	})

	t.Run("3. Cursor: end, range == 0. Expected behaviour: insert after block", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 6, To: 6}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qwerty", "aaaaa", "bbbbb", "55555"})
	})

	t.Run("4. Cursor: from 1/4 to 3/4, range == 1/2. Expected behaviour: split block top + bottom, remove Range, insert in a middle", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 2, To: 4}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qw", "aaaaa", "bbbbb", "ty", "55555"})
	})

	t.Run("5. Cursor: from start to middle, range == 1/2. Expected Behavior: top insert, range removal", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 0, To: 3}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa", "bbbbb", "rty", "55555"})
	})

	t.Run("6. Cursor: middle to end, range == 1/2. Expected Behavior: bottom insert, range removal", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 3, To: 6}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qwe", "aaaaa", "bbbbb", "55555"})
	})

	t.Run("7. Cursor from start to end, range == 1. Expected behavior: bottom / top insert, block deletion", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 0, To: 6}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa", "bbbbb", "55555"})
	})

	t.Run("8. Replace selection", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "44444", "55555"}, emptyMarks))
		pasteAny(t, sb, "", model.Range{}, []string{"3", "4"}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "aaaaa", "bbbbb", "55555"})
	})

	t.Run("9. Return ids of new blocks", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "44444", "55555"}, emptyMarks))
		ids, isSameFocusedBlock := pasteAny(t, sb, "4", model.Range{}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa", "bbbbb", "44444", "55555"})
		assert.Len(t, ids, 2)
		assert.False(t, isSameFocusedBlock)
	})
}

func TestCommonSmart_splitMarks(t *testing.T) {
	t.Run("<b>lorem</b> lorem (**********)  :--->   <b>lorem</b> lorem __PASTE__  \n(m.Range.From < r.From) && (m.Range.To <= r.From)", func(t *testing.T) {
		initialText := []string{"abcdef"}
		initialMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 3},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		pasteText := []string{"123456"}
		pasteMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 0, To: 4},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		sb := createPage(t, createBlocks([]string{}, initialText, initialMarks))
		pasteAny(t, sb, "1", model.Range{From: 5, To: 5}, []string{}, createBlocks([]string{"new1"}, pasteText, pasteMarks)) // @marks
		checkBlockMarksDebug(t, sb, [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 3},
				Type:  model.BlockContentTextMark_Bold,
			}, {
				Range: &model.Range{From: 0 + 5, To: 4 + 5},
				Type:  model.BlockContentTextMark_Bold,
			}},
		})
	})

	t.Run("<b>lorem lorem(******</b>******)  :--->   <b>lorem lorem</b> __PASTE__  \n(m.Range.From < r.From) && (m.Range.To > r.From) && (m.Range.To < r.To)", func(t *testing.T) {
		initialText := []string{"abcdef"}
		initialMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 3},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		pasteText := []string{"123456"}
		pasteMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 0, To: 4},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		sb := createPage(t, createBlocks([]string{}, initialText, initialMarks))
		pasteAny(t, sb, "1", model.Range{From: 2, To: 5}, []string{}, createBlocks([]string{"new1"}, pasteText, pasteMarks)) // @marks
		checkBlockMarks(t, sb, [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 6},
				Type:  model.BlockContentTextMark_Bold,
			}},
		})
	})

	t.Run("(**<b>******</b>******)  :--->     __PASTE__  (m.Range.From >= r.From) && (m.Range.To <= r.To)", func(t *testing.T) {
		initialText := []string{"abcdef"}
		initialMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 3},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		pasteText := []string{"123456"}
		pasteMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 0, To: 4},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		sb := createPage(t, createBlocks([]string{}, initialText, initialMarks))

		pasteAny(t, sb, "1", model.Range{From: 1, To: 3}, []string{}, createBlocks([]string{"new1"}, pasteText, pasteMarks)) // @marks
		checkBlockMarks(t, sb, [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 5},
				Type:  model.BlockContentTextMark_Bold,
			}},
		})
	})

	t.Run("<b>lorem (*********) lorem</b>  :--->   <b>lorem</b> __PASTE__ <b>lorem</b>  (m.Range.From < r.From) && (m.Range.To > r.To)", func(t *testing.T) {
		initialText := []string{"abcdef"}
		initialMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 4},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		pasteText := []string{"123456"}
		pasteMarks := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 4},
				Type:  model.BlockContentTextMark_Italic,
			}},
		}

		sb := createPage(t, createBlocks([]string{}, initialText, initialMarks))

		pasteAny(t, sb, "1", model.Range{From: 2, To: 3}, []string{}, createBlocks([]string{"new1"}, pasteText, pasteMarks)) // @marks
		checkBlockMarks(t, sb, [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 3, To: 6},
				Type:  model.BlockContentTextMark_Italic,
			}, {
				Range: &model.Range{From: 1, To: 2},
				Type:  model.BlockContentTextMark_Bold,
			},
				{
					Range: &model.Range{From: 8, To: 9},
					Type:  model.BlockContentTextMark_Bold,
				}},
		})
	})

	t.Run("(*********) <b>lorem lorem</b>  :--->   __PASTE__ <b>lorem lorem</b>  (m.Range.From > r.To)", func(t *testing.T) {
		sb := page(
			block("1", "abcdef", mark(bold, 3, 5)),
		)
		rangePaste(sb, t, "1", rng(1, 2), rng(0, 6),
			block("n1", "123456", mark(bold, 1, 4)),
		)
		shouldBe(sb, t,
			block("1", "a123456cdef", mark(bold, 2, 5), mark(bold, 8, 10)),
		)

	})
}

func TestCommonSmart_pasteAny_marks(t *testing.T) {
	t.Run("should paste single mark paste to the end, no focus", func(t *testing.T) {
		textArr := []string{"11111"}
		marksArr := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 2},
				Type:  model.BlockContentTextMark_Bold,
			}},
		}

		sb := createPage(t, createBlocks([]string{}, textArr, emptyMarks))
		pasteAny(t, sb, "", model.Range{From: 0, To: 0}, []string{}, createBlocks([]string{"new1"}, []string{"99999"}, marksArr)) // @marks
		checkBlockMarks(t, sb, [][]*model.BlockContentTextMark{
			{{}},
			{{
				Range: &model.Range{From: 1, To: 2},
				Type:  model.BlockContentTextMark_Bold,
			}},
		})
	})

	t.Run("should paste multiple marks paste to the end, no focus", func(t *testing.T) {
		pasteMarksArr := [][]*model.BlockContentTextMark{
			{{
				Range: &model.Range{From: 1, To: 2},
				Type:  model.BlockContentTextMark_Bold,
			}, {
				Range: &model.Range{From: 4, To: 5},
				Type:  model.BlockContentTextMark_Strikethrough,
			}},
			{{
				Range: &model.Range{From: 0, To: 4},
				Type:  model.BlockContentTextMark_Italic,
			}},
		}

		sb := createPage(t, createBlocks([]string{}, []string{"11111"}, emptyMarks))
		pasteAny(t, sb, "", model.Range{From: 0, To: 0}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"99999", "00000"}, pasteMarksArr))
		checkBlockMarks(t, sb, [][]*model.BlockContentTextMark{
			{{}},
			{{
				Range: &model.Range{From: 1, To: 2},
				Type:  model.BlockContentTextMark_Bold,
			}, {
				Range: &model.Range{From: 4, To: 5},
				Type:  model.BlockContentTextMark_Strikethrough,
			}},
			{{
				Range: &model.Range{From: 0, To: 4},
				Type:  model.BlockContentTextMark_Italic,
			}},
		})
	})
}

func TestCommonSmart_RangeSplit(t *testing.T) {
	t.Run("1. Cursor at the beginning, range == 0. Expected behavior: inserting blocks on top", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 0, To: 0}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa", "bbbbb", "qwerty", "55555"})
	})

	t.Run("2. Cursor in a middle, range == 0. Expected behaviour: split block top + bottom, insert in a middle", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 2, To: 2}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qw", "aaaaa", "bbbbb", "erty", "55555"})
	})

	t.Run("3. Cursor: end, range == 0. Expected behaviour: insert after block", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 6, To: 6}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qwerty", "aaaaa", "bbbbb", "55555"})
	})

	t.Run("4. Cursor: from 1/4 to 3/4, range == 1/2. Expected behaviour: split block top + bottom, remove Range, insert in a middle", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 2, To: 4}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qw", "aaaaa", "bbbbb", "ty", "55555"})
	})

	t.Run("5. Cursor: from start to middle, range == 1/2. Expected Behavior: top insert, range removal", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 0, To: 3}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa", "bbbbb", "rty", "55555"})
	})

	t.Run("6. Cursor: middle to end, range == 1/2. Expected Behavior: bottom insert, range removal", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 3, To: 6}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qwe", "aaaaa", "bbbbb", "55555"})
	})

	t.Run("7. Cursor from start to end, range == 1. Expected behavior: bottom / top insert, block deletion", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteAny(t, sb, "4", model.Range{From: 0, To: 6}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"aaaaa", "bbbbb"}, emptyMarks))
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa", "bbbbb", "55555"})
	})
}

func TestCommonSmart_TextSlot_RangeSplitCases(t *testing.T) {
	t.Run("1. Cursor at the beginning, range == 0. Expected behavior: paste text is merged into block at cursor position", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 0, To: 0}, []string{}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa\nbbbbbqwerty", "55555"})
	})

	t.Run("2. Cursor in a middle, range == 0. Expected behaviour: split block top + bottom, insert in a middle", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 2, To: 2}, []string{}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qwaaaaa\nbbbbberty", "55555"})
	})

	t.Run("3. Cursor: end, range == 0. Expected behaviour: insert after block", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 6, To: 6}, []string{}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qwertyaaaaa\nbbbbb", "55555"})
	})

	t.Run("4. Cursor from 1/4 to 3/4, range == 1/2. Expected behaviour: split block: top + bottom, remove Range, insert in a middle", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 2, To: 4}, []string{}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qwaaaaa\nbbbbbty", "55555"})
	})

	t.Run("5. Cursor from stast to middle, range == 1/2. Expected behaviour: insert top, remove Range", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 0, To: 3}, []string{}, "eeeee\naaaaa\nbbbbb\nccccc")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "eeeee\naaaaa\nbbbbb\ncccccrty", "55555"})
	})

	t.Run("6. Cursor: middle to end, range == 1/2. Expected Behavior: bottom insert, range removal", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 3, To: 6}, []string{}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "qweaaaaa\nbbbbb", "55555"})
	})

	t.Run("7. Cursor from start to end, range == 1. Expected behavior: bottom / top insert, block deletion", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "qwerty", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 0, To: 6}, []string{}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "aaaaa\nbbbbb", "55555"})
	})

	t.Run("8.0 Cursor in the middle. Paste two blocks", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"123456789"}, emptyMarks))
		pasteAny(t, sb, "1", model.Range{From: 0, To: 0}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"abc", "def"}, emptyMarks))
		checkBlockText(t, sb, []string{"abc", "def", "123456789"})
	})

	t.Run("8.1 Cursor in the middle. Paste two blocks", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"123456789"}, emptyMarks))
		pasteAny(t, sb, "1", model.Range{From: 1, To: 1}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"abc", "def"}, emptyMarks))
		checkBlockText(t, sb, []string{"1", "abc", "def", "23456789"})
	})

	t.Run("8.2 Cursor in the middle. Paste two blocks", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"123456789"}, emptyMarks))
		pasteAny(t, sb, "1", model.Range{From: 2, To: 2}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"abc", "def"}, emptyMarks))
		checkBlockText(t, sb, []string{"12", "abc", "def", "3456789"})
	})

	t.Run("9. Cursor at the pre-end. Paste two blocks", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"123456789"}, emptyMarks))
		pasteAny(t, sb, "1", model.Range{From: 4, To: 4}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"abc", "def"}, emptyMarks))
		checkBlockText(t, sb, []string{"1234", "abc", "def", "56789"})
	})

	t.Run("10. Cursor at the end. Paste two blocks", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"123456789"}, emptyMarks))
		pasteAny(t, sb, "1", model.Range{From: 9, To: 9}, []string{}, createBlocks([]string{"new1", "new2"}, []string{"abc", "def"}, emptyMarks))
		checkBlockText(t, sb, []string{"123456789", "abc", "def"})
	})
}

func TestCommonSmart_TextSlot_CommonCases(t *testing.T) {
	t.Run("should split block on paste", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "abcde", "55555"}, emptyMarks))
		pasteText(t, sb, "4", model.Range{From: 2, To: 4}, []string{}, "22222\n33333")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "ab22222\n33333e", "55555"})
	})

	t.Run("should paste to the end when no focus", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "44444", "55555"}, emptyMarks))
		pasteText(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"11111", "22222", "33333", "44444", "55555", "aaaaa\nbbbbb"})
	})

	t.Run("should paste to the end when no focus", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "44444", "55555"}, emptyMarks))
		pasteText(t, sb, "", model.Range{From: 0, To: 0}, []string{"2", "3", "4"}, "22222\n33333")
		checkBlockText(t, sb, []string{"11111", "22222\n33333", "55555"})
	})

	t.Run("should paste to the empty page", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		pasteText(t, sb, "", model.Range{From: 0, To: 0}, []string{}, "22222\n33333")
		checkBlockText(t, sb, []string{"22222\n33333"})
	})

	t.Run("should paste when all blocks selected", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "22222", "33333", "44444", "55555"}, emptyMarks))
		pasteText(t, sb, "", model.Range{From: 0, To: 0}, []string{"1", "2", "3", "4", "5"}, "aaaaa\nbbbbb")
		checkBlockText(t, sb, []string{"aaaaa\nbbbbb"})
	})

	t.Run("paste single to empty block", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "", "33333"}, emptyMarks))
		pasteText(t, sb, "2", model.Range{From: 0, To: 0}, []string{}, "text")
		checkBlockText(t, sb, []string{"11111", "text", "33333"})
	})

	t.Run("paste multi to empty block", func(t *testing.T) {
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "", "33333"}, emptyMarks))
		pasteText(t, sb, "2", model.Range{From: 0, To: 0}, []string{}, "text\ntext2")
		checkBlockText(t, sb, []string{"11111", "text\ntext2", "33333"})
	})
}

func TestClipboard_TitleOps(t *testing.T) {
	newTextBlock := func(text string) simple.Block {
		return simple.New(&model.Block{
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Text: text,
				},
			},
		})
	}

	newBookmark := func(url string) simple.Block {
		return simple.New(&model.Block{
			Content: &model.BlockContentOfBookmark{
				Bookmark: &model.BlockContentBookmark{
					Url: url,
				},
			},
		})
	}

	withTitle := func(t *testing.T, title string, textBlocks ...string) *smarttest.SmartTest {
		sb := smarttest.New("text")
		s := sb.NewState()
		template.InitTemplate(s, template.WithTitle)
		s.Get(template.TitleBlockId).(text.Block).SetText(title, nil)
		for i, tt := range textBlocks {
			tb := newTextBlock(tt)
			tb.Model().Id = "id" + strconv.Itoa(i)
			s.Add(tb)
			s.InsertTo("", 0, tb.Model().Id)
		}
		_, _, err := state.ApplyState("", s, false)
		require.NoError(t, err)
		return sb
	}

	withBookmark := func(t *testing.T, firstTextBlock, lastTextBlock, bookmarkUrl string) *smarttest.SmartTest {
		sb := smarttest.New("text")
		s := sb.NewState()
		template.InitTemplate(s, template.WithTitle)
		if firstTextBlock != "" {
			tb := newTextBlock(firstTextBlock)
			tb.Model().Id = "firstTextBlockId"
			s.Add(tb)
			s.InsertTo("", 0, tb.Model().Id)
		}
		if lastTextBlock != "" {
			tb := newTextBlock(lastTextBlock)
			tb.Model().Id = "lastTextBlockId"
			s.Add(tb)
			s.InsertTo("", 0, tb.Model().Id)
		}
		bm := newBookmark(bookmarkUrl)
		bm.Model().Id = "bookmarkId"
		s.Add(bm)
		s.InsertTo("", 0, bm.Model().Id)
		_, _, err := state.ApplyState("", s, false)
		require.NoError(t, err)
		return sb
	}

	singleBlockReq := &pb.RpcBlockPasteRequest{
		FocusedBlockId:    template.TitleBlockId,
		SelectedTextRange: &model.Range{},
		AnySlot: []*model.Block{
			newTextBlock("single").Model(),
		},
	}

	descriptionBlockReq := func() *pb.RpcBlockPasteRequest {
		textBlock := newTextBlock("paste description")
		textBlock.Model().Id = template.DescriptionBlockId
		textBlock.Model().Fields = &types.Struct{
			Fields: map[string]*types.Value{
				text.DetailsKeyFieldName: pbtypes.String("default description"),
			},
		}
		return &pb.RpcBlockPasteRequest{
			FocusedBlockId:    template.TitleBlockId,
			SelectedTextRange: &model.Range{},
			AnySlot: []*model.Block{
				newTextBlock("whatever").Model(),
				textBlock.Model(),
			},
		}
	}

	requiredBlockReq := func(blockId string) *pb.RpcBlockPasteRequest {
		return &pb.RpcBlockPasteRequest{
			SelectedBlockIds:  []string{blockId},
			SelectedTextRange: &model.Range{},
			AnySlot: []*model.Block{
				newTextBlock("whatever").Model(),
			},
		}
	}

	multiBlockReq := &pb.RpcBlockPasteRequest{
		FocusedBlockId:    template.TitleBlockId,
		SelectedTextRange: &model.Range{},
		AnySlot: []*model.Block{
			newTextBlock("first").Model(),
			newTextBlock("second").Model(),
			newTextBlock("third").Model(),
		},
	}

	t.Run("paste - when base64 file", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
		))

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			HtmlSlot: `<img src="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAABgAAAAYCAYAAADgdz34AAAABHNCSVQICAgIfAhkiAAAAAlwSFlzAAAApgAAAKYB3X3/OAAAABl0RVh0U29mdHdhcmUAd3d3Lmlua3NjYXBlLm9yZ5vuPBoAAANCSURBVEiJtZZPbBtFFMZ/M7ubXdtdb1xSFyeilBapySVU8h8OoFaooFSqiihIVIpQBKci6KEg9Q6H9kovIHoCIVQJJCKE1ENFjnAgcaSGC6rEnxBwA04Tx43t2FnvDAfjkNibxgHxnWb2e/u992bee7tCa00YFsffekFY+nUzFtjW0LrvjRXrCDIAaPLlW0nHL0SsZtVoaF98mLrx3pdhOqLtYPHChahZcYYO7KvPFxvRl5XPp1sN3adWiD1ZAqD6XYK1b/dvE5IWryTt2udLFedwc1+9kLp+vbbpoDh+6TklxBeAi9TL0taeWpdmZzQDry0AcO+jQ12RyohqqoYoo8RDwJrU+qXkjWtfi8Xxt58BdQuwQs9qC/afLwCw8tnQbqYAPsgxE1S6F3EAIXux2oQFKm0ihMsOF71dHYx+f3NND68ghCu1YIoePPQN1pGRABkJ6Bus96CutRZMydTl+TvuiRW1m3n0eDl0vRPcEysqdXn+jsQPsrHMquGeXEaY4Yk4wxWcY5V/9scqOMOVUFthatyTy8QyqwZ+kDURKoMWxNKr2EeqVKcTNOajqKoBgOE28U4tdQl5p5bwCw7BWquaZSzAPlwjlithJtp3pTImSqQRrb2Z8PHGigD4RZuNX6JYj6wj7O4TFLbCO/Mn/m8R+h6rYSUb3ekokRY6f/YukArN979jcW+V/S8g0eT/N3VN3kTqWbQ428m9/8k0P/1aIhF36PccEl6EhOcAUCrXKZXXWS3XKd2vc/TRBG9O5ELC17MmWubD2nKhUKZa26Ba2+D3P+4/MNCFwg59oWVeYhkzgN/JDR8deKBoD7Y+ljEjGZ0sosXVTvbc6RHirr2reNy1OXd6pJsQ+gqjk8VWFYmHrwBzW/n+uMPFiRwHB2I7ih8ciHFxIkd/3Omk5tCDV1t+2nNu5sxxpDFNx+huNhVT3/zMDz8usXC3ddaHBj1GHj/As08fwTS7Kt1HBTmyN29vdwAw+/wbwLVOJ3uAD1wi/dUH7Qei66PfyuRj4Ik9is+hglfbkbfR3cnZm7chlUWLdwmprtCohX4HUtlOcQjLYCu+fzGJH2QRKvP3UNz8bWk1qMxjGTOMThZ3kvgLI5AzFfo379UAAAAASUVORK5CYII=">`,
		}, "")

		// then
		assert.Equal(t, "image", sb.Doc.Blocks()[len(sb.Doc.Blocks())-1].GetFile().Name)
		require.NoError(t, err)
	})

	t.Run("single to empty title", func(t *testing.T) {
		st := withTitle(t, "")
		cb := newFixture(t, st)
		_, _, _, _, err := cb.Paste(nil, singleBlockReq, "")
		require.NoError(t, err)
		assert.Equal(t, "single", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
	})

	for _, text := range []string{"", "full"} {
		t.Run("paste - when text is ("+text+")", func(t *testing.T) {
			// given
			sb := smarttest.New("text")
			require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
			sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
				blockbuilder.ID("root"),
				blockbuilder.Children(
					blockbuilder.Text(
						text,
						blockbuilder.ID("1"),
						blockbuilder.TextStyle(model.BlockContentText_Paragraph),
					),
					blockbuilder.Text(
						"toggle",
						blockbuilder.ID("2"),
						blockbuilder.TextStyle(model.BlockContentText_Toggle),
					),
				)))

			// when
			cb := newFixture(t, sb)
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "1",
				SelectedTextRange: &model.Range{From: 0, To: int32(textutil.UTF16RuneCountString(sb.Pick("1").Model().GetText().Text))},
				AnySlot:           []*model.Block{sb.Pick("2").Model()},
				IsPartOfBlock:     true,
			}, "")

			// then
			require.NoError(t, err)
			assert.Equal(t, model.BlockContentText_Toggle, sb.Doc.Pick("1").Model().GetText().Style)
		})
	}
	t.Run("paste - when text is empty, and style is not Paragraph", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text(
					"",
					blockbuilder.ID("1"),
					blockbuilder.TextStyle(model.BlockContentText_Numbered),
				),
				blockbuilder.Text(
					"toggle",
					blockbuilder.ID("2"),
					blockbuilder.TextStyle(model.BlockContentText_Toggle),
				),
			)))

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "1",
			SelectedTextRange: &model.Range{From: 0, To: int32(textutil.UTF16RuneCountString(sb.Pick("1").Model().GetText().Text))},
			AnySlot:           []*model.Block{sb.Pick("2").Model()},
			IsPartOfBlock:     true,
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, model.BlockContentText_Numbered, sb.Doc.Pick("1").Model().GetText().Style)
	})
	for _, text := range []string{template.TitleBlockId, template.DescriptionBlockId} {
		t.Run("paste - when to block with id ("+text+")", func(t *testing.T) {
			// given
			sb := smarttest.New("text")
			require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
			sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
				blockbuilder.ID("root"),
				blockbuilder.Children(
					blockbuilder.Text(
						"whatever",
						blockbuilder.ID(text),
						blockbuilder.TextStyle(model.BlockContentText_Paragraph),
					),
					blockbuilder.Text(
						"toggle",
						blockbuilder.ID("2"),
						blockbuilder.TextStyle(model.BlockContentText_Toggle),
					),
				)))

			// when
			cb := newFixture(t, sb)
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "1",
				SelectedTextRange: &model.Range{From: 0, To: int32(textutil.UTF16RuneCountString(sb.Pick(text).Model().GetText().Text))},
				AnySlot:           []*model.Block{sb.Pick("2").Model()},
				IsPartOfBlock:     true,
			}, "")

			// then
			require.NoError(t, err)
			assert.Equal(t, model.BlockContentText_Paragraph, sb.Doc.Pick(text).Model().GetText().Style)
		})
	}
	for _, style := range []model.BlockContentTextStyle{
		model.BlockContentText_Description,
		model.BlockContentText_Title,
	} {
		t.Run("paste - when from block with style ("+style.String()+")", func(t *testing.T) {
			// given
			sb := smarttest.New("text")
			require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
			sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
				blockbuilder.ID("root"),
				blockbuilder.Children(
					blockbuilder.Text(
						"whatever",
						blockbuilder.ID("1"),
						blockbuilder.TextStyle(model.BlockContentText_Paragraph),
					),
					blockbuilder.Text(
						"toggle",
						blockbuilder.ID("2"),
						blockbuilder.TextStyle(style),
					),
				)))

			// when
			cb := newFixture(t, sb)
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "1",
				SelectedTextRange: &model.Range{From: 0, To: int32(textutil.UTF16RuneCountString(sb.Pick("1").Model().GetText().Text))},
				AnySlot:           []*model.Block{sb.Pick("2").Model()},
				IsPartOfBlock:     true,
			}, "")

			// then
			require.NoError(t, err)
			assert.Equal(t, model.BlockContentText_Paragraph, sb.Doc.Pick("1").Model().GetText().Style)
		})
	}

	for _, blockId := range []string{
		template.TitleBlockId,
		template.DescriptionBlockId,
	} {
		t.Run("paste - when to system blockId ("+blockId+")", func(t *testing.T) {
			// given
			sb := smarttest.New("text")
			require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
			sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
				blockbuilder.ID("root"),
				blockbuilder.Children(
					blockbuilder.Text(
						"",
						blockbuilder.ID(blockId),
					),
				)))

			// when
			cb := newFixture(t, sb)
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId: blockId,
				FileSlot: []*pb.RpcBlockPasteRequestFile{
					{
						Name: "image.jpg",
					},
				},
			}, "")

			// then
			require.NoError(t, err)
			changes := sb.Doc.(*state.State).GetChanges()
			_, blockRemoved := lo.Find(changes, func(cc *pb.ChangeContent) bool {
				if blockRemove, ok := cc.Value.(*pb.ChangeContentValueOfBlockRemove); ok {
					_, blockIdFound := lo.Find(blockRemove.BlockRemove.Ids, func(s string) bool {
						return s == blockId
					})
					return blockIdFound
				}
				return false
			})
			require.False(t, blockRemoved)

			_, hasBlockId := lo.Find(sb.Doc.Pick("root").Model().ChildrenIds, func(s string) bool {
				return s == blockId
			})

			require.True(t, hasBlockId)
		})
	}
	t.Run("paste - when pasted blocks contain featuredRelations system block", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
		cb := newFixture(t, sb)

		// when
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			AnySlot: []*model.Block{
				{
					Id: "paste1",
					Content: &model.BlockContentOfText{
						Text: &model.BlockContentText{Text: "some text"},
					},
				},
				{
					Id:      template.FeaturedRelationsId,
					Content: &model.BlockContentOfFeaturedRelations{FeaturedRelations: &model.BlockContentFeaturedRelations{}},
				},
			},
		}, "")

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), "system block")
		assert.Contains(t, err.Error(), template.FeaturedRelationsId)
	})
	t.Run("paste - when insert partially", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text(
					"123",
					blockbuilder.ID("1"),
				),
				blockbuilder.Text(
					"toggle",
					blockbuilder.ID("2"),
					blockbuilder.TextStyle(model.BlockContentText_Toggle),
				),
			)))

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "1",
			SelectedTextRange: &model.Range{From: 1, To: 1},
			AnySlot:           []*model.Block{sb.Pick("2").Model()},
			IsPartOfBlock:     true,
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, model.BlockContentText_Paragraph, sb.Pick("1").Model().GetText().Style)
	})
	t.Run("single description to empty title", func(t *testing.T) {
		// given
		sb := withTitle(t, "")
		addDescription(sb, "current description")
		cb := newFixture(t, sb)

		// when
		_, _, _, _, err := cb.Paste(nil, descriptionBlockReq(), "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "current description", sb.Doc.Pick(template.DescriptionBlockId).Model().GetText().Text)
		find, _ := lo.Find(
			sb.Doc.Blocks(),
			func(block *model.Block) bool {
				return block.GetText() != nil && block.GetText().Text == "paste description"
			},
		)
		assert.True(t, true, find)
	})

	for _, blockIdToPasteTo := range []string{
		template.TitleBlockId,
		template.HeaderLayoutId,
		template.FeaturedRelationsId,
		template.DescriptionBlockId,
	} {
		t.Run("single text to "+blockIdToPasteTo, func(t *testing.T) {
			// given
			sb := withTitle(t, "")
			addRelations(sb)
			cb := newFixture(t, sb)

			// when
			_, _, _, _, err := cb.Paste(nil, requiredBlockReq(blockIdToPasteTo), "")

			// then
			require.NoError(t, err)
			assert.NotNil(t, sb.Doc.Pick(blockIdToPasteTo))
		})
	}
	t.Run("single to not empty title", func(t *testing.T) {
		st := withTitle(t, "title")
		cb := newFixture(t, st)
		req := singleBlockReq
		req.SelectedTextRange = &model.Range{From: 1, To: 4}
		_, _, _, _, err := cb.Paste(nil, req, "")
		require.NoError(t, err)
		assert.Equal(t, "tsinglee", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, model.BlockContentText_Title, st.Doc.Pick(template.TitleBlockId).Model().GetText().Style)
	})
	t.Run("single to not empty title - select all", func(t *testing.T) {
		st := withTitle(t, "title")
		cb := newFixture(t, st)
		req := singleBlockReq
		req.SelectedTextRange = &model.Range{From: 0, To: 5}
		_, _, _, _, err := cb.Paste(nil, req, "")
		require.NoError(t, err)
		assert.Equal(t, "single", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, model.BlockContentText_Title, st.Doc.Pick(template.TitleBlockId).Model().GetText().Style)
	})
	t.Run("multi to empty title", func(t *testing.T) {
		st := withTitle(t, "")
		cb := newFixture(t, st)
		_, _, _, _, err := cb.Paste(nil, multiBlockReq, "")
		require.NoError(t, err)
		rootChild := st.Doc.Pick(st.RootId()).Model().ChildrenIds
		assert.Equal(t, "first", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, "second", st.Doc.Pick(rootChild[1]).Model().GetText().Text)
		assert.Equal(t, "third", st.Doc.Pick(rootChild[2]).Model().GetText().Text)
	})
	t.Run("multi to not empty title", func(t *testing.T) {
		st := withTitle(t, "title")
		cb := newFixture(t, st)
		_, _, _, _, err := cb.Paste(nil, multiBlockReq, "")
		require.NoError(t, err)
		rootChild := st.Doc.Pick(st.RootId()).Model().ChildrenIds
		assert.Equal(t, "first", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, "second", st.Doc.Pick(rootChild[1]).Model().GetText().Text)
		assert.Equal(t, "third", st.Doc.Pick(rootChild[2]).Model().GetText().Text)
		assert.Equal(t, "title", st.Doc.Pick(rootChild[3]).Model().GetText().Text)
	})
	t.Run("multi to not empty title with range", func(t *testing.T) {
		st := withTitle(t, "title")
		cb := newFixture(t, st)
		req := multiBlockReq
		req.SelectedTextRange = &model.Range{From: 1, To: 4}
		_, _, _, _, err := cb.Paste(nil, req, "")
		require.NoError(t, err)
		rootChild := st.Doc.Pick(st.RootId()).Model().ChildrenIds
		assert.Equal(t, "t", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, "first", st.Doc.Pick(rootChild[1]).Model().GetText().Text)
		assert.Equal(t, "second", st.Doc.Pick(rootChild[2]).Model().GetText().Text)
		assert.Equal(t, "third", st.Doc.Pick(rootChild[3]).Model().GetText().Text)
		assert.Equal(t, "e", st.Doc.Pick(rootChild[4]).Model().GetText().Text)
	})
	t.Run("multi to end of title", func(t *testing.T) {
		st := withTitle(t, "title")
		cb := newFixture(t, st)
		req := multiBlockReq
		req.SelectedTextRange = &model.Range{From: 5, To: 5}
		_, _, _, _, err := cb.Paste(nil, req, "")
		require.NoError(t, err)
		rootChild := st.Doc.Pick(st.RootId()).Model().ChildrenIds
		assert.Equal(t, "title", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, "first", st.Doc.Pick(rootChild[1]).Model().GetText().Text)
		assert.Equal(t, "second", st.Doc.Pick(rootChild[2]).Model().GetText().Text)
		assert.Equal(t, "third", st.Doc.Pick(rootChild[3]).Model().GetText().Text)
	})

	t.Run("cut title and another block", func(t *testing.T) {
		// given
		ctx := session.NewContext()
		st := withTitle(t, "real title", "second")
		cb := newFixture(t, st)

		secondTextBlock := newTextBlock("second").Model()
		secondTextBlock.Id = "id0"

		req := pb.RpcBlockCutRequest{
			Blocks: []*model.Block{
				st.Doc.NewState().Get("title").Model(),
				secondTextBlock,
			},
			SelectedTextRange: &model.Range{},
		}

		// when
		_, _, anySlot, err := cb.Cut(ctx, req)

		// then
		require.NoError(t, err)
		assert.Equal(t, "", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, "real title", anySlot[0].GetText().Text)
	})

	t.Run("cut text and object block", func(t *testing.T) {
		var (
			url              = "http://example.com"
			text             = "simple text"
			firstTextBlockId = "firstTextBlockId"
			bookmarkId       = "bookmarkId"
			result           = text
		)
		st := withBookmark(t, text, "", url)
		cb := newFixture(t, st)
		textBlock := newTextBlock(text).Model()
		textBlock.Id = firstTextBlockId
		bookmark := newBookmark(url).Model()
		bookmark.Id = bookmarkId
		blockCutReq := pb.RpcBlockCutRequest{
			ContextId:         "context",
			SelectedTextRange: &model.Range{From: 0, To: 11},
			Blocks:            []*model.Block{textBlock, bookmark},
		}
		textSlot, htmlSlot, anySlot, err := cb.Cut(session.NewContext(), blockCutReq)
		require.NoError(t, err)
		assert.Equal(t, result, textSlot)
		assert.Len(t, anySlot, 2)
		assert.Equal(t, firstTextBlockId, anySlot[0].Id)
		assert.Equal(t, bookmarkId, anySlot[1].Id)
		assert.Contains(t, htmlSlot, text)
		assert.Contains(t, htmlSlot, url)
	})
	t.Run("cut simple text, link object and simple text", func(t *testing.T) {
		var (
			url              = "http://example.com"
			firstText        = "first text"
			firstTextBlockId = "firstTextBlockId"
			lastTextBlockId  = "lastTextBlockId"
			bookmarkId       = "bookmarkId"
			secondText       = "second text"
			result           = firstText + "\n" + secondText
		)
		st := withBookmark(t, firstText, secondText, url)
		cb := newFixture(t, st)
		textBlock := newTextBlock(firstText).Model()
		textBlock.Id = firstTextBlockId
		bookmark := newBookmark(url).Model()
		bookmark.Id = bookmarkId
		lastTextBlock := newTextBlock(secondText).Model()
		lastTextBlock.Id = lastTextBlockId
		blockCutReq := pb.RpcBlockCutRequest{
			ContextId:         "context",
			SelectedTextRange: &model.Range{From: 0, To: 11},
			Blocks:            []*model.Block{textBlock, bookmark, lastTextBlock},
		}
		textSlot, htmlSlot, anySlot, err := cb.Cut(session.NewContext(), blockCutReq)
		require.NoError(t, err)
		assert.Equal(t, result, textSlot)
		assert.Len(t, anySlot, 3)
		assert.Equal(t, firstTextBlockId, anySlot[0].Id)
		assert.Equal(t, bookmarkId, anySlot[1].Id)
		assert.Equal(t, lastTextBlockId, anySlot[2].Id)
		assert.Contains(t, htmlSlot, firstText)
		assert.Contains(t, htmlSlot, url)
		assert.Contains(t, htmlSlot, secondText)
	})
	t.Run("cut from title", func(t *testing.T) {
		st := withTitle(t, "title")
		cb := newFixture(t, st)
		req := pb.RpcBlockCutRequest{
			Blocks: []*model.Block{
				st.Doc.NewState().Get("title").Model(),
			},
			SelectedTextRange: &model.Range{From: 1, To: 3},
		}
		textSlot, htmlSlot, anySlot, err := cb.Cut(session.NewContext(), req)
		require.NoError(t, err)
		assert.Equal(t, "tle", st.Doc.Pick(template.TitleBlockId).Model().GetText().Text)
		assert.Equal(t, "it", textSlot)
		assert.NotContains(t, htmlSlot, ">title<")
		assert.Contains(t, htmlSlot, ">it<")
		require.Len(t, anySlot, 1)
		assert.Equal(t, "it", anySlot[0].GetText().Text)
	})

	t.Run("do not paste if Blocks restriction is set to smartblock", func(t *testing.T) {
		// given
		sb := smarttest.New("test")
		sb.TestRestrictions = restriction.Restrictions{Object: restriction.ObjectRestrictions{model.Restrictions_Blocks: {}}}
		cb := newFixture(t, sb)

		// when
		_, _, _, _, err := cb.Paste(nil, nil, "")

		// then
		assert.Error(t, err)
		assert.True(t, errors.Is(err, restriction.ErrRestricted))
	})
}

func addDescription(st *smarttest.SmartTest, description string) {
	newState := st.Doc.NewState()
	template.InitTemplate(newState, template.WithForcedDescription)
	newState.Get(template.DescriptionBlockId).(text.Block).SetText(description, nil)
	state.ApplyState("", newState, false)
}

func addRelations(st *smarttest.SmartTest) {
	newState := st.Doc.NewState()
	template.InitTemplate(newState, template.RequireHeader)
	template.InitTemplate(newState, template.WithFeaturedRelationsBlock)
	template.InitTemplate(newState, template.WithForcedDescription)
	state.ApplyState("", newState, false)
}

func TestClipboard_PasteToCodeBlock(t *testing.T) {
	sb := smarttest.New("text")
	require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
	s := sb.NewState()
	codeBlock := simple.New(&model.Block{
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{
				Style: model.BlockContentText_Code,
				Text:  "some code",
			},
		},
	})
	s.Add(codeBlock)
	s.InsertTo("", model.Block_Inner, codeBlock.Model().Id)
	require.NoError(t, sb.Apply(s))

	cb := newFixture(t, sb)
	_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    codeBlock.Model().Id,
		SelectedTextRange: &model.Range{4, 5},
		TextSlot:          "\nsome text\nhere\n",
	}, "")
	require.NoError(t, err)
	assert.Equal(t, "some\nsome text\nhere\ncode", sb.Doc.Pick(codeBlock.Model().Id).Model().GetText().Text)
	assert.Equal(t, model.BlockContentText_Code, sb.Doc.Pick(codeBlock.Model().Id).Model().GetText().Style)
}

func TestClipboard_PasteToCodeBlock_TrailingNewline(t *testing.T) {
	t.Run("strip trailing newline when selection extends to end", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
		s := sb.NewState()
		codeBlock := simple.New(&model.Block{
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Style: model.BlockContentText_Code,
					Text:  "some code",
				},
			},
		})
		s.Add(codeBlock)
		s.InsertTo("", model.Block_Inner, codeBlock.Model().Id)
		require.NoError(t, sb.Apply(s))

		// when — select " code" (positions 4..9, end of text) and paste with trailing \n
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    codeBlock.Model().Id,
			SelectedTextRange: rng(4, 9),
			TextSlot:          " replacement\n",
		}, "")

		// then — trailing newline should be stripped
		require.NoError(t, err)
		assert.Equal(t, "some replacement", sb.Doc.Pick(codeBlock.Model().Id).Model().GetText().Text)
	})

	t.Run("full text replacement strips trailing newline", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
		s := sb.NewState()
		codeBlock := simple.New(&model.Block{
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Style: model.BlockContentText_Code,
					Text:  "hello world",
				},
			},
		})
		s.Add(codeBlock)
		s.InsertTo("", model.Block_Inner, codeBlock.Model().Id)
		require.NoError(t, sb.Apply(s))

		// when — select all text and paste with trailing \n
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    codeBlock.Model().Id,
			SelectedTextRange: rng(0, 11),
			TextSlot:          "replacement\n",
		}, "")

		// then — no blank line at the end
		require.NoError(t, err)
		assert.Equal(t, "replacement", sb.Doc.Pick(codeBlock.Model().Id).Model().GetText().Text)
	})

	t.Run("preserve trailing newline when selection is in the middle", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
		s := sb.NewState()
		codeBlock := simple.New(&model.Block{
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Style: model.BlockContentText_Code,
					Text:  "some code here",
				},
			},
		})
		s.Add(codeBlock)
		s.InsertTo("", model.Block_Inner, codeBlock.Model().Id)
		require.NoError(t, sb.Apply(s))

		// when — select "code" (positions 5..9, NOT end of text) and paste with trailing \n
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    codeBlock.Model().Id,
			SelectedTextRange: rng(5, 9),
			TextSlot:          "block\n",
		}, "")

		// then — trailing newline should be preserved as a separator
		require.NoError(t, err)
		assert.Equal(t, "some block\n here", sb.Doc.Pick(codeBlock.Model().Id).Model().GetText().Text)
	})
}

func TestClipboard_PasteToTableCellBlock(t *testing.T) {
	// given
	sb := smarttest.New("text")
	sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(
				"table",
				blockbuilder.ID("2-2"),
				blockbuilder.TextStyle(model.BlockContentText_Paragraph),
			),
		)))

	// when
	cb := newFixture(t, sb)
	_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "2-2",
		SelectedTextRange: rng(0, 0),
		AnySlot: []*model.Block{
			blockbuilder.Text(
				"text1",
				blockbuilder.ID("id1"),
				blockbuilder.TextStyle(model.BlockContentText_Code),
			).Block(),
			blockbuilder.Text(
				"text2",
				blockbuilder.ID("id2"),
				blockbuilder.TextStyle(model.BlockContentText_Toggle),
			).Block(),
			blockbuilder.Text(
				"table",
				blockbuilder.ID("2-2"),
				blockbuilder.TextStyle(model.BlockContentText_Paragraph),
			).Block(),
		},
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, "text1\ntext2\ntabletable", sb.Doc.Pick("2-2").Model().GetText().Text)
}

// anytype-ts#2321: a table cell holds a single text block, so pasted content is flattened, but the
// formatting of what was copied must survive that flatten.
func TestClipboard_PasteToTableCellKeepsFormatting(t *testing.T) {
	newCell := func() *smarttest.SmartTest {
		sb := smarttest.New("text")
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text("", blockbuilder.ID("2-2"), blockbuilder.TextStyle(model.BlockContentText_Paragraph)),
			)))
		return sb
	}
	bold := func(from, to int32) *model.BlockContentTextMark {
		return &model.BlockContentTextMark{Range: &model.Range{From: from, To: to}, Type: model.BlockContentTextMark_Bold}
	}
	textColor := func(from, to int32, color string) *model.BlockContentTextMark {
		return &model.BlockContentTextMark{Range: &model.Range{From: from, To: to}, Type: model.BlockContentTextMark_TextColor, Param: color}
	}

	t.Run("single block keeps its color and marks", func(t *testing.T) {
		// given
		sb := newCell()
		pasted := givenTextBlockWithMarks("id1", "hello", []*model.BlockContentTextMark{bold(0, 5)})
		pasted.GetText().Color = "purple"

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{pasted},
		}, "")

		// then
		require.NoError(t, err)
		cell := sb.Doc.Pick("2-2").Model().GetText()
		assert.Equal(t, "hello", cell.Text)
		assert.Empty(t, cell.Color, "the cell's own text color stays; the pasted one arrives as a mark")
		assert.Equal(t, []*model.BlockContentTextMark{bold(0, 5), textColor(0, 5, "purple")}, cell.Marks.Marks,
			"the pasted bold mark and text color must survive the flatten")
	})

	t.Run("marks shift by the flattened line offsets", func(t *testing.T) {
		// given
		sb := newCell()

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot: []*model.Block{
				givenTextBlockWithMarks("id1", "ab", []*model.BlockContentTextMark{bold(0, 2)}),
				givenTextBlockWithMarks("id2", "cd", []*model.BlockContentTextMark{bold(0, 2)}),
			},
		}, "")

		// then
		require.NoError(t, err)
		cell := sb.Doc.Pick("2-2").Model().GetText()
		assert.Equal(t, "ab\ncd", cell.Text)
		assert.Equal(t, []*model.BlockContentTextMark{bold(0, 2), bold(3, 5)}, cell.Marks.Marks,
			"the second line's mark must be shifted past the line separator")
	})

	t.Run("several paragraphs keep their marks and colors", func(t *testing.T) {
		// given
		sb := newCell()
		first := givenTextBlockWithMarks("id1", "ab", []*model.BlockContentTextMark{bold(0, 2)})
		first.GetText().Color = "purple"
		second := givenTextBlockWithMarks("id2", "cd", []*model.BlockContentTextMark{bold(0, 2)})

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{first, second},
			// a text slot is present, as clients send one on every copy, but paragraph
			// text does not need it
			TextSlot: "ab\ncd",
		}, "")

		// then
		require.NoError(t, err)
		cell := sb.Doc.Pick("2-2").Model().GetText()
		assert.Equal(t, "ab\ncd", cell.Text)
		assert.Equal(t, []*model.BlockContentTextMark{bold(0, 2), bold(3, 5), textColor(0, 2, "purple")}, cell.Marks.Marks,
			"paragraph text must keep its marks and color, not fall back to the text slot")
	})

	t.Run("each line keeps its own text color", func(t *testing.T) {
		// given
		sb := newCell()
		plain := givenTextBlockWithMarks("id1", "ab", nil)
		red := givenTextBlockWithMarks("id2", "cd", nil)
		red.GetText().Color = "red"
		want := &model.BlockContentText{
			Text:  "ab\ncd",
			Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{textColor(3, 5, "red")}},
		}

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{plain, red},
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, sb.Doc.Pick("2-2").Model().GetText(),
			"only the red line is red: a block color must not spread to the other lines")
	})

	t.Run("an inline color wins over its block's color", func(t *testing.T) {
		// given
		sb := newCell()
		pasted := givenTextBlockWithMarks("id1", "abcd", []*model.BlockContentTextMark{textColor(1, 3, "blue")})
		pasted.GetText().Color = "red"
		want := []*model.BlockContentTextMark{
			textColor(0, 1, "red"),
			textColor(1, 3, "blue"),
			textColor(3, 4, "red"),
		}

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{pasted},
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, sb.Doc.Pick("2-2").Model().GetText().Marks.Marks,
			"the block color fills only the spans no inline color covers")
	})

	t.Run("a pasted color survives a paste into the middle of a cell", func(t *testing.T) {
		// given
		sb := newCell()
		sb.Doc.Pick("2-2").Model().GetText().Text = "xy"
		red := givenTextBlockWithMarks("id1", "ab", nil)
		red.GetText().Color = "red"
		want := &model.BlockContentText{
			Text:  "xaby",
			Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{textColor(1, 3, "red")}},
		}

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(1, 1),
			AnySlot:           []*model.Block{red},
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, sb.Doc.Pick("2-2").Model().GetText())
	})

	t.Run("the cell keeps its own text color", func(t *testing.T) {
		heading := givenTextBlockWithMarks("id1", "a heading", nil)
		heading.GetText().Style = model.BlockContentText_Header2
		for _, tc := range []struct {
			name string
			req  *pb.RpcBlockPasteRequest
		}{
			{
				name: "paragraph",
				req:  &pb.RpcBlockPasteRequest{AnySlot: []*model.Block{givenTextBlockWithMarks("id1", "ab", nil)}},
			},
			{
				name: "text slot only",
				req:  &pb.RpcBlockPasteRequest{TextSlot: "ab"},
			},
			{
				name: "content that pastes from the text slot",
				req:  &pb.RpcBlockPasteRequest{AnySlot: []*model.Block{heading}, TextSlot: "## a heading"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				sb := newCell()
				sb.Doc.Pick("2-2").Model().GetText().Color = "blue"
				tc.req.FocusedBlockId = "2-2"
				tc.req.SelectedTextRange = rng(0, 0)

				// when
				cb := newFixture(t, sb)
				_, _, _, _, err := cb.Paste(nil, tc.req, "")

				// then
				require.NoError(t, err)
				assert.Equal(t, "blue", sb.Doc.Pick("2-2").Model().GetText().Color,
					"a column's text color belongs to the cell, so a paste must not clear it")
			})
		}
	})

	t.Run("marks land on UTF-16 offsets across lines", func(t *testing.T) {
		// given
		sb := newCell()
		emoji := givenTextBlockWithMarks("id1", "😀a", []*model.BlockContentTextMark{bold(2, 3)})
		link := givenTextBlockWithMarks("id2", "bc", []*model.BlockContentTextMark{
			{Range: &model.Range{From: 0, To: 2}, Type: model.BlockContentTextMark_Link, Param: "https://example.com"},
		})
		red := givenTextBlockWithMarks("id3", "d", nil)
		red.GetText().Color = "red"
		// "😀" takes two UTF-16 units, so the lines start at 0, 4 and 7
		want := &model.BlockContentText{
			Text: "😀a\nbc\nd",
			Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
				bold(2, 3),
				{Range: &model.Range{From: 4, To: 6}, Type: model.BlockContentTextMark_Link, Param: "https://example.com"},
				textColor(7, 8, "red"),
			}},
		}

		// when
		cb := newFixture(t, sb)
		blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{emoji, link, red},
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, sb.Doc.Pick("2-2").Model().GetText())
		assert.Empty(t, blockIds, "the pasted paragraphs go into the cell, not next to it")
		assert.Equal(t, []string{"2-2"}, sb.Doc.Pick("root").Model().ChildrenIds,
			"the pasted paragraphs go into the cell, not next to it")
	})

	t.Run("a block color fills only the gaps between inline colors", func(t *testing.T) {
		// given
		sb := newCell()
		// inline colors out of order, one of them inside another
		pasted := givenTextBlockWithMarks("id1", "abcdef", []*model.BlockContentTextMark{
			textColor(4, 5, "blue"),
			textColor(1, 3, "green"),
			textColor(1, 2, "yellow"),
		})
		pasted.GetText().Color = "red"
		want := []*model.BlockContentTextMark{
			textColor(0, 1, "red"),
			textColor(1, 3, "green"),
			textColor(1, 2, "yellow"),
			textColor(3, 4, "red"),
			textColor(4, 5, "blue"),
			textColor(5, 6, "red"),
		}

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{pasted},
		}, "")

		// then
		require.NoError(t, err)
		assert.ElementsMatch(t, want, sb.Doc.Pick("2-2").Model().GetText().Marks.Marks)
	})

	t.Run("replacing all of a cell's text keeps the cell's colors", func(t *testing.T) {
		// given
		sb := newCell()
		cellBlock := sb.Doc.Pick("2-2").Model()
		cellBlock.GetText().Text = "old"
		cellBlock.GetText().Color = "blue"
		cellBlock.GetText().Marks = &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{bold(0, 3)}}
		cellBlock.BackgroundColor = "grey"
		red := givenTextBlockWithMarks("id1", "new", nil)
		red.GetText().Color = "red"
		want := &model.BlockContentText{
			Text:  "new",
			Color: "blue",
			Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{textColor(0, 3, "red")}},
		}

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 3),
			AnySlot:           []*model.Block{red},
		}, "")

		// then
		require.NoError(t, err)
		got := sb.Doc.Pick("2-2").Model()
		assert.Equal(t, want, got.GetText())
		assert.Equal(t, "grey", got.BackgroundColor)
	})

	t.Run("an HTML paste keeps its marks", func(t *testing.T) {
		// given
		sb := newCell()
		want := &model.BlockContentText{
			Text:  "x y",
			Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{bold(0, 1)}},
		}

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			HtmlSlot:          "<p><strong>x</strong> y</p>",
			TextSlot:          "x y",
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, sb.Doc.Pick("2-2").Model().GetText())
	})

	t.Run("a Code block whose id looks like a cell still pastes as code", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text("", blockbuilder.ID("code-1"), blockbuilder.TextStyle(model.BlockContentText_Code)),
			)))
		pasted := givenTextBlockWithMarks("id1", "x := 1", []*model.BlockContentTextMark{bold(0, 1)})
		pasted.GetText().Color = "red"

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "code-1",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{pasted},
		}, "")

		// then
		require.NoError(t, err)
		code := sb.Doc.Pick("code-1").Model().GetText()
		assert.Equal(t, "x := 1", code.Text)
		assert.Empty(t, code.GetMarks().GetMarks(), "code takes plain text, whatever its id looks like")
	})

	t.Run("a highlighted block does not paint the cell", func(t *testing.T) {
		// given
		sb := newCell()
		highlighted := givenTextBlockWithMarks("id1", "background color", nil)
		highlighted.BackgroundColor = "yellow"

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{highlighted},
		}, "")

		// then
		require.NoError(t, err)
		cell := sb.Doc.Pick("2-2").Model()
		assert.Equal(t, "background color", cell.GetText().Text)
		assert.Empty(t, cell.BackgroundColor,
			"a cell's fill belongs to the cell, not to the block that was copied")
	})

	t.Run("pasting into a header cell keeps its fill", func(t *testing.T) {
		// given
		sb := newCell()
		sb.Doc.Pick("2-2").Model().BackgroundColor = "grey"
		highlighted := givenTextBlockWithMarks("id1", "background color", nil)
		highlighted.BackgroundColor = "yellow"

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{highlighted},
		}, "")

		// then
		require.NoError(t, err)
		cell := sb.Doc.Pick("2-2").Model()
		assert.Equal(t, "background color", cell.GetText().Text)
		assert.Equal(t, "grey", cell.BackgroundColor,
			"the header fill must survive a paste that carries a different one")
	})

	t.Run("a text-slot paste keeps the cell's fill too", func(t *testing.T) {
		// given
		sb := newCell()
		sb.Doc.Pick("2-2").Model().BackgroundColor = "grey"
		heading := givenTextBlockWithMarks("id1", "a heading", nil)
		heading.GetText().Style = model.BlockContentText_Header2

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{heading},
			TextSlot:          "## a heading",
		}, "")

		// then
		require.NoError(t, err)
		cell := sb.Doc.Pick("2-2").Model()
		assert.Equal(t, "## a heading", cell.GetText().Text)
		assert.Equal(t, "grey", cell.BackgroundColor,
			"a paste that arrives as plain text must not blank the cell's fill either")
	})

	t.Run("text-slot-only paste stays verbatim", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			text string
		}{
			{name: "expression", text: "2*3*4"},
			{name: "blank line", text: "a\n\nb"},
			{name: "edge spaces", text: "  42  "},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				sb := newCell()

				// when
				cb := newFixture(t, sb)
				_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
					FocusedBlockId:    "2-2",
					SelectedTextRange: rng(0, 0),
					TextSlot:          tc.text,
				}, "")

				// then
				require.NoError(t, err)
				cell := sb.Doc.Pick("2-2").Model().GetText()
				assert.Equal(t, tc.text, cell.Text,
					"plain text must reach the cell unparsed: markdown would eat the asterisks, the blank line or the edge spaces")
				assert.Empty(t, cell.GetMarks().GetMarks(), "plain text must not gain marks")
			})
		}
	})

	t.Run("mixed content pastes from the text slot", func(t *testing.T) {
		// given
		sb := newCell()
		code := givenTextBlockWithMarks("id1", "print('hello')", nil)
		code.GetText().Style = model.BlockContentText_Code
		// what renderText produces for a multi-block copy: markdown with code fences and
		// the indentation of nested blocks
		const textSlot = "```\nprint('hello')\n```\ntoggle 1\n  hi\none two three"

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot: []*model.Block{
				code,
				givenTextBlockWithMarks("id2", "toggle 1", nil),
				givenTextBlockWithMarks("id3", "hi", nil),
				givenTextBlockWithMarks("id4", "one two three", nil),
			},
			TextSlot: textSlot,
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, textSlot, sb.Doc.Pick("2-2").Model().GetText().Text,
			"mixed content must keep the text slot's structure instead of being joined as raw text")
	})

	t.Run("a single styled block keeps the text slot's markdown", func(t *testing.T) {
		// given
		sb := newCell()
		heading := givenTextBlockWithMarks("id1", "a heading", []*model.BlockContentTextMark{bold(0, 9)})
		heading.GetText().Style = model.BlockContentText_Header2

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{heading},
			TextSlot:          "## a heading",
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "## a heading", sb.Doc.Pick("2-2").Model().GetText().Text,
			"only paragraph text flattens losslessly; a heading keeps the text slot's markdown")
	})

	t.Run("nested blocks paste from the text slot", func(t *testing.T) {
		// given
		sb := newCell()
		parent := givenTextBlockWithMarks("id1", "para 1", nil)
		child := givenTextBlockWithMarks("id2", "hi", nil)
		parent.ChildrenIds = []string{"id2"}

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "2-2",
			SelectedTextRange: rng(0, 0),
			AnySlot:           []*model.Block{parent, child},
			TextSlot:          "para 1\n  hi",
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "para 1\n  hi", sb.Doc.Pick("2-2").Model().GetText().Text,
			"a paragraph with children is not lossless to flatten: a raw line join would drop the indentation")
	})

}

func TestPasteIntoEmptyStyledBlock(t *testing.T) {
	for _, tc := range []struct {
		name        string
		style       model.BlockContentTextStyle
		pasteBlocks []*model.Block
	}{
		{
			name:  "multi-block header paste into empty bullet",
			style: model.BlockContentText_Marked,
			pasteBlocks: []*model.Block{
				withBold(blockbuilder.Text("Header Text", blockbuilder.ID("p1"), blockbuilder.TextStyle(model.BlockContentText_Header1)).Block(), 0, 6),
				blockbuilder.Text("Paragraph Text", blockbuilder.ID("p2"), blockbuilder.TextStyle(model.BlockContentText_Paragraph)).Block(),
			},
		},
		{
			name:  "multi-block header paste into empty toggle",
			style: model.BlockContentText_Toggle,
			pasteBlocks: []*model.Block{
				withBold(blockbuilder.Text("Header Text", blockbuilder.ID("p1"), blockbuilder.TextStyle(model.BlockContentText_Header1)).Block(), 0, 6),
				blockbuilder.Text("Paragraph Text", blockbuilder.ID("p2"), blockbuilder.TextStyle(model.BlockContentText_Paragraph)).Block(),
			},
		},
		{
			name:  "multi-block header paste into empty callout",
			style: model.BlockContentText_Callout,
			pasteBlocks: []*model.Block{
				withBold(blockbuilder.Text("Header Text", blockbuilder.ID("p1"), blockbuilder.TextStyle(model.BlockContentText_Header1)).Block(), 0, 6),
				blockbuilder.Text("Paragraph Text", blockbuilder.ID("p2"), blockbuilder.TextStyle(model.BlockContentText_Paragraph)).Block(),
			},
		},
		{
			name:  "single header paste into empty bullet",
			style: model.BlockContentText_Marked,
			pasteBlocks: []*model.Block{
				withBold(blockbuilder.Text("Header Text", blockbuilder.ID("p1"), blockbuilder.TextStyle(model.BlockContentText_Header1)).Block(), 0, 6),
			},
		},
		{
			name:  "multi-block paragraph paste into empty checkbox",
			style: model.BlockContentText_Checkbox,
			pasteBlocks: []*model.Block{
				withBold(blockbuilder.Text("First Line", blockbuilder.ID("p1"), blockbuilder.TextStyle(model.BlockContentText_Paragraph)).Block(), 0, 5),
				blockbuilder.Text("Second Line", blockbuilder.ID("p2"), blockbuilder.TextStyle(model.BlockContentText_Paragraph)).Block(),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := smarttest.New("test")
			sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
				blockbuilder.ID("root"),
				blockbuilder.Children(
					blockbuilder.Text(
						"",
						blockbuilder.ID("1"),
						blockbuilder.TextStyle(tc.style),
					),
				)))

			// when
			cb := newFixture(t, sb)
			blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "1",
				SelectedTextRange: &model.Range{From: 0, To: 0},
				AnySlot:           tc.pasteBlocks,
			}, "")

			// then
			require.NoError(t, err)
			// Resolve the replacement through the live tree. forkFilledEmptyBlock
			// unlinks the focused block and re-creates it under a fresh id, so
			// Pick("1") still returns the unlinked original — asserting on that
			// passes even when the block actually in the document lost its style.
			st := sb.NewState()
			childIds := st.Pick("root").Model().ChildrenIds
			assert.NotContains(t, childIds, "1", "the original block id must be unlinked after the fork")
			// one live block per pasted block, single- and multi-block alike, so a paste
			// that duplicates the first line instead of reusing the target is caught
			require.Len(t, childIds, len(tc.pasteBlocks), "one live block per pasted block")
			// the caller must be handed the live replacement, never the unlinked target
			assert.Equal(t, childIds, blockIds, "returned ids must be the live blocks, in document order")

			targetBlock := st.Pick(childIds[0])
			require.NotNil(t, targetBlock, "replacement block should be in the document")
			assert.Equal(t, tc.style, targetBlock.Model().GetText().Style, "target block style should be preserved")

			// The empty focused block is reused for the first paste line (both for
			// single- and multi-block paste) instead of being left as a stray empty
			// paragraph above the pasted content; remaining paste blocks are inserted
			// below. The block keeps its own style.
			assert.Equal(t, tc.pasteBlocks[0].GetText().Text, targetBlock.Model().GetText().Text, "first paste text should be merged into target")
			assert.Equal(t, tc.pasteBlocks[0].GetText().Marks.GetMarks(), targetBlock.Model().GetText().Marks.GetMarks(),
				"the first pasted line's marks must be carried into the reused block")
			if len(tc.pasteBlocks) > 1 {
				lastPasteBlock := st.Pick(childIds[len(childIds)-1])
				require.NotNil(t, lastPasteBlock, "last paste block should be in the document")
				assert.Equal(t, tc.pasteBlocks[len(tc.pasteBlocks)-1].GetText().Text, lastPasteBlock.Model().GetText().Text, "remaining paste block text should be preserved")
			}
		})
	}
}

// A plain empty paragraph carries no style intent of its own, so a multi-block paste
// must drop it and let the first pasted block land untouched. Contrast with
// TestPasteIntoEmptyStyledBlock, where the target's own style is what has to survive.
func TestPasteMultiBlockIntoEmptyParagraph(t *testing.T) {
	type want struct {
		style   model.BlockContentTextStyle
		text    string
		checked bool
		color   string
		bgColor string
		icon    string
		lang    string
		// text of each child, so a corrupted child is caught rather than just a missing one
		children []string
		// text of each grandchild: one level of nesting cannot show that deeper levels survive
		grandchildren []string
		// the marks carried onto the first pasted block, compared in full: a count alone
		// passes when the type or range is corrupted
		marks []*model.BlockContentTextMark
	}
	for _, tc := range []struct {
		name        string
		pasteBlocks []*model.Block
		want        want
	}{
		{
			name: "header style is adopted",
			pasteBlocks: []*model.Block{
				withBold(textBlock("p1", "Title", model.BlockContentText_Header2), 0, 5),
				textBlock("p2", "body", model.BlockContentText_Paragraph),
			},
			want: want{style: model.BlockContentText_Header2, text: "Title", marks: []*model.BlockContentTextMark{
				{Range: &model.Range{From: 0, To: 5}, Type: model.BlockContentTextMark_Bold},
				{Range: &model.Range{From: 0, To: 5}, Type: model.BlockContentTextMark_Link,
					Param: "https://example.com/kept"},
			}},
		},
		{
			name: "checked checkbox stays checked",
			pasteBlocks: []*model.Block{
				func() *model.Block {
					b := textBlock("p1", "done", model.BlockContentText_Checkbox)
					b.GetText().Checked = true
					return b
				}(),
				textBlock("p2", "todo", model.BlockContentText_Checkbox),
			},
			want: want{style: model.BlockContentText_Checkbox, text: "done", checked: true},
		},
		{
			name: "title style is demoted, never adopted",
			pasteBlocks: []*model.Block{
				textBlock("p1", "I am a title", model.BlockContentText_Title),
				textBlock("p2", "body", model.BlockContentText_Paragraph),
			},
			want: want{style: model.BlockContentText_Header1, text: "I am a title"},
		},
		{
			name: "description style is demoted, never adopted",
			pasteBlocks: []*model.Block{
				textBlock("p1", "I am a description", model.BlockContentText_Description),
				textBlock("p2", "body", model.BlockContentText_Paragraph),
			},
			want: want{style: model.BlockContentText_Paragraph, text: "I am a description"},
		},
		{
			name: "code block keeps its language",
			pasteBlocks: []*model.Block{
				func() *model.Block {
					b := textBlock("p1", "fmt.Println(1)", model.BlockContentText_Code)
					b.Fields = &types.Struct{Fields: map[string]*types.Value{
						"lang": pbtypes.String("go"),
					}}
					return b
				}(),
				textBlock("p2", "after", model.BlockContentText_Paragraph),
			},
			want: want{style: model.BlockContentText_Code, text: "fmt.Println(1)", lang: "go"},
		},
		{
			name: "callout keeps its icon and colors",
			pasteBlocks: []*model.Block{
				func() *model.Block {
					b := textBlock("p1", "note", model.BlockContentText_Callout)
					b.GetText().IconEmoji = "💡"
					b.GetText().Color = "red"
					b.BackgroundColor = "blue"
					return b
				}(),
				textBlock("p2", "body", model.BlockContentText_Paragraph),
			},
			want: want{
				style: model.BlockContentText_Callout, text: "note",
				color: "red", bgColor: "blue", icon: "💡",
			},
		},
		{
			name: "toggle keeps its children and grandchildren",
			pasteBlocks: []*model.Block{
				func() *model.Block {
					b := textBlock("p1", "toggle head", model.BlockContentText_Toggle)
					b.ChildrenIds = []string{"c1"}
					return b
				}(),
				func() *model.Block {
					b := textBlock("c1", "nested child", model.BlockContentText_Paragraph)
					b.ChildrenIds = []string{"g1"}
					return b
				}(),
				textBlock("g1", "nested grandchild", model.BlockContentText_Paragraph),
				textBlock("p2", "body", model.BlockContentText_Paragraph),
			},
			want: want{
				style: model.BlockContentText_Toggle, text: "toggle head",
				children:      []string{"nested child"},
				grandchildren: []string{"nested grandchild"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := smarttest.New("test")
			sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
				blockbuilder.ID("root"),
				blockbuilder.Children(
					blockbuilder.Text("", blockbuilder.ID("1"),
						blockbuilder.TextStyle(model.BlockContentText_Paragraph)),
				)))
			cb := newFixture(t, sb)

			// when
			blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "1",
				SelectedTextRange: &model.Range{From: 0, To: 0},
				AnySlot:           tc.pasteBlocks,
			}, "")

			// then
			require.NoError(t, err)
			childIds := sb.NewState().Pick("root").Model().ChildrenIds
			require.Len(t, childIds, 2, "the empty paragraph must be dropped, not left above the paste")
			// the caller is told about every block that landed, nested ones included, in
			// document order — a count alone passes when an id is duplicated or misordered
			st0 := sb.NewState()
			var walk func(ids []string) []string
			walk = func(ids []string) []string {
				var out []string
				for _, id := range ids {
					out = append(out, id)
					if b := st0.Pick(id); b != nil {
						out = append(out, walk(b.Model().ChildrenIds)...)
					}
				}
				return out
			}
			assert.Equal(t, walk(childIds), blockIds,
				"returned ids must be the live pasted tree in traversal order")

			st := sb.NewState()
			first := st.Pick(childIds[0])
			require.NotNil(t, first)
			var childTexts, grandchildTexts []string
			for _, id := range first.Model().ChildrenIds {
				child := st.Pick(id)
				require.NotNil(t, child, "pasted child %s must be in the document", id)
				childTexts = append(childTexts, child.Model().GetText().Text)
				for _, gid := range child.Model().ChildrenIds {
					g := st.Pick(gid)
					require.NotNil(t, g, "pasted grandchild %s must be in the document", gid)
					grandchildTexts = append(grandchildTexts, g.Model().GetText().Text)
				}
			}
			got := want{
				style:         first.Model().GetText().Style,
				text:          first.Model().GetText().Text,
				checked:       first.Model().GetText().Checked,
				color:         first.Model().GetText().Color,
				bgColor:       first.Model().BackgroundColor,
				icon:          first.Model().GetText().IconEmoji,
				lang:          pbtypes.GetString(first.Model().Fields, "lang"),
				children:      childTexts,
				grandchildren: grandchildTexts,
				marks:         first.Model().GetText().Marks.GetMarks(),
			}
			assert.Equal(t, tc.want, got)

			// the trailing pasted block must survive too
			last := st.Pick(childIds[len(childIds)-1])
			require.NotNil(t, last)
			assert.Equal(t, tc.pasteBlocks[len(tc.pasteBlocks)-1].GetText().Text, last.Model().GetText().Text,
				"last pasted block text must be preserved")
		})
	}
}

// A paragraph is only disposable when it holds nothing the user put there. Every case here
// has empty text but carries one setting that develop preserves by reusing the block, so
// dropping the block would silently destroy it. Style residue (a code block's language, a
// callout icon, a checkbox's checked state) survives a style change back to Paragraph and
// reappears when the style changes back, so it is not dead data.
func TestPasteIntoConfiguredEmptyParagraph(t *testing.T) {
	type want struct {
		align   model.BlockAlign
		vAlign  model.BlockVerticalAlign
		color   string
		bgColor string
		icon    string
		iconImg string
		lang    string
		checked bool
	}
	for _, tc := range []struct {
		name  string
		apply func(b *model.Block)
		want  want
	}{
		{"center aligned", func(b *model.Block) { b.Align = model.Block_AlignCenter },
			want{align: model.Block_AlignCenter}},
		{"vertical align", func(b *model.Block) { b.VerticalAlign = model.Block_VerticalAlignBottom },
			want{vAlign: model.Block_VerticalAlignBottom}},
		{"text color", func(b *model.Block) { b.GetText().Color = "red" },
			want{color: "red"}},
		{"background color", func(b *model.Block) { b.BackgroundColor = "blue" },
			want{bgColor: "blue"}},
		{"callout icon residue", func(b *model.Block) { b.GetText().IconEmoji = "\U0001f525" },
			want{icon: "\U0001f525"}},
		{"icon image residue", func(b *model.Block) { b.GetText().IconImage = "imagehash" },
			want{iconImg: "imagehash"}},
		{"code language residue", func(b *model.Block) {
			b.Fields = &types.Struct{Fields: map[string]*types.Value{"lang": pbtypes.String("go")}}
		}, want{lang: "go"}},
		{"checked residue", func(b *model.Block) { b.GetText().Checked = true },
			want{checked: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			target := textBlock("target", "", model.BlockContentText_Paragraph)
			tc.apply(target)
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
			sb.AddBlock(simple.New(target))
			cb := newFixture(t, sb)

			// when
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "target",
				SelectedTextRange: &model.Range{From: 0, To: 0},
				AnySlot: []*model.Block{
					textBlock("p1", "first", model.BlockContentText_Paragraph),
					textBlock("p2", "second", model.BlockContentText_Paragraph),
				},
			}, "")

			// then
			require.NoError(t, err)
			st := sb.NewState()
			childIds := st.Pick("test").Model().ChildrenIds
			require.Len(t, childIds, 2)
			first := st.Pick(childIds[0])
			require.NotNil(t, first)
			got := want{
				align:   first.Model().Align,
				vAlign:  first.Model().VerticalAlign,
				color:   first.Model().GetText().Color,
				bgColor: first.Model().BackgroundColor,
				icon:    first.Model().GetText().IconEmoji,
				iconImg: first.Model().GetText().IconImage,
				lang:    pbtypes.GetString(first.Model().Fields, "lang"),
				checked: first.Model().GetText().Checked,
			}
			assert.Equal(t, tc.want, got, "the setting must survive the paste")
			assert.Equal(t, "first", first.Model().GetText().Text, "first pasted line still lands here")
			second := st.Pick(childIds[1])
			require.NotNil(t, second)
			assert.Equal(t, "second", second.Model().GetText().Text, "trailing pasted line must be intact")
		})
	}
}

// Dropping the focused block instead of writing to it must not slip past a restriction that a
// write would have failed, and must not silently discard the restriction itself. Each flag is
// exercised on its own: a fixture that sets several at once passes even if the predicate only
// looks at one of them.
func TestPasteIntoRestrictedEmptyParagraph(t *testing.T) {
	for _, tc := range []struct {
		name       string
		r          *model.BlockRestrictions
		wantReject bool // Edit forbids the write the reuse path performs
	}{
		{"read", &model.BlockRestrictions{Read: true}, false},
		{"edit", &model.BlockRestrictions{Edit: true}, true},
		{"remove", &model.BlockRestrictions{Remove: true}, false},
		{"drag", &model.BlockRestrictions{Drag: true}, false},
		{"dropOn", &model.BlockRestrictions{DropOn: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			target := textBlock("target", "", model.BlockContentText_Paragraph)
			target.Restrictions = tc.r
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
			sb.AddBlock(simple.New(target))
			cb := newFixture(t, sb)

			// when
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "target",
				SelectedTextRange: &model.Range{From: 0, To: 0},
				AnySlot: []*model.Block{
					textBlock("p1", "first", model.BlockContentText_Paragraph),
					textBlock("p2", "second", model.BlockContentText_Paragraph),
				},
			}, "")

			// then: Edit forbids writing to the block, so the paste must be rejected and the
			// document left alone. Every other flag permits the paste, and the block must be
			// reused rather than dropped, so the restriction survives with it. Accepting
			// "any error" here would hide a regression that rejects permitted pastes.
			st := sb.NewState()
			if tc.wantReject {
				require.Error(t, err, "a write-forbidding restriction must reject the paste")
				assert.Equal(t, []string{"target"}, st.Pick("test").Model().ChildrenIds,
					"a rejected paste must leave the document untouched")
				assert.Equal(t, "", st.Pick("target").Model().GetText().Text,
					"a rejected paste must not write into the block")
				return
			}
			require.NoError(t, err, "this restriction does not forbid the paste")
			childIds := st.Pick("test").Model().ChildrenIds
			require.Len(t, childIds, 2, "both pasted lines must land")
			first := st.Pick(childIds[0])
			require.NotNil(t, first)
			assert.Equal(t, "first", first.Model().GetText().Text)
			assert.Equal(t, tc.r, first.Model().Restrictions,
				"the restriction must survive the paste")
		})
	}
}

// An empty paragraph is only dropped when it holds nothing worth keeping. Empty text does
// not imply an empty subtree: unlinking a block orphans its children, and the state apply
// then deletes them, so a paragraph with children is reused the way it always was.
func TestPasteIntoEmptyParagraphWithChildren(t *testing.T) {
	// given
	sb := smarttest.New("test")
	sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
	sb.AddBlock(simple.New(&model.Block{
		Id:          "target",
		ChildrenIds: []string{"child"},
		Content: &model.BlockContentOfText{Text: &model.BlockContentText{
			Text: "", Style: model.BlockContentText_Paragraph}},
	}))
	sb.AddBlock(simple.New(&model.Block{
		Id:          "child",
		ChildrenIds: []string{"grandchild"},
		Content:     &model.BlockContentOfText{Text: &model.BlockContentText{Text: "existing child"}},
	}))
	sb.AddBlock(simple.New(&model.Block{
		Id:      "grandchild",
		Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "existing grandchild"}},
	}))
	cb := newFixture(t, sb)

	// when
	_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "target",
		SelectedTextRange: &model.Range{From: 0, To: 0},
		AnySlot: []*model.Block{
			textBlock("p1", "one", model.BlockContentText_Paragraph),
			textBlock("p2", "two", model.BlockContentText_Paragraph),
		},
	}, "")

	// then: the paste itself must be correct, with no stray empty block left behind
	require.NoError(t, err)
	st := sb.NewState()
	childIds := st.Pick("test").Model().ChildrenIds
	require.Len(t, childIds, 2, "exactly the two pasted lines, no stray empty paragraph")

	first, second := st.Pick(childIds[0]), st.Pick(childIds[1])
	require.NotNil(t, first)
	require.NotNil(t, second)
	assert.Equal(t, "one", first.Model().GetText().Text)
	assert.Equal(t, "two", second.Model().GetText().Text)

	// and the existing subtree must still hang off the reused block, with its content intact
	require.Equal(t, []string{"child"}, first.Model().ChildrenIds, "existing child stays under the reused block")
	child := st.Pick("child")
	require.NotNil(t, child, "existing child must survive the paste")
	assert.Equal(t, "existing child", child.Model().GetText().Text)
	require.Equal(t, []string{"grandchild"}, child.Model().ChildrenIds)
	grandchild := st.Pick("grandchild")
	require.NotNil(t, grandchild, "existing grandchild must survive the paste")
	assert.Equal(t, "existing grandchild", grandchild.Model().GetText().Text)
}

// A single-block markdown body goes through intoBlock/RangeTextPaste rather than singleRange,
// so it needs its own guard: a checked task pasted there must stay checked. The API creates an
// empty paragraph and pastes into it, so `{"markdown": "- [x] Done"}` hits exactly this path.
func TestPasteSingleBlockIntoEmptyParagraphKeepsChecked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		markdown  string
		want      []bool   // checked state per resulting block
		wantTexts []string // and its label, so a truncated or blanked task is caught
	}{
		{"single checked task", "- [x] Done\n", []bool{true}, []string{"Done"}},
		{"single unchecked task", "- [ ] Todo\n", []bool{false}, []string{"Todo"}},
		{"checked then unchecked", "- [x] Done\n- [ ] Todo\n", []bool{true, false}, []string{"Done", "Todo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"b"}}))
			sb.AddBlock(simple.New(textBlock("b", "", model.BlockContentText_Paragraph)))
			cb := newFixture(t, sb)

			// when
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId: "b",
				TextSlot:       tc.markdown,
			}, "")

			// then
			require.NoError(t, err)
			st := sb.NewState()
			childIds := st.Pick("test").Model().ChildrenIds
			require.Len(t, childIds, len(tc.want))
			got := make([]bool, 0, len(childIds))
			for _, id := range childIds {
				b := st.Pick(id)
				require.NotNil(t, b)
				assert.Equal(t, model.BlockContentText_Checkbox, b.Model().GetText().Style)
				assert.Equal(t, tc.wantTexts[len(got)], b.Model().GetText().Text,
					"the task label must survive the paste")
				got = append(got, b.Model().GetText().Checked)
			}
			assert.Equal(t, tc.want, got, "checked state must survive the paste")
		})
	}
}

// Replacing the label of a completed task must not reopen it. GO-250 makes a plain pasted
// paragraph inherit the focused block's style, so an HTML paste into a checkbox arrives as a
// checkbox — and RangeTextPaste adopts the pasted block's checked state along with its style.
// The synthesized block therefore has to borrow the target's checked state too, or the adoption
// silently clears it. A real checkbox carrying its own state is a different case and is adopted.
func TestPasteOverCheckedCheckbox(t *testing.T) {
	for _, tc := range []struct {
		name        string
		req         func(r *pb.RpcBlockPasteRequest)
		wantStyle   model.BlockContentTextStyle
		wantChecked bool
	}{
		{
			name:        "plain html keeps the task completed",
			req:         func(r *pb.RpcBlockPasteRequest) { r.HtmlSlot = "<p>New</p>" },
			wantStyle:   model.BlockContentText_Checkbox,
			wantChecked: true,
		},
		{
			// replacing the label never moves the state, whatever was pasted over it
			name: "an unchecked checkbox pasted over it leaves it completed",
			req: func(r *pb.RpcBlockPasteRequest) {
				r.AnySlot = []*model.Block{textBlock("p1", "New", model.BlockContentText_Checkbox)}
			},
			wantStyle:   model.BlockContentText_Checkbox,
			wantChecked: true,
		},
		{
			// checked is meaningful only for a checkbox, so adopting some other style
			// leaves it untouched: the block keeps its state while it is a paragraph and
			// gets it back if it is turned into a checkbox again.
			name:        "plain text turns it into a paragraph without touching the state",
			req:         func(r *pb.RpcBlockPasteRequest) { r.TextSlot = "New" },
			wantStyle:   model.BlockContentText_Paragraph,
			wantChecked: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			done := textBlock("t", "Done", model.BlockContentText_Checkbox)
			done.GetText().Checked = true
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"t"}}))
			sb.AddBlock(simple.New(done))
			cb := newFixture(t, sb)

			req := &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "t",
				SelectedTextRange: &model.Range{From: 0, To: 4}, // replaces the whole label
			}
			tc.req(req)

			// when
			_, _, _, _, err := cb.Paste(nil, req, "")

			// then
			require.NoError(t, err)
			st := sb.NewState()
			childIds := st.Pick("test").Model().ChildrenIds
			require.Len(t, childIds, 1)
			got := st.Pick(childIds[0])
			require.NotNil(t, got)
			assert.Equal(t, "New", got.Model().GetText().Text)
			assert.Equal(t, tc.wantStyle, got.Model().GetText().Style)
			assert.Equal(t, tc.wantChecked, got.Model().GetText().Checked, "checked state")
		})
	}
}

// A paragraph carrying checked residue — a checked checkbox someone turned into a paragraph —
// must survive a paste with its state intact, and single-block and multi-block paste must agree.
// They are fixed by different mechanisms in different packages, so nothing else pins that.
func TestPasteKeepsCheckedResidue(t *testing.T) {
	for _, tc := range []struct{ name, markdown string }{
		{"single block", "New text"},
		{"multi block", "New text\n\nAfter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			residue := textBlock("t", "", model.BlockContentText_Paragraph)
			residue.GetText().Checked = true
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"t"}}))
			sb.AddBlock(simple.New(residue))
			cb := newFixture(t, sb)

			// when
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId: "t", TextSlot: tc.markdown,
			}, "")

			// then
			require.NoError(t, err)
			st := sb.NewState()
			first := st.Pick(st.Pick("test").Model().ChildrenIds[0])
			require.NotNil(t, first)
			assert.Equal(t, "New text", first.Model().GetText().Text)
			assert.True(t, first.Model().GetText().Checked, "checked residue must survive the paste")
		})
	}
}

// Lines pasted under a completed task become new tasks, and new tasks are not born complete.
// GO-250 gives them the focused block's style; the state that goes with it is not theirs.
func TestPasteHtmlUnderCheckedCheckbox(t *testing.T) {
	// given
	done := textBlock("t", "Done", model.BlockContentText_Checkbox)
	done.GetText().Checked = true
	sb := smarttest.New("test")
	sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"t"}}))
	sb.AddBlock(simple.New(done))
	cb := newFixture(t, sb)

	// when: caret at the end of the label, nothing replaced
	_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "t",
		SelectedTextRange: &model.Range{From: 4, To: 4},
		HtmlSlot:          "<p>new task one</p><p>new task two</p>",
	}, "")

	// then
	require.NoError(t, err)
	st := sb.NewState()
	childIds := st.Pick("test").Model().ChildrenIds
	require.Len(t, childIds, 3)

	first := st.Pick(childIds[0])
	require.NotNil(t, first)
	assert.True(t, first.Model().GetText().Checked, "the original task stays completed")

	for i, id := range childIds[1:] {
		b := st.Pick(id)
		require.NotNil(t, b)
		assert.Equal(t, model.BlockContentText_Checkbox, b.Model().GetText().Style,
			"GO-250: pasted lines inherit the focused block's style")
		assert.Equal(t, []string{"new task one", "new task two"}[i], b.Model().GetText().Text,
			"the pasted label must survive, in order")
		assert.False(t, b.Model().GetText().Checked,
			"a new task must not be born completed: %q", b.Model().GetText().Text)
	}
}

// withBold attaches a bold mark, so a test that would otherwise ignore marks notices when
// they are dropped on the way into the reused block.
func withBold(b *model.Block, from, to int32) *model.Block {
	b.GetText().Marks = &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
		{Range: &model.Range{From: from, To: to}, Type: model.BlockContentTextMark_Bold},
		// a link keeps its destination in Param: a bold-only fixture cannot show that a
		// mark's payload survives, only that a mark of some kind does
		{Range: &model.Range{From: from, To: to}, Type: model.BlockContentTextMark_Link,
			Param: "https://example.com/kept"},
	}}
	return b
}

// textBlock builds a styled text block for the paste slot.
func textBlock(id, txt string, style model.BlockContentTextStyle) *model.Block {
	return &model.Block{
		Id: id,
		Content: &model.BlockContentOfText{Text: &model.BlockContentText{
			Text:  txt,
			Style: style,
			Marks: &model.BlockContentTextMarks{},
		}},
	}
}

func Test_PasteText(t *testing.T) {

	t.Run("paste", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()
		b1 := simple.New(&model.Block{
			Id: "1",
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Text: "some text 1",
				},
			},
		})
		s.Add(b1)
		s.InsertTo("", model.Block_Inner, b1.Model().Id)
		b2 := simple.New(&model.Block{
			Id: "2",
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Text: "some text 2",
				},
			},
		})
		s.Add(b2)
		s.InsertTo("", model.Block_Inner, b2.Model().Id)
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			SelectedBlockIds: []string{"1", "2"},
			TextSlot:         "One string",
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "One string", sb.NewState().Snippet())
	})

	t.Run("paste - when asterisks", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()
		b1 := simple.New(&model.Block{
			Id: "1",
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Text: "some text 1",
				},
			},
		})
		s.Add(b1)
		s.InsertTo("", model.Block_Inner, b1.Model().Id)
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			SelectedBlockIds: []string{"1"},
			TextSlot:         "a * b * c",
			HtmlSlot:         "<meta charset='utf-8'><p data-pm-slice=\"1 1 []\">a *<em> b</em> * c</p>",
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "a * b * c", sb.NewState().Snippet())
	})
}

func TestPasteKeepsZeroWidthNonJoiner(t *testing.T) {
	// the Persian word "mi-ravam" ("I go") is misspelled without its zero width non-joiner
	const word = "می\u200cروم"

	t.Run("html slot", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "abcde"}, emptyMarks))

		// when
		pasteHtml(t, sb, "2", model.Range{From: 2, To: 4}, []string{}, "<p>"+word+"</p>")

		// then
		checkBlockText(t, sb, []string{"11111", "ab" + word + "e"})
	})

	t.Run("text slot only", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "abcde"}, emptyMarks))

		// when
		pasteText(t, sb, "2", model.Range{From: 2, To: 4}, []string{}, word)

		// then
		checkBlockText(t, sb, []string{"11111", "ab" + word + "e"})
	})

	t.Run("text slot with two paragraphs", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{"11111", "abcde"}, emptyMarks))

		// when
		pasteText(t, sb, "2", model.Range{From: 2, To: 4}, []string{}, "من "+word+"\n\n"+word)

		// then
		checkBlockText(t, sb, []string{"11111", "ab", "من " + word, word, "e"})
	})
}

func TestPasteKeepsMongolianSeparators(t *testing.T) {
	for _, tc := range []struct {
		name string
		word string
	}{
		{
			// U+180E selects the final form of the vowel after it
			name: "vowel separator",
			word: "ᠬᠠᠷ\u180eᠠ",
		},
		{
			// U+202F joins the stem to its suffix and affects shaping
			name: "vowel separator and narrow no-break space before a suffix",
			word: "ᠰᠠᠷ\u180eᠠ\u202fᠶᠢᠨ",
		},
	} {
		t.Run(tc.name+", html slot", func(t *testing.T) {
			// given
			sb := createPage(t, createBlocks([]string{}, []string{"11111", "abcde"}, emptyMarks))

			// when
			pasteHtml(t, sb, "2", model.Range{From: 2, To: 4}, []string{}, "<p>"+tc.word+"</p>")

			// then
			checkBlockText(t, sb, []string{"11111", "ab" + tc.word + "e"})
		})

		t.Run(tc.name+", text slot only", func(t *testing.T) {
			// given
			sb := createPage(t, createBlocks([]string{}, []string{"11111", "abcde"}, emptyMarks))

			// when
			pasteText(t, sb, "2", model.Range{From: 2, To: 4}, []string{}, tc.word)

			// then
			checkBlockText(t, sb, []string{"11111", "ab" + tc.word + "e"})
		})
	}
}

// French puts U+202F before ":;?!". It is Unicode whitespace, so the markdown
// delimiters next to it must parse as they did when it became a regular space.
func TestPasteKeepsNarrowNoBreakSpaceAroundMarks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		paste     func(t *testing.T, sb *smarttest.SmartTest)
		wantText  string
		wantMarks []*model.BlockContentTextMark
	}{
		{
			name: "html slot",
			paste: func(t *testing.T, sb *smarttest.SmartTest) {
				pasteHtml(t, sb, "", model.Range{}, []string{}, "<p>Attention\u202f: <b>gras</b>\u202f!</p>")
			},
			wantText:  "Attention\u202f: gras\u202f!",
			wantMarks: []*model.BlockContentTextMark{{Range: &model.Range{From: 12, To: 16}, Type: model.BlockContentTextMark_Bold}},
		},
		{
			name: "text slot only",
			paste: func(t *testing.T, sb *smarttest.SmartTest) {
				pasteText(t, sb, "", model.Range{}, []string{}, "Attention\u202f: **gras**\u202f!")
			},
			wantText:  "Attention\u202f: gras\u202f!",
			wantMarks: []*model.BlockContentTextMark{{Range: &model.Range{From: 12, To: 16}, Type: model.BlockContentTextMark_Bold}},
		},
		// The closing delimiter follows a period, so it only closes because
		// U+202F after it counts as whitespace.
		{
			name: "html slot, bold ending with punctuation",
			paste: func(t *testing.T, sb *smarttest.SmartTest) {
				pasteHtml(t, sb, "", model.Range{}, []string{}, "<p><b>Oui.</b>\u202f!</p>")
			},
			wantText:  "Oui.\u202f!",
			wantMarks: []*model.BlockContentTextMark{{Range: &model.Range{From: 0, To: 4}, Type: model.BlockContentTextMark_Bold}},
		},
		{
			name: "text slot only, bold ending with punctuation",
			paste: func(t *testing.T, sb *smarttest.SmartTest) {
				pasteText(t, sb, "", model.Range{}, []string{}, "**Oui.**\u202f!")
			},
			wantText:  "Oui.\u202f!",
			wantMarks: []*model.BlockContentTextMark{{Range: &model.Range{From: 0, To: 4}, Type: model.BlockContentTextMark_Bold}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))

			// when
			tc.paste(t, sb)

			// then
			ids := sb.Pick("test").Model().ChildrenIds
			require.Len(t, ids, 1)
			got := sb.Pick(ids[0]).Model().GetText()
			assert.Equal(t, tc.wantText, got.Text)
			assert.Equal(t, tc.wantMarks, got.GetMarks().GetMarks())
		})
	}
}

// A line with no visible content must stay a blank line: before U+202F was
// kept, such a line became spaces and ended the table above it.
func TestPasteKeepsBlankLineWithNarrowNoBreakSpace(t *testing.T) {
	t.Run("line of only a narrow no-break space ends a table", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))

		// when
		pasteText(t, sb, "", model.Range{}, []string{}, "| A |\n|---|\n| 1 |\n\u202f\nTotal | 12\u202f345\u202f€")

		// then
		ids := sb.Pick("test").Model().ChildrenIds
		require.Len(t, ids, 2)
		assert.NotNil(t, sb.Pick(ids[0]).Model().GetTable())
		assert.Equal(t, "Total | 12\u202f345\u202f€", sb.Pick(ids[1]).Model().GetText().GetText())
	})

	t.Run("narrow no-break space next to text stays", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))

		// when
		pasteText(t, sb, "", model.Range{}, []string{}, "Prix\u202f: 12\u202f345\u202f€\n\nb")

		// then
		checkBlockText(t, sb, []string{"Prix\u202f: 12\u202f345\u202f€", "b"})
	})
}

func Test_CopyAndCutText(t *testing.T) {

	t.Run("preserve style - when empty text copied", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text(
					"toggle",
					blockbuilder.ID("2"),
					blockbuilder.TextStyle(model.BlockContentText_Toggle),
					blockbuilder.BackgroundColor("grey"),
				),
			)))

		// when
		cb := newFixture(t, sb)
		_, _, anySlotCopy, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks:            []*model.Block{sb.Pick("2").Model()},
			SelectedTextRange: &model.Range{From: 1, To: 1},
		})
		_, _, anySlotCut, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{From: 1, To: 1},
			Blocks:            []*model.Block{sb.Pick("2").Model()},
		})

		// then
		require.NoError(t, err)

		assert.Equal(t, model.BlockContentText_Toggle, anySlotCopy[0].GetText().Style)
		assert.Equal(t, model.BlockContentText_Toggle, anySlotCut[0].GetText().Style)

		assert.Equal(t, "", anySlotCopy[0].GetText().Text)
		assert.Equal(t, "", anySlotCut[0].GetText().Text)

		assert.Equal(t, "grey", anySlotCopy[0].BackgroundColor)
		assert.Equal(t, "grey", anySlotCut[0].BackgroundColor)
	})

	t.Run("do not preserve style - when not empty and not full text copied", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text(
					"toggle",
					blockbuilder.ID("2"),
					blockbuilder.TextStyle(model.BlockContentText_Toggle),
				),
			)))

		// when
		cb := newFixture(t, sb)
		_, _, anySlotCopy, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks:            []*model.Block{sb.Pick("2").Model()},
			SelectedTextRange: &model.Range{From: 1, To: 2},
		})
		_, _, anySlotCut, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{From: 1, To: 2},
			Blocks:            []*model.Block{sb.Pick("2").Model()},
		})

		// then
		require.NoError(t, err)

		assert.Equal(t, model.BlockContentText_Paragraph, anySlotCopy[0].GetText().Style)
		assert.Equal(t, model.BlockContentText_Paragraph, anySlotCut[0].GetText().Style)

		assert.Equal(t, "", anySlotCopy[0].BackgroundColor)
		assert.Equal(t, "", anySlotCut[0].BackgroundColor)
	})

	t.Run("copy/cut preserve style - when full text copied", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
			blockbuilder.ID("root"),
			blockbuilder.Children(
				blockbuilder.Text(
					"toggle",
					blockbuilder.ID("2"),
					blockbuilder.TextStyle(model.BlockContentText_Toggle),
					blockbuilder.BackgroundColor("grey"),
				),
			)))

		// when
		cb := newFixture(t, sb)
		_, _, anySlotCopy, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks:            []*model.Block{sb.Pick("2").Model()},
			SelectedTextRange: &model.Range{From: 0, To: int32(textutil.UTF16RuneCountString(sb.Pick("2").Model().GetText().Text))},
		})
		_, _, anySlotCut, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{From: 0, To: int32(textutil.UTF16RuneCountString(sb.Pick("2").Model().GetText().Text))},
			Blocks:            []*model.Block{sb.Pick("2").Model()},
		})

		// then
		require.NoError(t, err)

		assert.Equal(t, model.BlockContentText_Toggle, anySlotCopy[0].GetText().Style)
		assert.Equal(t, model.BlockContentText_Toggle, anySlotCut[0].GetText().Style)

		assert.Equal(t, "grey", anySlotCopy[0].BackgroundColor)
		assert.Equal(t, "grey", anySlotCut[0].BackgroundColor)
	})

	t.Run("copy/cut - when with children", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()
		block1 := &model.Block{
			Id: "1",
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Text: "some text 1",
				},
			},
		}
		simpleBlock1 := simple.New(block1)
		s.Add(simpleBlock1)
		s.InsertTo("", model.Block_Inner, simpleBlock1.Model().Id)
		block2 := &model.Block{
			Id: "2",
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Text: "some text 2",
				},
			},
		}
		simpleBlock2 := simple.New(block2)
		s.Add(simpleBlock2)
		s.InsertTo("1", model.Block_Inner, simpleBlock2.Model().Id)
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		textSlotCopy, _, _, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks: []*model.Block{block1, block2},
		})
		textSlotCut, _, _, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{},
			Blocks:            []*model.Block{block1, block2},
		})

		// then
		require.NoError(t, err)
		const expected = "some text 1\n\tsome text 2"
		assert.Equal(t, expected, textSlotCopy)
		assert.Equal(t, expected, textSlotCut)
	})

	t.Run("copy/cut - when numbered with children", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()

		block1 := givenRow1Level1NumberedBlock(s)
		block2 := givenRow2Level2NumberedBlockNestedInFirst(s)
		block3 := givenRow3Level1NumberedBlock(s)
		block4 := givenRow4Level1TextBlock(s)
		block5 := givenRow5Level1NumberedBlock(s)
		block6 := givenRow6Level1NumberedBlock(s)
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		textSlotCopy, _, _, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks: []*model.Block{block1, block2, block3, block4, block5, block6},
		})
		textSlotCut, _, _, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{},
			Blocks:            []*model.Block{block1, block2, block3, block4, block5, block6},
		})

		// then
		require.NoError(t, err)
		const expected = "1. A-1\n\t1. B-1\n2. C-1\nD-1\n1. E-1\n2. F-1"
		assert.Equal(t, expected, textSlotCopy)
		assert.Equal(t, expected, textSlotCut)
	})

	t.Run("cut/copy - text range from 0", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()

		bl := givenBlockWithStyle(0, "")
		insertBlock(s, bl, "")
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		textSlotCopy, _, _, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			SelectedTextRange: &model.Range{From: 0, To: 7},
			Blocks:            []*model.Block{bl},
		})
		textSlotCut, _, _, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{From: 0, To: 7},
			Blocks:            []*model.Block{bl},
		})

		// then
		require.NoError(t, err)
		const expected = "some te"
		assert.Equal(t, expected, textSlotCopy)
		assert.Equal(t, expected, textSlotCut)
		assert.Len(t, sb.Blocks(), 2)
	})

	t.Run("cut/copy - text range from 0 to the end of block", func(t *testing.T) {
		// given
		const expected = "some text 1"
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()

		bl := givenBlockWithStyle(0, "")
		insertBlock(s, bl, "")
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		textSlotCopy, _, _, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			SelectedTextRange: &model.Range{From: 0, To: int32(len(expected))},
			Blocks:            []*model.Block{bl},
		})
		textSlotCut, _, _, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{From: 0, To: int32(len(expected))},
			Blocks:            []*model.Block{bl},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, expected, textSlotCopy)
		assert.Equal(t, expected, textSlotCut)
		assert.Len(t, sb.Blocks(), 1)
	})

	t.Run("cut/copy - inner text range", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()

		bl := givenBlockWithStyle(0, "")
		insertBlock(s, bl, "")
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		textSlotCopy, _, _, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			SelectedTextRange: &model.Range{From: 2, To: 8},
			Blocks:            []*model.Block{bl},
		})
		textSlotCut, _, _, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{From: 2, To: 8},
			Blocks:            []*model.Block{bl},
		})

		// then
		require.NoError(t, err)
		const expected = "me tex"
		assert.Equal(t, expected, textSlotCopy)
		assert.Equal(t, expected, textSlotCut)
		assert.Len(t, sb.Blocks(), 2)
	})

	t.Run("cut/copy - text range from 0 to 0", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()

		bl := givenBlockWithStyle(0, "")
		insertBlock(s, bl, "")
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		textSlotCopy, _, anySlotCopy, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			SelectedTextRange: &model.Range{From: 0, To: 0},
			Blocks:            []*model.Block{bl},
		})
		textSlotCut, _, anySlotCut, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			SelectedTextRange: &model.Range{From: 0, To: 0},
			Blocks:            []*model.Block{bl},
		})

		// then
		require.NoError(t, err)
		const expected = "some text 1"
		assert.Equal(t, expected, textSlotCopy)
		assert.Equal(t, expected, textSlotCut)
		assert.Len(t, sb.Blocks(), 1)
		assert.Len(t, anySlotCopy, 1)
		assert.Len(t, anySlotCut, 1)
	})

}

func Test_CopyAndCutMultiBlockRange(t *testing.T) {
	givenSbWithThreeTextBlocks := func(t *testing.T) (*smarttest.SmartTest, []*model.Block) {
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()
		blocks := []*model.Block{
			givenTextBlockWithMarks("1", "first block", nil),
			givenTextBlockWithMarks("2", "middle block", nil),
			givenTextBlockWithMarks("3", "last block", nil),
		}
		for _, b := range blocks {
			insertBlock(s, b, "")
		}
		require.NoError(t, sb.Apply(s))
		return sb, blocks
	}

	t.Run("copy - partial first and last block", func(t *testing.T) {
		// given
		sb, blocks := givenSbWithThreeTextBlocks(t)
		cb := newFixture(t, sb)

		// when
		textSlot, htmlSlot, anySlot, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks:                     blocks,
			SelectedTextRange:          &model.Range{From: 6, To: 11},
			SelectedTextRangeLastBlock: &model.Range{From: 0, To: 4},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "block\nmiddle block\nlast", textSlot)
		require.Len(t, anySlot, 3)
		assert.Equal(t, "block", anySlot[0].GetText().Text)
		assert.Equal(t, "middle block", anySlot[1].GetText().Text)
		assert.Equal(t, "last", anySlot[2].GetText().Text)
		assert.NotEmpty(t, htmlSlot)

		// document is not modified
		assert.Equal(t, "first block", sb.Pick("1").Model().GetText().Text)
		assert.Equal(t, "middle block", sb.Pick("2").Model().GetText().Text)
		assert.Equal(t, "last block", sb.Pick("3").Model().GetText().Text)
	})

	t.Run("copy - marks are shifted to the range start", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()
		blocks := []*model.Block{
			givenTextBlockWithMarks("1", "first block", []*model.BlockContentTextMark{
				{Range: &model.Range{From: 6, To: 11}, Type: model.BlockContentTextMark_Bold},
			}),
			givenTextBlockWithMarks("2", "last block", []*model.BlockContentTextMark{
				{Range: &model.Range{From: 0, To: 4}, Type: model.BlockContentTextMark_Italic},
			}),
		}
		for _, b := range blocks {
			insertBlock(s, b, "")
		}
		require.NoError(t, sb.Apply(s))
		cb := newFixture(t, sb)
		want := []*model.BlockContentTextMark{
			{Range: &model.Range{From: 0, To: 5}, Type: model.BlockContentTextMark_Bold},
		}

		// when
		_, _, anySlot, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks:                     blocks,
			SelectedTextRange:          &model.Range{From: 6, To: 11},
			SelectedTextRangeLastBlock: &model.Range{From: 0, To: 4},
		})

		// then
		require.NoError(t, err)
		require.Len(t, anySlot, 2)
		assert.Equal(t, want, anySlot[0].GetText().Marks.Marks)
		assert.Equal(t, []*model.BlockContentTextMark{
			{Range: &model.Range{From: 0, To: 4}, Type: model.BlockContentTextMark_Italic},
		}, anySlot[1].GetText().Marks.Marks)
	})

	t.Run("copy - zero ranges mean whole blocks", func(t *testing.T) {
		// given
		sb, blocks := givenSbWithThreeTextBlocks(t)
		cb := newFixture(t, sb)

		// when
		textSlot, _, anySlot, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks:                     blocks,
			SelectedTextRange:          &model.Range{},
			SelectedTextRangeLastBlock: &model.Range{},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "first block\nmiddle block\nlast block", textSlot)
		require.Len(t, anySlot, 3)
		assert.Equal(t, "first block", anySlot[0].GetText().Text)
		assert.Equal(t, "last block", anySlot[2].GetText().Text)
	})

	t.Run("copy - last block range only", func(t *testing.T) {
		// given
		sb, blocks := givenSbWithThreeTextBlocks(t)
		cb := newFixture(t, sb)

		// when
		textSlot, _, _, err := cb.Copy(nil, pb.RpcBlockCopyRequest{
			Blocks:                     blocks,
			SelectedTextRangeLastBlock: &model.Range{From: 0, To: 4},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "first block\nmiddle block\nlast", textSlot)
	})

	t.Run("cut - partial first and last block", func(t *testing.T) {
		// given
		sb, blocks := givenSbWithThreeTextBlocks(t)
		cb := newFixture(t, sb)

		// when
		textSlot, htmlSlot, anySlot, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			Blocks:                     blocks,
			SelectedTextRange:          &model.Range{From: 6, To: 11},
			SelectedTextRangeLastBlock: &model.Range{From: 0, To: 5},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "block\nmiddle block\nlast ", textSlot)
		require.Len(t, anySlot, 3)
		assert.Equal(t, "block", anySlot[0].GetText().Text)
		assert.Equal(t, "middle block", anySlot[1].GetText().Text)
		assert.Equal(t, "last ", anySlot[2].GetText().Text)
		assert.NotEmpty(t, htmlSlot)

		// partially selected blocks keep the rest of their text, the middle block is removed
		assert.Equal(t, "first ", sb.Pick("1").Model().GetText().Text)
		assert.Nil(t, sb.Pick("2"))
		assert.Equal(t, "block", sb.Pick("3").Model().GetText().Text)
	})

	t.Run("cut - zero ranges cut whole blocks", func(t *testing.T) {
		// given
		sb, blocks := givenSbWithThreeTextBlocks(t)
		cb := newFixture(t, sb)

		// when
		textSlot, _, anySlot, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			Blocks:                     blocks,
			SelectedTextRange:          &model.Range{},
			SelectedTextRangeLastBlock: &model.Range{},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "first block\nmiddle block\nlast block", textSlot)
		require.Len(t, anySlot, 3)
		assert.Nil(t, sb.Pick("1"))
		assert.Nil(t, sb.Pick("2"))
		assert.Nil(t, sb.Pick("3"))
	})

	t.Run("cut - backward compatibility: no last block range cuts whole blocks", func(t *testing.T) {
		// given
		sb, blocks := givenSbWithThreeTextBlocks(t)
		cb := newFixture(t, sb)

		// when
		textSlot, _, _, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			Blocks:            blocks,
			SelectedTextRange: &model.Range{From: 6, To: 11},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "first block\nmiddle block\nlast block", textSlot)
		assert.Nil(t, sb.Pick("1"))
		assert.Nil(t, sb.Pick("2"))
		assert.Nil(t, sb.Pick("3"))
	})

	t.Run("cut - single block ignores last block range", func(t *testing.T) {
		// given
		sb, blocks := givenSbWithThreeTextBlocks(t)
		cb := newFixture(t, sb)

		// when
		textSlot, _, _, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			Blocks:                     blocks[:1],
			SelectedTextRange:          &model.Range{From: 0, To: 5},
			SelectedTextRangeLastBlock: &model.Range{From: 0, To: 4},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "first", textSlot)
		assert.Equal(t, " block", sb.Pick("1").Model().GetText().Text)
	})

	t.Run("cut - non-text first block is cut whole", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithEmpty))
		s := sb.NewState()
		fileBlock := &model.Block{
			Id:      "1",
			Content: &model.BlockContentOfFile{File: &model.BlockContentFile{Name: "image"}},
		}
		insertBlock(s, fileBlock, "")
		textBlock := givenTextBlockWithMarks("2", "last block", nil)
		insertBlock(s, textBlock, "")
		require.NoError(t, sb.Apply(s))
		cb := newFixture(t, sb)

		// when
		textSlot, _, anySlot, err := cb.Cut(nil, pb.RpcBlockCutRequest{
			Blocks:                     []*model.Block{fileBlock, textBlock},
			SelectedTextRange:          &model.Range{},
			SelectedTextRangeLastBlock: &model.Range{From: 0, To: 4},
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, "last", textSlot)
		require.Len(t, anySlot, 2)
		assert.Nil(t, sb.Pick("1"))
		assert.Equal(t, " block", sb.Pick("2").Model().GetText().Text)
	})
}

func givenTextBlockWithMarks(id string, text string, marks []*model.BlockContentTextMark) *model.Block {
	return &model.Block{
		Id: id,
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{
				Text:  text,
				Marks: &model.BlockContentTextMarks{Marks: marks},
			},
		},
	}
}

func givenRow3Level1NumberedBlock(s *state.State) *model.Block {
	numberedBlock := givenNumberedBlock("3", "C-1")
	insertBlock(s, numberedBlock, "")
	return numberedBlock
}

func givenRow4Level1TextBlock(s *state.State) *model.Block {
	block := &model.Block{
		Id: "4",
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{
				Text: "D-1",
			},
		},
	}
	insertBlock(s, block, "")
	return block
}

func givenRow5Level1NumberedBlock(s *state.State) *model.Block {
	numberedBlock := givenNumberedBlock("5", "E-1")
	insertBlock(s, numberedBlock, "")
	return numberedBlock
}

func givenRow6Level1NumberedBlock(s *state.State) *model.Block {
	numberedBlock := givenNumberedBlock("6", "F-1")
	insertBlock(s, numberedBlock, "")
	return numberedBlock
}

func givenRow2Level2NumberedBlockNestedInFirst(s *state.State) *model.Block {
	numberedBlock := givenNumberedBlock("2", "B-1")
	insertBlock(s, numberedBlock, "1")
	return numberedBlock
}

func givenRow1Level1NumberedBlock(s *state.State) *model.Block {
	numberedBlock := givenNumberedBlock("1", "A-1")
	insertBlock(s, numberedBlock, "")
	return numberedBlock
}

func insertBlock(s *state.State, block1 *model.Block, targetID string) {
	simpleBlock1 := simple.New(block1)
	s.Add(simpleBlock1)
	s.InsertTo(targetID, model.Block_Inner, simpleBlock1.Model().Id)
}

func givenNumberedBlock(id string, text string) *model.Block {
	return &model.Block{
		Id: id,
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{
				Text:  text,
				Style: model.BlockContentText_Numbered,
			},
		},
	}
}

func Test_StyleAndTabExtractionIgnoreStyle(t *testing.T) {
	type fixture struct {
		styleName string
		style     model.BlockContentTextStyle
		expected  string
		emoji     string
	}
	testData := []*fixture{
		{"title", model.BlockContentText_Title, "some text 1", ""},
		{"header1", model.BlockContentText_Header1, "some text 1", ""},
		{"header2", model.BlockContentText_Header2, "some text 1", ""},
		{"header3", model.BlockContentText_Header3, "some text 1", ""},
		{"header4", model.BlockContentText_Header4, "some text 1", ""},
		{"quote", model.BlockContentText_Quote, "some text 1", ""},
		{"code", model.BlockContentText_Code, "some text 1", ""},
		{"checkbox", model.BlockContentText_Checkbox, "some text 1", ""},
		{"bulleted", model.BlockContentText_Marked, "some text 1", ""},
		{"numbered", model.BlockContentText_Numbered, "some text 1", ""},
		{"callout", model.BlockContentText_Callout, "some text 1", "👍"},
		{"toggle_header1", model.BlockContentText_ToggleHeader1, "some text 1", ""},
		{"toggle_header2", model.BlockContentText_ToggleHeader2, "some text 1", ""},
		{"toggle_header3", model.BlockContentText_ToggleHeader3, "some text 1", ""},
	}

	for _, testCase := range testData {
		t.Run("extract - when style is "+testCase.styleName, func(t *testing.T) {
			// given
			givenBlock := givenBlockWithStyle(testCase.style, testCase.emoji)

			// when
			result, _ := extractTextWithStyleAndTabs(givenBlock, []string{}, 1, 0, true)

			// then
			assert.Equal(t, []string{testCase.expected}, result)
		})
	}
}

func Test_StyleAndTabExtraction(t *testing.T) {
	type fixture struct {
		styleName string
		style     model.BlockContentTextStyle
		expected  string
		emoji     string
	}
	testDataWithStyle := []*fixture{
		{"title", model.BlockContentText_Title, "\t# some text 1", ""},
		{"header1", model.BlockContentText_Header1, "\t## some text 1", ""},
		{"header2", model.BlockContentText_Header2, "\t### some text 1", ""},
		{"header3", model.BlockContentText_Header3, "\t#### some text 1", ""},
		{"header4", model.BlockContentText_Header4, "\t##### some text 1", ""},
		{"quote", model.BlockContentText_Quote, "\t> some text 1", ""},
		{"code", model.BlockContentText_Code, "\t```some text 1```", ""},
		{"checkbox", model.BlockContentText_Checkbox, "\t- [ ] some text 1", ""},
		{"bulleted", model.BlockContentText_Marked, "\t- some text 1", ""},
		{"numbered", model.BlockContentText_Numbered, "\t1. some text 1", ""},
		{"callout", model.BlockContentText_Callout, "\t👍 some text 1", "👍"},
		{"toggle_header1", model.BlockContentText_ToggleHeader1, "\t## some text 1", ""},
		{"toggle_header2", model.BlockContentText_ToggleHeader2, "\t### some text 1", ""},
		{"toggle_header3", model.BlockContentText_ToggleHeader3, "\t#### some text 1", ""},
	}

	for _, testCase := range testDataWithStyle {
		t.Run("extract - when style is "+testCase.styleName, func(t *testing.T) {
			// given
			givenBlock := givenBlockWithStyle(testCase.style, testCase.emoji)

			// when
			result, _ := extractTextWithStyleAndTabs(givenBlock, []string{}, 1, 0, false)

			// then
			assert.Equal(t, []string{testCase.expected}, result)
		})
	}
}

func givenBlockWithStyle(style model.BlockContentTextStyle, emoji string) *model.Block {
	return &model.Block{
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{
				Text:      "some text 1",
				Style:     style,
				IconEmoji: emoji,
			},
		},
	}
}

func Test_splitStringIntoParagraphs(t *testing.T) {
	type args struct {
		s                  string
		lineBreakSoftLimit int
	}
	tests := []struct {
		name string
		args args
		want []string
	}{
		{
			"double",
			args{
				s: `aaa

bbb

ccc`,
				lineBreakSoftLimit: 1024,
			},
			[]string{"aaa", "bbb", "ccc"},
		},
		{
			"double with whitespaces",
			args{
				s: `aaa
   
bbb
 
ccc`,
				lineBreakSoftLimit: 1024,
			},
			[]string{"aaa", "bbb", "ccc"},
		},
		{
			"more than 2 line breaks with whitespaces",
			args{
				s: `aaa
   

 
  


bbb


ccc`,
				lineBreakSoftLimit: 1024,
			},
			[]string{"aaa", "bbb", "ccc"},
		},
		{
			"single",
			args{
				s: `aaa
bbb`,
				lineBreakSoftLimit: 1024,
			},
			[]string{`aaa
bbb`},
		},
		{
			"mixed",
			args{
				s: `aaa
bbb

ccc`,
				lineBreakSoftLimit: 1024,
			},
			[]string{`aaa
bbb`, "ccc"},
		},
		{
			"soft limit",
			args{
				s: `very long string that is longer than the soft limit
bbb`,
				lineBreakSoftLimit: 15,
			},
			[]string{`very long string that is longer than the soft limit`, `bbb`},
		},
		{
			"soft limit disabled",
			args{
				s: `very long string
bbb`,
				lineBreakSoftLimit: 0,
			},
			[]string{`very long string
bbb`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, splitStringIntoParagraphs(tt.args.s, tt.args.lineBreakSoftLimit), "splitStringIntoParagraphs(%v, %v)", tt.args.s, tt.args.lineBreakSoftLimit)
		})
	}
}

func TestProcessFileBlock(t *testing.T) {
	const (
		fileObject1 = "fileObject1"
		fileObject2 = "fileObject2"
		space1      = "space1"
		space2      = "space2"
		fileId      = domain.FileId("fileId")
	)

	sb := smarttest.New("test")
	sb.SetSpaceId(space1)

	t.Run("old target object id remains if space is the same", func(t *testing.T) {
		// given
		file := mock_fileobject.NewMockService(t)
		file.EXPECT().GetFileIdFromObject(fileObject1).Return(domain.FullFileId{SpaceId: space1, FileId: fileId}, nil)

		c := &clipboard{
			SmartBlock:        sb,
			fileObjectService: file,
		}

		fb := &model.BlockContentOfFile{File: &model.BlockContentFile{TargetObjectId: fileObject1}}

		// when
		c.processFileBlock(fb)

		// then
		assert.Equal(t, fileObject1, fb.File.TargetObjectId)
	})

	t.Run("new target object id is set if space is different", func(t *testing.T) {
		// given
		file := mock_fileobject.NewMockService(t)
		file.EXPECT().GetFileIdFromObject(fileObject1).Return(domain.FullFileId{SpaceId: space2, FileId: fileId}, nil)
		file.EXPECT().CreateFromImport(domain.FullFileId{FileId: fileId, SpaceId: space1}, mock.Anything, mock.Anything).Return(fileObject2, nil)

		c := &clipboard{
			SmartBlock:        sb,
			fileObjectService: file,
		}

		fb := &model.BlockContentOfFile{File: &model.BlockContentFile{TargetObjectId: fileObject1}}

		// when
		c.processFileBlock(fb)

		// then
		assert.Equal(t, fileObject2, fb.File.TargetObjectId)
	})

	t.Run("old target object id remains if failed to create new object", func(t *testing.T) {
		// given
		file := mock_fileobject.NewMockService(t)
		file.EXPECT().GetFileIdFromObject(fileObject1).Return(domain.FullFileId{SpaceId: space2, FileId: fileId}, nil)
		file.EXPECT().CreateFromImport(domain.FullFileId{FileId: fileId, SpaceId: space1}, mock.Anything, mock.Anything).Return("", fmt.Errorf("some error"))

		c := &clipboard{
			SmartBlock:        sb,
			fileObjectService: file,
		}

		fb := &model.BlockContentOfFile{File: &model.BlockContentFile{TargetObjectId: fileObject1}}

		// when
		c.processFileBlock(fb)

		// then
		assert.Equal(t, fileObject1, fb.File.TargetObjectId)
	})

	t.Run("old target object id remains if failed to get file id", func(t *testing.T) {
		// given
		file := mock_fileobject.NewMockService(t)
		file.EXPECT().GetFileIdFromObject(fileObject1).Return(domain.FullFileId{}, fmt.Errorf("not found"))

		c := &clipboard{
			SmartBlock:        sb,
			fileObjectService: file,
		}

		fb := &model.BlockContentOfFile{File: &model.BlockContentFile{TargetObjectId: fileObject1}}

		// when
		c.processFileBlock(fb)

		// then
		assert.Equal(t, fileObject1, fb.File.TargetObjectId)
	})

	t.Run("empty target object id is skipped without calling GetFileIdFromObject", func(t *testing.T) {
		// given
		file := mock_fileobject.NewMockService(t)
		// No expectations set — any call to GetFileIdFromObject would fail the test

		c := &clipboard{
			SmartBlock:        sb,
			fileObjectService: file,
		}

		fb := &model.BlockContentOfFile{File: &model.BlockContentFile{TargetObjectId: ""}}

		// when
		c.processFileBlock(fb)

		// then
		assert.Equal(t, "", fb.File.TargetObjectId)
	})

	t.Run("nil file content is skipped", func(t *testing.T) {
		// given
		file := mock_fileobject.NewMockService(t)

		c := &clipboard{
			SmartBlock:        sb,
			fileObjectService: file,
		}

		fb := &model.BlockContentOfFile{File: nil}

		// when
		c.processFileBlock(fb)

		// then
		assert.Nil(t, fb.File)
	})
}

func TestClipboard_PasteHtmlWithAngleBrackets(t *testing.T) {
	t.Run("HTML-only paste into code block preserves angle brackets", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		require.NoError(t, smartblock.ObjectApplyTemplate(sb, nil, template.WithTitle))
		s := sb.NewState()
		codeBlock := simple.New(&model.Block{
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Style: model.BlockContentText_Code,
					Text:  "",
				},
			},
		})
		s.Add(codeBlock)
		s.InsertTo("", model.Block_Inner, codeBlock.Model().Id)
		require.NoError(t, sb.Apply(s))

		// when
		cb := newFixture(t, sb)
		_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    codeBlock.Model().Id,
			SelectedTextRange: &model.Range{From: 0, To: 0},
			HtmlSlot:          `<pre><code>fmt.Println(&lt;T&gt;)</code></pre>`,
		}, "")

		// then
		require.NoError(t, err)
		assert.Equal(t, "fmt.Println(<T>)\n", sb.Doc.Pick(codeBlock.Model().Id).Model().GetText().Text)
		assert.Equal(t, model.BlockContentText_Code, sb.Doc.Pick(codeBlock.Model().Id).Model().GetText().Style)
	})

	t.Run("HTML paste with angle brackets into paragraph", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))

		// when
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, `<p>const fn = (x) =&gt; x + 1</p>`)

		// then
		checkBlockText(t, sb, []string{"const fn = (x) => x + 1"})
	})

	t.Run("HTML paste with generics preserves angle brackets", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))

		// when
		pasteHtml(t, sb, "", model.Range{From: 0, To: 0}, []string{}, `<p>List&lt;String&gt; items</p>`)

		// then
		checkBlockText(t, sb, []string{"List<String> items"})
	})
}

func TestPasteEmptyFileBlock(t *testing.T) {
	t.Run("empty file placeholder pastes without error", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{"text1"}, emptyMarks))
		cb := newFixture(t, sb)

		req := &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "1",
			SelectedTextRange: &model.Range{From: 5, To: 5},
			AnySlot: []*model.Block{
				{
					Id: "fileBlock1",
					Content: &model.BlockContentOfFile{
						File: &model.BlockContentFile{
							State: model.BlockContentFile_Empty,
							Type:  model.BlockContentFile_File,
						},
					},
				},
			},
		}

		// when
		blockIds, uploadArr, _, _, err := cb.Paste(nil, req, "")

		// then
		require.NoError(t, err)
		assert.NotEmpty(t, blockIds)
		assert.Empty(t, uploadArr)
	})

	t.Run("empty file placeholder generates no upload requests", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		cb := newFixture(t, sb)

		req := &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "",
			SelectedTextRange: &model.Range{},
			AnySlot: []*model.Block{
				{
					Id: "fileBlock1",
					Content: &model.BlockContentOfFile{
						File: &model.BlockContentFile{
							State: model.BlockContentFile_Empty,
							Type:  model.BlockContentFile_Image,
						},
					},
				},
			},
		}

		// when
		_, uploadArr, _, _, err := cb.Paste(nil, req, "")

		// then
		require.NoError(t, err)
		assert.Empty(t, uploadArr)
	})

	t.Run("file block with URL in Name still generates upload request", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		cb := newFixture(t, sb)

		req := &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "",
			SelectedTextRange: &model.Range{},
			AnySlot: []*model.Block{
				{
					Id: "fileBlock1",
					Content: &model.BlockContentOfFile{
						File: &model.BlockContentFile{
							State: model.BlockContentFile_Empty,
							Type:  model.BlockContentFile_Image,
							Name:  "https://example.com/image.png",
						},
					},
				},
			},
		}

		// when
		_, uploadArr, _, _, err := cb.Paste(nil, req, "")

		// then
		require.NoError(t, err)
		require.Len(t, uploadArr, 1)
		assert.Equal(t, "https://example.com/image.png", uploadArr[0].Url)
	})

	t.Run("mixed text and empty file blocks all paste correctly", func(t *testing.T) {
		// given
		sb := createPage(t, createBlocks([]string{}, []string{}, emptyMarks))
		cb := newFixture(t, sb)

		req := &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "",
			SelectedTextRange: &model.Range{},
			AnySlot: []*model.Block{
				{
					Id: "textBlock1",
					Content: &model.BlockContentOfText{
						Text: &model.BlockContentText{Text: "hello"},
					},
				},
				{
					Id: "fileBlock1",
					Content: &model.BlockContentOfFile{
						File: &model.BlockContentFile{
							State: model.BlockContentFile_Empty,
							Type:  model.BlockContentFile_File,
						},
					},
				},
				{
					Id: "textBlock2",
					Content: &model.BlockContentOfText{
						Text: &model.BlockContentText{Text: "world"},
					},
				},
			},
		}

		// when
		blockIds, uploadArr, _, _, err := cb.Paste(nil, req, "")

		// then
		require.NoError(t, err)
		assert.Len(t, blockIds, 3)
		assert.Empty(t, uploadArr)
	})
}

func TestClipboard_PasteIntoEmptyBlockForksId(t *testing.T) {
	newTextModel := func(text string) *model.Block {
		return &model.Block{Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: text}}}
	}
	newPage := func(t *testing.T) *smarttest.SmartTest {
		return createPage(t, []*model.Block{
			{Id: "a", Content: &model.BlockContentOfText{Text: &model.BlockContentText{Text: "existing"}}},
			{Id: "empty", Content: &model.BlockContentOfText{Text: &model.BlockContentText{}}},
		})
	}

	t.Run("single text block into empty block gets a fresh id", func(t *testing.T) {
		// given
		sb := newPage(t)
		cb := newFixture(t, sb)

		// when
		blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "empty",
			SelectedTextRange: &model.Range{},
			AnySlot:           []*model.Block{newTextModel("pasted")},
		}, "")

		// then
		require.NoError(t, err)
		assert.Nil(t, sb.Pick("empty"), "the peer-known empty block id must be replaced")
		require.Len(t, blockIds, 1)
		forked := sb.Pick(blockIds[0])
		require.NotNil(t, forked)
		assert.Equal(t, "pasted", forked.Model().GetText().Text)
		assert.EqualValues(t, -1, caret, "caret must be reported via blockIds, not a position in the replaced block")
		checkBlockText(t, sb, []string{"existing", "pasted"})
	})

	t.Run("multi block paste into empty block forks the first line", func(t *testing.T) {
		// given
		sb := newPage(t)
		cb := newFixture(t, sb)

		// when
		blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "empty",
			SelectedTextRange: &model.Range{},
			AnySlot:           []*model.Block{newTextModel("first"), newTextModel("second")},
		}, "")

		// then
		require.NoError(t, err)
		assert.Nil(t, sb.Pick("empty"))
		require.Len(t, blockIds, 2)
		assert.Equal(t, "first", sb.Pick(blockIds[0]).Model().GetText().Text)
		checkBlockText(t, sb, []string{"existing", "first", "second"})
	})

	t.Run("paste into non-empty block keeps its id", func(t *testing.T) {
		// given
		sb := newPage(t)
		cb := newFixture(t, sb)

		// when: caret at the end of "existing"
		_, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    "a",
			SelectedTextRange: &model.Range{From: 8, To: 8},
			AnySlot:           []*model.Block{newTextModel("-tail")},
		}, "")

		// then
		require.NoError(t, err)
		require.NotNil(t, sb.Pick("a"))
		assert.Equal(t, "existing-tail", sb.Pick("a").Model().GetText().Text)
		assert.EqualValues(t, 13, caret)
	})

	t.Run("empty title keeps its id", func(t *testing.T) {
		// given
		sb := smarttest.New("text")
		s := sb.NewState()
		template.InitTemplate(s, template.WithTitle)
		_, _, err := state.ApplyState("", s, false)
		require.NoError(t, err)
		cb := newFixture(t, sb)

		// when
		_, _, _, _, err = cb.Paste(nil, &pb.RpcBlockPasteRequest{
			FocusedBlockId:    template.TitleBlockId,
			SelectedTextRange: &model.Range{},
			AnySlot:           []*model.Block{newTextModel("t")},
		}, "")

		// then
		require.NoError(t, err)
		require.NotNil(t, sb.Pick(template.TitleBlockId))
		assert.Equal(t, "t", sb.Pick(template.TitleBlockId).Model().GetText().Text)
	})
}

// renderTree draws the live document one line per block, indented by nesting depth and
// prefixed with the block's style. A child that vanished, lost its parent or changed places
// is then as visible in the diff as one whose text was corrupted.
func renderTree(t *testing.T, sb *smarttest.SmartTest) []string {
	t.Helper()
	st := sb.NewState()
	var out []string
	var walk func(ids []string, depth int)
	walk = func(ids []string, depth int) {
		for _, id := range ids {
			b := st.Pick(id)
			require.NotNil(t, b, "block %s is referenced but not in the document", id)
			out = append(out, fmt.Sprintf("%s%s %s", strings.Repeat("  ", depth),
				b.Model().GetText().GetStyle(), b.Model().GetText().GetText()))
			walk(b.Model().ChildrenIds, depth+1)
		}
	}
	walk(st.Pick(st.RootId()).Model().ChildrenIds, 0)
	return out
}

// liveIds lists the document's blocks in the order a reader meets them, which is the order
// paste reports them in.
func liveIds(t *testing.T, sb *smarttest.SmartTest) []string {
	t.Helper()
	st := sb.NewState()
	var out []string
	var walk func(ids []string)
	walk = func(ids []string) {
		for _, id := range ids {
			out = append(out, id)
			if b := st.Pick(id); b != nil {
				walk(b.Model().ChildrenIds)
			}
		}
	}
	walk(st.Pick(st.RootId()).Model().ChildrenIds)
	return out
}

// A multi-block paste into an empty block the user styled reuses that block for the first
// pasted line and drops the pasted block it stood in for. State.Unlink only detaches an id
// from its parent, so the dropped block's subtree stayed in the paste state unreachable from
// its root, and insertUnderSelection — which walks the tree — never moved it into the
// document: pasting a toggle with anything under it lost everything under it.
//
// The subtree is re-parented onto the reused block when its style can own children, and
// follows it as siblings when it cannot. GO-7513 keeps the target's own children alive, so
// both sides can be populated at once: the pasted subtree goes first, where the caret was.
func TestPasteNestedContentIntoEmptyStyledBlock(t *testing.T) {
	nestedPaste := func() []*model.Block {
		head := textBlock("p1", "head", model.BlockContentText_Toggle)
		head.ChildrenIds = []string{"c1"}
		child := textBlock("c1", "nested child", model.BlockContentText_Paragraph)
		child.ChildrenIds = []string{"g1"}
		return []*model.Block{
			head, child,
			textBlock("g1", "nested grandchild", model.BlockContentText_Paragraph),
			textBlock("p2", "body", model.BlockContentText_Paragraph),
		}
	}
	type want struct {
		tree []string
		// the reused block's own Fields must come through the re-parenting and the fork
		// untouched: it is the block the user configured, not the one that was pasted
		firstLang string
	}
	for _, tc := range []struct {
		name        string
		targetStyle model.BlockContentTextStyle
		targetKids  []string // text of the children the target already had
		targetLang  string   // a code language the target was left carrying
		pasteBlocks []*model.Block
		want        want
	}{
		{
			name:        "a style that can own children adopts the pasted subtree",
			targetStyle: model.BlockContentText_Toggle,
			pasteBlocks: nestedPaste(),
			want: want{tree: []string{
				"Toggle head",
				"  Paragraph nested child",
				"    Paragraph nested grandchild",
				"Paragraph body",
			}},
		},
		{
			name:        "a callout adopts it too",
			targetStyle: model.BlockContentText_Callout,
			pasteBlocks: nestedPaste(),
			want: want{tree: []string{
				"Callout head",
				"  Paragraph nested child",
				"    Paragraph nested grandchild",
				"Paragraph body",
			}},
		},
		{
			// a header cannot own children, so the subtree keeps the place
			// insertUnderSelection gave it rather than being forced under a block that
			// would not render it
			name:        "a style that cannot own children is followed by the subtree",
			targetStyle: model.BlockContentText_Header1,
			pasteBlocks: nestedPaste(),
			want: want{tree: []string{
				"Header1 head",
				"Paragraph nested child",
				"  Paragraph nested grandchild",
				"Paragraph body",
			}},
		},
		{
			// the caret sat in the block's text, above everything nested under it, so
			// what was pasted at the caret belongs in front of what was already there
			name:        "the pasted subtree goes in front of the block's own children",
			targetStyle: model.BlockContentText_Toggle,
			targetKids:  []string{"own child"},
			pasteBlocks: nestedPaste(),
			want: want{tree: []string{
				"Toggle head",
				"  Paragraph nested child",
				"    Paragraph nested grandchild",
				"  Paragraph own child",
				"Paragraph body",
			}},
		},
		{
			name:        "a block that cannot own children keeps its own and is followed by the subtree",
			targetStyle: model.BlockContentText_Header1,
			targetKids:  []string{"own child"},
			pasteBlocks: nestedPaste(),
			want: want{tree: []string{
				"Header1 head",
				"  Paragraph own child",
				"Paragraph nested child",
				"  Paragraph nested grandchild",
				"Paragraph body",
			}},
		},
		{
			name:        "several children keep their order",
			targetStyle: model.BlockContentText_Toggle,
			pasteBlocks: func() []*model.Block {
				head := textBlock("p1", "head", model.BlockContentText_Toggle)
				head.ChildrenIds = []string{"c1", "c2", "c3"}
				return []*model.Block{
					head,
					textBlock("c1", "one", model.BlockContentText_Paragraph),
					textBlock("c2", "two", model.BlockContentText_Paragraph),
					textBlock("c3", "three", model.BlockContentText_Paragraph),
					textBlock("p2", "body", model.BlockContentText_Paragraph),
				}
			}(),
			want: want{tree: []string{
				"Toggle head",
				"  Paragraph one",
				"  Paragraph two",
				"  Paragraph three",
				"Paragraph body",
			}},
		},
		{
			// the target keeps the fields the user left on it. The pasted head is dropped
			// in favour of this block, so nothing of the pasted block's own may be
			// written onto it on the way past.
			name:        "the reused block keeps its own fields through the adoption",
			targetStyle: model.BlockContentText_Toggle,
			targetLang:  "go",
			pasteBlocks: nestedPaste(),
			want: want{tree: []string{
				"Toggle head",
				"  Paragraph nested child",
				"    Paragraph nested grandchild",
				"Paragraph body",
			}, firstLang: "go"},
		},
		{
			// the same, with the pasted head carrying a conflicting language of its own
			name:        "a conflicting language on the pasted head does not reach the reused block",
			targetStyle: model.BlockContentText_Toggle,
			targetLang:  "go",
			pasteBlocks: func() []*model.Block {
				blocks := nestedPaste()
				blocks[0].Fields = &types.Struct{Fields: map[string]*types.Value{
					"lang": pbtypes.String("rust"),
				}}
				return blocks
			}(),
			want: want{tree: []string{
				"Toggle head",
				"  Paragraph nested child",
				"    Paragraph nested grandchild",
				"Paragraph body",
			}, firstLang: "go"},
		},
		{
			// and where the subtree is not adopted, the sibling path must leave the
			// block's fields alone too
			name:        "the fields survive on the sibling path as well",
			targetStyle: model.BlockContentText_Header1,
			targetLang:  "go",
			pasteBlocks: nestedPaste(),
			want: want{tree: []string{
				"Header1 head",
				"Paragraph nested child",
				"  Paragraph nested grandchild",
				"Paragraph body",
			}, firstLang: "go"},
		},
		{
			// the block the reuse drops carries no children of its own here, so nothing
			// should move: the plain case must keep behaving exactly as GO-7513 left it
			name:        "a paste with no nesting is unaffected",
			targetStyle: model.BlockContentText_Toggle,
			pasteBlocks: []*model.Block{
				textBlock("p1", "head", model.BlockContentText_Header1),
				textBlock("p2", "body", model.BlockContentText_Paragraph),
			},
			want: want{tree: []string{
				"Toggle head",
				"Paragraph body",
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			target := textBlock("target", "", tc.targetStyle)
			if tc.targetLang != "" {
				target.Fields = &types.Struct{Fields: map[string]*types.Value{
					"lang": pbtypes.String(tc.targetLang),
				}}
			}
			sb := smarttest.New("test")
			for i, txt := range tc.targetKids {
				id := fmt.Sprintf("own%d", i)
				target.ChildrenIds = append(target.ChildrenIds, id)
				sb.AddBlock(simple.New(textBlock(id, txt, model.BlockContentText_Paragraph)))
			}
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
			sb.AddBlock(simple.New(target))
			cb := newFixture(t, sb)

			// when
			blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "target",
				SelectedTextRange: &model.Range{From: 0, To: 0},
				AnySlot:           tc.pasteBlocks,
			}, "")

			// then
			require.NoError(t, err)
			st := sb.NewState()
			first := st.Pick(st.Pick(st.RootId()).Model().ChildrenIds[0])
			require.NotNil(t, first)
			got := want{
				tree:      renderTree(t, sb),
				firstLang: pbtypes.GetString(first.Model().Fields, "lang"),
			}
			assert.Equal(t, tc.want, got)
			// Every pasted block must be reported, nested ones included, each once and in
			// the order a reader meets it: a tree alone passes when the caller is told
			// nothing. The count pins that none went missing — one live block per pasted
			// block, the reused target standing in for the first — and comparing against
			// the live document filtered to the reported ids pins their order and that
			// every one of them is really there.
			live := liveIds(t, sb)
			require.Len(t, blockIds, len(tc.pasteBlocks), "one reported id per pasted block")
			reported := lo.Filter(live, func(id string, _ int) bool {
				return lo.Contains(blockIds, id)
			})
			assert.Equal(t, reported, blockIds,
				"returned ids must be live, unique and in traversal order")
			assert.NotContains(t, live, "target",
				"the original block id must be unlinked after the fork")
		})
	}
}

// A body of exactly one block goes through intoBlock and RangeTextPaste, a longer one through
// singleRange, and the two disagreed about what a pasted block is: the short route carried
// the style but not the callout's icon nor the code block's language, so the same clipboard
// arrived stripped or intact depending on whether a trailing line happened to follow it.
// Every case here is pasted both ways and must come out the same.
func TestPasteSingleBlockKeepsStyleProperties(t *testing.T) {
	type want struct {
		style model.BlockContentTextStyle
		text  string
		icon  string
		lang  string
	}
	for _, tc := range []struct {
		name  string
		block *model.Block
		want  want
	}{
		{
			name: "a fenced code block keeps its language",
			block: func() *model.Block {
				b := textBlock("p1", "fmt.Println(1)", model.BlockContentText_Code)
				b.Fields = &types.Struct{Fields: map[string]*types.Value{
					"lang": pbtypes.String("go"),
				}}
				return b
			}(),
			want: want{style: model.BlockContentText_Code, text: "fmt.Println(1)", lang: "go"},
		},
		{
			name: "a callout keeps its icon",
			block: func() *model.Block {
				b := textBlock("p1", "note", model.BlockContentText_Callout)
				b.GetText().IconEmoji = "\U0001f4a1"
				return b
			}(),
			want: want{style: model.BlockContentText_Callout, text: "note", icon: "\U0001f4a1"},
		},
	} {
		for _, route := range []struct {
			name    string
			trailer []*model.Block
		}{
			{name: "pasted alone", trailer: nil},
			{name: "pasted with a trailing paragraph", trailer: []*model.Block{
				textBlock("p2", "after", model.BlockContentText_Paragraph),
			}},
		} {
			t.Run(tc.name+", "+route.name, func(t *testing.T) {
				// given
				sb := smarttest.New("test")
				sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
				sb.AddBlock(simple.New(textBlock("target", "", model.BlockContentText_Paragraph)))
				cb := newFixture(t, sb)
				blocks := append([]*model.Block{pbtypes.CopyBlock(tc.block)}, route.trailer...)

				// when
				_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
					FocusedBlockId:    "target",
					SelectedTextRange: &model.Range{From: 0, To: 0},
					AnySlot:           blocks,
				}, "")

				// then
				require.NoError(t, err)
				st := sb.NewState()
				childIds := st.Pick("test").Model().ChildrenIds
				require.Len(t, childIds, len(blocks), "one live block per pasted block")
				first := st.Pick(childIds[0])
				require.NotNil(t, first)
				got := want{
					style: first.Model().GetText().Style,
					text:  first.Model().GetText().Text,
					icon:  first.Model().GetText().IconEmoji,
					lang:  pbtypes.GetString(first.Model().Fields, "lang"),
				}
				assert.Equal(t, tc.want, got)
			})
		}
	}
}

// caretPosition addresses a position inside the block the request focused. singleRange never
// set it, so it kept its zero value and Paste reported 0 for a block it had just unlinked —
// either dropped outright or forked to a fresh id. Android prefers any caretPosition >= 0 over
// blockIds, so it pinned the caret to an id that no longer exists; -1 sends it to blockIds,
// which is how intoBlock already reports the same situation.
//
// A focused block that survives a multi-block paste at the start of its text, or over the
// whole text of a block with children (GO-7647), gets -1 too: the caret goes to the end of the
// paste, which is in another block, and a position would pin it to this one. A paste later in
// the text still reports the zero value, see TestPasteKeepsChildrenOfFocusedBlock.
func TestPasteCaretPositionWhenFocusedBlockIsReplaced(t *testing.T) {
	type want struct {
		caret int32
		// whether the focused block is still in the document; -1 is correct either because
		// it is not, or because the end of the paste is in another block, so asserting the
		// number alone would not say why
		focusedSurvives bool
	}
	for _, tc := range []struct {
		name        string
		targetStyle model.BlockContentTextStyle
		targetText  string
		rng         model.Range
		pasteBlocks []*model.Block
		want        want
	}{
		{
			name:        "several blocks into an empty styled block, which is reused and forked",
			targetStyle: model.BlockContentText_Toggle,
			rng:         model.Range{From: 0, To: 0},
			pasteBlocks: []*model.Block{
				textBlock("p1", "first", model.BlockContentText_Paragraph),
				textBlock("p2", "second", model.BlockContentText_Paragraph),
			},
			want: want{caret: -1},
		},
		{
			name:        "several blocks into an empty paragraph, which is dropped",
			targetStyle: model.BlockContentText_Paragraph,
			rng:         model.Range{From: 0, To: 0},
			pasteBlocks: []*model.Block{
				textBlock("p1", "first", model.BlockContentText_Paragraph),
				textBlock("p2", "second", model.BlockContentText_Paragraph),
			},
			want: want{caret: -1},
		},
		{
			name:        "several blocks at the start of a block with text, which is emptied and dropped",
			targetStyle: model.BlockContentText_Paragraph,
			targetText:  "existing",
			rng:         model.Range{From: 0, To: 8},
			pasteBlocks: []*model.Block{
				textBlock("p1", "first", model.BlockContentText_Paragraph),
				textBlock("p2", "second", model.BlockContentText_Paragraph),
			},
			want: want{caret: -1},
		},
		{
			name:        "several blocks at the start of a block with text, which stays below them",
			targetStyle: model.BlockContentText_Paragraph,
			targetText:  "existing",
			rng:         model.Range{From: 0, To: 0},
			pasteBlocks: []*model.Block{
				textBlock("p1", "first", model.BlockContentText_Paragraph),
				textBlock("p2", "second", model.BlockContentText_Paragraph),
			},
			want: want{caret: -1, focusedSurvives: true},
		},
		{
			name:        "several blocks over the whole text of a styled block without children, which is replaced",
			targetStyle: model.BlockContentText_Toggle,
			targetText:  "existing",
			rng:         model.Range{From: 0, To: 8},
			pasteBlocks: []*model.Block{
				textBlock("p1", "first", model.BlockContentText_Paragraph),
				textBlock("p2", "second", model.BlockContentText_Paragraph),
			},
			want: want{caret: -1},
		},
		{
			// intoBlock, which has always reported -1 here for the same reason
			name:        "one block into an empty paragraph, which is filled and forked",
			targetStyle: model.BlockContentText_Paragraph,
			rng:         model.Range{From: 0, To: 0},
			pasteBlocks: []*model.Block{
				textBlock("p1", "first", model.BlockContentText_Paragraph),
			},
			want: want{caret: -1},
		},
		{
			// the block survives, so a position inside it is meaningful and is reported
			name:        "one block into a block with text, which survives",
			targetStyle: model.BlockContentText_Paragraph,
			targetText:  "existing",
			rng:         model.Range{From: 8, To: 8},
			pasteBlocks: []*model.Block{
				textBlock("p1", "first", model.BlockContentText_Paragraph),
			},
			want: want{caret: 13, focusedSurvives: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
			sb.AddBlock(simple.New(textBlock("target", tc.targetText, tc.targetStyle)))
			cb := newFixture(t, sb)
			rng := tc.rng

			// when
			_, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "target",
				SelectedTextRange: &rng,
				AnySlot:           tc.pasteBlocks,
			}, "")

			// then
			require.NoError(t, err)
			got := want{
				caret:           caret,
				focusedSurvives: lo.Contains(liveIds(t, sb), "target"),
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// Retitling a callout through the HTML slot must not cost it its icon. pasteHtml hands an
// incoming plain paragraph the focused block's style and nothing else (GO-250), so the block
// that reaches RangeTextPaste is a Callout with an empty icon — and an icon adopted
// unconditionally would take that emptiness for an instruction and wipe the real one.
//
// Driven through the HtmlSlot rather than AnySlot on purpose: the synthesized block is what
// makes this case, and a hand-built paste block cannot reproduce it.
func TestPasteHtmlIntoStyledBlockKeepsItsIcon(t *testing.T) {
	type want struct {
		style model.BlockContentTextStyle
		text  string
		icon  string
		image string
	}
	for _, tc := range []struct {
		name       string
		targetText string
		rng        model.Range
		html       string
		want       want
	}{
		{
			name:       "replacing all of the text",
			targetText: "old",
			rng:        model.Range{From: 0, To: 3},
			html:       "<p>New note</p>",
			want: want{
				style: model.BlockContentText_Callout, text: "New note",
				icon: "\U0001f4a1", image: "imagehash",
			},
		},
		{
			name:       "appending at the end",
			targetText: "old",
			rng:        model.Range{From: 3, To: 3},
			html:       "<p>more</p>",
			want: want{
				style: model.BlockContentText_Callout, text: "oldmore",
				icon: "\U0001f4a1", image: "imagehash",
			},
		},
		{
			// an empty callout has a style of its own, so it is not adopting one
			name:       "filling it while it is empty",
			targetText: "",
			rng:        model.Range{From: 0, To: 0},
			html:       "<p>New note</p>",
			want: want{
				style: model.BlockContentText_Callout, text: "New note",
				icon: "\U0001f4a1", image: "imagehash",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			target := textBlock("target", tc.targetText, model.BlockContentText_Callout)
			target.GetText().IconEmoji = "\U0001f4a1"
			target.GetText().IconImage = "imagehash"
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
			sb.AddBlock(simple.New(target))
			cb := newFixture(t, sb)
			rng := tc.rng

			// when
			_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "target",
				SelectedTextRange: &rng,
				HtmlSlot:          tc.html,
			}, "")

			// then
			require.NoError(t, err)
			st := sb.NewState()
			childIds := st.Pick("test").Model().ChildrenIds
			require.Len(t, childIds, 1, "the paste must stay in the one block")
			b := st.Pick(childIds[0])
			require.NotNil(t, b)
			got := want{
				style: b.Model().GetText().Style,
				text:  b.Model().GetText().Text,
				icon:  b.Model().GetText().IconEmoji,
				image: b.Model().GetText().IconImage,
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// The icon follows the style it belongs to, driven end to end through the public Paste.
// Every case runs twice, once carrying the emoji field and once the image field: a guard that
// special-cases one of the two passes every fixture written with only the other, and both
// "adopt the image whenever the source has one" and "adopt the image only into an empty
// paragraph" survive an emoji-only suite.
func TestPasteIconFollowsTheStyle(t *testing.T) {
	type want struct {
		style model.BlockContentTextStyle
		text  string
		icon  string
	}
	for _, tc := range []struct {
		name        string
		targetStyle model.BlockContentTextStyle
		targetText  string
		targetIcon  string
		pastedStyle model.BlockContentTextStyle
		pastedIcon  string
		rng         model.Range
		want        want
	}{
		{
			name:        "a callout pasted over a paragraph's text brings its icon",
			targetStyle: model.BlockContentText_Paragraph, targetText: "old",
			pastedStyle: model.BlockContentText_Callout, pastedIcon: "B",
			rng:  model.Range{From: 0, To: 3},
			want: want{style: model.BlockContentText_Callout, text: "note", icon: "B"},
		},
		{
			name:        "a callout pasted into an empty paragraph brings its icon",
			targetStyle: model.BlockContentText_Paragraph,
			pastedStyle: model.BlockContentText_Callout, pastedIcon: "B",
			rng:  model.Range{From: 0, To: 0},
			want: want{style: model.BlockContentText_Callout, text: "note", icon: "B"},
		},
		{
			// the block keeps the icon it has: the style is not changing, so the paste is
			// not replacing the thing the icon belongs to
			name:        "a callout pasted over a callout does not take its icon",
			targetStyle: model.BlockContentText_Callout, targetText: "old", targetIcon: "A",
			pastedStyle: model.BlockContentText_Callout, pastedIcon: "B",
			rng:  model.Range{From: 0, To: 3},
			want: want{style: model.BlockContentText_Callout, text: "note", icon: "A"},
		},
		{
			name:        "a plain paragraph pasted over an empty block's text leaves its icon alone",
			targetStyle: model.BlockContentText_Paragraph, targetIcon: "A",
			pastedStyle: model.BlockContentText_Paragraph,
			rng:         model.Range{From: 0, To: 0},
			want:        want{style: model.BlockContentText_Paragraph, text: "note", icon: "A"},
		},
		{
			name:        "a block that stops being a callout stops carrying its icon",
			targetStyle: model.BlockContentText_Callout, targetText: "old", targetIcon: "A",
			pastedStyle: model.BlockContentText_Paragraph,
			rng:         model.Range{From: 0, To: 3},
			want:        want{style: model.BlockContentText_Paragraph, text: "note"},
		},
	} {
		for _, field := range []struct {
			name string
			get  func(*model.BlockContentText) string
			set  func(*model.BlockContentText, string)
		}{
			{
				name: "emoji",
				get:  func(c *model.BlockContentText) string { return c.IconEmoji },
				set:  func(c *model.BlockContentText, v string) { c.IconEmoji = v },
			},
			{
				name: "image",
				get:  func(c *model.BlockContentText) string { return c.IconImage },
				set:  func(c *model.BlockContentText, v string) { c.IconImage = v },
			},
		} {
			t.Run(tc.name+", "+field.name, func(t *testing.T) {
				// given
				target := textBlock("target", tc.targetText, tc.targetStyle)
				field.set(target.GetText(), tc.targetIcon)
				sb := smarttest.New("test")
				sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target"}}))
				sb.AddBlock(simple.New(target))
				cb := newFixture(t, sb)
				pasted := textBlock("p1", "note", tc.pastedStyle)
				field.set(pasted.GetText(), tc.pastedIcon)
				rng := tc.rng

				// when
				_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
					FocusedBlockId:    "target",
					SelectedTextRange: &rng,
					AnySlot:           []*model.Block{pasted},
				}, "")

				// then
				require.NoError(t, err)
				st := sb.NewState()
				childIds := st.Pick("test").Model().ChildrenIds
				require.Len(t, childIds, 1)
				b := st.Pick(childIds[0])
				require.NotNil(t, b)
				got := want{
					style: b.Model().GetText().Style,
					text:  b.Model().GetText().Text,
					icon:  field.get(b.Model().GetText()),
				}
				assert.Equal(t, tc.want, got)
				// the other field must not have been written on the way past
				other := b.Model().GetText().IconImage
				if field.name == "image" {
					other = b.Model().GetText().IconEmoji
				}
				assert.Empty(t, other, "the paste must not touch the other icon field")
			})
		}
	}
}

// reportedMark ends a renderTreeWithIds line whose block the paste returned in blockIds.
const reportedMark = " (reported)"

// renderTreeWithIds is renderTree with every line led by the block's id when the document
// held that block before the paste, and by "new" when the paste created it. Texts alone pass
// when a block is re-created under a fresh id with the same text, which is how GO-7647 lost
// children: the text moved on to a new block and the children went with the old one.
//
// Each line also spells out the block's marks, or a bookmark's URL, so that expected values
// are written down independently of the request: comparing against the marks the request was
// built from would pass even if the paste rewrote them in place. A line whose block is among
// the reported ids ends in reportedMark, so the expected tree says exactly which blocks the
// paste must report; assertReportedLiveInOrder covers their order.
func renderTreeWithIds(t *testing.T, sb *smarttest.SmartTest, known, reported []string) []string {
	t.Helper()
	st := sb.NewState()
	var out []string
	var walk func(ids []string, depth int)
	walk = func(ids []string, depth int) {
		for _, id := range ids {
			b := st.Pick(id)
			require.NotNil(t, b, "block %s is referenced but not in the document", id)
			line := fmt.Sprintf("%s%s %s", strings.Repeat("  ", depth), knownOrNew(id, known), describeBlock(b.Model()))
			if lo.Contains(reported, id) {
				line += reportedMark
			}
			out = append(out, line)
			walk(b.Model().ChildrenIds, depth+1)
		}
	}
	walk(st.Pick(st.RootId()).Model().ChildrenIds, 0)
	return out
}

// describeBlock renders a text block's style, text and marks, a bookmark's URL, and the
// content type of anything else.
func describeBlock(m *model.Block) string {
	if bookmark := m.GetBookmark(); bookmark != nil {
		return "Bookmark " + bookmark.Url
	}
	txt := m.GetText()
	if txt == nil {
		return fmt.Sprintf("%T", m.Content)
	}
	out := fmt.Sprintf("%s %s", txt.GetStyle(), txt.GetText())
	var marks []string
	for _, mark := range txt.GetMarks().GetMarks() {
		s := fmt.Sprintf("%s %d..%d", mark.Type, mark.Range.GetFrom(), mark.Range.GetTo())
		if mark.Param != "" {
			s += " " + mark.Param
		}
		marks = append(marks, s)
	}
	if len(marks) > 0 {
		out += " [" + strings.Join(marks, ", ") + "]"
	}
	return out
}

func knownOrNew(id string, known []string) string {
	if lo.Contains(known, id) {
		return id
	}
	return "new"
}

// reportedLines marks tree lines as reported, see renderTreeWithIds.
func reportedLines(lines ...string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		out = append(out, l+reportedMark)
	}
	return out
}

// assertReportedLiveInOrder checks that the returned block ids are live, each once, in the
// order a reader meets them.
func assertReportedLiveInOrder(t *testing.T, sb *smarttest.SmartTest, blockIds []string) {
	t.Helper()
	var liveReported []string
	for _, id := range liveIds(t, sb) {
		if lo.Contains(blockIds, id) {
			liveReported = append(liveReported, id)
		}
	}
	assert.Equal(t, liveReported, blockIds)
}

// flatLines joins groups of tree lines into one tree.
func flatLines(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// newParentPage builds a page with the focused block "p", which owns "c1" (with grandchild
// "g1") and "c2", followed by its sibling "after".
func newParentPage(style model.BlockContentTextStyle, txt string, marks []*model.BlockContentTextMark) *smarttest.SmartTest {
	sb := smarttest.New("test")
	sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text(txt,
				blockbuilder.ID("p"),
				blockbuilder.TextStyle(style),
				blockbuilder.TextMarks(model.BlockContentTextMarks{Marks: marks}),
				blockbuilder.Children(
					blockbuilder.Text("child one", blockbuilder.ID("c1"), blockbuilder.Children(
						blockbuilder.Text("grandchild", blockbuilder.ID("g1")),
					)),
					blockbuilder.Text("child two", blockbuilder.ID("c2")),
				),
			),
			blockbuilder.Text("after", blockbuilder.ID("after")),
		)))
	return sb
}

// newHeaderPage builds a page with a title, and a description when that is the block to
// focus, and gives the focused one the text.
func newHeaderPage(t *testing.T, focusedId, txt string) *smarttest.SmartTest {
	t.Helper()
	sb := smarttest.New("test")
	s := sb.NewState()
	template.InitTemplate(s, template.WithTitle)
	if focusedId == template.DescriptionBlockId {
		template.InitTemplate(s, template.WithForcedDescription)
	}
	s.Get(focusedId).(text.Block).SetText(txt, nil)
	_, _, err := state.ApplyState("", s, false)
	require.NoError(t, err)
	return sb
}

// GO-7647. A paste of two or more blocks at the very start of a block with text split the
// block there, which moved all of its text onto a fresh block below the paste and left the
// focused block empty. The empty block was then dropped, and everything nested under it went
// with it. Selecting text from the start of the block, up to the middle or all of it, and
// pasting over it emptied and dropped the block the same way.
//
// The caret at the start now leaves the focused block alone and puts the paste above it; a
// selection that ends in the middle of the text is cut first. A paste over the whole text
// writes the first pasted line into the block, the way a paste into an empty block of the
// same shape does, so the block keeps its id, style and children.
func TestPasteKeepsChildrenOfFocusedBlock(t *testing.T) {
	type slot struct {
		name  string
		apply func(req *pb.RpcBlockPasteRequest)
		// the pasted lines, in order
		lines []string
		// the first pasted line's marks, as describeBlock renders them
		firstMarks string
		// GO-250: plain paragraphs pasted as HTML take the style of the focused block
		takesFocusedStyle bool
	}
	// a line over the renderer's soft limit makes the line break after it start a new block
	longLine := strings.Repeat("a", anymark.TextBlockLengthSoftLimit+1)
	multiBlock := []slot{
		{
			name:  "text",
			apply: func(req *pb.RpcBlockPasteRequest) { req.TextSlot = "one\n\ntwo" },
			lines: []string{"one", "two"},
		},
		{
			name:              "html",
			apply:             func(req *pb.RpcBlockPasteRequest) { req.HtmlSlot = "<p>one</p><p>two</p>" },
			lines:             []string{"one", "two"},
			takesFocusedStyle: true,
		},
		{
			name: "blocks",
			apply: func(req *pb.RpcBlockPasteRequest) {
				first := textBlock("a1", "one", model.BlockContentText_Paragraph)
				first.GetText().Marks.Marks = []*model.BlockContentTextMark{
					{Range: &model.Range{From: 0, To: 2}, Type: model.BlockContentTextMark_Italic},
				}
				req.AnySlot = []*model.Block{first, textBlock("a2", "two", model.BlockContentText_Paragraph)}
			},
			lines:      []string{"one", "two"},
			firstMarks: " [Italic 0..2]",
		},
		{
			name:  "text with a line over the soft limit",
			apply: func(req *pb.RpcBlockPasteRequest) { req.TextSlot = longLine + "\nend" },
			lines: []string{longLine, "end"},
		},
	}
	singleBlock := []slot{
		{name: "single text", apply: func(req *pb.RpcBlockPasteRequest) { req.TextSlot = "one" }},
		{name: "single html", apply: func(req *pb.RpcBlockPasteRequest) { req.HtmlSlot = "<p>one</p>" }},
		{name: "single block", apply: func(req *pb.RpcBlockPasteRequest) {
			req.AnySlot = []*model.Block{textBlock("a1", "one", model.BlockContentText_Paragraph)}
		}},
	}
	known := []string{"p", "c1", "g1", "c2", "after"}
	children := []string{
		"  c1 Paragraph child one",
		"    g1 Paragraph grandchild",
		"  c2 Paragraph child two",
	}
	after := []string{"after Paragraph after"}

	type want struct {
		// the live document; lines of the blocks the paste reports end in reportedMark
		tree  []string
		caret int32
	}
	type testCase struct {
		name  string
		style model.BlockContentTextStyle
		// the focused block has no text, only its children
		emptyParent bool
		slot        slot
		rng         *model.Range
		want        want
	}
	var cases []testCase
	for _, style := range []model.BlockContentTextStyle{
		model.BlockContentText_Toggle,
		model.BlockContentText_Marked,
		model.BlockContentText_Paragraph,
	} {
		line := func(id string, style model.BlockContentTextStyle, text, marks string) string {
			return fmt.Sprintf("%s %s %s%s", id, style, text, marks)
		}
		focused := func(text, marks string) []string {
			return append([]string{line("p", style, text, marks)}, children...)
		}
		for _, sl := range multiBlock {
			pasteStyle := model.BlockContentText_Paragraph
			if sl.takesFocusedStyle {
				pasteStyle = style
			}
			first, last := sl.lines[0], sl.lines[len(sl.lines)-1]
			pasted := reportedLines(line("new", pasteStyle, first, sl.firstMarks), line("new", pasteStyle, last, ""))
			cases = append(cases,
				testCase{
					name: "caret at the start, " + sl.name, style: style, slot: sl, rng: rng(0, 0),
					want: want{tree: flatLines(pasted, focused("parent", " [Bold 0..3]"), after), caret: -1},
				},
				testCase{
					// the selected text is cut, and the block keeps the rest, its marks
					// shifted along with it
					name: "selection from the start to the middle, " + sl.name, style: style, slot: sl, rng: rng(0, 2),
					want: want{tree: flatLines(pasted, focused("rent", " [Bold 0..1]"), after), caret: -1},
				},
				testCase{
					name: "whole text selected, " + sl.name, style: style, slot: sl, rng: rng(0, 6),
					want: want{
						tree: flatLines(reportedLines(line("p", style, first, sl.firstMarks)), children,
							pasted[1:], after),
						caret: -1,
					},
				},
				testCase{
					// unchanged: the block keeps the text before the caret and its children,
					// and the text after the caret follows the paste. The caret is the zero
					// value singleRange has always left for a block it keeps.
					name: "caret later in the text, " + sl.name, style: style, slot: sl, rng: rng(3, 3),
					want: want{
						tree: flatLines(focused("par", " [Bold 0..3]"), pasted,
							[]string{line("new", style, "ent", "")}, after),
						caret: 0,
					},
				},
			)
		}
		for _, sl := range singleBlock {
			// unchanged: a single block goes into the focused block's text
			cases = append(cases, testCase{
				name: "caret at the start, " + sl.name, style: style, slot: sl, rng: rng(0, 0),
				want: want{tree: flatLines(focused("oneparent", " [Bold 3..6]"), after), caret: 3},
			})
		}
	}

	// A paste that starts with a block holding no text has nothing to write into the focused
	// block. Over the whole text, or into a block with no text to begin with, a block with
	// children is kept, empty, below the paste.
	bookmarkFirst := slot{
		name: "bookmark first",
		apply: func(req *pb.RpcBlockPasteRequest) {
			req.AnySlot = []*model.Block{
				blockbuilder.Bookmark("https://example.com/first").Block(),
				textBlock("a2", "two", model.BlockContentText_Paragraph),
			}
		},
	}
	for _, style := range []model.BlockContentTextStyle{
		model.BlockContentText_Toggle,
		model.BlockContentText_Marked,
		model.BlockContentText_Paragraph,
	} {
		above := func(focusedLine string) []string {
			return flatLines(
				reportedLines("new Bookmark https://example.com/first", "new Paragraph two"),
				[]string{fmt.Sprintf("p %s %s", style, focusedLine)},
				children, after)
		}
		cases = append(cases,
			testCase{
				name: "caret at the start, " + bookmarkFirst.name, style: style,
				slot: bookmarkFirst, rng: rng(0, 0),
				want: want{tree: above("parent [Bold 0..3]"), caret: -1},
			},
			testCase{
				name: "whole text selected, " + bookmarkFirst.name, style: style,
				slot: bookmarkFirst, rng: rng(0, 6),
				want: want{tree: above(""), caret: -1},
			},
			testCase{
				name: "empty block, " + bookmarkFirst.name, style: style, emptyParent: true,
				slot: bookmarkFirst, rng: rng(0, 0),
				want: want{tree: above(""), caret: -1},
			},
		)
	}

	// A first pasted block with a subtree of its own, over the whole text of a block that has
	// children too. As for an empty block (GO-7518), the pasted subtree goes in front of the
	// block's own children: the selection sat in the block's text, above everything nested
	// under it. A heading cannot own children, so there the pasted subtree follows the block.
	nested := slot{
		name: "nested blocks",
		apply: func(req *pb.RpcBlockPasteRequest) {
			head := textBlock("a1", "head", model.BlockContentText_Toggle)
			head.ChildrenIds = []string{"a2"}
			child := textBlock("a2", "nested child", model.BlockContentText_Paragraph)
			child.ChildrenIds = []string{"a3"}
			req.AnySlot = []*model.Block{
				head, child,
				textBlock("a3", "nested grandchild", model.BlockContentText_Paragraph),
				textBlock("a4", "body", model.BlockContentText_Paragraph),
			}
		},
	}
	cases = append(cases,
		testCase{
			name: "whole text selected, " + nested.name, style: model.BlockContentText_Toggle,
			slot: nested, rng: rng(0, 6),
			want: want{
				tree: flatLines(reportedLines(
					"p Toggle head",
					"  new Paragraph nested child",
					"    new Paragraph nested grandchild",
				), children, reportedLines("new Paragraph body"), after),
				caret: -1,
			},
		},
		testCase{
			name: "whole text selected, " + nested.name, style: model.BlockContentText_Header1,
			slot: nested, rng: rng(0, 6),
			want: want{
				tree: flatLines(reportedLines("p Header1 head"), children, reportedLines(
					"new Paragraph nested child",
					"  new Paragraph nested grandchild",
					"new Paragraph body",
				), after),
				caret: -1,
			},
		},
	)

	for _, tc := range cases {
		t.Run(tc.style.String()+", "+tc.name, func(t *testing.T) {
			// given
			sb := newParentPage(tc.style, "parent", []*model.BlockContentTextMark{
				{Range: &model.Range{From: 0, To: 3}, Type: model.BlockContentTextMark_Bold},
			})
			if tc.emptyParent {
				sb = newParentPage(tc.style, "", nil)
			}
			cb := newFixture(t, sb)
			req := &pb.RpcBlockPasteRequest{FocusedBlockId: "p", SelectedTextRange: tc.rng}
			tc.slot.apply(req)

			// when
			blockIds, _, caret, _, err := cb.Paste(nil, req, "")

			// then
			require.NoError(t, err)
			got := want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret}
			assert.Equal(t, tc.want, got)
			assertReportedLiveInOrder(t, sb, blockIds)
		})
	}
}

// The focused block is nested: the second of three list items under a toggle. Everything the
// paste does at the start of its text happens among the toggle's children, in its place.
func TestPasteFromStartOfNestedBlock(t *testing.T) {
	known := []string{"list", "i1", "i2", "i3", "after"}
	type want struct {
		tree  []string
		caret int32
	}
	for _, tc := range []struct {
		name string
		rng  *model.Range
		want want
	}{
		{
			name: "caret at the start",
			rng:  rng(0, 0),
			want: want{tree: flatLines(
				[]string{"list Toggle list", "  i1 Marked item one"},
				reportedLines("  new Paragraph one", "  new Paragraph two"),
				[]string{"  i2 Marked item two", "  i3 Marked item three", "after Paragraph after"},
			), caret: -1},
		},
		{
			name: "selection from the start to the middle",
			rng:  rng(0, 5),
			want: want{tree: flatLines(
				[]string{"list Toggle list", "  i1 Marked item one"},
				reportedLines("  new Paragraph one", "  new Paragraph two"),
				[]string{"  i2 Marked two", "  i3 Marked item three", "after Paragraph after"},
			), caret: -1},
		},
		{
			// the item has no children, so the pasted blocks replace it, as on develop
			name: "whole text selected",
			rng:  rng(0, 8),
			want: want{tree: flatLines(
				[]string{"list Toggle list", "  i1 Marked item one"},
				reportedLines("  new Paragraph one", "  new Paragraph two"),
				[]string{"  i3 Marked item three", "after Paragraph after"},
			), caret: -1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := smarttest.New("test")
			sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
				blockbuilder.ID("root"),
				blockbuilder.Children(
					blockbuilder.Text("list", blockbuilder.ID("list"),
						blockbuilder.TextStyle(model.BlockContentText_Toggle),
						blockbuilder.Children(
							blockbuilder.Text("item one", blockbuilder.ID("i1"), blockbuilder.TextStyle(model.BlockContentText_Marked)),
							blockbuilder.Text("item two", blockbuilder.ID("i2"), blockbuilder.TextStyle(model.BlockContentText_Marked)),
							blockbuilder.Text("item three", blockbuilder.ID("i3"), blockbuilder.TextStyle(model.BlockContentText_Marked)),
						),
					),
					blockbuilder.Text("after", blockbuilder.ID("after")),
				)))
			cb := newFixture(t, sb)

			// when
			blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "i2",
				SelectedTextRange: tc.rng,
				AnySlot: []*model.Block{
					textBlock("a1", "one", model.BlockContentText_Paragraph),
					textBlock("a2", "two", model.BlockContentText_Paragraph),
				},
			}, "")

			// then
			require.NoError(t, err)
			got := want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret}
			assert.Equal(t, tc.want, got)
			assertReportedLiveInOrder(t, sb, blockIds)
		})
	}
}

// A range outside the focused block's text is rejected, whichever branch of singleRange it
// would otherwise reach, and the document is left alone. GO-7647 made the caret-at-start
// branch return before RangeSplit, which is what used to reject it.
//
// An HTML paste that fails is retried from the text slot, and with an empty text slot that
// retry did nothing and reported success, so the range error never reached the caller. A
// range error is not retried.
func TestPasteRejectsInvalidRange(t *testing.T) {
	known := []string{"p", "c1", "g1", "c2", "after"}
	for _, r := range []model.Range{
		{From: 0, To: -1},
		{From: -1, To: 0},
		{From: -1, To: -1},
		{From: 4, To: 2},
		{From: 0, To: 7},
		{From: 7, To: 7},
	} {
		for _, sl := range []struct {
			name  string
			apply func(req *pb.RpcBlockPasteRequest)
		}{
			{name: "blocks", apply: func(req *pb.RpcBlockPasteRequest) {
				req.AnySlot = []*model.Block{
					textBlock("a1", "one", model.BlockContentText_Paragraph),
					textBlock("a2", "two", model.BlockContentText_Paragraph),
				}
			}},
			{name: "html only", apply: func(req *pb.RpcBlockPasteRequest) {
				req.HtmlSlot = "<p>one</p><p>two</p>"
			}},
		} {
			t.Run(fmt.Sprintf("%d..%d, %s", r.From, r.To, sl.name), func(t *testing.T) {
				// given
				sb := newParentPage(model.BlockContentText_Toggle, "parent", nil)
				want := renderTreeWithIds(t, sb, known, nil)
				cb := newFixture(t, sb)
				rng := r
				req := &pb.RpcBlockPasteRequest{FocusedBlockId: "p", SelectedTextRange: &rng}
				sl.apply(req)

				// when
				_, _, _, _, err := cb.Paste(nil, req, "")

				// then
				require.ErrorIs(t, err, text.ErrOutOfRange)
				assert.Equal(t, want, renderTreeWithIds(t, sb, known, nil), "a rejected paste must leave the document alone")
			})
		}
	}
}

// A title or description takes the text of the first pasted block, and the block itself is
// unlinked from the paste. State.Unlink leaves its children unreachable, so a copied toggle
// with anything nested under it lost all of it. A header block cannot own children, so they
// land below the header, in their order, ahead of the rest of the paste.
//
// The caret is the zero value the header branch has always left, pinned here as unchanged.
func TestPasteIntoHeaderKeepsChildrenOfFirstPastedBlock(t *testing.T) {
	pasteBlocks := func() []*model.Block {
		plan := textBlock("plan", "Plan", model.BlockContentText_Toggle)
		plan.ChildrenIds = []string{"budget"}
		budget := textBlock("budget", "Budget", model.BlockContentText_Paragraph)
		budget.ChildrenIds = []string{"detail"}
		return []*model.Block{
			plan, budget,
			textBlock("detail", "Detail", model.BlockContentText_Paragraph),
			textBlock("next", "Next", model.BlockContentText_Paragraph),
		}
	}
	pasted := reportedLines(
		"new Paragraph Budget",
		"  new Paragraph Detail",
		"new Paragraph Next",
	)
	type want struct {
		tree  []string
		caret int32
	}
	for _, tc := range []struct {
		name      string
		focusedId string
		text      string
		want      want
	}{
		{
			name:      "empty title",
			focusedId: template.TitleBlockId,
			want: want{tree: flatLines([]string{
				"header *model.BlockContentOfLayout",
				"  title Title Plan",
			}, pasted)},
		},
		{
			// the title's own text moves to a block of its own below the paste, as before
			name:      "title with text, caret at the start",
			focusedId: template.TitleBlockId,
			text:      "Draft",
			want: want{tree: flatLines([]string{
				"header *model.BlockContentOfLayout",
				"  title Title Plan",
			}, pasted, []string{"new Title Draft"})},
		},
		{
			name:      "empty description",
			focusedId: template.DescriptionBlockId,
			want: want{tree: flatLines([]string{
				"header *model.BlockContentOfLayout",
				"  title Title ",
				"  description Description Plan",
			}, pasted)},
		},
		{
			name:      "description with text, caret at the start",
			focusedId: template.DescriptionBlockId,
			text:      "Draft",
			want: want{tree: flatLines([]string{
				"header *model.BlockContentOfLayout",
				"  title Title ",
				"  description Description Plan",
			}, pasted, []string{"new Description Draft"})},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := newHeaderPage(t, tc.focusedId, tc.text)
			known := []string{template.HeaderLayoutId, template.TitleBlockId, template.DescriptionBlockId}
			cb := newFixture(t, sb)

			// when
			blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    tc.focusedId,
				SelectedTextRange: rng(0, 0),
				AnySlot:           pasteBlocks(),
			}, "")

			// then
			require.NoError(t, err)
			got := want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret}
			assert.Equal(t, tc.want, got)
			assertReportedLiveInOrder(t, sb, blockIds)
		})
	}
}

// A paste over the whole text of a block without children replaces the block with the pasted
// blocks, exactly as develop does: there are no children to keep, and the pasted blocks keep
// their own style and state. Only a block with children is kept and takes the first line
// (see TestPasteKeepsChildrenOfFocusedBlock).
func TestPasteOverWholeTextOfChildlessBlock(t *testing.T) {
	type want struct {
		tree  []string
		caret int32
		// the settings of the block that holds the first pasted line
		checked      bool
		bgColor      string
		lang         string
		restrictions model.BlockRestrictions
	}
	twoParagraphs := func() []*model.Block {
		return []*model.Block{
			textBlock("a1", "first", model.BlockContentText_Paragraph),
			textBlock("a2", "second", model.BlockContentText_Paragraph),
		}
	}
	replaced := flatLines(
		reportedLines("new Paragraph first", "new Paragraph second"),
		[]string{"after Paragraph after"})
	for _, tc := range []struct {
		name   string
		target func() *model.Block
		paste  func() []*model.Block
		want   want
	}{
		{
			name:   "toggle",
			target: func() *model.Block { return textBlock("target", "existing", model.BlockContentText_Toggle) },
			paste:  twoParagraphs,
			want:   want{tree: replaced, caret: -1},
		},
		{
			name: "checked checkbox",
			target: func() *model.Block {
				b := textBlock("target", "existing", model.BlockContentText_Checkbox)
				b.GetText().Checked = true
				return b
			},
			paste: twoParagraphs,
			want:  want{tree: replaced, caret: -1},
		},
		{
			name: "paragraph with a background color",
			target: func() *model.Block {
				b := textBlock("target", "existing", model.BlockContentText_Paragraph)
				b.BackgroundColor = "blue"
				return b
			},
			paste: twoParagraphs,
			want:  want{tree: replaced, caret: -1},
		},
		{
			// the pasted todo lands as it was copied, style and checked state included
			name: "paragraph with a background color, replaced by a checked todo",
			target: func() *model.Block {
				b := textBlock("target", "existing", model.BlockContentText_Paragraph)
				b.BackgroundColor = "blue"
				return b
			},
			paste: func() []*model.Block {
				todo := textBlock("a1", "done", model.BlockContentText_Checkbox)
				todo.GetText().Checked = true
				return []*model.Block{todo, textBlock("a2", "second", model.BlockContentText_Paragraph)}
			},
			want: want{
				tree: flatLines(
					reportedLines("new Checkbox done", "new Paragraph second"),
					[]string{"after Paragraph after"}),
				caret:   -1,
				checked: true,
			},
		},
		{
			name: "paragraph with a field",
			target: func() *model.Block {
				b := textBlock("target", "existing", model.BlockContentText_Paragraph)
				b.Fields = &types.Struct{Fields: map[string]*types.Value{"lang": pbtypes.String("go")}}
				return b
			},
			paste: twoParagraphs,
			want:  want{tree: replaced, caret: -1},
		},
		{
			name: "paragraph with a restriction",
			target: func() *model.Block {
				b := textBlock("target", "existing", model.BlockContentText_Paragraph)
				b.Restrictions = &model.BlockRestrictions{Drag: true}
				return b
			},
			paste: twoParagraphs,
			want:  want{tree: replaced, caret: -1},
		},
		{
			name:   "plain paragraph",
			target: func() *model.Block { return textBlock("target", "existing", model.BlockContentText_Paragraph) },
			paste:  twoParagraphs,
			want:   want{tree: replaced, caret: -1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			target := tc.target()
			target.GetText().Marks.Marks = []*model.BlockContentTextMark{
				{Range: &model.Range{From: 0, To: 3}, Type: model.BlockContentTextMark_Bold},
			}
			sb := smarttest.New("test")
			sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target", "after"}}))
			sb.AddBlock(simple.New(target))
			sb.AddBlock(simple.New(textBlock("after", "after", model.BlockContentText_Paragraph)))
			known := []string{"target", "after"}
			cb := newFixture(t, sb)

			// when
			blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "target",
				SelectedTextRange: rng(0, 8),
				AnySlot:           tc.paste(),
			}, "")

			// then
			require.NoError(t, err)
			st := sb.NewState()
			first := st.Pick(st.Pick(st.RootId()).Model().ChildrenIds[0]).Model()
			var restrictions model.BlockRestrictions
			if first.Restrictions != nil {
				restrictions = *first.Restrictions
			}
			got := want{
				tree:         renderTreeWithIds(t, sb, known, blockIds),
				caret:        caret,
				checked:      first.GetText().GetChecked(),
				bgColor:      first.BackgroundColor,
				lang:         pbtypes.GetString(first.Fields, "lang"),
				restrictions: restrictions,
			}
			assert.Equal(t, tc.want, got)
			assertReportedLiveInOrder(t, sb, blockIds)
		})
	}
}

// Ranges count UTF-16 units, as the clients send them: the emoji below is two units long, so
// the text is three. A selection up to the end of the emoji cuts it and leaves "a" on the
// focused block; a selection of all three units is the whole-text case. One mark crosses the
// cut and one follows it, and both must end up on "a".
func TestPasteFromStartCountsUTF16Units(t *testing.T) {
	known := []string{"p", "c1", "g1", "c2", "after"}
	children := []string{
		"  c1 Paragraph child one",
		"    g1 Paragraph grandchild",
		"  c2 Paragraph child two",
	}
	type want struct {
		tree  []string
		caret int32
	}
	for _, tc := range []struct {
		name string
		rng  *model.Range
		want want
	}{
		{
			name: "selection up to the end of the emoji",
			rng:  rng(0, 2),
			want: want{tree: flatLines(
				reportedLines("new Paragraph one", "new Paragraph two"),
				[]string{"p Toggle a [Italic 0..1, Bold 0..1]"},
				children, []string{"after Paragraph after"},
			), caret: -1},
		},
		{
			name: "selection over the whole text",
			rng:  rng(0, 3),
			want: want{tree: flatLines(
				reportedLines("p Toggle one"), children,
				reportedLines("new Paragraph two"), []string{"after Paragraph after"},
			), caret: -1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := newParentPage(model.BlockContentText_Toggle, "\U0001F600a", []*model.BlockContentTextMark{
				{Range: &model.Range{From: 0, To: 3}, Type: model.BlockContentTextMark_Bold},
				{Range: &model.Range{From: 2, To: 3}, Type: model.BlockContentTextMark_Italic},
			})
			cb := newFixture(t, sb)

			// when
			blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "p",
				SelectedTextRange: tc.rng,
				AnySlot: []*model.Block{
					textBlock("a1", "one", model.BlockContentText_Paragraph),
					textBlock("a2", "two", model.BlockContentText_Paragraph),
				},
			}, "")

			// then
			require.NoError(t, err)
			got := want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret}
			assert.Equal(t, tc.want, got)
			assertReportedLiveInOrder(t, sb, blockIds)
		})
	}
}

// The description is a header block, which GO-7647 leaves out: a selection from its start to
// the middle of its text still goes the header way. The description takes the first pasted
// line, and the rest of the paste and of its own text follow the header. The caret is the
// zero value the header branch has always left.
func TestPasteIntoDescriptionFromStartIsUnchanged(t *testing.T) {
	// given
	sb := newHeaderPage(t, template.DescriptionBlockId, "parent")
	known := []string{template.HeaderLayoutId, template.TitleBlockId, template.DescriptionBlockId}
	cb := newFixture(t, sb)
	type want struct {
		tree  []string
		caret int32
	}
	wantResult := want{tree: flatLines([]string{
		"header *model.BlockContentOfLayout",
		"  title Title ",
		"  description Description first",
	}, reportedLines("new Paragraph second"), []string{"new Description rent"})}

	// when
	blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    template.DescriptionBlockId,
		SelectedTextRange: rng(0, 2),
		AnySlot: []*model.Block{
			textBlock("a1", "first", model.BlockContentText_Paragraph),
			textBlock("a2", "second", model.BlockContentText_Paragraph),
		},
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, wantResult, want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret})
	assertReportedLiveInOrder(t, sb, blockIds)
}

// A paste over the whole text of a block with children writes the first pasted line into the
// block (GO-7647). Doing that with Text.SetText normalizes link targets, which turned a
// relative "guide.md" into "http://guide.md", where develop kept it as written: the pasted
// block used to land on its own. The line keeps its marks as they were parsed.
func TestPasteKeepsRelativeLinkTargets(t *testing.T) {
	// given
	sb := smarttest.New("test")
	sb.Doc = testutil.BuildStateFromAST(blockbuilder.Root(
		blockbuilder.ID("root"),
		blockbuilder.Children(
			blockbuilder.Text("old", blockbuilder.ID("p"),
				blockbuilder.TextStyle(model.BlockContentText_Quote),
				blockbuilder.Children(blockbuilder.Text("child", blockbuilder.ID("c1"))),
			),
			blockbuilder.Text("after", blockbuilder.ID("after")),
		)))
	known := []string{"p", "c1", "after"}
	cb := newFixture(t, sb)
	type want struct {
		tree  []string
		caret int32
	}
	wantResult := want{tree: flatLines(
		reportedLines("p Quote See guide [Link 4..9 guide.md]"),
		[]string{"  c1 Paragraph child"},
		reportedLines("new Paragraph Next"),
		[]string{"after Paragraph after"},
	), caret: -1}

	// when
	blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "p",
		SelectedTextRange: rng(0, 3),
		TextSlot:          "See [guide](guide.md)\n\nNext",
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, wantResult, want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret})
	assertReportedLiveInOrder(t, sb, blockIds)
}

// A copied block can arrive bound to a detail, and is then built as a details-bound text
// block. Writing its line into a focused block that has children, which keeps the block, must
// work from its model like any other pasted block's: Text.Merge, for one, refuses anything
// but a plain text block.
func TestPasteOverWholeTextWithDetailBoundFirstBlock(t *testing.T) {
	// given
	sb := newParentPage(model.BlockContentText_Toggle, "parent", nil)
	known := []string{"p", "c1", "g1", "c2", "after"}
	first := textBlock("a1", "one", model.BlockContentText_Checkbox)
	first.Fields = &types.Struct{Fields: map[string]*types.Value{
		text.DetailsKeyFieldName: pbtypes.StringList([]string{"", "done"}),
	}}
	cb := newFixture(t, sb)
	want := flatLines(reportedLines("p Toggle one"), []string{
		"  c1 Paragraph child one",
		"    g1 Paragraph grandchild",
		"  c2 Paragraph child two",
	}, reportedLines("new Paragraph two"), []string{"after Paragraph after"})

	// when
	blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "p",
		SelectedTextRange: rng(0, 6),
		AnySlot:           []*model.Block{first, textBlock("a2", "two", model.BlockContentText_Paragraph)},
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, want, renderTreeWithIds(t, sb, known, blockIds))
	assertReportedLiveInOrder(t, sb, blockIds)
}

// Header blocks are recognized by id, and a description stored with the Paragraph style is
// still one. Its style would let it own children, so the children of the first pasted block
// were nested under it, and hiding the description, which unlinks it, then took them out of
// the document. Pasted children never go under a header block, whatever its style.
func TestPasteIntoParagraphStyledDescriptionKeepsChildrenOut(t *testing.T) {
	// given
	sb := newHeaderPage(t, template.DescriptionBlockId, "")
	s := sb.NewState()
	s.Get(template.DescriptionBlockId).Model().GetText().Style = model.BlockContentText_Paragraph
	_, _, err := state.ApplyState("", s, false)
	require.NoError(t, err)
	known := []string{template.HeaderLayoutId, template.TitleBlockId, template.DescriptionBlockId}
	plan := textBlock("plan", "Plan", model.BlockContentText_Toggle)
	plan.ChildrenIds = []string{"budget"}
	budget := textBlock("budget", "Budget", model.BlockContentText_Paragraph)
	budget.ChildrenIds = []string{"detail"}
	cb := newFixture(t, sb)
	pasted := reportedLines(
		"new Paragraph Budget",
		"  new Paragraph Detail",
		"new Paragraph Next",
	)
	want := flatLines([]string{
		"header *model.BlockContentOfLayout",
		"  title Title ",
		"  description Paragraph Plan",
	}, pasted)
	wantAfterHiding := flatLines([]string{
		"header *model.BlockContentOfLayout",
		"  title Title ",
	}, pasted)

	// when
	blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    template.DescriptionBlockId,
		SelectedTextRange: rng(0, 0),
		AnySlot: []*model.Block{
			plan, budget,
			textBlock("detail", "Detail", model.BlockContentText_Paragraph),
			textBlock("next", "Next", model.BlockContentText_Paragraph),
		},
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, want, renderTreeWithIds(t, sb, known, blockIds))
	assertReportedLiveInOrder(t, sb, blockIds)

	// and the pasted subtree outlives the description
	s = sb.NewState()
	s.Unlink(template.DescriptionBlockId)
	_, _, err = state.ApplyState("", s, false)
	require.NoError(t, err)
	assert.Equal(t, wantAfterHiding, renderTreeWithIds(t, sb, known, blockIds))
}

// An HTML paste that fails is retried from the text slot. pasteHtml had already put the HTML
// blocks into AnySlot, and pasteText adds its own to whatever AnySlot holds, so the retry
// pasted both. At the start of an edit-restricted block the inline HTML paste is rejected,
// while the retry, two blocks now, went above the block untouched and succeeded with the line
// in twice. The retry starts from the text slot alone.
func TestPasteRetryAfterHtmlFailureStartsFromText(t *testing.T) {
	// given
	target := textBlock("target", "existing", model.BlockContentText_Paragraph)
	target.Restrictions = &model.BlockRestrictions{Edit: true}
	sb := smarttest.New("test")
	sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"target", "after"}}))
	sb.AddBlock(simple.New(target))
	sb.AddBlock(simple.New(textBlock("after", "after", model.BlockContentText_Paragraph)))
	known := []string{"target", "after"}
	want := renderTreeWithIds(t, sb, known, nil)
	cb := newFixture(t, sb)

	// when
	_, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "target",
		SelectedTextRange: rng(0, 0),
		HtmlSlot:          "<p>one</p>",
		TextSlot:          "one",
	}, "")

	// then
	require.ErrorIs(t, err, state.ErrRestricted)
	assert.Equal(t, want, renderTreeWithIds(t, sb, known, nil), "a rejected paste must leave the document alone")
}

// A copied toggle with only a child, and nothing after it, pasted into an empty title: the
// title takes the toggle's text, and the child, the whole rest of the paste, lands below the
// header and is reported under its live id.
func TestPasteIntoTitleKeepsOnlyChildOfFirstPastedBlock(t *testing.T) {
	// given
	sb := newHeaderPage(t, template.TitleBlockId, "")
	known := []string{template.HeaderLayoutId, template.TitleBlockId}
	plan := textBlock("plan", "Plan", model.BlockContentText_Toggle)
	plan.ChildrenIds = []string{"budget"}
	cb := newFixture(t, sb)
	want := flatLines([]string{
		"header *model.BlockContentOfLayout",
		"  title Title Plan",
	}, reportedLines("new Paragraph Budget"))

	// when
	blockIds, _, _, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    template.TitleBlockId,
		SelectedTextRange: rng(0, 0),
		AnySlot:           []*model.Block{plan, textBlock("budget", "Budget", model.BlockContentText_Paragraph)},
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, want, renderTreeWithIds(t, sb, known, blockIds))
	rootChildren := sb.NewState().Pick(sb.RootId()).Model().ChildrenIds
	require.Len(t, rootChildren, 2)
	assert.Equal(t, []string{rootChildren[1]}, blockIds, "the live id of Budget must be returned")
}

// A selection from the start to the middle of a plain paragraph without children: the
// selected text is cut, the paragraph keeps its id and the rest of its text, and the three
// pasted paragraphs go above it, each reported once, in order.
func TestPasteOverStartOfChildlessParagraph(t *testing.T) {
	// given
	sb := smarttest.New("test")
	sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"p", "after"}}))
	sb.AddBlock(simple.New(textBlock("p", "parent", model.BlockContentText_Paragraph)))
	sb.AddBlock(simple.New(textBlock("after", "after", model.BlockContentText_Paragraph)))
	known := []string{"p", "after"}
	cb := newFixture(t, sb)
	want := flatLines(
		reportedLines("new Paragraph one", "new Paragraph two", "new Paragraph three"),
		[]string{"p Paragraph rent", "after Paragraph after"},
	)

	// when
	blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "p",
		SelectedTextRange: rng(0, 2),
		AnySlot: []*model.Block{
			textBlock("a1", "one", model.BlockContentText_Paragraph),
			textBlock("a2", "two", model.BlockContentText_Paragraph),
			textBlock("a3", "three", model.BlockContentText_Paragraph),
		},
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, want, renderTreeWithIds(t, sb, known, blockIds))
	assert.EqualValues(t, -1, caret)
	rootChildren := sb.NewState().Pick(sb.RootId()).Model().ChildrenIds
	require.Len(t, rootChildren, 5)
	assert.Equal(t, rootChildren[:3], blockIds, "the three pasted ids, in order")
	assert.Equal(t, "p", rootChildren[3], "the paragraph keeps its id")
}

// A paste into an empty block that holds a style of its own writes the first pasted line into
// it with SetText, as develop does, and SetText keeps a zero-width mark: an empty line that
// was bold when copied is still bold, so typing into it continues in bold. Writing the line
// with RangeTextPaste instead, as the whole-text path does, would drop that mark.
func TestPasteIntoEmptyBlockKeepsZeroWidthMarkOfFirstLine(t *testing.T) {
	// given
	sb := smarttest.New("test")
	sb.AddBlock(simple.New(&model.Block{Id: "test", ChildrenIds: []string{"p", "after"}}))
	sb.AddBlock(simple.New(textBlock("p", "", model.BlockContentText_Toggle)))
	sb.AddBlock(simple.New(textBlock("after", "after", model.BlockContentText_Paragraph)))
	known := []string{"p", "after"}
	first := textBlock("a1", "", model.BlockContentText_Paragraph)
	first.GetText().Marks.Marks = []*model.BlockContentTextMark{
		{Range: &model.Range{From: 0, To: 0}, Type: model.BlockContentTextMark_Bold},
	}
	cb := newFixture(t, sb)
	type want struct {
		tree  []string
		caret int32
	}
	// the empty block takes the line and is then forked to a fresh id
	wantResult := want{tree: flatLines(
		reportedLines("new Toggle  [Bold 0..0]", "new Paragraph two"),
		[]string{"after Paragraph after"},
	), caret: -1}

	// when
	blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "p",
		SelectedTextRange: rng(0, 0),
		AnySlot:           []*model.Block{first, textBlock("a2", "two", model.BlockContentText_Paragraph)},
	}, "")

	// then
	require.NoError(t, err)
	assert.Equal(t, wantResult, want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret})
	assertReportedLiveInOrder(t, sb, blockIds)
}

// Over the whole text of a block with children, the first pasted line is written into the
// block without taking the pasted block's style: a paragraph with children that takes the
// line of a checked todo stays an unchecked paragraph, with its id and children.
func TestPasteOverWholeTextOfParagraphWithChildrenKeepsItsStyle(t *testing.T) {
	// given
	sb := newParentPage(model.BlockContentText_Paragraph, "parent", nil)
	known := []string{"p", "c1", "g1", "c2", "after"}
	todo := textBlock("a1", "done", model.BlockContentText_Checkbox)
	todo.GetText().Checked = true
	cb := newFixture(t, sb)
	type want struct {
		tree    []string
		caret   int32
		checked bool
	}
	wantResult := want{tree: flatLines(
		reportedLines("p Paragraph done"),
		[]string{
			"  c1 Paragraph child one",
			"    g1 Paragraph grandchild",
			"  c2 Paragraph child two",
		},
		reportedLines("new Paragraph second"),
		[]string{"after Paragraph after"},
	), caret: -1}

	// when
	blockIds, _, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
		FocusedBlockId:    "p",
		SelectedTextRange: rng(0, 6),
		AnySlot:           []*model.Block{todo, textBlock("a2", "second", model.BlockContentText_Paragraph)},
	}, "")

	// then
	require.NoError(t, err)
	got := want{
		tree:    renderTreeWithIds(t, sb, known, blockIds),
		caret:   caret,
		checked: sb.NewState().Pick("p").Model().GetText().GetChecked(),
	}
	assert.Equal(t, wantResult, got)
	assertReportedLiveInOrder(t, sb, blockIds)
}

// A paste of a single block that holds no text, into an empty block with children, has
// nothing to write into the block, so the block is kept with its children and the pasted
// block goes above it. This holds for any block without text, not only a bookmark.
func TestPasteSingleNonTextBlockIntoEmptyBlockWithChildren(t *testing.T) {
	const fileURL = "https://example.com/picture.png"
	known := []string{"p", "c1", "g1", "c2", "after"}
	type want struct {
		tree    []string
		caret   int32
		uploads []pb.RpcBlockUploadRequest
	}
	for _, tc := range []struct {
		name  string
		block func() *model.Block
		// the line describeBlock renders for the pasted block
		line string
		// whether the pasted block asks for an upload of fileURL
		uploads bool
	}{
		{
			name: "divider",
			block: func() *model.Block {
				return &model.Block{Content: &model.BlockContentOfDiv{Div: &model.BlockContentDiv{}}}
			},
			line: "new *model.BlockContentOfDiv",
		},
		{
			name: "file with a URL",
			block: func() *model.Block {
				return &model.Block{Content: &model.BlockContentOfFile{File: &model.BlockContentFile{
					Name:  fileURL,
					State: model.BlockContentFile_Empty,
					Type:  model.BlockContentFile_Image,
				}}}
			},
			line:    "new *model.BlockContentOfFile",
			uploads: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			sb := newParentPage(model.BlockContentText_Toggle, "", nil)
			cb := newFixture(t, sb)

			// when
			blockIds, uploads, caret, _, err := cb.Paste(nil, &pb.RpcBlockPasteRequest{
				FocusedBlockId:    "p",
				SelectedTextRange: rng(0, 0),
				AnySlot:           []*model.Block{tc.block()},
			}, "")

			// then
			require.NoError(t, err)
			require.Len(t, blockIds, 1)
			wantResult := want{tree: flatLines(reportedLines(tc.line), []string{
				"p Toggle ",
				"  c1 Paragraph child one",
				"    g1 Paragraph grandchild",
				"  c2 Paragraph child two",
				"after Paragraph after",
			}), caret: -1}
			if tc.uploads {
				wantResult.uploads = []pb.RpcBlockUploadRequest{{
					ContextId: sb.NewState().RootId(),
					BlockId:   blockIds[0],
					Url:       fileURL,
				}}
			}
			got := want{tree: renderTreeWithIds(t, sb, known, blockIds), caret: caret, uploads: uploads}
			assert.Equal(t, wantResult, got)
			assertReportedLiveInOrder(t, sb, blockIds)
		})
	}
}
