package anymark

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

type wantMark struct {
	Type  model.BlockContentTextMarkType
	From  int32
	To    int32
	Param string
}

type wantTextBlock struct {
	Style model.BlockContentTextStyle
	Text  string
	Marks []wantMark
}

func textBlocksOf(blocks []*model.Block) []wantTextBlock {
	var res []wantTextBlock
	for _, b := range blocks {
		t := b.GetText()
		if t == nil {
			continue
		}
		var marks []wantMark
		for _, m := range t.GetMarks().GetMarks() {
			marks = append(marks, wantMark{Type: m.Type, From: m.Range.From, To: m.Range.To, Param: m.Param})
		}
		res = append(res, wantTextBlock{Style: t.Style, Text: t.Text, Marks: marks})
	}
	return res
}

func paragraph(text string, marks ...wantMark) []wantTextBlock {
	return []wantTextBlock{{Style: model.BlockContentText_Paragraph, Text: text, Marks: marks}}
}

func bold(from, to int32) wantMark {
	return wantMark{Type: model.BlockContentTextMark_Bold, From: from, To: to}
}

func italic(from, to int32) wantMark {
	return wantMark{Type: model.BlockContentTextMark_Italic, From: from, To: to}
}

func link(from, to int32, url string) wantMark {
	return wantMark{Type: model.BlockContentTextMark_Link, From: from, To: to, Param: url}
}

func underline(from, to int32) wantMark {
	return wantMark{Type: model.BlockContentTextMark_Underscored, From: from, To: to}
}

// The renderer keeps a stack of mark starts; AddMark must pop the start whether
// the mark is kept (paragraph, no open block) or dropped (heading), otherwise
// the enclosing mark reads the start of the mark nested inside it.
func TestBlocksRendererAddMarkPopsMarkStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(r *blocksRenderer)
	}{
		{
			name: "paragraph",
			open: func(r *blocksRenderer) { r.OpenNewTextBlock(model.BlockContentText_Paragraph, nil) },
		},
		{
			name: "heading, where the mark is dropped",
			open: func(r *blocksRenderer) { r.OpenNewTextBlock(model.BlockContentText_Header1, nil) },
		},
		{
			name: "no open block",
			open: func(r *blocksRenderer) {},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			r := newBlocksRenderer("", nil, false)
			tc.open(r)
			r.AddTextToBuffer("a ")
			r.SetMarkStart()
			r.AddTextToBuffer("b ")
			r.SetMarkStart()
			r.AddTextToBuffer("c")

			// when
			r.AddMark(model.BlockContentTextMark{
				Range: &model.Range{From: int32(r.GetMarkStart()), To: 5},
				Type:  model.BlockContentTextMark_Italic,
			})

			// then
			assert.Equal(t, 2, r.GetMarkStart())
		})
	}
}

func TestRawUnderlineMarks(t *testing.T) {
	t.Run("markdown", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			md   string
			want []wantTextBlock
		}{
			{
				name: "closing tag without an opening one inside bold",
				md:   "pre **a</u>b**",
				want: paragraph("pre ab", bold(4, 6)),
			},
			{
				name: "underline crossing bold",
				md:   "p **a <u>b** c</u>",
				want: paragraph("p a b c", bold(2, 5), underline(4, 7)),
			},
			{
				name: "opening tag without a closing one inside bold",
				md:   "**a <u>b** c",
				want: paragraph("a b c", bold(0, 3)),
			},
			{
				name: "underline inside bold",
				md:   "**a <u>b</u> c**",
				want: paragraph("a b c", underline(2, 3), bold(0, 5)),
			},
			{
				name: "tag with an attribute",
				md:   `<u class="term">word</u>`,
				want: paragraph("word", underline(0, 4)),
			},
			{
				name: "upper case tag",
				md:   "<U>word</U>",
				want: paragraph("word", underline(0, 4)),
			},
			{
				name: "tag with a quoted attribute inside bold",
				md:   `**a <u title="x y">b</u> c**`,
				want: paragraph("a b c", underline(2, 3), bold(0, 5)),
			},
			{
				name: "tags in different paragraphs",
				md:   "<u>a\n\nb</u>",
				want: []wantTextBlock{
					{Style: model.BlockContentText_Paragraph, Text: "a"},
					{Style: model.BlockContentText_Paragraph, Text: "b"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// when
				blocks, _, err := MarkdownToBlocks([]byte(tc.md), "", nil)

				// then
				require.NoError(t, err)
				assert.Equal(t, tc.want, textBlocksOf(blocks))
			})
		}
	})

	t.Run("html underline inside bold", func(t *testing.T) {
		// when
		blocks, _, err := HTMLToBlocks([]byte(`<p><strong>a <u>b</u> c</strong></p>`), "")

		// then
		require.NoError(t, err)
		assert.Equal(t, paragraph("a b c", underline(2, 3), bold(0, 5)), textBlocksOf(blocks))
	})
}

func TestNestedInlineMarkRanges(t *testing.T) {
	strike := func(from, to int32) wantMark {
		return wantMark{Type: model.BlockContentTextMark_Strikethrough, From: from, To: to}
	}
	keyboard := func(from, to int32) wantMark {
		return wantMark{Type: model.BlockContentTextMark_Keyboard, From: from, To: to}
	}
	heading := []wantTextBlock{{Style: model.BlockContentText_Header2, Text: "one two three"}}

	t.Run("html", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			html string
			want []wantTextBlock
		}{
			{
				name: "italic inside bold",
				html: `<p><strong>one <em>two</em> three</strong></p>`,
				want: paragraph("one two three", italic(4, 7), bold(0, 13)),
			},
			{
				name: "link inside bold",
				html: `<p><strong>see <a href="https://x.io">link</a> now</strong></p>`,
				want: paragraph("see link now", link(4, 8, "https://x.io"), bold(0, 12)),
			},
			{
				name: "bold inside italic followed by plain text",
				html: `<p><em>say <strong>hi</strong> there</em> end</p>`,
				want: paragraph("say hi there end", bold(4, 6), italic(0, 12)),
			},
			{
				name: "three levels deep",
				html: `<p><strong>a <em>b <del>c</del> d</em> e</strong></p>`,
				want: paragraph("a b c d e", strike(4, 5), italic(2, 7), bold(0, 9)),
			},
			{
				name: "inner mark at the very start of the outer one",
				html: `<p><strong><em>one</em> two</strong></p>`,
				want: paragraph("one two", italic(0, 3), bold(0, 7)),
			},
			{
				name: "inner mark at the very end of the outer one",
				html: `<p><strong>one <em>two</em></strong></p>`,
				want: paragraph("one two", italic(4, 7), bold(0, 7)),
			},
			{
				name: "two sibling marks inside one outer mark",
				html: `<p><strong>a <em>b</em> c <em>d</em> e</strong></p>`,
				want: paragraph("a b c d e", italic(2, 3), italic(6, 7), bold(0, 9)),
			},
			{
				name: "nested marks inside a heading are dropped",
				html: `<h2><strong>one <em>two</em> three</strong></h2>`,
				want: heading,
			},
			{
				name: "nested mark followed by a sibling bold after a space",
				html: `<p>a <strong>b <em>c</em></strong> <strong>d</strong></p>`,
				want: paragraph("a b c d", italic(4, 5), bold(2, 5), bold(6, 7)),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// when
				blocks, _, err := HTMLToBlocks([]byte(tc.html), "")

				// then
				require.NoError(t, err)
				assert.Equal(t, tc.want, textBlocksOf(blocks))
			})
		}
	})

	t.Run("markdown", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			md   string
			want []wantTextBlock
		}{
			{
				name: "italic inside bold",
				md:   "**one *two* three**",
				want: paragraph("one two three", italic(4, 7), bold(0, 13)),
			},
			{
				name: "link inside bold",
				md:   "**see [link](https://x.io) now**",
				want: paragraph("see link now", link(4, 8, "https://x.io"), bold(0, 12)),
			},
			{
				name: "autolink inside bold",
				md:   "**see <https://x.io> now**",
				want: paragraph("see https://x.io now", link(4, 16, "https://x.io"), bold(0, 20)),
			},
			{
				name: "code span inside bold",
				md:   "**a `b` c**",
				want: paragraph("a b c", keyboard(2, 3), bold(0, 5)),
			},
			{
				name: "bold inside italic followed by plain text",
				md:   "*say **hi** there* end",
				want: paragraph("say hi there end", bold(4, 6), italic(0, 12)),
			},
			{
				name: "three levels deep",
				md:   "**a *b ~~c~~ d* e**",
				want: paragraph("a b c d e", strike(4, 5), italic(2, 7), bold(0, 9)),
			},
			{
				name: "inner mark at the very start of the outer one",
				md:   "***one* two**",
				want: paragraph("one two", italic(0, 3), bold(0, 7)),
			},
			{
				name: "inner mark at the very end of the outer one",
				md:   "**one *two***",
				want: paragraph("one two", italic(4, 7), bold(0, 7)),
			},
			{
				name: "two sibling marks inside one outer mark",
				md:   "**a *b* c *d* e**",
				want: paragraph("a b c d e", italic(2, 3), italic(6, 7), bold(0, 9)),
			},
			{
				name: "nested marks inside a heading are dropped",
				md:   "## **one *two* three**",
				want: heading,
			},
			{
				name: "nested mark followed by a sibling bold",
				md:   "a **b *c*** **d**",
				want: paragraph("a b c d", italic(4, 5), bold(2, 5), bold(6, 7)),
			},
			{
				name: "nested marks in a list item",
				md:   "- **one *two* three**",
				want: []wantTextBlock{{
					Style: model.BlockContentText_Marked,
					Text:  "one two three",
					Marks: []wantMark{italic(4, 7), bold(0, 13)},
				}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// when
				blocks, _, err := MarkdownToBlocks([]byte(tc.md), "", nil)

				// then
				require.NoError(t, err)
				assert.Equal(t, tc.want, textBlocksOf(blocks))
			})
		}
	})
}

func TestHTMLToBlocksKeepsSpaceBetweenInlineElements(t *testing.T) {
	for _, tc := range []struct {
		name string
		html string
		want []wantTextBlock
	}{
		{
			name: "bold and italic",
			html: `<p><b>x</b> <i>y</i></p>`,
			want: paragraph("x y", bold(0, 1), italic(2, 3)),
		},
		{
			name: "bold label and span value",
			html: `<p><b>Name:</b> <span>value</span></p>`,
			want: paragraph("Name: value", bold(0, 5)),
		},
		{
			name: "two spans",
			html: `<p><span>a</span> <span>b</span></p>`,
			want: paragraph("a b"),
		},
		{
			name: "link and bold",
			html: `<p><a href="https://x.io">l</a> <strong>d</strong></p>`,
			want: paragraph("l d", link(0, 1, "https://x.io"), bold(2, 3)),
		},
		{
			name: "code and bold",
			html: `<p><code>c</code> <strong>d</strong></p>`,
			want: paragraph("c d", wantMark{Type: model.BlockContentTextMark_Keyboard, From: 0, To: 1}, bold(2, 3)),
		},
		// The cases below already kept their space; they guard against a doubled one.
		{
			name: "bold and link",
			html: `<p><strong>d</strong> <a href="https://x.io">l</a></p>`,
			want: paragraph("d l", bold(0, 1), link(2, 3, "https://x.io")),
		},
		{
			name: "two links",
			html: `<p><a href="https://x.io">l</a> <a href="https://y.io">m</a></p>`,
			want: paragraph("l m", link(0, 1, "https://x.io"), link(2, 3, "https://y.io")),
		},
		{
			name: "link and span",
			html: `<p><a href="https://x.io">l</a> <span>s</span></p>`,
			want: paragraph("l s", link(0, 1, "https://x.io")),
		},
		{
			name: "bold ending with a space",
			html: `<p><strong>b </strong> <em>c</em></p>`,
			want: paragraph("b c", bold(0, 1), italic(2, 3)),
		},
		// The link adds no space before text that starts with punctuation.
		{
			name: "link and span starting with a parenthesis",
			html: `<p><a href="/x">ref</a> <span>(draft)</span></p>`,
			want: paragraph("ref (draft)", link(0, 3, "/x.md")),
		},
		// "[" is escaped to a private-use rune before conversion, so the link adds
		// the space itself; this case guards against a doubled one.
		{
			name: "link and span starting with a bracket",
			html: `<p><a href="/x">ref</a> <span>[draft]</span></p>`,
			want: paragraph("ref [draft]", link(0, 3, "/x.md")),
		},
		// The converter drops the script, so the span ends with its space.
		{
			name: "span ending with a space before a script",
			html: `<p><span>A <script>0</script></span> <span>B</span></p>`,
			want: paragraph("A B"),
		},
		{
			name: "span ending with a space before a textarea",
			html: `<p><span>A <textarea hidden>state</textarea></span> <span>B</span></p>`,
			want: paragraph("A B"),
		},
		// The library decides the link's own space from the raw text, script
		// included: "0(draft)" does not start with punctuation, so it adds one.
		{
			name: "link and span starting with a script and a parenthesis",
			html: `<p><a href="/x">ref</a> <span><script>0</script>(draft)</span></p>`,
			want: paragraph("ref (draft)", link(0, 3, "/x.md")),
		},
		// A line break at the edge of a neighbour already separates the words.
		{
			name: "span ending with a line break in a table cell",
			html: `<table><tr><th>h</th></tr><tr><td><span>one<br></span> <span>two</span></td></tr></table>`,
			want: []wantTextBlock{
				{Style: model.BlockContentText_Paragraph, Text: "h"},
				{Style: model.BlockContentText_Paragraph, Text: "one\ntwo"},
			},
		},
		{
			name: "span starting with a line break in a table cell",
			html: `<table><tr><th>h</th></tr><tr><td><span>one</span> <span><br>two</span></td></tr></table>`,
			want: []wantTextBlock{
				{Style: model.BlockContentText_Paragraph, Text: "h"},
				{Style: model.BlockContentText_Paragraph, Text: "one\ntwo"},
			},
		},
		// These rules trim the content, so the space inside does not survive.
		{
			name: "underline ending with a space and a span",
			html: `<p><u>Due </u> <span>today</span></p>`,
			want: paragraph("Due today", underline(0, 3)),
		},
		{
			name: "strikethrough ending with a space and bold",
			html: `<p><s>x </s> <b>y</b></p>`,
			want: paragraph("x y", wantMark{Type: model.BlockContentTextMark_Strikethrough, From: 0, To: 1}, bold(2, 3)),
		},
		// Inline elements the converter passes through as plain text.
		{
			name: "bdi and span",
			html: `<p><bdi>Alice</bdi> <span>joined</span></p>`,
			want: paragraph("Alice joined"),
		},
		{
			name: "acronym, data, nobr, output and ruby",
			html: `<p><acronym>A</acronym> <data value="1">B</data> <nobr>C</nobr> <output>D</output> <ruby>E</ruby> <span>F</span></p>`,
			want: paragraph("A B C D E F"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// when
			blocks, _, err := HTMLToBlocks([]byte(tc.html), "")

			// then
			require.NoError(t, err)
			assert.Equal(t, tc.want, textBlocksOf(blocks))
		})
	}
}

// The space rule reads only the edges of its neighbours; a long run of text
// inside nested spans must come out unchanged around each separator.
func TestHTMLToBlocksKeepsSpacesAroundLongNestedRun(t *testing.T) {
	// given
	run := strings.Repeat("lorem ", 499) + "lorem"
	html := "<p><span><span><span>" + run + "</span> <i>mid</i></span> <span><b>tail</b></span></span></p>"
	runLen := int32(len(run))
	want := paragraph(run+" mid tail", italic(runLen+1, runLen+4), bold(runLen+5, runLen+9))

	// when
	blocks, _, err := HTMLToBlocks([]byte(html), "")

	// then
	require.NoError(t, err)
	assert.Equal(t, want, textBlocksOf(blocks))
}
