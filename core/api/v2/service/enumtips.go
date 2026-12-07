package v2service

// enumtips.go adds a "did you mean" to the refusals of a value outside an
// enum, so a caller fixes it in one retry: `"bulleted" is not a block type —
// did you mean "bulleted_list_item"?`. The full allowed list stays in the
// hint. The suggestion is computed, not looked up: a value equal up to case
// and separators, then a prefix or a whole word of one equal to the other,
// then a small edit distance. When nothing is close the refusal is left as
// it was.
//
// Two kinds of refusal get the tip: the format's own verdicts on a document
// or fragment (enumTipIssue, wired into every place a codec validation error
// becomes API issues), and this layer's own enum checks (enumIssue).

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// maxValueSuggestions caps how many close values one tip names.
const maxValueSuggestions = 3

// maxSuggestibleLen bounds the refused values a tip is computed for, in
// bytes. Every allowed value and every key a slot takes is far shorter, so
// nothing longer can be close to one; and the tip runs on a refusal path a
// caller controls, where a megabyte value must not cost an edit-distance
// matrix per candidate.
const maxSuggestibleLen = 256

// v2ValueTipTable is the one place a suggestion is not computed: color names
// models reach for that the option palette spells otherwise, and that are
// too far from it for any distance rule. It feeds the tip ONLY — a value it
// names is still refused — and a row applies only when its target is one of
// the values the refusing slot allows.
var v2ValueTipTable = map[string]string{
	"green":  "lime",
	"gray":   "grey",
	"cyan":   "ice",
	"violet": "purple",
}

// v2EndTipTable names the ends of a list in the spelling each slot takes: a
// position says first and last, a sort's empty_placement start and end, and
// models carry one vocabulary into the other. Unlike the color table it is
// not consulted for every enum — only by the slots whose values ARE list
// ends (positionIssue, and the format's empty_placement verdict), so a
// property or column named first or start is never offered for "start".
// It feeds the tip ONLY, and a row applies only when its target is allowed,
// so end stays legal on empty_placement and first on a position.
var v2EndTipTable = map[string]string{
	"end":    "last",
	"start":  "first",
	"bottom": "last",
	"top":    "first",
	"first":  "start",
	"last":   "end",
}

// v2Positions is the position vocabulary every placement slot takes.
var v2Positions = []string{"first", "last"}

// normalizeEnumValue folds the spellings a value can differ in without being
// another value: case, surrounding space, and the separator between words.
func normalizeEnumValue(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer("-", "_", " ", "_", ".", "_").Replace(s)
}

// singularWords folds each word of a normalized value to its singular —
// "properties" → "property", "blocks" → "block" — so two values that differ
// only in number fold to one. It is a fold for comparing, not a spelling:
// "status" folds to "statu", on both sides alike.
func singularWords(s string) string {
	words := strings.Split(s, "_")
	for i, word := range words {
		switch {
		case len(word) > 4 && strings.HasSuffix(word, "ies"):
			words[i] = word[:len(word)-3] + "y"
		case len(word) > 3 && strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss"):
			words[i] = word[:len(word)-1]
		}
	}
	return strings.Join(words, "_")
}

// closestValues returns the allowed values a refused one most likely meant,
// at most maxValueSuggestions, in the allowed list's order — from the first
// of these rules that matches anything:
//  1. the same value up to case, separators and number ("Heading 1",
//     "multiselect", "set_property" → "set_properties", "widgets" →
//     "widget");
//  2. one is a prefix of the other, or a whole word of the other, three
//     characters or more ("bulleted" → "bulleted_list_item", "ascending" →
//     "asc", "kanban_board" → "kanban");
//  3. the smallest edit distance within a cutoff: none under three
//     characters, one up to five, two beyond ("kanbn" → "kanban").
//
// A row of v2ValueTipTable comes first when its target is allowed.
// Nothing close, or a value longer than maxSuggestibleLen, returns nil.
func closestValues(sent string, allowed []string) []string {
	return closestValuesWith(sent, allowed, nil)
}

// closestValuesWith is closestValues with a slot's own synonym table, which
// is consulted after the color table and before the computed rules.
func closestValuesWith(sent string, allowed []string, synonyms map[string]string) []string {
	if len(sent) > maxSuggestibleLen {
		return nil
	}
	in := normalizeEnumValue(sent)
	if in == "" || len(allowed) == 0 {
		return nil
	}
	if target, ok := v2ValueTipTable[in]; ok && slices.Contains(allowed, target) {
		return []string{target}
	}
	if target, ok := synonyms[in]; ok && slices.Contains(allowed, target) {
		return []string{target}
	}
	squash := func(s string) string { return strings.ReplaceAll(s, "_", "") }
	tier := func(match func(candidate string) bool) []string {
		var out []string
		for _, value := range allowed {
			if value != sent && match(normalizeEnumValue(value)) {
				out = append(out, value)
			}
		}
		return out
	}
	fold := func(s string) string { return squash(singularWords(s)) }
	if out := tier(func(c string) bool { return c == in || squash(c) == squash(in) || fold(c) == fold(in) }); len(out) > 0 {
		return capValues(out)
	}
	if out := tier(func(c string) bool { return relatedByPrefixOrWord(in, c) }); len(out) > 0 {
		return capValues(out)
	}
	cutoff := 2
	n := utf8.RuneCountInString(in)
	switch {
	case n < 3:
		return nil
	case n <= 5:
		cutoff = 1
	}
	best := cutoff + 1
	out := make([]string, 0, 2)
	for _, value := range allowed {
		candidate := normalizeEnumValue(value)
		if diff := n - utf8.RuneCountInString(candidate); diff > cutoff || -diff > cutoff {
			continue // the length difference alone is past the cutoff
		}
		d := optimalStringAlignment(in, candidate)
		switch {
		case d < best:
			best, out = d, append(out[:0], value)
		case d == best:
			out = append(out, value)
		}
	}
	if best > cutoff {
		return nil
	}
	return capValues(out)
}

func capValues(values []string) []string {
	if len(values) > maxValueSuggestions {
		return values[:maxValueSuggestions]
	}
	return values
}

// relatedByPrefixOrWord is rule 2: a prefix either way, or one value equal to
// a whole word of the other. Both sides need three characters, so "t" names
// neither table nor text.
func relatedByPrefixOrWord(in, candidate string) bool {
	if len(in) < 3 || len(candidate) < 3 {
		return false
	}
	if strings.HasPrefix(candidate, in) || strings.HasPrefix(in, candidate) {
		return true
	}
	return slices.Contains(strings.Split(candidate, "_"), in) || slices.Contains(strings.Split(in, "_"), candidate)
}

// optimalStringAlignment is the edit distance with adjacent transpositions
// counted as one edit ("qoute" → "quote" is one).
func optimalStringAlignment(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	d := make([][]int, len(ra)+1)
	for i := range d {
		d[i] = make([]int, len(rb)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(ra)][len(rb)]
}

// valueTip is the "did you mean" for a refused value: `did you mean "x"?`,
// `did you mean "x" or "y"?`, or "" when nothing allowed is close.
func valueTip(sent string, allowed []string) string {
	return tipWording(closestValues(sent, allowed))
}

// tipWording words the values a tip names, or "" for none.
func tipWording(closest []string) string {
	if len(closest) == 0 {
		return ""
	}
	quoted := make([]string, len(closest))
	for i, value := range closest {
		quoted[i] = strconv.Quote(value)
	}
	if len(quoted) == 1 {
		return "did you mean " + quoted[0] + "?"
	}
	return "did you mean " + strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1] + "?"
}

// enumIssue is this layer's refusal of a value outside an enum. When an
// allowed value is close, it reads `"kanbn" is not a view type — did you mean
// "kanban"?`, keeping the slot's own hint (fallback's) or, when it has none,
// the allowed list as the hint; otherwise the slot's own refusal is returned
// unchanged.
func enumIssue(path, sent, noun string, allowed []string, fallback v2model.Issue) v2model.Issue {
	return tippedIssue(path, sent, noun, closestValues(sent, allowed), allowed, fallback)
}

// positionIssue is enumIssue for a placement slot's position, the one slot
// family the list-end synonyms apply to: `"end" is not a position — did you
// mean "last"?`.
func positionIssue(path, sent string, fallback v2model.Issue) v2model.Issue {
	return tippedIssue(path, sent, "a position", closestValuesWith(sent, v2Positions, v2EndTipTable), v2Positions, fallback)
}

// tippedIssue is the one formatter every tip goes through: the values
// computed once (closest), the refused value and the vocabulary named, the
// slot's own hint kept, or the allowed list when it has none. No close
// value returns fallback unchanged.
func tippedIssue(path, sent, noun string, closest, allowed []string, fallback v2model.Issue) v2model.Issue {
	if len(closest) == 0 {
		return fallback
	}
	tipped := fallback
	tipped.Path = path
	tipped.Message = fmt.Sprintf("%q is not %s: %s", sent, noun, tipWording(closest))
	if tipped.Hint == "" {
		tipped.Hint = "allowed: " + strings.Join(allowed, ", ")
	}
	return tipped
}

// formatEnumVerdict is the JSON Schema enum verdict the format's validator
// gives: "value must be one of 'a', 'b', …". It names the allowed values but
// not the value refused, which is read back from the document.
var formatEnumVerdict = regexp.MustCompile(`^value must be one of ((?:'[^']*'(?:, )?)+)$`)

// formatEnumItem picks the quoted values out of a formatEnumVerdict list.
var formatEnumItem = regexp.MustCompile(`'([^']*)'`)

// formatUnknownVerdict is the format's own wording for a refused vocabulary
// word in a sort or filter: `unknown direction "ascending" — allowed: asc,
// desc, custom`, which names the value refused.
var formatUnknownVerdict = regexp.MustCompile(`^(unknown [a-z_ ]+) ("(?:[^"\\]|\\.)*") — allowed: (.+)$`)

// validatedDoc reads a value back out of the document a format verdict's
// paths point into; nil when no document is at hand.
type validatedDoc func(pointer string) (any, bool)

// docLookup is a validatedDoc over a JSON document, decoded once on first
// use.
func docLookup(body []byte) validatedDoc {
	if len(body) == 0 {
		return nil
	}
	var root any
	decoded := false
	return func(pointer string) (any, bool) {
		if !decoded {
			decoded = true
			if json.Unmarshal(body, &root) != nil {
				root = nil
			}
		}
		return jsonPointerValue(root, pointer)
	}
}

// blocksDoc is the validatedDoc of a fragment the format validated inside
// its one-document scaffold, {"blocks": [...]}.
func blocksDoc(blocks ...json.RawMessage) validatedDoc {
	raw, err := json.Marshal(map[string]any{"blocks": blocks})
	if err != nil {
		return nil
	}
	return docLookup(raw)
}

// memberDoc is the validatedDoc of a value the format validated under one
// member, {"<member>": raw} — a sorts or filters array.
func memberDoc(member string, raw json.RawMessage) validatedDoc {
	doc, err := json.Marshal(map[string]json.RawMessage{member: raw})
	if err != nil {
		return nil
	}
	return docLookup(doc)
}

// jsonPointerValue resolves an RFC 6901 pointer in a decoded document.
func jsonPointerValue(root any, pointer string) (any, bool) {
	if pointer == "" {
		return root, root != nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	node := root
	for _, segment := range strings.Split(pointer[1:], "/") {
		segment = strings.NewReplacer("~1", "/", "~0", "~").Replace(segment)
		switch typed := node.(type) {
		case map[string]any:
			next, ok := typed[segment]
			if !ok {
				return nil, false
			}
			node = next
		case []any:
			index, err := strconv.Atoi(segment)
			if err != nil || index < 0 || index >= len(typed) {
				return nil, false
			}
			node = typed[index]
		default:
			return nil, false
		}
	}
	return node, true
}

// enumNoun names the vocabulary a refused value was checked against, from
// the slot's path: "a block type", "a view type", "a color", …
func enumNoun(path string) string {
	segments := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '.' || r == '[' || r == ']' })
	last, container := "", ""
	if n := len(segments); n > 0 {
		last = segments[n-1]
		for i := n - 2; i >= 0; i-- {
			if !isAllDigits(segments[i]) {
				container = segments[i]
				break
			}
		}
	}
	switch last {
	case "type":
		switch container {
		case "blocks":
			return "a block type"
		case "views":
			return "a view type"
		}
	case "color", "background_color":
		return "a color"
	case "layout":
		return "a layout"
	case "format":
		return "a property format"
	case "card_size":
		return "a card size"
	case "list_size":
		return "a list size"
	case "align":
		return "an alignment"
	case "aggregation":
		return "an aggregation"
	}
	if last == "" {
		return "an allowed value"
	}
	return fmt.Sprintf("an allowed value of %s", last)
}

// enumTipIssue adds the tip to one format verdict on a value outside an
// enum, before its path is rebased onto the request (the path is how the
// refused value is read back from doc). Any other issue, a value nothing
// allowed is close to, or a value the document cannot give back is
// returned unchanged — the verdict's own allowed list stays.
func enumTipIssue(v v2model.Issue, doc validatedDoc) v2model.Issue {
	if m := formatUnknownVerdict.FindStringSubmatch(v.Message); m != nil {
		sent, err := strconv.Unquote(m[2])
		if err != nil {
			return v
		}
		allowed := strings.Split(m[3], ", ")
		var synonyms map[string]string
		if m[1] == "unknown empty_placement" {
			synonyms = v2EndTipTable // its values are list ends, like a position's
		}
		tip := tipWording(closestValuesWith(sent, allowed, synonyms))
		if tip == "" {
			return v
		}
		return withAllowedList(v, m[1]+" "+m[2]+": "+tip, m[3])
	}
	m := formatEnumVerdict.FindStringSubmatch(v.Message)
	if m == nil || doc == nil {
		return v
	}
	value, ok := doc(v.Path)
	sent, isString := value.(string)
	if !ok || !isString {
		return v
	}
	var allowed []string
	for _, item := range formatEnumItem.FindAllStringSubmatch(m[1], -1) {
		allowed = append(allowed, item[1])
	}
	tip := valueTip(sent, allowed)
	if tip == "" {
		return v
	}
	return withAllowedList(v, fmt.Sprintf("%q is not %s: %s", sent, enumNoun(v.Path), tip), strings.Join(allowed, ", "))
}

// withAllowedList sets a tipped message and keeps the allowed list: as the
// hint, or — when the issue already carries a hint of its own — after the
// message.
func withAllowedList(v v2model.Issue, message, allowed string) v2model.Issue {
	if v.Hint == "" {
		v.Message = message
		v.Hint = "allowed: " + allowed
		return v
	}
	v.Message = message + " (allowed: " + allowed + ")"
	return v
}

// enumTipIssues is enumTipIssue over a list.
func enumTipIssues(issues []v2model.Issue, doc validatedDoc) []v2model.Issue {
	for i := range issues {
		issues[i] = enumTipIssue(issues[i], doc)
	}
	return issues
}

// endpointKindRepair is the repair a refused `kind` is told on an endpoint
// whose discovery kind narrows the vocabulary, when no accepted value is
// close to what was sent.
var endpointKindRepair = map[string]string{
	"object": `omit kind for an ordinary object, or use "page"`,
}

// endpointKindIssues re-judges the format's verdict on `kind` against the
// vocabulary the endpoint takes (apiV2KindNarrowings: page and template on
// create_object), not the format's thirty-odd internal kinds. The
// similarity tip over the format's list answered `kind: "object"` — the
// schema lookup is named get_schema kind: object — with "object_type",
// which create_object refuses; the endpoint's own answer is to omit kind.
// A verdict on layout_width_percent that only follows from the unknown kind
// ("only valid on pages and templates", on what was meant as a page) is
// dropped with it. Other issues, and endpoints without a narrowing, pass
// through.
func endpointKindIssues(issues []v2model.Issue, doc validatedDoc, schemaKind string) []v2model.Issue {
	narrowing, ok := apiV2KindNarrowings[schemaKind]
	if !ok || len(narrowing.kinds) == 0 || doc == nil {
		return issues
	}
	refused := -1
	for i, issue := range issues {
		if issue.Path == "/kind" && formatEnumVerdict.MatchString(issue.Message) {
			refused = i
			break
		}
	}
	if refused < 0 {
		return issues
	}
	value, _ := doc("/kind")
	sent, isString := value.(string)
	if !isString {
		return issues
	}
	allowed := strings.Join(narrowing.kinds, ", ")
	issue := v2model.Issue{Path: "/kind", Hint: "allowed: " + allowed}
	if tip := valueTip(sent, narrowing.kinds); tip != "" {
		issue.Message = fmt.Sprintf("kind %q is not accepted here: %s", sent, tip)
	} else if repair, ok := endpointKindRepair[schemaKind]; ok {
		issue.Message = fmt.Sprintf("kind %q is not accepted here: %s", sent, repair)
	} else {
		issue.Message = fmt.Sprintf("kind %q is not accepted here: omit it, or use one of %s", sent, allowed)
	}
	out := make([]v2model.Issue, 0, len(issues))
	for i, other := range issues {
		switch {
		case i == refused:
			out = append(out, issue)
		case other.Path == "/layout_width_percent" && strings.Contains(other.Message, "only valid on pages and templates"):
			// judged against the refused kind; the kind's repair settles it
		default:
			out = append(out, other)
		}
	}
	return out
}

// valueDoc is the validatedDoc of a bare value the format validated as
// itself (the checked property-value door: paths "" or "/<i>").
func valueDoc(value any) validatedDoc {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return docLookup(raw)
}

// v2PropertyFormatNames is the property format vocabulary POST /properties
// takes (v2PropertyFormatEnum, the list its schema serves).
func v2PropertyFormatNames() []string {
	var names []string
	if err := json.Unmarshal([]byte("["+v2PropertyFormatEnum+"]"), &names); err != nil {
		panic(fmt.Sprintf("property format enum: %v", err))
	}
	return names
}

// typeLayoutNames is the layout vocabulary a type's layout member resolves
// against (model.ObjectTypeLayout_value), sorted.
func typeLayoutNames() []string {
	names := make([]string, 0, len(model.ObjectTypeLayout_value))
	for name := range model.ObjectTypeLayout_value {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
