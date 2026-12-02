package v2service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// A cross-space object reference is the platform's own two-parameter deep
// link, `anytype://object?objectId=<id>&spaceId=<space id>`
// (core/block/export/writer.go). The codec keeps it as an ordinary Link
// mark, destination verbatim — a second parameter makes it not a same-space
// object link, and nothing guesses. The API serves space ids SHORT (§8.35)
// and accepts the short form anywhere a space id is accepted, so a caller
// echoing a served space reference into such a link must get a link the
// client can open: the short reference is expanded to the full id on every
// path that turns caller text into marks.
//
// The API, unlike the codec, knows which space the text is written into: it
// is the request's, resolved from the route. So in NEW content (within: a
// create's document, the markdown channel, an inserted run) the same deep
// link whose space IS that space, exactly {objectId, spaceId} and nothing
// else, is stored as the Object mark the editor itself makes when a person
// links text to an object. Only Object and Mention marks feed the object's
// links and the target's backlinks; a Link mark never does, so storing the
// platform's universal link, the one a desktop copy of a private space's
// object and every md read spell, as a URL silently dropped the relation
// the caller meant. Nothing is guessed: the space is a fact of the request,
// and every other shape stays a Link. A read posted back as a create is new
// content too, so the copy gains links its source's URL marks never made
// (decided for T1). Edits of existing blocks (update_block, set_cell,
// replace_subtree, replace_text) and chat messages expand only, as before.
const (
	crossSpaceLinkPrefix = "anytype://object?"
	crossSpaceLinkParam  = "spaceId"
	objectLinkParam      = "objectId"
	// maxCrossSpaceLinkDest is the codec's destination bound (INLINE_MARKUP:
	// 2048 code points AS SPELLED in the document). Expanding a short
	// reference makes a destination longer, so a link that parsed could
	// become one the renderer refuses to write — and export then fails with
	// no partial output. Such a link keeps its short reference instead, with
	// the warning below.
	maxCrossSpaceLinkDest = 2048
)

// spaceLinkExpander rewrites the spaceId of cross-space object links for one
// request, and stores a same-space one as an Object mark when it knows the
// space being written (within). It exists as a value rather than a bare
// function because both of
// its jobs are per-request: ResolveSpaceRef reads the visible-space census
// from the store for any reference that is not already a full id, and a
// document can carry hundreds of links, so every distinct reference is
// resolved once; and a reference it could NOT expand is reported to the
// caller rather than silently stored (round-six review — a stored link that
// quietly does not open is the R6-1 failure again).
type spaceLinkExpander struct {
	svc *Service
	ctx context.Context
	// spaceId is the full id of the space new content is written into, and
	// importOptions the write's own codec options, both set by within.
	// Empty spaceId: links are expanded and never change kind.
	spaceId       string
	importOptions anyblockjson.Options
	// targets memoizes objectMarkTarget per object id
	targets map[string]objectMarkTarget
	// lookups is the request's one resolution of each space reference,
	// shared by expansion and the same-space check (lookup)
	lookups map[string]spaceRefLookup
	issues  []v2model.Issue
	// refusals are links new content cannot store in any form, reported by
	// the Blocks call that met them
	refusals []string
	// reported keeps one warning per reference, however many links carry it
	reported map[string]bool
}

// objectMarkTarget is the Object mark the importer makes of an object id,
// or none (ok false) when it would make none.
type objectMarkTarget struct {
	id string
	ok bool
}

// spaceRefLookup is one space reference's resolution: the full id, or the
// reference itself when nothing answers to it, or the ambiguity refusal.
type spaceRefLookup struct {
	full string
	err  error
}

func (s *Service) newSpaceLinkExpander(ctx context.Context) *spaceLinkExpander {
	return &spaceLinkExpander{svc: s, ctx: ctx, targets: map[string]objectMarkTarget{},
		lookups: map[string]spaceRefLookup{}, reported: map[string]bool{}}
}

// within names the space new content is written into, and the import
// options the write runs the codec with, which turns a deep link into that
// space into an Object mark (Blocks).
func (e *spaceLinkExpander) within(spaceId string, opts anyblockjson.Options) *spaceLinkExpander {
	e.spaceId = spaceId
	e.importOptions = opts
	return e
}

// Blocks is for NEW content: a create's document and an inserted run. Every
// Link mark is expanded, a same-space deep link becomes an Object mark, and
// every link it keeps or converts must render back within the codec's
// destination bound, by the codec's own checked renderer: an Object mark
// that would not stays a Link with a warning, and a Link that would not is
// refused, addressed at path, so no write stores what the next read cannot
// serve.
func (e *spaceLinkExpander) Blocks(path string, blocks []*model.Block) error {
	for _, block := range blocks {
		e.newContentMarks(block.GetText().GetMarks().GetMarks())
	}
	return e.refusal(path)
}

// ExpandBlocks expands every text block's Link marks and never changes a
// mark's kind: text an edit rebuilds from a block the object already has
// (update_block, set_cell, replace_subtree).
func (e *spaceLinkExpander) ExpandBlocks(blocks []*model.Block) {
	for _, block := range blocks {
		e.Marks(block.GetText().GetMarks().GetMarks())
	}
}

// Marks expands the Link marks that are cross-space object links, in place,
// and never changes a mark's kind: edits of existing text (replace_text) and
// chat messages. An Object mark's param is an object id and a Mention's is
// an object id too, so neither is touched.
func (e *spaceLinkExpander) Marks(marks []*model.BlockContentTextMark) {
	for _, mark := range marks {
		if mark == nil || mark.Type != model.BlockContentTextMark_Link {
			continue
		}
		mark.Param = e.destination(mark.Param)
	}
}

// newContentMarks expands and converts one block's Link marks (Blocks).
func (e *spaceLinkExpander) newContentMarks(marks []*model.BlockContentTextMark) {
	for _, mark := range marks {
		if mark == nil || mark.Type != model.BlockContentTextMark_Link {
			continue
		}
		sent := mark.Param
		mark.Param = e.destination(sent)
		objectId, sameSpace := e.sameSpaceObject(sent)
		var kept string
		if sameSpace {
			if kept = e.convert(marks, mark, objectId); kept == "" {
				continue
			}
		}
		if !markRenders(mark) {
			e.refusals = append(e.refusals, fmt.Sprintf("the link to %q cannot be stored: its destination would be longer than the %d characters a document holds, as an object link and as a link alike", mark.Param, maxCrossSpaceLinkDest))
			continue
		}
		if sameSpace {
			e.warn("object:"+objectId, v2model.Issue{
				Message: fmt.Sprintf("the link to object %q stays a web-style link and adds no backlink: %s", objectId, kept),
			})
		}
	}
}

// convert turns a same-space Link into the Object mark the importer makes
// of its object, and returns "" — or leaves it a Link and returns why: the
// importer would make no Object mark of the id, the mark would overlap
// another Object mark (the codec merges or truncates two overlapping marks
// of a kind, so a range would be lost on the next read), or the Object
// mark would not render back.
func (e *spaceLinkExpander) convert(marks []*model.BlockContentTextMark, mark *model.BlockContentTextMark, objectId string) string {
	target, ok := e.objectMarkTarget(objectId)
	if !ok {
		return "its id cannot be stored as an object link"
	}
	if overlapsObjectMark(marks, mark) {
		return "its text overlaps another object link, and two object links cannot share text"
	}
	object := &model.BlockContentTextMark{Type: model.BlockContentTextMark_Object, Param: target, Range: mark.Range}
	if !markRenders(object) {
		return "as an object link its destination would be too long to read back"
	}
	mark.Type, mark.Param = object.Type, object.Param
	return ""
}

// markRenders reports whether the codec's checked renderer writes a mark
// back: its destination, escaped and wrapped as the renderer spells it,
// within the format's bound.
func markRenders(mark *model.BlockContentTextMark) bool {
	probe := &model.BlockContentTextMark{Type: mark.Type, Param: mark.Param, Range: &model.Range{From: 0, To: 1}}
	_, err := anyblockjson.RenderInlineTextChecked("x", []*model.BlockContentTextMark{probe})
	return err == nil
}

// refusal returns the links refused since the last call as one validation
// failure at path, and clears them.
func (e *spaceLinkExpander) refusal(path string) error {
	if len(e.refusals) == 0 {
		return nil
	}
	issues := make([]v2model.Issue, len(e.refusals))
	for i, message := range e.refusals {
		issues[i] = v2model.Issue{Path: path, Message: message, Hint: "shorten the link's destination"}
	}
	e.refusals = nil
	return v2model.ValidationFailed("a link cannot be stored", issues...)
}

// sameSpaceObject reports the object a Link names when the destination, as
// the caller sent it, is exactly the platform's two-parameter deep link and
// its space reference names, by the request's one lookup, the space being
// written into. The expanded spelling is not consulted: expansion keeps a
// short reference it cannot fit, and the link is still this space's. Such a
// link says nothing an Object mark in this space does not, and a read of
// that mark serves the same two-parameter spelling back (writer.go). Any
// other shape, an unresolved or ambiguous reference among them, stays a
// Link.
func (e *spaceLinkExpander) sameSpaceObject(sent string) (string, bool) {
	if e.spaceId == "" {
		return "", false
	}
	objectId, spaceRef, ok := exactObjectLink(sent)
	if !ok {
		return "", false
	}
	if r := e.lookup(spaceRef); r.err != nil || r.full != e.spaceId {
		return "", false
	}
	return objectId, true
}

// exactObjectLink parses a destination that is exactly
// anytype://object?objectId=<id>&spaceId=<ref>, in either order: a URL that
// parses, two non-empty query components and no fragment delimiter (checked
// on the spelling too, because the parsed query forgets an empty component:
// a doubled or trailing &, a bare #), one value each, an id that is valid
// UTF-8. It is the codec's own object-link test with the second parameter.
func exactObjectLink(dest string) (objectId, spaceRef string, ok bool) {
	if !strings.HasPrefix(dest, crossSpaceLinkPrefix) {
		return "", "", false
	}
	rawQuery := dest[len(crossSpaceLinkPrefix):]
	if strings.Contains(rawQuery, "#") {
		return "", "", false
	}
	parts := strings.Split(rawQuery, "&")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	u, err := url.Parse(dest)
	if err != nil || u.Scheme != "anytype" || u.Host != "object" || u.Path != "" || u.User != nil || u.Opaque != "" {
		return "", "", false
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil || len(q) != 2 || len(q[objectLinkParam]) != 1 || len(q[crossSpaceLinkParam]) != 1 {
		return "", "", false
	}
	objectId, spaceRef = q[objectLinkParam][0], q[crossSpaceLinkParam][0]
	if objectId == "" || spaceRef == "" || !utf8.ValidString(objectId) {
		return "", "", false
	}
	return objectId, spaceRef, true
}

// objectMarkTarget is importedObjectTarget, memoized per object id.
func (e *spaceLinkExpander) objectMarkTarget(objectId string) (string, bool) {
	if t, ok := e.targets[objectId]; ok {
		return t.id, t.ok
	}
	id, ok := importedObjectTarget(e.importOptions, objectId)
	e.targets[objectId] = objectMarkTarget{id, ok}
	return id, ok
}

// importedObjectTarget is the Object mark the codec's importer makes of the
// one-parameter link to objectId, under the write's own options: the same
// reference rebuilding a link written that way gets (a folded
// participant-<identity> or type-<key> becomes this space's stored id).
// Whatever the importer would not make an Object mark of stays a Link.
func importedObjectTarget(opts anyblockjson.Options, objectId string) (string, bool) {
	dest := crossSpaceLinkPrefix + url.Values{objectLinkParam: {objectId}}.Encode()
	opts.OnWarning = nil  // a probe, not the caller's document
	opts.GenerateId = nil // the codec's own ids: the probe block is discarded
	raw, err := json.Marshal(map[string]string{"type": "paragraph", "text": "[x](" + dest + ")"})
	if err != nil {
		return "", false
	}
	blocks, _, err := anyblockjson.UnmarshalBlocks([]json.RawMessage{raw}, opts)
	if err != nil {
		return "", false
	}
	for _, block := range blocks {
		for _, mark := range block.GetText().GetMarks().GetMarks() {
			if mark.GetType() == model.BlockContentTextMark_Object && mark.Param != "" {
				return mark.Param, true
			}
		}
	}
	return "", false
}

// overlapsObjectMark reports whether mark's range overlaps an Object mark
// in the same block, whatever its target: the codec resolves two
// overlapping marks of a kind by merging or truncating, so either would
// lose a range.
func overlapsObjectMark(marks []*model.BlockContentTextMark, mark *model.BlockContentTextMark) bool {
	r := mark.GetRange()
	for _, other := range marks {
		if other == nil || other == mark || other.Type != model.BlockContentTextMark_Object {
			continue
		}
		if o := other.GetRange(); r != nil && o != nil && o.From < r.To && r.From < o.To {
			return true
		}
	}
	return false
}

// objectDeepLink is the platform's deep link that opens an object in the
// app (domain.ObjectDeepLink). Both ids are FULL: it is handed out to be
// stored and opened elsewhere, where a short space reference means nothing
// (§1.4), so no ids shape shortens it.
func objectDeepLink(spaceId, objectId string) string {
	return domain.ObjectDeepLink(spaceId, objectId)
}

// Warnings returns what could not be expanded, addressed at path. Empty when
// every link resolved, which is the ordinary case.
func (e *spaceLinkExpander) Warnings(path string) []v2model.Issue {
	if len(e.issues) == 0 {
		return nil
	}
	out := make([]v2model.Issue, len(e.issues))
	for i, issue := range e.issues {
		issue.Path = path
		out[i] = issue
	}
	return out
}

// destination rewrites the spaceId parameter of a cross-space object link;
// any other destination is returned untouched, byte for byte.
func (e *spaceLinkExpander) destination(dest string) string {
	if !strings.HasPrefix(dest, crossSpaceLinkPrefix) {
		return dest
	}
	u, err := url.Parse(dest)
	if err != nil || u.Scheme != "anytype" || u.Host != "object" {
		return dest
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q[crossSpaceLinkParam]) != 1 {
		return dest
	}
	ref := q[crossSpaceLinkParam][0]
	full := e.resolve(ref)
	if full == ref {
		return dest
	}
	q.Set(crossSpaceLinkParam, full)
	u.RawQuery = q.Encode()
	expanded := u.String()
	if spelledDestLen(expanded) > maxCrossSpaceLinkDest {
		// storing it would produce a document the renderer cannot write
		e.warn(ref, v2model.Issue{
			Message: "expanding the space reference in an object link would make its destination too long to write back, so the link keeps the reference as sent",
		}.Hintf("shorten the link's destination, or write the full space id — %s prints it", v2model.RefListSpaces()))
		return dest
	}
	return expanded
}

// lookup is the request's one resolution of a space reference, memoized:
// expansion and the live-mark check read the same answer, and each distinct
// reference reads the visible-space census once. The request's own space
// needs no census.
func (e *spaceLinkExpander) lookup(ref string) spaceRefLookup {
	if r, ok := e.lookups[ref]; ok {
		return r
	}
	r := spaceRefLookup{full: ref}
	if ref == "" || ref != e.spaceId {
		r.full, r.err = e.svc.ResolveSpaceRef(e.ctx, ref)
	}
	e.lookups[ref] = r
	return r
}

// resolve is lookup with the diagnostics ResolveSpaceRef would have given a
// path parameter kept as warnings: the link is preserved either way, but the
// caller is told it will not open.
func (e *spaceLinkExpander) resolve(ref string) string {
	r := e.lookup(ref)
	switch {
	case r.err != nil:
		// ambiguous: the refusal a path parameter gets, as a warning here
		message := "the reference matches more than one space"
		var v2Err *v2model.Error
		if errors.As(r.err, &v2Err) && len(v2Err.Issues) > 0 {
			message = v2Err.Issues[0].Message
		}
		e.warn(ref, v2model.Issue{
			Message: fmt.Sprintf("the space reference %q in an object link is ambiguous, so the link keeps it as sent: %s", ref, message),
		}.Hintf("use a longer reference, or the id exactly as %s prints it", v2model.RefListSpaces()))
		return ref
	case r.full == ref && !isSpaceIdShaped(ref):
		e.warn(ref, v2model.Issue{
			Message: fmt.Sprintf("the space reference %q in an object link names no space this key can read, so the link keeps it as sent and will not open", ref),
		}.Hintf("use a space id exactly as %s prints it, or the full id", v2model.RefListSpaces()))
	}
	return r.full
}

func (e *spaceLinkExpander) warn(ref string, issue v2model.Issue) {
	if e.reported[ref] {
		return
	}
	e.reported[ref] = true
	e.issues = append(e.issues, issue)
}

// spelledDestLen is the length of a destination as the renderer WRITES it:
// code points, plus one backslash for each character it escapes, plus the
// angle wrapping whitespace forces (any-block inline.go escapeDest). It
// over-counts nothing that matters and never under-counts.
func spelledDestLen(dest string) int {
	n := utf8.RuneCountInString(dest)
	for _, r := range dest {
		switch r {
		case '\\', '(', ')', '&', '<', '[', ']', '`':
			n++
		case ' ', '\t', '\n':
			n += 2 // the angle brackets, counted once each is enough
		}
	}
	return n
}
