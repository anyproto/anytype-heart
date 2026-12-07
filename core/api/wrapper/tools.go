package wrapper

// tools.go — the per-tool executors: each maps one task tool onto its
// backing /v2 primitive (§7.2) through the wrapper channels — enumerated
// handles in, markdown in, anchors in; short labels out.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
)

// defaultFindLimit is find's page size when no limit is given.
const defaultFindLimit = 10

// defaultSpacesLimit is spaces' page size when no limit is given.
const defaultSpacesLimit = 25

// spacesResult is spaces' machine shape.
type spacesResult struct {
	Spaces  []v2model.SpaceRow `json:"spaces"`
	Total   int                `json:"total"`
	HasMore bool               `json:"has_more"`
}

// runSpaces lists the user's spaces — the bootstrap tool: every trace needs
// a space id, and before this tool nothing in the set could produce one.
// spaceRowSeparator joins a space's name to its id in the `spaces` listing.
// The renderer and the reader below share it: what a tool PRINTS has to be
// accepted as what a tool TAKES, or the surface teaches a format it then
// refuses.
const spaceRowSeparator = " — "

// spaceArg reads the `space` argument, tolerating the shape `spaces` serves:
// "Name — id". A small model that hands a listing line straight back is not
// confused about which space it means — it is quoting the surface. Measured:
// gemma-4-e2b sent the whole rendered row on 19 of its 28 failed calls and
// scored 1/18 almost entirely because of it, while every other model
// extracted the id and passed.
func spaceArg(args map[string]any) string {
	v := strArg(args, "space")
	if _, id, ok := strings.Cut(v, spaceRowSeparator); ok {
		return strings.TrimSpace(id)
	}
	return v
}

func (r *Runner) runSpaces(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	limit := defaultSpacesLimit
	if v, ok := args["limit"]; ok {
		limit, _ = intArg(v)
		if limit < 1 {
			limit = 1
		}
		if limit > 100 {
			limit = 100
		}
	}
	var resp v2model.ListResponse[v2model.SpaceRow]
	err := r.client.decode(ctx, apiRequest{
		method: "GET",
		path:   "/v2/spaces",
		query:  url.Values{"limit": []string{strconv.Itoa(limit)}},
	}, &resp)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, row := range resp.Data {
		name := row.Name
		if name == "" {
			name = "(unnamed)"
		}
		fmt.Fprintf(&b, "%s%s%s\n", name, spaceRowSeparator, row.Id)
	}
	switch {
	case resp.Total == 0:
		b.WriteString("no spaces")
	case resp.HasMore:
		fmt.Fprintf(&b, "%d spaces — showing %d; raise limit for the rest", resp.Total, len(resp.Data))
	default:
		fmt.Fprintf(&b, "%d spaces", resp.Total)
	}
	b.WriteString("\npass the id after the dash as space to find, describe and create")
	return &Result{
		Text: b.String(),
		JSON: spacesResult{Spaces: resp.Data, Total: resp.Total, HasMore: resp.HasMore},
	}, nil
}

// listTypesResult is list_types' machine shape.
type listTypesResult struct {
	Types   []v2model.TypeRow `json:"types"`
	Total   int               `json:"total"`
	Offset  int               `json:"offset"`
	HasMore bool              `json:"has_more"`
}

// runListTypes lists the types the space has: the only types create, find
// and set_properties accept, since nothing adds a built-in type to a space
// on first use.
func (r *Runner) runListTypes(ctx context.Context, _ *Session, args map[string]any) (*Result, error) {
	offset, limit := 0, 50
	if v, ok := args["offset"]; ok {
		n, err := intArg(v)
		if err != nil {
			return nil, fmt.Errorf("list_types: offset: %w", err)
		}
		offset = n
	}
	if v, ok := args["limit"]; ok {
		n, err := intArg(v)
		if err != nil {
			return nil, fmt.Errorf("list_types: limit: %w", err)
		}
		limit = n
	}
	var resp v2model.ListResponse[v2model.TypeRow]
	err := r.client.decode(ctx, apiRequest{
		method: "GET",
		path:   "/v2/spaces/" + seg(spaceArg(args)) + "/types",
		query:  url.Values{"limit": []string{strconv.Itoa(limit)}, "offset": []string{strconv.Itoa(offset)}},
	}, &resp)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, row := range resp.Data {
		name := row.Name
		if name == "" {
			name = "(unnamed)"
		}
		fmt.Fprintf(&b, "%s%s%s\n", name, spaceRowSeparator, row.Key)
	}
	switch {
	case resp.Total == 0:
		b.WriteString("no types")
	case resp.HasMore:
		fmt.Fprintf(&b, "%d types — showing %d; continue with offset %d", resp.Total, len(resp.Data), offset+len(resp.Data))
	default:
		fmt.Fprintf(&b, "%d types", resp.Total)
	}
	// by key, as find's type rows steer: a name can spell another type's
	// key (a type named "task" beside the built-in keyed `task`)
	b.WriteString("\nthese are the types this space has: pass a type's key (the word after the dash), not its name, as type to create, find, describe and set_properties")
	return &Result{
		Text: b.String(),
		JSON: listTypesResult{Types: resp.Data, Total: resp.Total, Offset: offset, HasMore: resp.HasMore},
	}, nil
}

// findResult is find's machine shape. Listing marks the no-criteria call
// (§8.33): its Rows carry no handle numbers, because nothing was matched.
type findResult struct {
	Handles []Handle `json:"handles"`
	// Types are the types the query matched by name, unnumbered; they count
	// in Total like every row the search served
	Types   []findType `json:"types,omitempty"`
	Total   int        `json:"total"`
	HasMore bool       `json:"has_more"`
	Listing bool       `json:"listing,omitempty"`
	Rows    []Handle   `json:"rows,omitempty"`
}

// runFind searches a space — or, when the call names no criterion at all,
// LISTS it (§8.33). The two are different acts and the difference is the
// whole point: a search ranks matches, so handle 1 is the object the caller
// asked for; a bare space matches nothing, so handle 1 is whichever object
// the index happened to return first. Both used to render as "N matches"
// with the same numbered handles, and a small model that dropped its
// `query` read that as a match, addressed handle 1 and wrote three blocks
// into an unrelated object. The listing therefore assigns NO handles: the
// intent is still served (you can see what a space holds), but nothing it
// returns can be passed as `object`, so that write is unreachable rather
// than discouraged.
func (r *Runner) runFind(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space := spaceArg(args)
	limit := defaultFindLimit
	if v, ok := args["limit"]; ok {
		limit, _ = intArg(v)
		if limit < 1 {
			limit = 1
		}
		if limit > 50 {
			limit = 50
		}
	}
	body := map[string]any{}
	for _, k := range []string{"query", "type"} {
		if v := strArg(args, k); v != "" {
			body[k] = v
		}
	}
	if filter := strArg(args, "filter"); filter != "" {
		resolved, err := r.resolveFilterMe(ctx, session, space, filter)
		if err != nil {
			return nil, err
		}
		body["filter"] = resolved
	}
	// no query, no type, no filter: nothing was matched, so this is a
	// listing and not a search (see the doc comment)
	listing := len(body) == 0
	var resp v2model.ListResponse[v2model.ObjectRow]
	search := func() error {
		return r.client.decode(ctx, apiRequest{
			method:   "POST",
			readOnly: true,
			path:     "/v2/spaces/" + seg(space) + "/search",
			// keys=name: a refused filter or type is refused in the name
			// vocabulary this surface teaches (§4.3) — the rows themselves
			// are unaffected (their `type` stays the key)
			query: url.Values{"limit": []string{strconv.Itoa(limit)}, "keys": []string{"name"}},
			body:  body,
		}, &resp)
	}
	if err := search(); err != nil {
		// the §8.21 case fold: retry once with the unique case variant
		folded, ok, foldErr := r.foldTypeArg(ctx, space, strArg(args, "type"), err)
		if foldErr != nil {
			return nil, foldErr
		}
		if !ok {
			return nil, err
		}
		body["type"] = folded
		if err := search(); err != nil {
			return nil, err
		}
	}

	handles := make([]Handle, 0, len(resp.Data))
	var types []findType
	for _, row := range resp.Data {
		if row.Kind != "" {
			// a row with a kind is no object: a text query's search leads
			// with the types whose names match it. A handle is the object
			// address a write goes to, so a type is listed unnumbered; it
			// still counts in total like every row the search served
			types = append(types, findType{Id: row.Id, Name: row.Name, Key: row.Key, PluralName: row.PluralName})
			continue
		}
		handles = append(handles, Handle{N: len(handles) + 1, Id: row.Id, Name: row.Name, Type: row.Type})
	}
	// the TEXT channel spells each row's type by display NAME — find is
	// where the model learns the type vocabulary it hands back to describe
	// and create, and the search row carries the internal key ("set" for
	// the type users call "Query"). Best-effort and text-only: the session
	// handle and the JSON channel keep the key (the machine identity), and
	// a failed listing degrades to the key rather than failing the find.
	var typeNames map[string]string
	if len(resp.Data) > 0 {
		typeNames = r.typeNameIndex(ctx, space)
	}
	// each find renumbers (§7.4) — and a listing numbers nothing, which
	// clears whatever the previous find left behind: stale handles surviving
	// a call that matched nothing would be the same mis-address one document
	// further away
	session.Space = space
	if listing {
		session.Handles = nil
		// the rows shed their numbers too: the JSON channel must not carry an
		// addressable-looking handle the text deliberately withheld
		rows := make([]Handle, 0, len(handles))
		for _, h := range handles {
			rows = append(rows, Handle{Id: h.Id, Name: h.Name, Type: h.Type})
		}
		return &Result{
			Text: listingText(rows, typeNames, resp.Total, resp.HasMore, resp.Warnings),
			JSON: findResult{Total: resp.Total, HasMore: resp.HasMore, Listing: true, Rows: rows},
		}, nil
	}
	session.Handles = storedHandles(handles)

	var b strings.Builder
	for _, t := range types {
		// the name labels the type; the argument is its key, the one
		// spelling that selects this type and no other: a key wins over a
		// display name, and two types can share a name
		fmt.Fprintf(&b, "type %s: find or create with type %q\n", t.Name, t.Key)
	}
	for _, h := range handles {
		fmt.Fprintf(&b, "%d. %s (%s)\n", h.N, displayName(h), typeLabel(typeNames, h.Type))
	}
	switch {
	case resp.Total == 0:
		b.WriteString("no matches")
	case resp.HasMore:
		// a clipped full-text total counts what the server read, a lower
		// bound, as the REST message says
		atLeast := ""
		if _, ok := body["query"]; ok {
			atLeast = "at least "
		}
		fmt.Fprintf(&b, "%s%d matches — showing %d; narrow with filter or query, or raise limit", atLeast, resp.Total, len(resp.Data))
	default:
		fmt.Fprintf(&b, "%d matches", resp.Total)
	}
	b.WriteString(warningsText(resp.Warnings))
	return &Result{
		Text: b.String(),
		JSON: findResult{Handles: handles, Types: types, Total: resp.Total, HasMore: resp.HasMore},
	}, nil
}

// findType is a type a find's query matched by name: listed, never numbered,
// because a handle is an object address.
type findType struct {
	Id         string `json:"id"`
	Name       string `json:"name"`
	Key        string `json:"key"`
	PluralName string `json:"plural_name,omitempty"`
}

// displayName renders a row's name, naming the empty case rather than
// serving a blank.
func displayName(h Handle) string {
	if h.Name == "" {
		return "(unnamed)"
	}
	return h.Name
}

// listingText renders the no-criteria find. The frame comes FIRST: a small
// model reads top-down, and the fact that nothing was matched has to reach
// it before the names do, or the names read as results. Nothing is
// numbered, and the closing line names the one repair that produces
// handles.
func listingText(rows []Handle, typeNames map[string]string, total int, hasMore bool, warnings []v2model.Issue) string {
	var b strings.Builder
	b.WriteString("nothing was searched for: find with only a space has no criterion to match on, so this is a listing of what the space holds — not results, and not numbered.\n")
	for _, h := range rows {
		fmt.Fprintf(&b, "  %s (%s)\n", displayName(h), typeLabel(typeNames, h.Type))
	}
	switch {
	case total == 0:
		b.WriteString("the space is empty")
	case hasMore:
		fmt.Fprintf(&b, "%d objects — showing %d", total, len(rows))
	default:
		fmt.Fprintf(&b, "%d objects", total)
	}
	b.WriteString("\nto address one, run find again with query (words from its name), type or filter — a search numbers its results 1, 2, …, and those numbers are what `object` takes.")
	b.WriteString(warningsText(warnings))
	return b.String()
}

func (r *Runner) runRead(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space, objectId, err := r.resolveObject(session, strArg(args, "object"), spaceArg(args))
	if err != nil {
		return nil, err
	}
	mode := strArg(args, "mode")
	// every body-serving GET asks for the name vocabulary (D5): the wrapper
	// teaches display names, so the document the model reads must spell them
	query := url.Values{"keys": []string{"name"}}
	if mode == "outline" {
		query.Set("outline", "true")
	}
	req := apiRequest{
		method: "GET",
		path:   "/v2/spaces/" + seg(space) + "/objects/" + seg(objectId),
		query:  query,
	}
	doc, err := r.client.raw(ctx, req)
	if err != nil {
		return nil, err
	}
	// a Query or a Collection is answered by its DEFINITION and its ROWS
	// (tools_list.go): the document carries neither in a form the writing
	// tools accept — the rows are computed and absent from it entirely, and
	// the filter is a structured tree no argument on this surface takes.
	// Only on the full read: mode=outline is the deliberately cheap survey,
	// and its envelope replaces the blocks the definition is read from.
	if mode != "outline" {
		if found, isList := r.detectListKind(ctx, space, doc); isList {
			if result, rendered := r.readList(ctx, session, space, objectId, found); rendered {
				return result, nil
			}
		}
	}
	// the served document already carries the reference vocabulary: the
	// server labels minted ids itself and resolves either
	// spelling on every write channel (C4), so the wrapper serves the body
	// verbatim — client-side relabeling retired with the session label map
	return &Result{Text: string(doc), JSON: rawJSONResult(doc)}, nil
}

func (r *Runner) runCreate(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space := spaceArg(args)
	body := map[string]any{
		"type": strArg(args, "type"),
		"name": strArg(args, "name"),
	}
	if width, present := args["layout_width_percent"]; present {
		body["layout_width_percent"] = width
	}
	if props := objArg(args, "properties"); len(props) > 0 {
		idx, err := r.propertyIndexFor(ctx, space)
		if err != nil {
			return nil, err
		}
		resolved, err := r.prepareValues(ctx, session, space, idx, props, true)
		if err != nil {
			return nil, err
		}
		body["properties"] = resolved
	}
	if md := strArg(args, "markdown"); md != "" {
		body["markdown"] = md
	}
	path := "/v2/spaces/" + seg(space) + "/objects"
	query := r.mutationQuery()
	var result v2model.CreateResult
	attempt := func() error {
		// the key re-derives per attempt: a folded type is a different
		// resolved request, so it must not reuse the failed body's key
		key := r.mutationKey(session, requestHash("POST", path, query, body), r.now())
		return r.client.decode(ctx, apiRequest{
			method:         "POST",
			path:           path,
			query:          query,
			body:           body,
			idempotencyKey: key,
		}, &result)
	}
	if err := attempt(); err != nil {
		// the §8.21 case fold: a 400 validated nothing into existence, so
		// retrying with the unique case variant is a fresh, correct create
		folded, ok, foldErr := r.foldTypeArg(ctx, space, strArg(args, "type"), err)
		if foldErr != nil {
			return nil, foldErr
		}
		if !ok {
			return nil, err
		}
		body["type"] = folded
		if err := attempt(); err != nil {
			return nil, err
		}
	}
	// the receipt spells the type by display NAME (find's rule: the text
	// channel teaches names, the machine channels keep the key) — best
	// effort, so a failed type listing serves the resolved key instead
	label := typeLabel(r.typeNameIndex(ctx, space), result.Type)
	text := fmt.Sprintf("created %s (%s)", result.Id, label)
	if !result.DryRun {
		// create used to dead-end: it returned a full id, registered no
		// handle and left the working space unset (only find set it), so a
		// caller had to SEARCH for the object it had just made — racing the
		// full-text index to address its own creation. The handle closes
		// that loop, and is named in the text because a number the caller
		// cannot see is a number it cannot pass.
		n := session.registerHandle(space, Handle{Id: result.Id, Name: strArg(args, "name"), Type: result.Type})
		text = fmt.Sprintf("created %s (%s) — handle %d", result.Id, label, n)
	}
	if result.DryRun {
		text = fmt.Sprintf("dry run — a %s object would be created", label)
	}
	// a template the TYPE chose is content the caller did not send; unsaid,
	// it reads as the server inventing a body — and a caller that cannot see
	// what the object holds reads it back to find out
	if result.Template != nil {
		text += fmt.Sprintf("\nstarted from template %s%s",
			templateLabel(result.Template), templateComposition(result.Template))
	}
	text += warningsText(result.Warnings)
	return &Result{Text: text, JSON: result}, nil
}

// templateComposition says what the template did to the object's body: how
// much of it the template wrote, and whether the caller's own content follows
// it. Both are facts a read-back would otherwise be sent to discover.
func templateComposition(applied *v2model.AppliedTemplate) string {
	added := 0
	if applied.BlocksAdded != nil {
		added = *applied.BlocksAdded
	}
	switch {
	case added > 0 && applied.Combined:
		return fmt.Sprintf(" — it wrote %s, and yours follow", blockCount(added))
	case added > 0:
		return fmt.Sprintf(" — it wrote %s", blockCount(added))
	case applied.Combined:
		return " — your blocks follow it"
	}
	return ""
}

// blockCount pluralizes a block count.
func blockCount(n int) string {
	if n == 1 {
		return "1 block"
	}
	return fmt.Sprintf("%d blocks", n)
}

// templateLabel names an applied template the way the text channel names
// everything else: by display name, falling back to the id, and saying so
// when the type chose it rather than the caller.
func templateLabel(applied *v2model.AppliedTemplate) string {
	name := applied.Name
	if name == "" {
		name = applied.Id
	}
	if applied.Source == "type_default" {
		return fmt.Sprintf("%s (the type's default)", name)
	}
	return name
}

// maxSetPropertiesObjects bounds one set_properties call's object list.
// Lower than delete_block's 64 because the shapes differ in kind: those 64
// deletes travel in ONE PATCH, while these are N separate requests against a
// server whose sustained write budget is about 1/s — a long list would turn
// one tool call into a minute-long stall the caller cannot see progress
// through, and would widen the blast radius of a mid-list failure past what
// one refusal can readably report. 16 covers "mark these three done" and
// every batch a human would dictate.
const maxSetPropertiesObjects = 16

// splitObjectRefs parses set_properties' comma-separated object list under
// splitRefList's shared rule, refusing in the object vocabulary.
func splitObjectRefs(list string) ([]string, error) {
	refs, duplicate := splitRefList(list)
	if duplicate != "" {
		return nil, fmt.Errorf("object %q is listed more than once — name each object once; nothing was written", duplicate)
	}
	if len(refs) == 0 {
		// validateArgs already refused an empty required string; this catches
		// a list of only separators (",,")
		return nil, fmt.Errorf("object names no object — give %s, or several separated by commas", objectArgDescription)
	}
	if len(refs) > maxSetPropertiesObjects {
		return nil, fmt.Errorf("set_properties takes at most %d objects in one call (got %d) — split the list; nothing was written", maxSetPropertiesObjects, len(refs))
	}
	return refs, nil
}

// setTarget is one resolved object of a set_properties call.
type setTarget struct {
	ref   string // as the caller wrote it
	id    string
	label string // the receipt spelling (targetLabel)
}

// runSetProperties writes the same property change to ONE or SEVERAL
// objects. The batch exists for the measured chain-length cliff (the same
// one delete_block's list answers): a 4-call dependent chain scored 0/6
// across every model until a batch primitive collapsed it to 2 calls, which
// then scored 5/5 — "mark these three done" must not be three calls the
// model can drop the last of.
//
// ATOMICITY — deliberately NOT delete_block's all-or-nothing, because the
// situation is different and pretending otherwise would be the dangerous
// half-truth. delete_block's references all live in ONE document, so its
// ops ride one PATCH the server commits with a single Apply and "all or
// none" is a fact the wrapper can state. Several objects have no such
// transaction anywhere in this API: N PATCHes are N commits, and a batch
// that reported success after a mid-list failure — or claimed rollback it
// cannot perform — would leave the caller believing a state that never
// existed. So the call splits in two:
//
//   - RESOLVE everything first — every reference, the property index, every
//     value (option-name guard, @me, dates, object references) — and refuse
//     the whole call before the first write when anything there fails. That
//     is where nearly every failure actually lives, and nothing has been
//     written when it fires.
//   - APPLY one object at a time, stopping at the first failure, and report
//     exactly which objects were written and which were not. Stopping (over
//     pressing on) keeps the outcome a PREFIX of the list, which is the one
//     shape a caller can repair by re-sending the tail — and a failure is
//     usually systemic, so continuing would mostly buy N-1 identical errors.
func (r *Runner) runSetProperties(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	refs, err := splitObjectRefs(strArg(args, "object"))
	if err != nil {
		return nil, err
	}
	space := ""
	targets := make([]setTarget, 0, len(refs))
	for _, ref := range refs {
		refSpace, objectId, err := r.resolveObject(session, ref, spaceArg(args))
		if err != nil {
			return nil, resolveBatchError(err, ref, refs)
		}
		// every reference in one call resolves into one space by
		// construction (a handle resolves through the session's space, and a
		// raw id through the session's or the given one — resolveObject
		// refuses the mix), so a disagreement here would be a bug in that
		// rule rather than a caller mistake; it is checked because a silent
		// cross-space write is not a failure mode worth trusting to a proof
		if space == "" {
			space = refSpace
		} else if refSpace != space {
			return nil, fmt.Errorf("the objects are in different spaces (%q and %q) — one call writes in one space; nothing was written", space, refSpace)
		}
		targets = append(targets, setTarget{ref: ref, id: objectId, label: targetLabel(session, ref)})
	}
	setM, addM, removeM := objArg(args, "set"), objArg(args, "add"), objArg(args, "remove")
	typeArg := strArg(args, "type")
	width, hasWidth := args["layout_width_percent"]
	if len(setM)+len(addM)+len(removeM) == 0 && typeArg == "" && !hasWidth {
		return nil, fmt.Errorf("set_properties needs set, add, remove, type or layout_width_percent — e.g. set: {\"Status\": \"Done\"}")
	}
	// the type change goes FIRST in the batch, so the values that follow are
	// set on the object as its new type; the server resolves the type's
	// spelling (name, key or api key) and refuses an impossible layout
	// conversion with the types the object can take (v2service set_type)
	var ops []map[string]any
	if typeArg != "" {
		ops = append(ops, map[string]any{"op": "set_type", "type": typeArg})
	}
	if len(setM)+len(addM)+len(removeM) > 0 {
		// one property-index fetch serves set, add AND remove
		idx, err := r.propertyIndexFor(ctx, space)
		if err != nil {
			return nil, err
		}
		op := map[string]any{"op": "set_properties"}
		if hasWidth {
			// Only the server sees each target's property scope. Preserve an
			// ambiguous width spelling so it can distinguish a custom property
			// from a second assignment to the type default.
			class := anyblockjson.FoldKeyTerm("Layout width")
			if len(idx.byFold[class]) > 1 {
				delete(idx.byFold, class)
			}
			op["layout_width_percent"] = width
		}
		for _, field := range []struct {
			name string
			m    map[string]any
		}{{"set", setM}, {"add", addM}} {
			if len(field.m) == 0 {
				continue
			}
			resolved, err := r.prepareValues(ctx, session, space, idx, field.m, true)
			if err != nil {
				return nil, err
			}
			op[field.name] = resolved
		}
		if len(removeM) > 0 {
			// remove never creates anything server-side — no option guard, but
			// @me / relative dates still resolve so entries match
			resolved, err := r.prepareValues(ctx, session, space, idx, removeM, false)
			if err != nil {
				return nil, err
			}
			op["remove"] = resolved
		}
		ops = append(ops, op)
	} else if hasWidth {
		ops = append(ops, map[string]any{"op": "set_layout_width", "layout_width_percent": width})
	}
	// one object keeps the receipt and the machine shape every other
	// mutation tool serves — the batch form must not change what a
	// single-object call has always returned
	if len(targets) == 1 {
		result, err := r.patchOpsBatch(ctx, session, space, targets[0].id, ops, nil)
		if err != nil {
			return nil, err
		}
		return &Result{Text: editSummary(targets[0].label, result), JSON: result}, nil
	}

	batch := setBatchResult{Objects: make([]setObjectResult, 0, len(targets))}
	var lines []string
	for i, t := range targets {
		// each object's PATCH mints its own Idempotency-Key (the hash covers
		// the path), and Session.LastWrite only remembers the most recent —
		// so a re-run of the whole call replays the last object's write and
		// RE-APPLIES the others. Harmless for this op in particular, which is
		// why the batch is allowed to be several requests at all: set
		// replaces, add appends without duplicating an existing entry,
		// remove is a no-op when the entry is absent (v2service stateops.go)
		// and set_type on an object already of that type is a no-op too
		// (v2service settype.go), so applying the same resolved body twice
		// lands on the same state and the second receipt reports 0
		// properties changed
		result, err := r.patchOpsBatch(ctx, session, space, t.id, ops, nil)
		if err != nil {
			return nil, setBatchError(err, targets, i)
		}
		batch.Objects = append(batch.Objects, setObjectResult{Object: t.ref, Id: t.id, Result: result})
		lines = append(lines, editSummary(t.label, result))
	}
	batch.Written = len(batch.Objects)
	lines = append(lines, fmt.Sprintf("%d objects written", batch.Written))
	return &Result{Text: strings.Join(lines, "\n"), JSON: batch}, nil
}

// setBatchResult / setObjectResult are the multi-object machine shape: one
// entry per object, in the order the caller listed them.
type setBatchResult struct {
	Objects []setObjectResult `json:"objects"`
	Written int               `json:"written"`
}

type setObjectResult struct {
	Object string              `json:"object"`
	Id     string              `json:"id"`
	Result *v2model.EditResult `json:"result"`
}

// resolveBatchError re-frames a reference that did not resolve. Resolution
// happens before the first write, so the fact to lead with is that nothing
// was written — a caller reading "not found" mid-list would otherwise have
// to guess how far the call got.
func resolveBatchError(err error, ref string, refs []string) error {
	if len(refs) < 2 {
		return err
	}
	return fmt.Errorf("nothing was written — every object is resolved before the first write, and %q did not resolve: %w", ref, err)
}

// setBatchError re-frames a failure part-way through a multi-object write.
// Two facts, in this order: what WAS written (the honest state — there is no
// cross-object transaction to roll back), and which object failed with the
// server's own words. The *ToolError is mutated in place rather than
// wrapped, exactly as deleteBatchError does, because Run's steer path
// returns the ToolError it finds and would drop a wrapper's text.
func setBatchError(err error, targets []setTarget, failed int) error {
	var written []string
	for _, t := range targets[:failed] {
		written = append(written, t.label)
	}
	var pending []string
	for _, t := range targets[failed+1:] {
		pending = append(pending, t.label)
	}
	prefix := fmt.Sprintf("wrote %d of %d", len(written), len(targets))
	if len(written) > 0 {
		prefix += " (" + strings.Join(written, ", ") + ")"
	}
	// the sentence that must never be omitted: these writes are separate
	// commits, so what is reported above IS the state on disk
	tail := "; the objects are written one at a time and nothing rolls back"
	if len(pending) > 0 {
		tail += ", so " + strings.Join(pending, ", ") + " were not attempted"
	}
	var te *ToolError
	if !errors.As(err, &te) {
		if unconfirmedWrite(err) {
			// no answer: this one object may yet be written, the rest is known
			return fmt.Errorf("%s — %s got no answer%s: %w", prefix, targets[failed].label, tail, err)
		}
		return fmt.Errorf("%s — %s was not written%s: %w", prefix, targets[failed].label, tail, err)
	}
	te.Text = fmt.Sprintf("%s — %s was not written%s: %s", prefix, targets[failed].label, tail, te.Text)
	return te
}

func (r *Runner) runCheckItem(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space, objectId, err := r.resolveObject(session, strArg(args, "object"), spaceArg(args))
	if err != nil {
		return nil, err
	}
	op := map[string]any{
		"op":  "update_block",
		"id":  strArg(args, "block"),
		"set": map[string]any{"checked": boolArg(args, "checked")},
	}
	result, err := r.patchOps(ctx, session, space, objectId, op, []string{"id"})
	if err != nil {
		return nil, err
	}
	return &Result{Text: editSummary(targetLabel(session, strArg(args, "object")), result), JSON: result}, nil
}

// anchorTarget maps the wrapper's after/under vocabulary onto the op
// targeting (under → inside; both omitted → root-append). Refs pass through
// verbatim — resolution is server-side (C4).
func anchorTarget(args map[string]any, op map[string]any) error {
	after := strArg(args, "after")
	under := strArg(args, "under")
	if after != "" && under != "" {
		return fmt.Errorf("give after or under, not both — after inserts next to the block, under inserts into it")
	}
	if after != "" {
		op["after"] = after
	}
	if under != "" {
		op["inside"] = under
	}
	return nil
}

func (r *Runner) runAddBlocks(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space, objectId, err := r.resolveObject(session, strArg(args, "object"), spaceArg(args))
	if err != nil {
		return nil, err
	}
	op := map[string]any{
		"op":       "insert_blocks",
		"markdown": strArg(args, "markdown"),
	}
	if err := anchorTarget(args, op); err != nil {
		return nil, err
	}
	result, err := r.patchOps(ctx, session, space, objectId, op, []string{"after", "inside"})
	if err != nil {
		return nil, err
	}
	return &Result{Text: editSummary(targetLabel(session, strArg(args, "object")), result), JSON: result}, nil
}

func (r *Runner) runEditText(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space, objectId, err := r.resolveObject(session, strArg(args, "object"), spaceArg(args))
	if err != nil {
		return nil, err
	}
	op := map[string]any{
		"op":      "replace_text",
		"find":    strArg(args, "find"),
		"replace": strArg(args, "replace"),
	}
	// block omitted (§8.21): the op's id is omitted too, and the SERVER
	// locates the block from the find snippet under the object lock
	// (APIV2.md §8.43) — same one-match-or-refuse rule this function used
	// to implement with its own GET, minus the read-then-patch TOCTOU (the
	// document could move between the locate read and the PATCH). The
	// refusals arrive server-shaped and steer.go/opsVocab re-spell them in
	// the tool vocabulary. No ref field is passed when id is absent: the
	// ambiguity retry has nothing to rewrite, so a locator ambiguity
	// surfaces directly instead of costing a wasted re-read.
	var refFields []string
	if blockRef := strArg(args, "block"); blockRef != "" {
		op["id"] = blockRef
		refFields = []string{"id"}
	}
	result, err := r.patchOps(ctx, session, space, objectId, op, refFields)
	if err != nil {
		return nil, err
	}
	return &Result{Text: editSummary(targetLabel(session, strArg(args, "object")), result), JSON: result}, nil
}

func (r *Runner) runSetCell(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space, objectId, err := r.resolveObject(session, strArg(args, "object"), spaceArg(args))
	if err != nil {
		return nil, err
	}
	// an empty value means "clear the cell" — the op documents null as clear
	var value any = strArg(args, "value")
	if value == "" {
		value = nil
	}
	op := map[string]any{
		"op":       "set_cell",
		"table_id": strArg(args, "table"),
		"row":      strArg(args, "row"),
		"col":      strArg(args, "col"),
		"value":    value,
	}
	result, err := r.patchOps(ctx, session, space, objectId, op, []string{"table_id", "row", "col"})
	if err != nil {
		return nil, err
	}
	return &Result{Text: editSummary(targetLabel(session, strArg(args, "object")), result), JSON: result}, nil
}

func (r *Runner) runMoveBlock(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space, objectId, err := r.resolveObject(session, strArg(args, "object"), spaceArg(args))
	if err != nil {
		return nil, err
	}
	op := map[string]any{
		"op": "move_block",
		"id": strArg(args, "block"),
	}
	if err := anchorTarget(args, op); err != nil {
		return nil, err
	}
	result, err := r.patchOps(ctx, session, space, objectId, op, []string{"id", "after", "inside"})
	if err != nil {
		return nil, err
	}
	return &Result{Text: editSummary(targetLabel(session, strArg(args, "object")), result), JSON: result}, nil
}

// maxDeleteBlocks bounds one delete_block call's reference list. The bound
// is wrapper-side so an over-long list earns a refusal in the tool's own
// vocabulary — the server's 512-op cap answers in PATCH terms ("split the
// edit across several PATCH requests") a model driving this tool never sees.
const maxDeleteBlocks = 64

// runDeleteBlock deletes one or SEVERAL blocks in one call. The batch form
// exists because of a measured chain-length cliff (manifest.go records the
// numbers): models that had to chain delete×3 dropped the third call, and
// batching turns the 4-call dependent chain into 2. All references travel
// in ONE PATCH — the server applies the batch to a child state committed
// with a single Apply, so either every named block is deleted or none is;
// a reference that fails to resolve refuses the whole call before anything
// is removed. Each ref still rides the existing block-reference path (the
// op's id field, server-resolved per C4, ambiguity-retried per §7.4). No
// wrapper-side pre-resolution is needed for order safety: block ids are
// stable state ids — deleting one block never renames another — and a
// suffix label can only get LESS ambiguous as earlier ops shrink the pool.
func (r *Runner) runDeleteBlock(ctx context.Context, session *Session, args map[string]any) (*Result, error) {
	space, objectId, err := r.resolveObject(session, strArg(args, "object"), spaceArg(args))
	if err != nil {
		return nil, err
	}
	refs, err := splitBlockRefs(strArg(args, "block"))
	if err != nil {
		return nil, err
	}
	ops := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		op := map[string]any{
			"op": "delete_block",
			"id": ref,
		}
		if boolArg(args, "recursive") {
			op["recursive"] = true
		}
		ops = append(ops, op)
	}
	result, err := r.patchOpsBatch(ctx, session, space, objectId, ops, []string{"id"})
	if err != nil {
		return nil, deleteBatchError(err, refs)
	}
	return &Result{Text: editSummary(targetLabel(session, strArg(args, "object")), result), JSON: result}, nil
}

// splitRefList is THE comma-separated reference-list rule, shared by every
// argument that takes several references (delete_block's `block`,
// set_properties' `object`). Whitespace around a ref and empty segments (a
// trailing comma, a doubled one) are tolerated — the intent is unambiguous
// — and a reference listed twice is reported as a duplicate rather than
// deduplicated: silently collapsing it could mask a caller that believed it
// named two different things. The refusal TEXTS stay with the callers,
// because a delete and a property write have to say different things about
// what did not happen; the parsing does not fork.
func splitRefList(list string) (refs []string, duplicate string) {
	seen := map[string]bool{}
	for _, part := range strings.Split(list, ",") {
		ref := strings.TrimSpace(part)
		if ref == "" {
			continue
		}
		if seen[ref] {
			return nil, ref
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs, ""
}

// splitBlockRefs parses delete_block's comma-separated reference list. A
// reference listed twice is refused, not deduplicated: the second op would
// fail as not-found after the first delete and refuse the whole batch with a
// message about a block the caller DID name correctly, which is the
// confusing shape.
func splitBlockRefs(list string) ([]string, error) {
	refs, duplicate := splitRefList(list)
	if duplicate != "" {
		return nil, fmt.Errorf("block %q is listed more than once — name each block once; nothing was deleted", duplicate)
	}
	if len(refs) == 0 {
		// validateArgs already refused an empty required string; this catches
		// a list of only separators (",,")
		return nil, fmt.Errorf("block names no block — give %s, or several separated by commas", blockArgDescription)
	}
	if len(refs) > maxDeleteBlocks {
		return nil, fmt.Errorf("delete_block takes at most %d blocks in one call (got %d) — split the list; nothing was deleted", maxDeleteBlocks, len(refs))
	}
	return refs, nil
}

// opsIndexPathRe matches the server's ops[i]-scoped path vocabulary for the
// delete batch's one ref field.
var opsIndexPathRe = regexp.MustCompile(`ops\[\d+\]\.id`)

// opsIndexPrefixRe strips any remaining ops[i]. prefix.
var opsIndexPrefixRe = regexp.MustCompile(`ops\[\d+\]\.`)

// deleteBatchError re-frames a failed multi-reference delete. Two facts the
// model MUST get, in this order: nothing was deleted (a partial delete that
// reads as success is the worst outcome — the batch is atomic server-side,
// so the wrapper can state this truthfully), and WHICH reference failed
// (the server names it verbatim; the position in the caller's list is
// appended when the text identifies one). Server paths speak ops[i], a
// vocabulary this tool's caller never sent — re-spelled to `block`, the way
// opsVocab does for the single-op tools. A single-reference call keeps its
// error untouched: it is the shape every other block tool reports.
func deleteBatchError(err error, refs []string) error {
	if len(refs) < 2 {
		return err
	}
	var te *ToolError
	if !errors.As(err, &te) {
		if unconfirmedWrite(err) {
			// no answer: the batch may yet be applied, as a whole
			return fmt.Errorf("the %d deletes apply together or not at all: %w", len(refs), err)
		}
		return fmt.Errorf("deleted nothing — the %d deletes apply together or not at all: %w", len(refs), err)
	}
	pos := ""
	for i, ref := range refs {
		if strings.Contains(te.Text, strconv.Quote(ref)) {
			pos = fmt.Sprintf(" (block %d of the %d given)", i+1, len(refs))
			break
		}
	}
	rewrite := func(s string) string {
		s = opsIndexPathRe.ReplaceAllString(s, "block")
		return opsIndexPrefixRe.ReplaceAllString(s, "")
	}
	te.Text = fmt.Sprintf("deleted nothing — the %d deletes apply together or not at all: %s%s", len(refs), rewrite(te.Text), pos)
	for i := range te.Issues {
		te.Issues[i].Path = rewrite(te.Issues[i].Path)
		te.Issues[i].Message = rewrite(te.Issues[i].Message)
		te.Issues[i].Hint = rewrite(te.Issues[i].Hint)
	}
	return te
}

// rawJSONResult wraps a raw document for the JSON output channel.
func rawJSONResult(doc []byte) any {
	return jsonRaw(doc)
}

type jsonRaw []byte

func (r jsonRaw) MarshalJSON() ([]byte, error) { return r, nil }
