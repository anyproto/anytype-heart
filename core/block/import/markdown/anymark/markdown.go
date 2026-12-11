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
// paragraph as their siblings.
var inlineTextElements = map[string]bool{
	"a": true, "abbr": true, "b": true, "big": true, "cite": true, "code": true, "del": true,
	"dfn": true, "em": true, "font": true, "i": true, "ins": true, "kbd": true, "label": true,
	"mark": true, "s": true, "samp": true, "small": true, "span": true, "strike": true,
	"strong": true, "sub": true, "sup": true, "time": true, "tt": true, "u": true, "var": true,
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
	prevText, nextText := renderedText(prev), renderedText(next)
	if strings.TrimSpace(prevText) == "" || strings.TrimSpace(nextText) == "" {
		return nil
	}
	firstNext, _ := utf8.DecodeRuneInString(nextText)
	lastPrev, _ := utf8.DecodeLastRuneInString(prevText)
	if unicode.IsSpace(lastPrev) || unicode.IsSpace(firstNext) {
		// One of the neighbours already carries the space.
		return nil
	}
	if addsSpaceAround(next) {
		// next sees prev's text, which does not end with a space, and adds one
		// in front of itself.
		return nil
	}
	if addsSpaceAround(prev) && !isTrimmedByLibrary(next) && !unicode.IsPunct(firstNext) {
		// prev adds a space after itself unless next is an element the library
		// trims (it then assumes next adds the space) or starts with punctuation.
		return nil
	}
	return html2md.String(" ")
}

// renderedText returns the text of n without the script, style and noscript
// elements the converter drops, so a neighbour that ends with a space before a
// <script> is seen as ending with that space.
func renderedText(n *html.Node) string {
	switch {
	case n.Type == html.TextNode:
		return n.Data
	case n.Type == html.ElementNode && (n.Data == "script" || n.Data == "style" || n.Data == "noscript"):
		return ""
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(renderedText(c))
	}
	return b.String()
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
