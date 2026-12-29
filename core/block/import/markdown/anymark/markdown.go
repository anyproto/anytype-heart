package anymark

import (
	"bytes"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	html2md "github.com/JohannesKaufmann/html-to-markdown"
	"github.com/JohannesKaufmann/html-to-markdown/plugin"
	"github.com/PuerkitoBio/goquery"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/util"
	"go.abhg.dev/goldmark/wikilink"
	"golang.org/x/net/html"

	"github.com/anyproto/anytype-heart/core/block/editor/table"
	"github.com/anyproto/anytype-heart/core/block/import/markdown/anymark/whitespace"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

var (
	reEmptyLinkText = regexp.MustCompile(`\[[\s]*?\]\(([\s\S]*?)\)`)
	reWikiCode      = regexp.MustCompile(`<span\s*?>(\s*?)</span>`)
	reNotionTable   = regexp.MustCompile(`(?s)(<table>.*?</table>)`)

	reWikiWbr = regexp.MustCompile(`<wbr[^>]*>`)
)

func convertBlocks(source []byte, extenders []goldmark.Extender, r ...renderer.NodeRenderer) error {
	nodeRenderers := make([]util.PrioritizedValue, 0, len(r))
	for _, nodeRenderer := range r {
		nodeRenderers = append(nodeRenderers, util.Prioritized(nodeRenderer, 100))
	}
	extensions := append([]goldmark.Extender{extension.Table, extension.Strikethrough, &wikilink.Extender{}}, extenders...)
	gm := goldmark.New(goldmark.WithRenderer(
		renderer.NewRenderer(renderer.WithNodeRenderers(nodeRenderers...)),
	), goldmark.WithExtensions(extensions...))
	return gm.Convert(source, &bytes.Buffer{})
}

// MarkdownToBlocks parses markdown into blocks. Optional extenders add
// dialect-specific goldmark extensions on top of the base set (tables,
// strikethrough, wiki-links); they are appended verbatim — passing a
// base-set extension again registers it twice. Known limitation: nested
// reparses (toggle / <details> inner content) run with the base set only.
func MarkdownToBlocks(markdownSource []byte,
	baseFilepath string,
	allFileShortPaths []string,
	extenders ...goldmark.Extender) (blocks []*model.Block, rootBlockIDs []string, err error) {
	br := newBlocksRenderer(baseFilepath, allFileShortPaths, false)

	r := NewRenderer(br)

	te := table.NewEditor(nil)
	tr := NewTableRenderer(br, te)
	// allFileShortPaths,
	err = convertBlocks(markdownSource, extenders, r, tr)
	if err != nil {
		return nil, nil, err
	}

	return r.GetBlocks(), r.GetRootBlockIDs(), nil
}

func escapeAll(n *html.Node) {
	if n.Type == html.TextNode {
		n.Data = Escape(n.Data)
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		escapeAll(c)
	}
}

// collapseTextWhitespace replaces interior runs of whitespace inside a text
// node with a single space, mirroring HTML's inline whitespace collapsing.
// Only interior runs (whitespace with content on both sides of it) are
// collapsed: leading and trailing whitespace is preserved so newlines that
// separate sibling inline elements still break them into distinct items (e.g.
// pasted "1. One\n2. Two" list-like spans). A whitespace-only node is left as
// a single space so adjacent inline elements don't get glued together.
func collapseTextWhitespace(s string) string {
	isSpace := func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v'
	}
	if !strings.ContainsFunc(s, isSpace) {
		return s
	}
	buf := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(buf) {
		j := i
		for j < len(buf) && !isSpace(buf[j]) {
			j++
		}
		b.WriteString(string(buf[i:j]))
		i = j
		j = i
		for j < len(buf) && isSpace(buf[j]) {
			j++
		}
		if j > i {
			if i == 0 || j == len(buf) {
				b.WriteString(string(buf[i:j]))
			} else {
				b.WriteByte(' ')
			}
			i = j
		}
	}
	out := b.String()
	if strings.Trim(out, " \t\n\r\f\v") == "" {
		return " "
	}
	return out
}

// collapseInlineTextWhitespace walks the DOM and collapses whitespace in text
// nodes, except inside elements where whitespace is significant (pre, textarea,
// script, style). This fixes imports where source newlines inside inline
// elements were turning into unwanted line breaks in the content.
func collapseInlineTextWhitespace(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		n.Data = collapseTextWhitespace(n.Data)
		return
	case html.ElementNode:
		switch n.Data {
		case "pre", "textarea", "script", "style":
			return
		}
	case html.DocumentNode:
	case html.DoctypeNode:
	case html.CommentNode:
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		collapseInlineTextWhitespace(c)
	}
}

// escapeRecursively mutates every text-node under sel (including sel itself)
func escapeRecursively(sel *goquery.Selection) {
	// operate on the direct text children of this element
	sel.Contents().Each(func(_ int, n *goquery.Selection) {
		if n.Nodes[0].Type == html.TextNode {
			text := n.Text()
			n.SetText(Escape(text))
		}
	})

	// recurse into element children
	sel.Children().Each(func(_ int, child *goquery.Selection) {
		escapeRecursively(child)
	})
}

func HTMLToBlocks(source []byte, url string) (blocks []*model.Block, rootBlockIDs []string, err error) {
	preprocessedSource := string(source)

	preprocessedSource = transformCSSUnderscore(preprocessedSource)
	// special wiki spaces
	preprocessedSource = strings.ReplaceAll(preprocessedSource, "<span> </span>", " ")
	preprocessedSource = reWikiWbr.ReplaceAllString(preprocessedSource, ``)

	// Pattern: <pre> <span>\n console \n</span> <span>\n . \n</span> <span>\n log \n</span>
	preprocessedSource = reWikiCode.ReplaceAllString(preprocessedSource, `$1`)
	preprocessedSource = reNotionTable.ReplaceAllStringFunc(preprocessedSource, func(match string) string {
		return strings.ReplaceAll(match, "\n", "")
	})

	converter := html2md.NewConverter("", true, &html2md.Options{
		DisableEscaping:  true,
		AllowHeaderBreak: true,
		EmDelimiter:      "*",
		GetAbsoluteURL: func(selec *goquery.Selection, src string, domain string) string {
			return getAbsolutePath(url, src)
		},
	})
	converter.Before(func(selec *goquery.Selection) {
		for _, n := range selec.Nodes { // the hook can hand you several roots
			collapseInlineTextWhitespace(n)
			escapeAll(n)
		}
	})
	// Replace the library's default after hook with a fence-aware one. The
	// default right-trims every line and collapses blank runs across the whole
	// document, which corrupts the contents of a fenced code block (GO-7515).
	converter.ClearAfter()
	converter.After(trimMarkdownOutsideFences)
	converter.Use(plugin.GitHubFlavored())
	converter.AddRules(getCustomHTMLRules()...)
	md, err := converter.ConvertString(preprocessedSource)
	if err != nil {
		return nil, nil, err
	}

	md = whitespace.WhitespaceNormalizeString(md)

	md = reEmptyLinkText.ReplaceAllString(md, `[$1]($1)`)

	blRenderer := newBlocksRenderer("", nil, false)
	r := NewRenderer(blRenderer)
	tr := NewTableRenderer(blRenderer, table.NewEditor(nil))
	err = convertBlocks([]byte(md), nil, r, tr)
	if err != nil {
		return nil, nil, err
	}
	return r.GetBlocks(), r.GetRootBlockIDs(), nil
}

func getCustomHTMLRules() []html2md.Rule {
	span := html2md.Rule{
		Filter: []string{"span"},
		Replacement: func(content string, selec *goquery.Selection, opt *html2md.Options) *string {
			return html2md.String(content)
		},
	}

	del := html2md.Rule{
		Filter: []string{"del"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			content = strings.TrimSpace(content)
			return html2md.String("~~" + content + "~~")
		},
	}

	underscore := html2md.Rule{
		Filter: []string{"u", "ins", "abbr"},
		Replacement: func(content string, selec *goquery.Selection, opt *html2md.Options) *string {
			content = strings.TrimSpace(content)
			return html2md.String("<u>" + content + "</u>")
		},
	}

	br := html2md.Rule{
		Filter: []string{"br"},
		Replacement: func(content string, selec *goquery.Selection, opt *html2md.Options) *string {
			content = strings.TrimSpace(content)
			return html2md.String("\n" + content)
		},
	}

	anohref := html2md.Rule{
		Filter: []string{"a"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			content = strings.ReplaceAll(content, `\`, ``)
			if _, exists := selec.Attr("href"); exists {
				return nil
			}
			return html2md.String(content)
		},
	}

	simpleText := html2md.Rule{
		Filter: []string{"small", "sub", "sup", "caption"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			return html2md.String(content)
		},
	}

	blockquote := html2md.Rule{
		Filter: []string{"blockquote", "q"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			return html2md.String("> " + strings.TrimSpace(content))
		},
	}

	// <details>/<summary> maps to a Toggle block. Re-emit it as a Markdown
	// <details> element (matching the md exporter), so the goldmark pass turns it
	// back into a Toggle with the inner content nested as children.
	summary := html2md.Rule{
		Filter: []string{"summary"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			return html2md.String("")
		},
	}

	details := html2md.Rule{
		Filter: []string{"details"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			summaryText := strings.TrimSpace(selec.Find("summary").First().Text())
			summaryText = strings.ReplaceAll(summaryText, "\n", " ")
			body := strings.TrimSpace(content)
			res := "\n\n<details>\n<summary>" + summaryText + "</summary>\n\n" + body + "\n\n</details>\n\n"
			return html2md.String(res)
		},
	}

	italic := html2md.Rule{
		Filter: []string{"cite", "dfn", "address"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			return html2md.String("*" + strings.TrimSpace(content) + "*")
		},
	}

	code := html2md.Rule{
		Filter: []string{"samp", "var"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			return html2md.String("`" + content + "`")
		},
	}

	bdo := html2md.Rule{
		Filter: []string{"bdo"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			runes := []rune(content)
			for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
				runes[i], runes[j] = runes[j], runes[i]
			}
			return html2md.String(string(runes))
		},
	}

	div := html2md.Rule{
		Filter: []string{"hr"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			return html2md.String("___")
		},
	}

	img := html2md.Rule{
		Filter: []string{"img"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			var src, title string
			if src = extractImageSource(selec); src == "" {
				return nil
			}

			title, _ = selec.Attr("alt")
			if title == "" {
				title = "image"
			}

			absolutePath := options.GetAbsoluteURL(selec, src, "")
			// if we simply return link, BlockPaste command will not recognize it as image
			return html2md.String(fmt.Sprintf("![%s](%s)", title, absolutePath))
		},
	}

	// Add header row to table to support tables without headers, because markdown doesn't parse tables without headers
	table := html2md.Rule{
		Filter: []string{"table"},
		Replacement: func(content string, selec *goquery.Selection, options *html2md.Options) *string {
			node := selec.Children()
			hasHeader, numberOfRows, numberOfCells := calculateTotalCellsAndRows(node)
			if hasHeader {
				return html2md.String(content)
			}

			if numberOfRows == 0 {
				return nil
			}
			headerRow := addHeaderRow(content, numberOfCells, numberOfRows)
			return html2md.String(headerRow)
		},
	}

	spaceBetweenInlines := html2md.Rule{
		Filter:      []string{"#text"},
		Replacement: keepSpaceBetweenInlineElements,
	}

	return []html2md.Rule{span, del, underscore, br, anohref,
		simpleText, blockquote, summary, details, italic, code, bdo, div, img, table, spaceBetweenInlines}
}

// inlineTextElements are the inline elements whose text ends up in the same
// paragraph as their siblings. bdi, acronym, data, nobr, output and ruby have no
// rule and pass through as plain text.
var inlineTextElements = map[string]bool{
	"a": true, "abbr": true, "acronym": true, "b": true, "bdi": true, "big": true, "cite": true,
	"code": true, "data": true, "del": true, "dfn": true, "em": true, "font": true, "i": true,
	"ins": true, "kbd": true, "label": true, "mark": true, "nobr": true, "output": true,
	"ruby": true, "s": true, "samp": true, "small": true, "span": true, "strike": true,
	"strong": true, "sub": true, "sup": true, "time": true, "tt": true, "u": true, "var": true,
}

// droppedElements are removed by the converter together with their text.
var droppedElements = map[string]bool{"script": true, "style": true, "textarea": true, "noscript": true}

// edgeTrimmingElements are converted by rules that trim the whitespace at the
// edges of their content: our custom del, u/ins/abbr and cite/dfn rules, and
// the strikethrough plugin for s/strike.
var edgeTrimmingElements = map[string]bool{
	"del": true, "u": true, "ins": true, "abbr": true, "cite": true, "dfn": true, "s": true, "strike": true,
}

// keepSpaceBetweenInlineElements keeps a whitespace-only text node that sits
// between two inline elements as a single space. The library's #text rule
// drops such a node and expects the elements on both sides to add the space
// back with AddSpaceIfNessesary. Only links, code/kbd/tt and s/strike do that
// here: the strong/b/em/i rules of our fork and our custom rules do not, so
// "<b>a</b> <i>b</i>" became "**a***b*", which goldmark reads as literal
// asterisks. Returning nil falls back to the library's #text rule.
func keepSpaceBetweenInlineElements(_ string, selec *goquery.Selection, _ *html2md.Options) *string {
	if len(selec.Nodes) == 0 {
		return nil
	}
	node := selec.Nodes[0]
	// The same test the library uses to drop the node.
	if node.Data == "" || strings.Trim(node.Data, "\t\v\f\r ") != "" {
		return nil
	}
	prev, next := node.PrevSibling, node.NextSibling
	if !isInlineTextElement(prev) || !isInlineTextElement(next) {
		return nil
	}
	// The library decides from the raw text, dropped elements included, and
	// looks past a neighbor without text: leave those cases to it.
	if _, ok := edgeRune(prev, true, rawText, isNotSpace); !ok {
		return nil
	}
	if _, ok := edgeRune(next, false, rawText, isNotSpace); !ok {
		return nil
	}
	if libraryAddsSpaceBefore(next, prev) || libraryAddsSpaceAfter(prev, next) {
		return nil
	}
	// What the neighbors render decides whether one of them already ends or
	// starts with whitespace or a line break.
	if _, ok := edgeRune(prev, true, renderedText, isNotSpace); !ok {
		return nil
	}
	if _, ok := edgeRune(next, false, renderedText, isNotSpace); !ok {
		return nil
	}
	lastPrev, _ := edgeRune(prev, true, renderedText, anyRune)
	firstNext, _ := edgeRune(next, false, renderedText, anyRune)
	if unicode.IsSpace(lastPrev) || unicode.IsSpace(firstNext) {
		return nil
	}
	return html2md.String(" ")
}

// libraryAddsSpaceBefore reports whether the rule for next adds a space in
// front of it: it does when prev's raw text, trimmed if the library treats prev
// as trimmed, does not end with whitespace. prev has non-space text.
func libraryAddsSpaceBefore(next, prev *html.Node) bool {
	if !addsSpaceAround(next) {
		return false
	}
	if isTrimmedByLibrary(prev) {
		return true
	}
	last, _ := edgeRune(prev, true, rawText, anyRune)
	return !unicode.IsSpace(last)
}

// libraryAddsSpaceAfter reports whether the rule for prev adds a space after
// it: it does unless next is an element the library treats as trimmed (it then
// expects next to add the space) or next's raw text starts with whitespace or
// punctuation.
func libraryAddsSpaceAfter(prev, next *html.Node) bool {
	if !addsSpaceAround(prev) || isTrimmedByLibrary(next) {
		return false
	}
	first, _ := edgeRune(next, false, rawText, anyRune)
	return !unicode.IsSpace(first) && !unicode.IsPunct(first)
}

// textView says which text of a subtree edgeRune reads.
type textView int

const (
	// rawText is what the library's CollectText returns: every text node,
	// those of dropped elements included.
	rawText textView = iota
	// renderedText approximates what the converter emits: dropped elements
	// give nothing, a <br> gives a line break, and elements whose rule trims
	// its content lose their edge whitespace.
	renderedText
)

func anyRune(rune) bool      { return true }
func isNotSpace(r rune) bool { return !unicode.IsSpace(r) }

// edgeRune returns the first rune, or the last one with fromEnd, of the view
// of n's text that satisfies match. It walks in from that edge and stops at
// the first match, so it does not build the subtree's text.
func edgeRune(n *html.Node, fromEnd bool, view textView, match func(rune) bool) (rune, bool) {
	switch n.Type {
	case html.TextNode:
		return edgeRuneInString(n.Data, fromEnd, match)
	case html.ElementNode:
	default:
		if view == renderedText {
			return 0, false
		}
	}
	if view == renderedText {
		switch {
		case droppedElements[n.Data]:
			return 0, false
		case n.Data == "br":
			if match('\n') {
				return '\n', true
			}
			return 0, false
		case edgeTrimmingElements[n.Data]:
			// Trimming removes only the whitespace at the edges, so the edge of
			// what is left is the first rune that is not a space.
			match = isNotSpace
		}
	}
	child := n.FirstChild
	if fromEnd {
		child = n.LastChild
	}
	for child != nil {
		if r, ok := edgeRune(child, fromEnd, view, match); ok {
			return r, true
		}
		if fromEnd {
			child = child.PrevSibling
		} else {
			child = child.NextSibling
		}
	}
	return 0, false
}

func edgeRuneInString(s string, fromEnd bool, match func(rune) bool) (rune, bool) {
	if !fromEnd {
		for _, r := range s {
			if match(r) {
				return r, true
			}
		}
		return 0, false
	}
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if match(r) {
			return r, true
		}
		s = s[:len(s)-size]
	}
	return 0, false
}

func isInlineTextElement(n *html.Node) bool {
	return n != nil && n.Type == html.ElementNode && inlineTextElements[n.Data]
}

// addsSpaceAround reports whether the rule that converts n calls
// AddSpaceIfNessesary: library rules for links with a target, code/kbd/tt, and
// s/strike from the strikethrough plugin. del, samp and the formatting tags are
// handled by rules that do not.
func addsSpaceAround(n *html.Node) bool {
	switch n.Data {
	case "code", "kbd", "tt", "s", "strike":
		return true
	case "a":
		for _, attr := range n.Attr {
			if attr.Key == "href" {
				href := strings.TrimSpace(attr.Val)
				return href != "" && href != "#"
			}
		}
	}
	return false
}

// isTrimmedByLibrary mirrors the element list the library's AddSpaceIfNessesary
// treats as "adds its own space".
func isTrimmedByLibrary(n *html.Node) bool {
	switch n.Data {
	case "a", "strong", "b", "i", "em", "del", "s", "strike", "code":
		return true
	}
	return false
}

func extractImageSource(selec *goquery.Selection) string {
	var (
		src string
		ok  bool
	)
	if src, ok = selec.Attr("src"); !ok || src == "" {
		if src, ok = selec.Attr("data-src"); !ok || src == "" {
			return ""
		}
	}
	return src
}

func addHeaderRow(content string, numberOfCells int, numberOfRows int) string {
	numberOfColumns := numberOfCells / numberOfRows

	headerRow := "|"
	for i := 0; i < numberOfColumns; i++ {
		headerRow += " |"
	}
	headerRow += "\n|"
	for i := 0; i < numberOfColumns; i++ {
		headerRow += " --- |"
	}
	headerRow += content
	return headerRow
}

func calculateTotalCellsAndRows(node *goquery.Selection) (bool, int, int) {
	var (
		isContinue                  = true
		hasHeader                   = false
		numberOfRows, numberOfCells int
	)
	for {
		if isContinue {
			if hasHeader, isContinue = isHeadingRow(node); hasHeader {
				break
			}
		}
		if len(node.Nodes) == 0 {
			break
		}
		node.Each(func(i int, s *goquery.Selection) {
			nodeName := goquery.NodeName(s)
			if nodeName == "tr" {
				numberOfRows++
			}
			if nodeName == "td" || nodeName == "th" {
				numberOfCells++
			}
		})
		node = node.Children()
	}
	return hasHeader, numberOfRows, numberOfCells
}

func isHeadingRow(s *goquery.Selection) (bool, bool) {
	parent := s.Parent()

	if goquery.NodeName(parent) == "thead" {
		return true, false
	}

	var (
		everyTH    = false
		isContinue = true
	)

	s.Children().Each(func(i int, s *goquery.Selection) {
		if isContinue {
			if goquery.NodeName(s) == "th" && goquery.NodeName(s.Next()) == "th" {
				everyTH = true
				isContinue = false
				return
			}
			if goquery.NodeName(s) != "th" {
				everyTH = false
			}
		}
	})

	if parent.Children().First().IsSelection(s) && everyTH {
		return true, false
	}

	return false, isContinue
}

func getAbsolutePath(rawUrl, relativeSrc string) string {
	parsedUrl, err := url.Parse(rawUrl)
	if err != nil {
		return relativeSrc
	}

	// cases like //upload.com/picture.png where we should add scheme
	if strings.HasPrefix(relativeSrc, "//") {
		if parsedUrl.Scheme == "" {
			parsedUrl.Scheme = "http"
		}
		return strings.Join([]string{parsedUrl.Scheme, relativeSrc}, ":")
	}

	// cases like /static/example.png where we should add root path
	if strings.HasPrefix(relativeSrc, "/") {
		if parsedUrl.Host != "" {
			parsedUrl.Path = relativeSrc
			return parsedUrl.String()
		}
	}

	// link to section of html page
	if strings.HasPrefix(relativeSrc, "#") {
		parsedUrl.Fragment = strings.TrimLeft(relativeSrc, "#")
		return parsedUrl.String()
	}
	return relativeSrc
}
