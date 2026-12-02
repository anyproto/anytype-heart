package v2service

// apiv2schema.go derives the document schema THIS API serves and accepts from
// the format's own published schema.
//
// The format has two published schemas and neither fits this surface. The full
// schema describes an EXPORTED document: it carries the legends, the store's
// minted keys and the export provenance that only a live space can produce, so
// serving it advertises members a caller cannot supply and this API does not
// return. The authoring subset is built for BUNDLE authoring — composing a
// whole space offline, where `internal_key` is the anchor every cross-reference
// resolves through — and it identifies a type by a member this API ignores
// while forbidding the one this API identifies a type by. Both are right for
// their own consumer; neither is right for this one.
//
// So this is the third artifact, and it is DERIVED rather than written. The
// full/authoring pair drifted into an inverted identity contract that nobody
// noticed until it was diffed; a third hand-maintained copy would drift the
// same way. Here the delta is one list, and the invariant that every document
// valid under it is valid AnyBlock JSON is a test rather than a promise.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
)

// apiV2ExcludedMember is one root member the format publishes and this API
// neither serves nor accepts, with the reason it does not travel here.
type apiV2ExcludedMember struct {
	member string
	why    string
}

// apiV2ExcludedMembers is the whole delta between the format's document and
// this API's. Every entry is a member an export writes and a caller of THIS
// surface can neither supply nor resolve.
var apiV2ExcludedMembers = []apiV2ExcludedMember{
	{"property_internal_keys", "an export legend: it rebinds every spelling in the document to the stored key it names, so a caller could aim a value at a property they never spelled in `properties`. Refused on write by rejectExportLegends."},
	{"option_ids", "the same legend, for select option names."},
	{"uninstalled", "a type the user removed. This API never serves one: the type listings filter isUninstalled and a direct read refuses a corpse outright, so the member cannot reach a caller."},
	{"root", "output-only in the format: an escape hatch for non-default root-block attributes a caller does not write."},
	{"store", "output-only in the format."},
	{"file_remote", "remote file metadata a caller cannot mint; the file endpoints own this."},
	{"property_settings", "the definition of a property document, which POST /v2/spaces/{space_id}/properties owns with its own body shape."},
	{"type_internal_key", "the STORED type key. This API spells a type by its minted api slug — that is what the `type` member already carries and what GET /v2/spaces/{space_id}/types/{type} accepts back — so the stored key is redundant here, and for a space's own type it is a bson id a caller cannot address anything with."},
}

// apiV2ExcludedSet is the same list as a set, for the response trim.
var apiV2ExcludedSet = func() map[string]bool {
	set := make(map[string]bool, len(apiV2ExcludedMembers))
	for _, e := range apiV2ExcludedMembers {
		set[e.member] = true
	}
	return set
}()

// apiV2AddedMembers are root members THIS API serves that the format's
// document does not have: facts about the live object that no export
// carries and no caller authors. Each is declared x-output-only — the
// format's own marker for a member a read serves and a write ignores — and
// normalizeCreateBody strips them from a create body, so a read body still
// writes back.
var apiV2AddedMembers = map[string]map[string]any{
	"discussion": {
		"type":          "string",
		"maxLength":     256,
		"x-output-only": true,
		"description":   "The id of this object's discussion (its comment thread), present when one exists. It is a chat: the chat operations take it as chat_id. Start one with create_discussion.",
	},
	"link": {
		"type":          "string",
		"maxLength":     maxCrossSpaceLinkDest,
		"x-output-only": true,
		"description":   "The anytype:// link that opens this object in the Anytype app, with full ids, to give to a person.",
	},
}

// apiV2DocumentSchema is the format's document schema with the excluded
// members removed and the API's own added, computed once. A failure returns
// the full schema unchanged rather than nothing: a schema that advertises
// too much is a documentation bug, an absent one breaks discovery.
var apiV2DocumentSchema = sync.OnceValue(func() []byte {
	trimmed, err := trimExcludedMembers(anyblockjson.SchemaJSON(), apiV2ExcludedSet)
	if err != nil {
		return anyblockjson.SchemaJSON()
	}
	widened, err := addAPIMembers(trimmed, apiV2AddedMembers)
	if err != nil {
		return trimmed
	}
	optional, err := formatVersionOptional(widened)
	if err != nil {
		return widened
	}
	reworded, err := rewordSameSpaceLinks(optional)
	if err != nil {
		return optional
	}
	return reworded
})

// apiV2ValidateSchema is the format's own schema with formatVersion
// optional and the read members validate ignores declared
// (apiV2ValidationIgnored), computed once; a failure serves it unchanged.
var apiV2ValidateSchema = sync.OnceValue(func() []byte {
	optional, err := formatVersionOptional(anyblockjson.SchemaJSON())
	if err != nil {
		return anyblockjson.SchemaJSON()
	}
	declared, err := addAPIMembers(optional, apiV2ValidationIgnored())
	if err != nil {
		return optional
	}
	reworded, err := rewordSameSpaceLinks(declared)
	if err != nil {
		return declared
	}
	return reworded
})

// codecTwoParameterLink and apiTwoParameterLink are the codec's line about
// the two-parameter deep link in its block-text descriptions, and what the
// API serves in its place. The codec only parses; this API stores a
// two-parameter link into the request's own space as an object link
// (spacelinks.go), so the codec's "another space" alone would undersell it.
const (
	codecTwoParameterLink = "`[text](anytype://object?objectId=<id>&spaceId=<space_id>)` links to an object in another space"
	apiTwoParameterLink   = "`[text](anytype://object?objectId=<id>&spaceId=<space_id>)` links to an object in the space it names: another space, or this one, where it is stored as the link above"
)

// rewordSameSpaceLinks replaces codecTwoParameterLink in every description
// of a served schema.
func rewordSameSpaceLinks(raw []byte) ([]byte, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("decode document schema: %w", err)
	}
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for k, v := range n {
				if text, ok := v.(string); ok && k == "description" {
					n[k] = strings.ReplaceAll(text, codecTwoParameterLink, apiTwoParameterLink)
					continue
				}
				walk(v)
			}
		case []any:
			for _, v := range n {
				walk(v)
			}
		}
	}
	walk(root)
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode document schema: %w", err)
	}
	return out, nil
}

// formatVersionOptional takes formatVersion out of a document schema's
// required list: every write assumes the current format when the member is
// absent (withCurrentFormat), so a caller is not asked for it. It stays
// declared, since an export pasted back carries it.
func formatVersionOptional(raw []byte) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("decode document schema: %w", err)
	}
	setOrDelete(root, "required", withoutExcluded(root["required"], map[string]bool{"formatVersion": true}))
	if props, ok := root["properties"].(map[string]any); ok {
		if member, ok := props["formatVersion"].(map[string]any); ok {
			member["description"] = "optional on a write: omitted, the current version is assumed"
		}
	}
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode document schema: %w", err)
	}
	return out, nil
}

// addAPIMembers declares the API's own root members on a document schema.
func addAPIMembers(raw []byte, added map[string]map[string]any) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("decode document schema: %w", err)
	}
	props, ok := root["properties"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("document schema root has no properties")
	}
	for member, schema := range added {
		props[member] = schema
	}
	return json.Marshal(root)
}

// trimExcludedMembers removes each excluded member from a document schema's
// root, together with the conditional gates that exist only to forbid it.
//
// The gates are the subtle part. A root allOf branch says "this member is
// false unless `kind` is X"; once the member is undeclared that clause is
// merely redundant, so it is dropped. One branch also REQUIRES a member
// (property_settings, when kind is a property document) and that clause is
// not redundant — left in place beside an undeclared member it would make
// that kind unsatisfiable, so it is dropped too. A branch whose then/else
// empties out is dropped whole.
func trimExcludedMembers(raw []byte, excluded map[string]bool) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("decode document schema: %w", err)
	}

	if props, ok := root["properties"].(map[string]any); ok {
		for member := range excluded {
			delete(props, member)
		}
	}
	setOrDelete(root, "required", withoutExcluded(root["required"], excluded))

	if branches, ok := root["allOf"].([]any); ok {
		kept := make([]any, 0, len(branches))
		for _, raw := range branches {
			branch, ok := raw.(map[string]any)
			if !ok {
				kept = append(kept, raw)
				continue
			}
			for _, arm := range []string{"then", "else"} {
				body, ok := branch[arm].(map[string]any)
				if !ok {
					continue
				}
				if props, ok := body["properties"].(map[string]any); ok {
					for member := range excluded {
						delete(props, member)
					}
					if len(props) == 0 {
						delete(body, "properties")
					}
				}
				setOrDelete(body, "required", withoutExcluded(body["required"], excluded))
				if len(body) == 0 {
					delete(branch, arm)
				}
			}
			if _, hasThen := branch["then"]; !hasThen {
				if _, hasElse := branch["else"]; !hasElse {
					continue // the branch only ever gated an excluded member
				}
			}
			kept = append(kept, branch)
		}
		root["allOf"] = kept
	}

	return json.Marshal(root)
}

// setOrDelete assigns a value, or removes the key when there is nothing left:
// assigning a nil here would serialise as JSON null, which is not a valid
// `required` and fails the metaschema.
func setOrDelete(node map[string]any, key string, value any) {
	if value == nil {
		delete(node, key)
		return
	}
	node[key] = value
}

// withoutExcluded returns a required list with the excluded names removed, or
// nil when nothing is left (so the caller's assignment deletes the key).
func withoutExcluded(value any, excluded map[string]bool) any {
	names, ok := value.([]any)
	if !ok {
		return nil
	}
	kept := make([]any, 0, len(names))
	for _, n := range names {
		if name, ok := n.(string); ok && excluded[name] {
			continue
		}
		kept = append(kept, n)
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// trimAPIDocumentEnvelope drops the excluded members from a document this API
// is about to serve, so a response matches the schema the same API publishes.
// The read path can emit a legend for a spelling its vocabulary cannot invert;
// that is an export's business, and a caller of this surface addresses
// properties by the served slug instead.
func trimAPIDocumentEnvelope(fields map[string]json.RawMessage) {
	for member := range apiV2ExcludedSet {
		delete(fields, member)
	}
}

// ---- per-kind narrowing ----
//
// Three discovery kinds serve the document schema: object, template and
// type_document. Serving the one trimmed schema for all three was
// measured as a byte-identical 44 KB three times (surface audit SA-c), and
// it advertised members the operation refuses: a type document with
// `blocks` is refused on create, a template must name `template_for`, and
// POST objects takes kind page or template only. Each kind now serves the
// document schema narrowed to what its operation accepts — the delta is
// data (apiV2KindNarrowings), derived from the trimmed schema at first use,
// and the invariant that a document valid under a narrowed schema is valid
// under the document schema is a test.

// apiV2KindNarrowing is one kind's delta from the document schema.
type apiV2KindNarrowing struct {
	// kinds is the closed `kind` vocabulary; one value becomes a const
	kinds []string
	// kindDescription describes `kind` where its name invites a wrong value
	kindDescription string
	// drop are root members the operation refuses or ignores
	drop []string
	// require are root members the operation demands
	require []string
	// add are root members the OPERATION takes that the document format does
	// not have: a create directive, lifted out of the body before the
	// document is validated. Widening a narrowing sounds like a
	// contradiction, and is not: the delta describes what the endpoint
	// accepts, and a member the endpoint accepts but never stores belongs in
	// the schema a caller writes against. It is also why an example must not
	// use one — an example is checked against the format.
	add map[string]string
}

// apiV2KindNarrowings is the whole delta, per kind. A kind absent here
// serves the document schema unchanged.
var apiV2KindNarrowings = map[string]apiV2KindNarrowing{
	// POST objects: validateDocumentRefs takes documentCreateKinds and sends
	// object_type to its own endpoint; type_settings is refused by the
	// format on every kind here
	"object": {
		kinds: documentCreateKindNames(),
		// the lookup that serves this schema is kind object, and callers
		// sent kind "object" (endpointKindIssues)
		kindDescription: apiV2ObjectKindDescription,
		drop:            []string{"type_settings", "uninstalled"},
		add:             map[string]string{"template": apiV2TemplateMember},
	},
	// POST templates: kind and type default to template, the target type
	// is required (createFromDocument with requireTemplate); a template of
	// a set carries its query_source, so that stays
	"template": {
		kinds:   []string{"template"},
		drop:    []string{"type_settings", "uninstalled", "collection_items"},
		require: []string{"template_for"},
	},
	// POST types (document form): CreateType injects kind object_type and
	// refuses blocks; the other dropped members belong to instances
	"type_document": {
		kinds: []string{"object_type"},
		drop:  []string{typeDocumentRefusedOnCreate, "template_for", "collection_items", "query_source", "layout_width_percent"},
	},
}

// apiV2ObjectKindDescription describes create_object's `kind`: the
// document's kind, which an ordinary object leaves out.
const apiV2ObjectKindDescription = "document kind: omit it for an ordinary object; template makes a template"

// documentCreateKindNames is documentCreateKinds without the omitted
// spelling, sorted: the closed vocabulary a schema can state.
func documentCreateKindNames() []string {
	names := make([]string, 0, len(documentCreateKinds))
	for kind := range documentCreateKinds {
		if kind != "" {
			names = append(names, kind)
		}
	}
	sort.Strings(names)
	return names
}

// apiV2ValidateKind is the discovery kind that serves the document schema
// as the validator applies it: the format's full schema, unnarrowed.
const apiV2ValidateKind = "document"

// apiV2KindSchemas caches each narrowed schema; the input is constant.
var apiV2KindSchemas sync.Map // kind → []byte

// apiV2KindSchema is the document schema narrowed for one discovery kind.
// A kind without a narrowing, or a narrowing that fails, serves the
// document schema: too wide is a documentation bug, absent breaks discovery.
func apiV2KindSchema(kind string) []byte {
	if kind == apiV2ValidateKind {
		// what POST /v2/validate checks is the format's own schema, legends
		// and all (anyblockjson.Validate); the trimmed schema describes what
		// a create accepts, which is narrower. Its formatVersion is optional
		// as everywhere: the endpoint assumes the current one.
		return apiV2ValidateSchema()
	}
	if cached, ok := apiV2KindSchemas.Load(kind); ok {
		return cached.([]byte)
	}
	narrowing, ok := apiV2KindNarrowings[kind]
	if !ok {
		return apiV2DocumentSchema()
	}
	narrowed, err := narrowDocumentSchema(apiV2DocumentSchema(), narrowing)
	if err != nil {
		narrowed = apiV2DocumentSchema()
	}
	apiV2KindSchemas.Store(kind, narrowed)
	return narrowed
}

// narrowDocumentSchema applies one narrowing: drops the members the way the
// excluded members are dropped (trimExcludedMembers: from the root, from
// every conditional gate's arms, and a gate left with nothing goes with
// them, while a gate that also constrains a kept member keeps that part),
// closes `kind`, adds the requirements, and prunes the definitions nothing
// references any more (the block family alone is a quarter of the document
// schema).
func narrowDocumentSchema(raw []byte, n apiV2KindNarrowing) ([]byte, error) {
	dropped := make(map[string]bool, len(n.drop))
	for _, member := range n.drop {
		dropped[member] = true
	}
	trimmed, err := trimExcludedMembers(raw, dropped)
	if err != nil {
		return nil, fmt.Errorf("drop narrowed members: %w", err)
	}
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil, fmt.Errorf("decode trimmed document schema: %w", err)
	}
	props, ok := root["properties"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("document schema has no properties")
	}
	switch len(n.kinds) {
	case 0:
	case 1:
		props["kind"] = map[string]any{"const": n.kinds[0]}
	default:
		props["kind"] = map[string]any{"enum": n.kinds}
	}
	if kind, ok := props["kind"].(map[string]any); ok && n.kindDescription != "" {
		kind["description"] = n.kindDescription
	}
	for member, schema := range n.add {
		var node any
		if err := json.Unmarshal([]byte(schema), &node); err != nil {
			return nil, fmt.Errorf("decode added member %s: %w", member, err)
		}
		props[member] = node
	}
	if len(n.require) > 0 {
		required, _ := root["required"].([]any)
		for _, member := range n.require {
			required = append(required, member)
		}
		root["required"] = required
	}
	pruneUnreferencedDefs(root)
	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode narrowed document schema: %w", err)
	}
	return out, nil
}

// pruneUnreferencedDefs keeps only the `$defs` reachable from the schema
// body, transitively through the definitions themselves.
func pruneUnreferencedDefs(root map[string]any) {
	defs, ok := root["$defs"].(map[string]any)
	if !ok {
		return
	}
	reachable := map[string]bool{}
	var walk func(node any)
	walk = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok && strings.HasPrefix(ref, "#/$defs/") {
				name := strings.TrimPrefix(ref, "#/$defs/")
				if !reachable[name] {
					reachable[name] = true
					walk(defs[name])
				}
			}
			for _, child := range v {
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	for key, child := range root {
		if key != "$defs" {
			walk(child)
		}
	}
	for name := range defs {
		if !reachable[name] {
			delete(defs, name)
		}
	}
	if len(defs) == 0 {
		delete(root, "$defs")
	}
}
