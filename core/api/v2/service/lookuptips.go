package v2service

// lookuptips.go gives the two shape lookups' 404s — get_schema with an
// unknown kind, get_op_schema with an unknown op — a repair. Before, both
// answered with the full list and nothing else, and the eval's guesses were
// mostly not misspellings a distance rule reaches but concept names: a
// caller looking for the block shapes asked for kind "block", one looking
// for a view's shape asked for "views". Each tip names where that shape IS
// served, as a typed reference the tool surface re-spells. A tip never
// resolves anything: the kind or op stays unknown and the 404 stands.

import (
	"fmt"
	"slices"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
)

// v2SchemaKindRedirects is the schema lookup's curated table, beside the
// value table (enumtips.go): concepts callers look up as a kind that are
// not one, keyed by their folded spelling (lookupFold), each with the issue
// that says where the concept's shape is served. No distance rule reaches
// them — "block" names a concept, it does not misspell a kind. A block
// type's own name (paragraph, link, table) needs no row: it is read from
// the format's block vocabulary (blockTypeKindRedirect). It feeds the tip
// ONLY.
var v2SchemaKindRedirects = map[string]func(sent string) v2model.Issue{
	"block":    blocksKindRedirect,
	"markdown": markdownKindRedirect,
	"view":     viewsKindRedirect,
	"kanban":   viewsKindRedirect,
	"dataview": dataviewKindRedirect,
}

// lookupFold is the spelling a redirect is keyed by: case, separators and
// number folded, so "Blocks" and "block" are one key.
func lookupFold(s string) string {
	return singularWords(normalizeEnumValue(s))
}

func blocksKindRedirect(sent string) v2model.Issue {
	return v2model.Issue{Path: "kind", Message: fmt.Sprintf("%q is not a schema kind — blocks are members of the object document", sent)}.
		Hintf("%s serves the document with every block type; %s serves a run of blocks to insert into an existing object",
			v2model.RefGetSchema("object"), v2model.RefGetOpSchema("insert_blocks"))
}

func markdownKindRedirect(sent string) v2model.Issue {
	return v2model.Issue{Path: "kind", Message: fmt.Sprintf("%q is not a schema kind — a markdown body is a plain string and needs no schema", sent)}.
		Hintf("send it as markdown on %s, or as an insert_blocks op's markdown; %s serves the op",
			v2model.NewRef(v2model.OpCreateObject), v2model.RefGetOpSchema("insert_blocks"))
}

func viewsKindRedirect(sent string) v2model.Issue {
	return v2model.Issue{Path: "kind", Message: fmt.Sprintf("%q is not a schema kind — views are edited with ops", sent)}.
		Hintf("%s serves a new view, %s a change to one; a new query's views are part of %s",
			v2model.RefGetOpSchema("insert_view"), v2model.RefGetOpSchema("update_view"), v2model.RefGetSchema("query"))
}

// dataviewKindRedirect separates the two things a dataview lookup can be
// after: the block itself, which a page carries like any other block, and
// the views inside it, which only the view ops edit — an insert_view on a
// page with no dataview block is refused.
func dataviewKindRedirect(sent string) v2model.Issue {
	return v2model.Issue{Path: "kind", Message: fmt.Sprintf("%q is not a schema kind — a dataview is a block of the object document, and its views are edited with ops", sent)}.
		Hintf("%s serves the document with the dataview block; to add one to an existing object, %s shows the insert_blocks op and %s applies it; %s and %s serve the views of one that exists",
			v2model.RefGetSchema("object"), v2model.RefGetOpSchema("insert_blocks"), v2model.NewRef(v2model.OpPatchObject),
			v2model.RefGetOpSchema("insert_view"), v2model.RefGetOpSchema("update_view"))
}

// blockTypeKindRedirect is the blocks redirect for a kind that names a
// block type of the format (paragraph, link, table), unless it is also a
// spelling of a real kind (files → file), which the did-you-mean answers.
func blockTypeKindRedirect(kind string, kinds []string) (v2model.Issue, bool) {
	folded := lookupFold(kind)
	if slices.ContainsFunc(kinds, func(k string) bool { return lookupFold(k) == folded }) {
		return v2model.Issue{}, false
	}
	if slices.ContainsFunc(anyblockjson.AuthorableBlockTypeNames(), func(t string) bool { return lookupFold(t) == folded }) {
		return blocksKindRedirect(kind), true
	}
	return v2model.Issue{}, false
}

// schemaKindTip is the issue an unknown kind's 404 carries when there is
// somewhere to send the caller: a concept the redirect table knows, an op
// name (the op lookup serves those), a block type, or a kind or guide close
// to the one sent. ok is false when nothing is close; the 404 then lists
// the kinds alone, as it always did.
func schemaKindTip(kind string, kinds []string) (v2model.Issue, bool) {
	if len(kind) > maxSuggestibleLen {
		return v2model.Issue{}, false
	}
	if redirect, ok := v2SchemaKindRedirects[lookupFold(kind)]; ok {
		return redirect(kind), true
	}
	if slices.Contains(v2AllOpNames(), kind) {
		return v2model.Issue{Path: "kind", Message: fmt.Sprintf("%q is an op, not a schema kind", kind)}.
			Hintf("%s serves it", v2model.RefGetOpSchema(kind)), true
	}
	if issue, ok := blockTypeKindRedirect(kind, kinds); ok {
		return issue, true
	}
	return lookupTipIssue("kind", kind, "a schema kind", kinds, v2model.RefGetSchema)
}

// schemaOpTip is the issue an unknown op's 404 carries: a schema kind or a
// guide sent as an op is sent to the kind lookup, and otherwise the closest
// op names (plural and singular fold included: set_property →
// set_properties). ok is false when nothing is close.
func schemaOpTip(op string) (v2model.Issue, bool) {
	if len(op) > maxSuggestibleLen {
		return v2model.Issue{}, false
	}
	if _, isKind := v2SchemaKinds[op]; isKind {
		return v2model.Issue{Path: "op", Message: fmt.Sprintf("%q is a schema kind, not an op", op)}.
			Hintf("%s serves it", v2model.RefGetSchema(op)), true
	}
	if slices.Contains(guideKinds(), op) {
		return v2model.Issue{Path: "op", Message: fmt.Sprintf("%q is a guide, not an op", op)}.
			Hintf("%s serves it", v2model.RefGetSchema(op)), true
	}
	return lookupTipIssue("op", op, "an op", v2AllOpNames(), v2model.RefGetOpSchema)
}

// lookupTipIssue is a lookup 404's did-you-mean, through the formatter
// every tip shares (tippedIssue): `"widgets" is not a schema kind — did you
// mean "widget"?`. When it names one value, the hint is the lookup that
// serves it; when it names several, the hint is the allowed list, as on
// every other tipped refusal. ok is false when nothing allowed is close.
func lookupTipIssue(path, sent, noun string, allowed []string, lookup func(string) v2model.Ref) (v2model.Issue, bool) {
	closest := closestValues(sent, allowed)
	if len(closest) == 0 {
		return v2model.Issue{}, false
	}
	fallback := v2model.Issue{Path: path}
	if len(closest) == 1 {
		fallback = fallback.Hintf("%s serves it", lookup(closest[0]))
	}
	return tippedIssue(path, sent, noun, closest, allowed, fallback), true
}
