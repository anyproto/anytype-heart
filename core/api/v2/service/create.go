package v2service

// create.go implements the object create surface:
// POST /v2/spaces/{space_id}/objects (full AnyBlock document or the
// {type, name, properties, markdown} shortcut — discriminated per §8/R7 on
// the presence of formatVersion/blocks) and POST .../templates. The create path is
// snapshot-based: anyblockjson.Unmarshal → apicore.ObjectCreator (one change
// set), with create-missing resolvers (resolver.go) and the referential
// validation layer (refs.go) in front.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"

	"github.com/gogo/protobuf/types"
)

// docEnvelope is the light envelope decode used for referential validation
// before Unmarshal runs (no side effects yet at that point).
type docEnvelope struct {
	Kind        string                     `json:"kind"`
	Type        string                     `json:"type"`
	TemplateFor string                     `json:"template_for"`
	Properties  map[string]json.RawMessage `json:"properties"`
	// TypeSettings is the §2a gated subtree of a TYPE document. The envelope
	// `key` and the top-level `type_properties` array both moved in here —
	// `key` as `api_key` (it was always the apiObjectKey slug) and the array
	// as `property_definitions`. Only the two members this package's own
	// logic reads are modelled: the rest reach the store through
	// anyblockjson.Unmarshal and the snapshot, never through this struct.
	TypeSettings *typeSettingsEnvelope `json:"type_settings"`
	Items        []string              `json:"collection_items"`
	// QuerySource is a query document's source: the types it queries, or the
	// properties whose holders it lists. Both are references to what the
	// space has (validateQuerySource).
	QuerySource *querySourceEnvelope `json:"query_source"`
}

type querySourceEnvelope struct {
	Types      []string `json:"types"`
	Properties []string `json:"properties"`
	// rewritten is set when validateQuerySource replaced an entry with the
	// spelling the import resolves, and the body has to carry it too
	rewritten bool
}

// typeSettingsEnvelope is the slice of §2a's type_settings the API's own
// identity and validation layers read.
type typeSettingsEnvelope struct {
	ApiKey              string          `json:"api_key"`
	PropertyDefinitions json.RawMessage `json:"property_definitions"`
}

// apiKey is the caller's proposed api slug, nil-safe.
func (e docEnvelope) apiKey() string {
	if e.TypeSettings == nil {
		return ""
	}
	return e.TypeSettings.ApiKey
}

// propertyDefinitions is the §2a property-definition array, nil-safe.
func (e docEnvelope) propertyDefinitions() json.RawMessage {
	if e.TypeSettings == nil {
		return nil
	}
	return e.TypeSettings.PropertyDefinitions
}

// v2ObjectShortcut contains the fields accepted by the create shortcut.
type v2ObjectShortcut struct {
	Type               string                     `json:"type"`
	Name               string                     `json:"name"`
	Properties         map[string]json.RawMessage `json:"properties"`
	Markdown           string                     `json:"markdown"`
	LayoutWidthPercent json.RawMessage            `json:"layout_width_percent"`
	Icon               json.RawMessage            `json:"icon"`
}

// shortcutKeys gates the shortcut body. `template` is absent on purpose: it
// is lifted out of the body before the discriminator runs (liftTemplate), so
// by the time this gate is reached no create body has one, whichever form it
// was sent in.
//
// `icon` is the document's own member, same slot and same shape, so the
// shortcut takes it too: an icon beside a name and a markdown body was the one
// mixed body callers actually sent, and the document form it used to select
// then refused the name and the body rather than the member that chose it.
// Without a name or markdown beside it the body stays the document it always
// was (picksDocumentForm).
var shortcutKeys = map[string]bool{"type": true, "name": true, "icon": true, "properties": true, "markdown": true, "layout_width_percent": true}

// shortcutOnlyKeys are the shortcut members the full document has no root
// member for: the display name and the markdown body, which the document
// spells properties.name and blocks.
var shortcutOnlyKeys = []string{"name", "markdown"}

// docCreateOptions parameterizes the shared document create path.
type docCreateOptions struct {
	dryRun          bool
	requireTemplate bool // POST /templates: template_for is mandatory
	// createMissingOptions is the request's ?create_missing_options=true consent, carried
	// to the resolver that would otherwise mint a select option for a name
	// that matches nothing.
	createMissingOptions bool
	// optionSites locates the request member an option name came from, for
	// a document the server composed (a query): its option refusals would
	// otherwise point into the composed document. Nil means the body is the
	// caller's own, addressed through its properties map.
	optionSites func(key domain.RelationKey, name string) *optionErrorSite
	// template is the create body's `template` member, lifted before
	// validation: a template id, the word none, or empty for absent.
	// honourTemplates gates the whole mechanism — the type's default template
	// included — to POST /objects.
	//
	// The other document creates are excluded because their document is
	// composed by the server, not by the caller: a query and a collection are
	// built around a dataview this endpoint generates, and dropping a
	// template's blocks into one would blend two structures nobody asked to
	// merge. A type of theirs that carries a default template still honours it
	// through POST /objects, which is where a caller creates an instance.
	template        string
	honourTemplates bool
	// sentBody is the shortcut's word that the request sent a markdown body,
	// carried because the document may no longer show it: a body that is
	// only the title is lifted into the name and leaves no blocks behind,
	// and the caller still chose its content rather than the type's default.
	sentBody bool
}

// CreateObject implements POST /v2/spaces/{space_id}/objects.
func (s *Service) CreateObject(ctx context.Context, spaceId string, body []byte, dryRun, createMissingOptions bool) (*v2model.CreateResult, error) {
	if err := s.ensureSpaceWrite(ctx, spaceId); err != nil {
		return nil, err
	}
	fields, err := parseEnvelope(body)
	if err != nil {
		return nil, v2model.ValidationFailed("request body is not a JSON object",
			v2model.Issue{Message: err.Error()})
	}
	// a version marker the reader cannot read is the verdict before any
	// other: every refusal and repair below reads the members under the
	// current grammar, which is not the one such a body was written in
	if err := formatVersionVerdict(body); err != nil {
		return nil, err
	}
	stripped, err := stripReadEnvelope(fields, formlessReadMembers)
	if err != nil {
		return nil, err
	}
	template, lifted, err := liftTemplate(fields)
	if err != nil {
		return nil, err
	}
	if lifted || stripped {
		if body, err = encodeEnvelope(fields); err != nil {
			return nil, err
		}
	}
	opts := docCreateOptions{
		dryRun:               dryRun,
		createMissingOptions: createMissingOptions,
		template:             template,
		honourTemplates:      true,
	}

	// §8/R7 discriminator: a member only the document has (blocks, kind,
	// formatVersion, cover…) picks the full document; a key neither form
	// takes stays with the shortcut, whose refusal lists its accepted members
	if picksDocumentForm(fields) {
		if err := mixedCreateFormError(fields); err != nil {
			return nil, err
		}
		return s.createFromDocument(ctx, spaceId, body, opts)
	}
	return s.createFromShortcut(ctx, spaceId, fields, opts)
}

// documentOnlyMembers are the object document's root members the shortcut
// does not take, read from the served schema so the two cannot drift.
var documentOnlyMembers = sync.OnceValue(func() map[string]bool {
	var root struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	members := map[string]bool{"formatVersion": true, "version": true, "blocks": true}
	if err := json.Unmarshal(apiV2KindSchema("object"), &root); err != nil {
		return members
	}
	for name := range root.Properties {
		if !shortcutKeys[name] {
			members[name] = true
		}
	}
	return members
})

// picksDocumentForm reports whether a create body is the full document
// form: it carries a member only the document takes, or it carries none of
// the shortcut-only members (name, markdown) and is one of the two documents
// the shortcut also reads as members of its own:
//
//   - an icon: the document's own member, and a typed body of properties and
//     an icon was a document before the shortcut took icons, so it stays one,
//     with the document's normalization (a pasted read's etag and warnings)
//     and its duplicate-member checks;
//   - a width with no type: a document may rely on the default page type,
//     while the shortcut requires an explicit one.
//
// A body of properties alone stays with the shortcut, whose refusal names the
// missing type.
func picksDocumentForm(fields map[string]json.RawMessage) bool {
	if fields["name"] == nil && fields["markdown"] == nil {
		if fields["icon"] != nil {
			return true
		}
		if fields["layout_width_percent"] != nil && fields["type"] == nil {
			return true
		}
	}
	only := documentOnlyMembers()
	for key := range fields {
		if only[key] {
			return true
		}
	}
	return false
}

// mixedCreateFormError refuses a body that carries a shortcut-only member
// (name, markdown) beside members only the document takes. The document
// members are what picked the form, so the refusal is addressed to them:
// left to the document validation, the body was refused at name and
// markdown, the two members the caller had right, and the ones that needed
// moving were never named. Each issue carries the same repair: for the
// shortcut, drop every member it does not take (and add the type it
// requires); for the document, where it takes the name and the markdown.
//
// CreateObject has already refused a version marker the reader cannot read,
// so the members here are the current grammar's. The shortcut repair names
// at most maxRepairMembers members and counts the rest: a body can carry
// any number of root members, and the refusal stays one bounded text.
func mixedCreateFormError(fields map[string]json.RawMessage) error {
	var sent, moves []string
	for _, key := range shortcutOnlyKeys {
		if _, ok := fields[key]; !ok {
			continue
		}
		sent = append(sent, key)
		switch key {
		case "name":
			moves = append(moves, "the name in properties.name")
		case "markdown":
			moves = append(moves, "the body as blocks")
		}
	}
	if len(sent) == 0 {
		return nil
	}
	only := documentOnlyMembers()
	// the issues go to the members that picked the document form; the
	// shortcut repair drops every member the shortcut does not take
	var members, drop []string
	for _, key := range sortedKeys(fields) {
		if only[key] {
			members = append(members, key)
		}
		if !shortcutKeys[key] {
			drop = append(drop, key)
		}
	}
	keep := "drop " + repairMemberList(drop)
	if fields["type"] == nil {
		keep += " and add type, the type key"
	}
	issues := make([]v2model.Issue, 0, len(members))
	for _, key := range members {
		issues = append(issues, v2model.Issue{
			Path:    v2model.MemberPointer(key),
			Message: fmt.Sprintf("%s belongs to the full document form, which takes no %s", key, strings.Join(sent, " or ")),
		}.Hintf("to keep the shortcut, %s; or send the document form with %s; %s shows it",
			keep, strings.Join(moves, " and "), v2model.RefGetSchema("object")))
	}
	return v2model.ValidationFailed("the body mixes the shortcut and the full document form", issues...)
}

// The repair's list of members is bounded twice: by count and by bytes. A
// member name is the caller's text and can be as long as the body, and the
// repair rides every issue of the refusal, so a pasted key must not be
// copied into it whole.
const (
	// maxRepairMembers bounds how many members a repair names.
	maxRepairMembers = 8
	// maxRepairNameBytes bounds one displayed name; a longer one is cut at
	// a character boundary and marked.
	maxRepairNameBytes = 64
	// maxRepairListBytes bounds the displayed names together.
	maxRepairListBytes = 256
)

// repairMemberList names members for a repair within maxRepairMembers names
// and maxRepairListBytes bytes, each name cut to maxRepairNameBytes, and
// counts the members it leaves out.
func repairMemberList(members []string) string {
	shown := make([]string, 0, maxRepairMembers)
	used := 0
	for _, member := range members {
		if len(shown) == maxRepairMembers {
			break
		}
		name := truncateRepairName(member)
		if len(shown) > 0 && used+len(name) > maxRepairListBytes {
			break
		}
		shown = append(shown, name)
		used += len(name)
	}
	if rest := len(members) - len(shown); rest > 0 {
		return fmt.Sprintf("%s and %d more the shortcut does not take", strings.Join(shown, ", "), rest)
	}
	return joinAnd(shown)
}

// truncateRepairName cuts a member name to maxRepairNameBytes at a
// character boundary.
func truncateRepairName(name string) string {
	if len(name) <= maxRepairNameBytes {
		return name
	}
	cut := maxRepairNameBytes
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut] + "..."
}

// formatVersionVerdict is the format's own refusal of a declared version
// marker it cannot read: a newer formatVersion (version_unsupported, naming
// both versions), an older or malformed one at /formatVersion, the legacy
// draft marker version 1, whose repair is a re-export, or a marker the body
// repeats. Nil when the body declares no marker or one the reader takes.
//
// The marker is judged on its own, in a probe holding nothing else: the
// format checks a whole body's JSON before its marker, so a duplicate member
// anywhere in it would otherwise be reported first and the marker never
// judged, and a repair offered for it under the current grammar. The probe
// is built from the body's raw members, not its decoded map, which keeps
// only the last of two equal keys: a marker the body repeats reaches the
// format repeated, and is refused as such. formatVersion is the marker when
// the body has one; the legacy version is judged only in its absence, since
// beside a readable formatVersion it is redundant rather than unreadable.
func formatVersionVerdict(body []byte) error {
	markers, err := rootMarkerMembers(body)
	if err != nil {
		return nil
	}
	key := "formatVersion"
	switch {
	case len(markers["version"]) > 1 && len(markers["formatVersion"]) <= 1:
		key = "version"
	case len(markers["formatVersion"]) == 0:
		key = "version"
	}
	if len(markers[key]) == 0 {
		return nil
	}
	var probe bytes.Buffer
	probe.WriteByte('{')
	for i, raw := range markers[key] {
		if i > 0 {
			probe.WriteByte(',')
		}
		fmt.Fprintf(&probe, "%q:", key)
		probe.Write(raw)
	}
	probe.WriteByte('}')
	err = anyblockjson.Validate(probe.Bytes())
	var verdict *anyblockjson.ValidationError
	if !errors.As(err, &verdict) || len(verdict.Issues) == 0 {
		return nil
	}
	if !verdict.NewerFormat {
		for _, issue := range verdict.Issues {
			if issue.Path != "/formatVersion" && issue.Path != "/version" {
				return nil
			}
		}
	}
	return mapUnmarshalError(probe.Bytes(), err, "object")
}

// rootMarkerMembers collects every occurrence of the version markers among a
// JSON object's top-level members, raw and in order, in one pass.
func rootMarkerMembers(body []byte) (map[string][]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object")
	}
	markers := map[string][]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if key == "formatVersion" || key == "version" {
			markers[key] = append(markers[key], value)
		}
	}
	return markers, nil
}

// liftTemplate takes the `template` member off a create body and reports
// whether it was there. It is a create DIRECTIVE, not document content: an
// object does not store which template it came from, a read never serves the
// member back, and the interchange document is a closed set that would refuse
// it outright. So it is lifted here, before the shortcut gate and before the
// format validation, and the same member works in both body forms — the same
// seam `etag` and `warnings` take on their way in (normalizeCreateBody).
func liftTemplate(fields map[string]json.RawMessage) (string, bool, error) {
	raw, ok := fields["template"]
	if !ok {
		return "", false, nil
	}
	delete(fields, "template")
	var template string
	if err := json.Unmarshal(raw, &template); err != nil {
		return "", true, v2model.ValidationFailed("invalid template",
			v2model.Issue{Path: "/template", Message: "expected the id of a template object, or \"none\""})
	}
	return template, true, nil
}

// CreateTemplate implements POST /v2/spaces/{space_id}/templates: an AnyBlock
// document with template_for, routed through the generic object-create path
// (no create-from-body template RPC exists).
//
// The endpoint IS the kind, exactly as POST /types is: a template must now
// say `kind: "template"` (the type "template" stopped carrying that meaning
// on its own), and requiring a caller to restate what the URL already said
// is the trap C2 exists to avoid. Injected here rather than defaulted deeper
// so the whole create path below sees a document that is already complete.
func (s *Service) CreateTemplate(ctx context.Context, spaceId string, body []byte, dryRun, createMissingOptions bool) (*v2model.CreateResult, error) {
	if err := s.ensureSpaceWrite(ctx, spaceId); err != nil {
		return nil, err
	}
	fields, err := parseEnvelope(body)
	if err != nil {
		return nil, v2model.ValidationFailed("request body is not a JSON object",
			v2model.Issue{Message: err.Error()})
	}
	changed := false
	if _, ok := fields["kind"]; !ok {
		if fields["kind"], err = rawJSON("template"); err != nil {
			return nil, err
		}
		changed = true
	}
	if _, ok := fields["type"]; !ok {
		if fields["type"], err = rawJSON(string(bundle.TypeKeyTemplate)); err != nil {
			return nil, err
		}
		changed = true
	}
	if changed {
		if body, err = encodeEnvelope(fields); err != nil {
			return nil, err
		}
	}
	return s.createFromDocument(ctx, spaceId, body, docCreateOptions{dryRun: dryRun, requireTemplate: true, createMissingOptions: createMissingOptions})
}

// createFromShortcut synthesizes an AnyBlock document from the shortcut
// shape and reuses the full-document path. markdown is parsed into flat
// blocks server-side (anyblockjson.ParseMarkdownBlocks)
// and rides the same single-change-set create as an explicit blocks array —
// dry runs validate it, no half-built object on failure, and the C8 result
// cache replays it safely (the §7.2 two-change-set caveats are gone).
func (s *Service) createFromShortcut(ctx context.Context, spaceId string, fields map[string]json.RawMessage, opts docCreateOptions) (*v2model.CreateResult, error) {
	for key := range fields {
		if !shortcutKeys[key] {
			return nil, v2model.ValidationFailed("unknown field in create shortcut",
				v2model.Issue{
					Path:    v2model.MemberPointer(key),
					Message: fmt.Sprintf("unknown key %q — the shortcut accepts type, name, icon, properties, markdown, layout_width_percent", key),
				}.Hintf("for blocks or a cover, send the full document form; %s shows it", v2model.RefGetSchema("object")))
		}
	}
	raw, err := encodeEnvelope(fields)
	if err != nil {
		return nil, err
	}
	var shortcut v2ObjectShortcut
	if err := json.Unmarshal(raw, &shortcut); err != nil {
		return nil, v2model.ValidationFailed("decode create shortcut: " + err.Error())
	}
	if shortcut.Type == "" {
		return nil, v2model.ValidationFailed("type is required",
			v2model.Issue{Path: "/type", Message: "the shortcut needs a type key"}.Hintf("list keys with %s", v2model.RefListTypes(spaceId)))
	}

	doc := map[string]json.RawMessage{}
	if doc["formatVersion"], err = rawJSON(anyblockjson.FormatVersion); err != nil {
		return nil, err
	}
	if doc["type"], err = rawJSON(shortcut.Type); err != nil {
		return nil, err
	}
	if shortcut.LayoutWidthPercent != nil {
		doc["layout_width_percent"] = shortcut.LayoutWidthPercent
	}
	// the document's own icon member, same slot and shape: the format
	// validates it, and a refusal is addressed at /icon as sent
	if shortcut.Icon != nil {
		doc["icon"] = shortcut.Icon
	}
	properties := shortcut.Properties
	if properties == nil {
		properties = map[string]json.RawMessage{}
	}
	// the shortcut takes a name either way, and both spellings reach the same
	// detail
	facts := s.inspectShortcutProperties(spaceId, properties)
	name := shortcut.Name
	if name == "" {
		name = facts.nameValue
	}

	var run []json.RawMessage
	if shortcut.Markdown != "" {
		exceeded := false
		run, exceeded = anyblockjson.ParseMarkdownBlocksLimit(shortcut.Markdown, v2MaxCreateMarkdownBlocks)
		if exceeded {
			return nil, v2model.ValidationFailed("markdown produced too many blocks",
				v2model.Issue{Path: "/markdown", Message: fmt.Sprintf(
					"the markdown parses to more than %d blocks — the create limit is %d; create with a shorter body and add the rest with PATCH insert_blocks",
					v2MaxCreateMarkdownBlocks, v2MaxCreateMarkdownBlocks)})
		}
		if len(run) == 0 {
			// same contract as the insert_blocks markdown channel — a silent
			// empty object teaches the caller nothing (C6)
			return nil, v2model.ValidationFailed("markdown produced no blocks",
				v2model.Issue{Path: "/markdown", Message: "the markdown body contains no content — give at least one non-blank line, or omit markdown"})
		}
	}
	// the leading heading is the title, not the first paragraph of the body
	promotable := name == "" && !facts.blocked
	run, promoted, titleNotice := s.liftMarkdownTitle(spaceId, shortcut.Type, run, name, promotable, opts.dryRun)
	droppedLeadingBlocks := 0
	if titleNotice != nil {
		droppedLeadingBlocks = 1
	}

	switch {
	case promoted != name:
		// a PROMOTED name goes under the caller's own spelling of the name
		// property when they sent one (an empty `Name` beside a new `name`
		// is two spellings of one property, which the format refuses), and
		// under `name` when they sent none
		key := facts.nameKey
		if key == "" {
			key = bundle.RelationKeyName.String()
		}
		if properties[key], err = rawJSON(promoted); err != nil {
			return nil, err
		}
		name = promoted
	case shortcut.Name != "":
		if properties["name"], err = rawJSON(shortcut.Name); err != nil {
			return nil, err
		}
	}
	if len(properties) > 0 {
		if doc["properties"], err = rawJSON(properties); err != nil {
			return nil, err
		}
	}
	markdownBlocks := false
	if len(run) > 0 {
		if doc["blocks"], err = rawJSON(run); err != nil {
			return nil, err
		}
		markdownBlocks = true
	}
	docJSON, err := encodeEnvelope(doc)
	if err != nil {
		return nil, err
	}

	// the whole option set travels, dryRun included. Dropping
	// createMissingOptions here once made ?create_missing_options=true inert
	// for the SHORTCUT body — the shape an agent actually sends — while the
	// document body honoured it, so the same flag worked or not depending on
	// which form the caller picked; passing the struct is what keeps a new
	// option from repeating that.
	opts.sentBody = shortcut.Markdown != ""
	result, err := s.createFromDocument(ctx, spaceId, docJSON, opts)
	if err != nil && markdownBlocks {
		// the blocks array is synthetic here — readdress its issues to the
		// markdown channel the caller actually sent (C6), counting from the
		// caller's first parsed block rather than from the first one kept
		err = rebaseMarkdownCreateError(err, droppedLeadingBlocks)
	}
	if err == nil && titleNotice != nil {
		result.Warnings = append(result.Warnings, *titleNotice)
	}
	return result, err
}

// markdownHeading is the parsed shape of one markdown block, enough to ask
// whether it is a top-of-document heading.
type markdownHeading struct {
	Type   string `json:"type"`
	Text   string `json:"text"`
	Indent int    `json:"indent"`
}

// headingStyles are the block types a title-shaped first line parses to.
var headingStyles = map[string]bool{"heading_1": true, "heading_2": true, "heading_3": true}

// liftMarkdownTitle applies the rule this product already has everywhere else
// a markdown document arrives: the leading heading is the object's TITLE, not
// the first line of its body. The markdown importer does exactly this
// (markdown.extractTitleAndEmojiFromBlock), which is why a file imported from
// disk shows its name once and an object created through this API showed it
// twice — a name plus a heading repeating it is the shape a model reaches for
// by default.
//
// Two cases, one rule:
//
//   - the heading repeats the name the request set: it is dropped, because an
//     object renders its name as its title and the block only duplicates it;
//   - the request set NO name and the document opens with a `heading_1`: the
//     heading becomes the name and is dropped, so the object is named instead
//     of being an untitled document whose first line is its title.
//
// A `heading_2` or `heading_3` is enough to be a DUPLICATE (a model that
// restates the name does not always pick the same level) but not enough to
// become one: promoting a subheading to the object's name would invent a
// title out of a section.
//
// promotable is false when the caller said anything that makes the object's
// name or layout theirs to decide: a name in any spelling, or a layout, which
// is what the note exemption below is read from.
//
// It returns the blocks to keep, the name to use and the notice to attach,
// nil when nothing was touched. The notice is worded for the run: a dry run
// says what the create would do with the heading.
func (s *Service) liftMarkdownTitle(spaceId, typeTerm string, run []json.RawMessage, name string, promotable, dryRun bool) ([]json.RawMessage, string, *v2model.Issue) {
	if len(run) == 0 {
		return run, name, nil
	}
	var first markdownHeading
	if err := json.Unmarshal(run[0], &first); err != nil || first.Indent != 0 || !headingStyles[first.Type] {
		return run, name, nil
	}
	// the heading's text is markdown, not plain text: `# **Title**` parses to
	// a block whose text carries the emphasis for the format to resolve into
	// marks. A name is a plain detail and cannot, so the comparison and the
	// promotion both take the rendered text — which also lets `**Title**`
	// match a name of "Title", as a reader would expect.
	heading, marks, err := anyblockjson.ParseInlineText(first.Text)
	if err != nil {
		heading = first.Text
	}
	heading = strings.TrimSpace(heading)
	if heading == "" {
		return run, name, nil
	}
	// a heading whose text carries a LINK, a mention or an object reference
	// is not a restatement of the name: its rendering matches, and its
	// content does not. Removing it would take the target with it, and a
	// promoted name could not carry one — a detail holds text, not marks.
	// Styling marks are another matter: dropping a bold duplicate loses the
	// bold of a line that was never going to be shown.
	for _, mark := range marks {
		if targetCarryingMarks[mark.GetType()] {
			return run, name, nil
		}
	}
	// a heading that owns nested content cannot be removed on its own: the
	// blocks under it would keep an indentation with nothing above them, and
	// the document would be refused. Left whole, it is a duplicate title and
	// nothing worse.
	if len(run) > 1 {
		var second markdownHeading
		if err := json.Unmarshal(run[1], &second); err != nil || second.Indent > 0 {
			return run, name, nil
		}
	}
	switch {
	case name != "" && heading == strings.TrimSpace(name):
		message := "the first heading repeated the object's name and was dropped"
		if dryRun {
			message = "the first heading repeats the object's name and would be dropped"
		}
		return run[1:], name, &v2model.Issue{
			Path:    "/markdown[0]",
			Message: message,
			Hint:    "an object shows its name as its title, so a heading that restates it appears twice",
		}
	case promotable && first.Type == "heading_1" && s.typeShowsNameAsTitle(spaceId, typeTerm):
		message := fmt.Sprintf("the first heading became the object's name: %q", heading)
		if dryRun {
			message = fmt.Sprintf("the first heading would become the object's name: %q", heading)
		}
		return run[1:], heading, &v2model.Issue{
			Path:    "/markdown[0]",
			Message: message,
			Hint:    "an object shows its name as its title; send name to choose it yourself",
		}
	}
	return run, name, nil
}

// targetCarryingMarks are the inline marks that hold something the text does
// not: a destination, an object, a mentioned id. A heading carrying one is
// left alone by the title rule.
var targetCarryingMarks = map[model.BlockContentTextMarkType]bool{
	model.BlockContentTextMark_Link:    true,
	model.BlockContentTextMark_Object:  true,
	model.BlockContentTextMark_Mention: true,
	model.BlockContentTextMark_Emoji:   true,
}

// shortcutPropertyFacts is what the title rule needs to know about the
// properties the caller sent. The two answers it holds are NOT the same
// question, and conflating them dropped a heading that was never a duplicate:
//
//   - nameKey/nameValue is what the object will actually be CALLED, so only a
//     key that resolves to the name property can supply it. A space that keys
//     some relation of its own `Name` sends that value to its own property,
//     and comparing a heading against it would delete a heading that repeats
//     nothing;
//   - blocked is whether a promotion may ADD `name`, which the FORMAT decides:
//     it folds separators, case and spacing together and refuses a document
//     carrying two spellings of one property, so any folding key blocks the
//     promotion whatever this space resolves it to.
type shortcutPropertyFacts struct {
	nameKey   string // the caller's own spelling of the name property
	nameValue string // the value under it
	blocked   bool   // a promotion must not add `name`
}

// inspectShortcutProperties resolves the caller's property keys the way every
// other channel does, rather than matching the word "name" by folding it.
// Both answers gate a rule that can change the body: a name the caller SENT
// is never replaced, and a layout they chose makes the type's recommended one
// the wrong thing to read.
//
// A store failure falls back to the fold. It is the weaker test, and losing
// the rule entirely on a store hiccup would be the worse trade.
func (s *Service) inspectShortcutProperties(spaceId string, properties map[string]json.RawMessage) shortcutPropertyFacts {
	var facts shortcutPropertyFacts
	if len(properties) == 0 {
		return facts
	}
	nameFold := anyblockjson.FoldKeyTerm(bundle.RelationKeyName.String())
	layoutFold := anyblockjson.FoldKeyTerm(bundle.RelationKeyLayout.String())
	entries, err := s.liveProperties(spaceId)
	for key, raw := range properties {
		fold := anyblockjson.FoldKeyTerm(key)
		resolved := ""
		if err == nil {
			if entry, ok, ambiguous := s.resolvePropertyInput(key, entries); ok && len(ambiguous) == 0 {
				resolved = entry.Key
			}
		} else if fold == nameFold {
			// the resolution is unavailable; the fold is the best answer
			// left, and losing the rule entirely on a store hiccup is worse
			resolved = bundle.RelationKeyName.String()
		}
		if fold == layoutFold || resolved == bundle.RelationKeyLayout.String() {
			// the caller chose the layout, so the type's recommended one is
			// no longer what this object will be
			facts.blocked = true
			continue
		}
		if resolved == bundle.RelationKeyName.String() {
			facts.nameKey = key
			var value string
			if json.Unmarshal(raw, &value) != nil {
				// unreadable here, but the caller's: never replaced
				facts.blocked = true
				continue
			}
			facts.nameValue = value
			if value != "" {
				facts.blocked = true
			}
			continue
		}
		if fold == nameFold {
			// it folds onto `name` without being it, so adding `name` beside
			// it would make a document the format refuses
			facts.blocked = true
		}
	}
	return facts
}

// typeShowsNameAsTitle reports whether objects of this type render their name
// as a title — true for every layout but the NOTE, which has no title and
// turns its name back into the first block of its body
// (template.WithNameToFirstBlock). Promoting a heading there would move the
// caller's line below any template content, strip it of its heading style and
// leave the object with no name at all, while the response claimed one.
//
// Unknown answers true: the type gate owns an unresolvable type, and the
// duplicate-dropping half of the rule is right for a note either way.
func (s *Service) typeShowsNameAsTitle(spaceId, typeTerm string) bool {
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return true
	}
	entry, ok, ambiguous, err := s.resolveTypeInput(spaceId, typeTerm, entries)
	if err != nil || !ok || len(ambiguous) > 0 {
		return true
	}
	if entry.Id == "" {
		// a system type without a live row (dormantBundledType): its layout
		// is the bundle's
		bundled, bundleErr := bundle.GetType(domain.TypeKey(entry.Key))
		if bundleErr != nil {
			return true
		}
		return bundled.Layout != model.ObjectType_note
	}
	objectType, err := s.store.SpaceIndex(spaceId).GetObjectType(entry.Id)
	if err != nil {
		return true
	}
	return objectType.Layout != model.ObjectType_note
}

// v2MaxCreateMarkdownBlocks caps how many blocks a create shortcut's markdown
// body may parse to. Wider than the per-op insert_blocks cap (a whole document
// vs one insertion) but still a hard bound: the byte-bounded markdown channel
// would otherwise reach hundreds of thousands of blocks in one change set.
const v2MaxCreateMarkdownBlocks = 2048

// rebaseMarkdownCreateError rewrites /blocks/<j>… issue paths onto
// /markdown[<j>]… — the create-shortcut caller sent markdown, never a blocks
// array, so a path into the synthesized document is unactionable (C6). j is
// the parsed block position, the same convention the insert_blocks op's
// created_blocks keys document.
//
// dropped is how many parsed blocks were taken off the FRONT before the
// document was synthesized (liftMarkdownTitle removes the leading heading),
// and it is added back: without it every path after a lifted title would
// address the block before the one that actually failed.
func rebaseMarkdownCreateError(err error, dropped int) error {
	var v2Err *v2model.Error
	if !errors.As(err, &v2Err) {
		return err
	}
	position := func(idx string) string {
		parsed, convErr := strconv.Atoi(idx)
		if convErr != nil {
			return idx
		}
		return strconv.Itoa(parsed + dropped)
	}
	for i := range v2Err.Issues {
		rest, ok := strings.CutPrefix(v2Err.Issues[i].Path, "/blocks/")
		if !ok {
			continue
		}
		if idx, tail, found := strings.Cut(rest, "/"); found {
			v2Err.Issues[i].Path = fmt.Sprintf("/markdown[%s]/%s", position(idx), tail)
		} else {
			v2Err.Issues[i].Path = fmt.Sprintf("/markdown[%s]", position(rest))
		}
	}
	return v2Err
}

// normalizeCreateBody strips the v2 read-envelope additions (etag,
// warnings, discussion, link) so "read a document, create a copy" works from every GET shape,
// and refuses the partial ?block= subtree marker — a subtree is not a
// document.
func normalizeCreateBody(body []byte) ([]byte, error) {
	fields, err := parseEnvelope(body)
	if err != nil {
		return nil, v2model.ValidationFailed("request body is not a JSON object",
			v2model.Issue{Message: err.Error()})
	}
	if _, err := stripReadEnvelope(fields, readEnvelopeMembers); err != nil {
		return nil, err
	}
	return encodeEnvelope(fields)
}

// stripReadEnvelope takes members of a read's envelope off a create body, in
// place, and reports whether it took any: the members a read serves about
// the SOURCE object that a copy does not start with. A subtree read is
// refused by name.
func stripReadEnvelope(fields map[string]json.RawMessage, members []string) (bool, error) {
	if _, partial := fields["subtree"]; partial {
		return false, v2model.ValidationFailed("this body is a partial subtree read (a read with the block parameter), not a whole document",
			v2model.Issue{Path: "/subtree", Message: "an object cannot be created from a subtree read — it is a fragment of another document"}.
				Hintf("read the source object whole with %s, without the block parameter, for a complete document", v2model.NewRef(v2model.OpGetObject).With("ids", "full")))
	}
	stripped := false
	for _, key := range members {
		if _, ok := fields[key]; ok {
			delete(fields, key)
			stripped = true
		}
	}
	return stripped, nil
}

// readEnvelopeMembers are the read-only members a pasted read carries:
// etag (C7: concurrency lives in headers, never in create bodies), the
// read's own warnings, discussion, a live fact about the source object, and
// link, the source's deep link (a copy gets its own).
var readEnvelopeMembers = []string{"etag", "warnings", "discussion", "link"}

// formlessReadMembers are the read envelope members neither form's schema
// declares as authorable (link is output-only). POST /objects drops them
// before it chooses a form, so they pick
// neither: the shortcut tolerates them as the document form always has, and
// a mixed body's repair is not one the shortcut then refuses at /etag.
// discussion is the document's own member and keeps picking that form,
// whose normalization drops it.
var formlessReadMembers = []string{"etag", "warnings", "link"}

// withCurrentFormat supplies the current format for an unversioned request.
// The codec validates both explicit markers, including the legacy numeric version.
func withCurrentFormat(body []byte) ([]byte, error) {
	fields, err := parseEnvelope(body)
	if err != nil || fields["formatVersion"] != nil || fields["version"] != nil {
		return body, nil
	}
	fields["formatVersion"], err = rawJSON(anyblockjson.FormatVersion)
	if err != nil {
		return nil, err
	}
	return encodeEnvelope(fields)
}

// docLocalIds collects the doc-local ids a flat AnyBlock document carries
// explicitly, in document order and deduplicated — the create path's view of
// the id domain compact relabeling covers. The walk itself is
// v2EditDoc.localIds (ops.go), shared with the PATCH payload resolver so the
// two guards cannot drift into covering different slots. A body that is not
// decodable yields nil (later validation owns that failure).
func docLocalIds(doc []byte) []string {
	parsed, err := parseEditDoc(doc)
	if err != nil {
		return nil
	}
	return parsed.localIds()
}

// warnLabelShapedIds flags a create body whose local ids look like the
// default read's compact labels (5 lowercase-hex chars). Adopting them is
// legal — the new object has no other holders of those ids — but almost
// never intended: the clone's stored ids become the labels, and the
// source's real ids are one query parameter away. A warning, not a
// refusal: with no owned-id baseline to check against, a 5-hex authored id
// is indistinguishable from a label, and a clone of a document that truly
// owns such ids (they never relabel, so its export carries them verbatim)
// must keep working.
func warnLabelShapedIds(body []byte) []v2model.Issue {
	labels := labelShapedIds(body)
	if len(labels) == 0 {
		return nil
	}
	// the warning describes the create, not its outcome: a dry run returns
	// it with nothing created
	return []v2model.Issue{labelIdIssue("ids %s look like compact labels from a default read and become this object's real ids", labels)}
}

// labelShapedIds are the body's local ids shaped like compact labels.
func labelShapedIds(body []byte) []string {
	var labels []string
	for _, id := range docLocalIds(body) {
		if anyblockjson.IsCompactLabelShaped(id) {
			labels = append(labels, id)
		}
	}
	return labels
}

// labelIdIssue is the label-adoption warning, its ids quoted into format.
func labelIdIssue(format string, ids []string) v2model.Issue {
	return v2model.Issue{Path: "/blocks", Message: fmt.Sprintf(format, quotedIds(ids))}.
		Hintf("to clone with the source's real ids, read it with %s; to mint fresh ids, omit them", v2model.NewRef(v2model.OpGetObject).With("ids", "full"))
}

func quotedIds(ids []string) string {
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = strconv.Quote(id)
	}
	return strings.Join(quoted, ", ")
}

// labelShapedIdWarnings is warnLabelShapedIds beside an applied template.
// The merge remints a request block whose id a block of the template already
// holds (mergeDocumentIntoTemplate), so such an id never becomes the
// object's: the template's own blocks say which, before the create as after
// it, and the warnings are worded for the run. Without a template the
// neutral warning stands; when the template cannot be read, the warning
// qualifies itself instead of guessing.
func (s *Service) labelShapedIdWarnings(ctx context.Context, spaceId string, body []byte, templateId string, dryRun bool) []v2model.Issue {
	if templateId == "" {
		return warnLabelShapedIds(body)
	}
	labels := labelShapedIds(body)
	if len(labels) == 0 {
		return nil
	}
	read, err := s.reader.ReadObject(ctx, spaceId, templateId)
	if err != nil || read.Snapshot == nil {
		if dryRun {
			return []v2model.Issue{labelIdIssue("ids %s look like compact labels from a default read and would become this object's real ids, except any a block of the applied template already holds, which would get a fresh id", labels)}
		}
		return []v2model.Issue{labelIdIssue("ids %s look like compact labels from a default read and became this object's real ids, except any a block of the applied template already held, which got a fresh id", labels)}
	}
	held := make(map[string]bool, len(read.Snapshot.Blocks))
	for _, block := range read.Snapshot.Blocks {
		held[block.GetId()] = true
	}
	// the merge renames block ids only: a view id is never reminted
	blockIds := map[string]bool{}
	if parsed, perr := parseEditDoc(body); perr == nil {
		blockIds = parsed.localBlockIds()
	}
	var kept, reminted []string
	for _, id := range labels {
		if held[id] && blockIds[id] {
			reminted = append(reminted, id)
		} else {
			kept = append(kept, id)
		}
	}
	var issues []v2model.Issue
	if len(kept) > 0 {
		format := "ids %s look like compact labels from a default read and became this object's real ids"
		if dryRun {
			format = "ids %s look like compact labels from a default read and would become this object's real ids"
		}
		issues = append(issues, labelIdIssue(format, kept))
	}
	if len(reminted) > 0 {
		if dryRun {
			issues = append(issues, v2model.Issue{Path: "/blocks", Message: fmt.Sprintf(
				"ids %s look like compact labels from a default read; blocks of the applied template already hold them, so the request's blocks would get fresh ids", quotedIds(reminted))})
		} else {
			issues = append(issues, v2model.Issue{Path: "/blocks", Message: fmt.Sprintf(
				"ids %s look like compact labels from a default read; blocks of the applied template already held them, so the request's blocks got fresh ids", quotedIds(reminted))}.
				Hintf("read the object with %s for the ids it holds", v2model.NewRef(v2model.OpGetObject).With("ids", "full")))
		}
	}
	return issues
}

// createFromDocument is the shared full-document create path: structural
// validation → referential validation → Unmarshal with create-missing
// resolvers → snapshot create (one change set) → etag read-back.
func (s *Service) createFromDocument(ctx context.Context, spaceId string, body []byte, opts docCreateOptions) (*v2model.CreateResult, error) {
	// 0. envelope normalization: a pasted read body creates a copy instead of
	// 400ing on its own etag
	body, err := normalizeCreateBody(body)
	if err != nil {
		return nil, err
	}
	// 0a. the body is a document by here (the shortcut and the endpoints
	// that compose one have decided), so an absent version means current
	if body, err = withCurrentFormat(body); err != nil {
		return nil, err
	}

	// 1. structural + format-semantic validation (no side effects)
	if err := s.rejectInvalidDocument(body, "object"); err != nil {
		return nil, err
	}

	// 1a. canonicalize addressing terms (§7.5a-5): api-key slugs in the
	// envelope's type/templateFor and in the properties map resolve to
	// their stored spellings before validation and import; the spelling map
	// keeps refusal paths addressed to the request as sent
	// the type terms as the caller wrote them, before canonicalization
	// replaces a custom type's slug with its stored key (a bson id)
	var sent sentTypeTerms
	sentBody := body // the body as written, for the option refusals' sites
	if err := json.Unmarshal(body, &sent); err != nil {
		// a slot that is not a string: the validators below refuse it, and a
		// refusal meanwhile quotes the canonical term
		sent = sentTypeTerms{}
	}
	body, spellings, err := s.canonicalizeDocumentKeys(spaceId, body)
	if err != nil {
		return nil, err
	}

	var envelope docEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, v2model.ValidationFailed("decode document envelope: " + err.Error())
	}
	if envelope.Type == "" {
		// absent type defaults to page on create (agent-friendly; SPEC §2
		// leaves it absent only for legacy/system objects); on the templates
		// endpoint the default is the template type itself
		envelope.Type = string(bundle.TypeKeyPage)
		if opts.requireTemplate {
			envelope.Type = string(bundle.TypeKeyTemplate)
		}
		var err error
		fields, err := parseEnvelope(body)
		if err != nil {
			return nil, err
		}
		if fields["type"], err = rawJSON(envelope.Type); err != nil {
			return nil, err
		}
		if body, err = encodeEnvelope(fields); err != nil {
			return nil, err
		}
	}

	// 1b. an option object names the property it belongs to by value
	if body, err = s.canonicalizeOptionOwner(ctx, spaceId, body, &envelope); err != nil {
		return nil, err
	}

	// 1c. a type or property object does not choose the stored identity it
	// is created under, and a property object does not take a built-in
	// property's stored key
	if err := rejectDefinitionInternalKey(spaceId, body, &envelope); err != nil {
		return nil, err
	}
	if err := rejectBuiltInRelationKey(spaceId, &envelope); err != nil {
		return nil, err
	}

	// 2. referential validation (R9) — reject before anything is created
	if err := s.validateDocumentRefs(ctx, spaceId, &envelope, opts, spellings, sent); err != nil {
		return nil, err
	}
	if body, err = withQuerySource(body, envelope.QuerySource); err != nil {
		return nil, err
	}

	// 2a. which template the object starts from. Resolved HERE, before the
	// create-missing resolvers run: on a real create those mint select
	// options as a side effect, and a template refusal after that point
	// would leave a caller's space holding options for an object that was
	// never created.
	var (
		appliedTemplate  *v2model.AppliedTemplate
		templateWarnings []v2model.Issue
	)
	if opts.honourTemplates {
		requested := opts.template
		if requested == "" && (opts.sentBody || documentHasBlocks(body)) {
			// a body is a choice of content. The type's default is where an
			// object the caller left empty starts; stacked under a body the
			// caller wrote, it added sections nobody asked for, whose
			// headings the body then repeated. Who chose the template
			// decides: a template the request names still applies.
			requested = createTemplateNone
		}
		appliedTemplate, templateWarnings, err = s.resolveDocumentTemplate(ctx, spaceId, &envelope, requested)
		if err != nil {
			return nil, err
		}
	}

	// 2b. the type F16 judges the properties against (step 3a), resolved
	// before the import below can mint an option: a lookup failure after it
	// would fail a create whose options already exist
	judged, forTemplate, found, err := s.offTypeJudgedType(spaceId, envelope.Kind, envelope.Type, envelope.TemplateFor)
	if err != nil {
		return nil, err
	}

	// 3. Unmarshal with create-missing resolvers (SPEC §3/§2a); on a dry run
	// the resolvers only record would-be creations
	resolvers := s.newCreatingResolvers(ctx, spaceId, opts.dryRun, opts.createMissingOptions)
	if resolvers.scope, err = s.createPropertyScope(spaceId, envelope.Kind, envelope.Type, envelope.TemplateFor); err != nil {
		return nil, err
	}
	// an option refusal names the member the caller wrote the name in
	resolvers.siteFor = opts.optionSites
	if resolvers.siteFor == nil {
		if resolvers.siteFor, err = s.documentOptionSites(spaceId, sentBody, envelope.Properties, spellings); err != nil {
			return nil, err
		}
	}
	// the document is the caller's new content: a deep link into this space
	// becomes the Object mark that feeds links and backlinks. That holds for
	// a read posted back as well, which then gains the links its source's
	// URL marks never made (APIV2.md §1.4)
	links := s.newSpaceLinkExpander(ctx).within(spaceId, resolvers.Options())
	// a link the document cannot store refuses the create BEFORE the import
	// below can mint an option or a property: the links are checked first on
	// a preview import whose resolvers only record what they would create.
	// A dry run's own import is that preview already.
	if !opts.dryRun && bytes.Contains(body, []byte("](")) {
		preview := s.newCreatingResolvers(ctx, spaceId, true, opts.createMissingOptions)
		preview.scope, preview.siteFor = resolvers.scope, resolvers.siteFor
		if _, previewed, err := anyblockjson.Unmarshal(body, preview.Options()); err == nil {
			if err := links.Blocks("/blocks", previewed.Blocks); err != nil {
				return nil, err
			}
		}
	}
	var widthWarnings []v2model.Issue
	importOptions := resolvers.Options()
	importOptions.OnWarning = collectWidthWarnings(&widthWarnings)
	nativeKind, snapshot, err := anyblockjson.Unmarshal(body, importOptions)
	if err != nil {
		return nil, mapUnmarshalError(body, err, "object")
	}
	if key := bundle.RelationKeyLayoutWidth.String(); envelope.Properties[key] != nil && pageWidthKind(nativeKind) && len(snapshot.Blocks) > 0 {
		if _, override := snapshot.Blocks[0].Fields.GetFields()["width"]; !override {
			widthWarnings = append(widthWarnings, layoutWidthPropertyIssue(propertiesPointer(orDefault(spellings[key], key))))
		}
	}
	if err := resolvers.err(); err != nil {
		return nil, fmt.Errorf("resolve document references: %w", err)
	}
	if err := links.Blocks("/blocks", snapshot.Blocks); err != nil {
		return nil, err
	}

	// The importer needs the stored type key, but every v2 response speaks the
	// stable API vocabulary. In particular, a custom type slug is rewritten to
	// its BSON key during canonicalization above and must not leak here.
	result := &v2model.CreateResult{Type: resolvers.keys.TypeSlug(envelope.Type), Created: resolvers.created()}
	// what the object starts from, on dry runs too: a dry run that did not
	// name the template would be silent about the one part of the outcome
	// the request did not state
	result.Template = appliedTemplate
	if appliedTemplate != nil {
		// the request's own content goes AFTER the template's, so an object
		// created this way holds blocks the request never sent. Said here, on
		// dry runs too, because the alternative is a caller reading the object
		// back to discover it — the snapshot is the request's own blocks, so
		// this is knowable without building the template.
		appliedTemplate.Combined = countRequestBlocks(snapshot) > 0
	}
	// the label-adoption tell rides real runs and dry runs alike (C9),
	// worded for the template the create applies
	labelWarnings := s.labelShapedIdWarnings(ctx, spaceId, body, appliedTemplate.GetId(), opts.dryRun)
	result.Warnings = append([]v2model.Issue(nil), labelWarnings...)
	result.Warnings = append(result.Warnings, templateWarnings...)
	result.Warnings = append(result.Warnings, widthWarnings...)
	// a cross-space object link whose space reference could not be expanded
	result.Warnings = append(result.Warnings, links.Warnings("/blocks")...)
	// F16: a value on a property the type does not list, said at create as
	// on set_properties (the object takes the key here for the first time).
	// A template is judged against template_for, never against `template`.
	if listed := s.listedKeysOf(spaceId, judged.Id, resolvers); found && listed != nil {
		typeWord := ""
		for _, key := range sortedKeys(envelope.Properties) {
			if listed.has(key) || !offTypeCandidate(key) {
				continue
			}
			spelling := key
			if original, ok := spellings[key]; ok {
				spelling = original
			}
			if typeWord == "" {
				typeWord = s.offTypeTypeWord(spaceId, judged, errKeysFor(ctx).names)
			}
			result.Warnings = append(result.Warnings, offTypePropertyIssue(spelling, typeWord, propertiesPointer(spelling), forTemplate, opts.dryRun))
		}
	}
	if opts.dryRun {
		result.DryRun = true
		return result, nil
	}

	// 4. template target: templateFor (a type key) becomes the
	// targetObjectType detail (a type object id) the editor resolves
	// layout from
	if envelope.Type == string(bundle.TypeKeyTemplate) && envelope.TemplateFor != "" {
		targetId, err := s.creator.TypeIdByKey(ctx, spaceId, domain.TypeKey(envelope.TemplateFor))
		if err != nil {
			return nil, fmt.Errorf("resolve template target type %q: %w", envelope.TemplateFor, err)
		}
		if snapshot.Details == nil {
			snapshot.Details = &types.Struct{Fields: map[string]*types.Value{}}
		}
		snapshot.Details.Fields[bundle.RelationKeyTargetObjectType.String()] = pbtypes.String(targetId)
	}

	// 5. create — the whole document as the object's initial state, on top of
	// the template's when one applies
	created, err := s.creator.CreateObjectFromSnapshot(ctx, spaceId, snapshot, appliedTemplate.GetId())
	if errors.Is(err, apicore.ErrTemplateUnavailable) {
		// the template passed every check this layer can make and then could
		// not be loaded — deleted between the two, in the usual case. Who
		// chose it decides what that means: the caller's choice is refused,
		// the type's is dropped with a warning rather than failing a create
		// over a setting the caller never touched.
		if appliedTemplate.GetSource() == templateSourceRequest {
			return nil, v2model.ValidationFailed("the template cannot be applied",
				v2model.Issue{Path: "/template", Message: fmt.Sprintf(
					"template %q could not be loaded — it was most likely deleted while this request was in flight", appliedTemplate.GetId())}.
					Hintf("list the templates of this type with %s", v2model.RefListTemplates(spaceId).With("type", result.Type)))
		}
		result.Warnings = append(result.Warnings, v2model.Issue{
			Path: "/type",
			Message: fmt.Sprintf("the default template of type %q was not applied: template %q could not be loaded",
				result.Type, appliedTemplate.GetId()),
		}.Hintf("point default_template at a live template, or clear it, with %s", v2model.RefUpdateType(spaceId, result.Type)))
		result.Template = nil
		// no template was applied after all, so nothing was reminted
		result.Warnings = append(warnLabelShapedIds(body), result.Warnings[len(labelWarnings):]...)
		created, err = s.creator.CreateObjectFromSnapshot(ctx, spaceId, snapshot, "")
	}
	if err != nil {
		if refusal := s.builtInCreateRefusal(spaceId, err, errKeysFor(ctx)); refusal != nil {
			return nil, refusal
		}
		return nil, fmt.Errorf("create object in space %s: %w", spaceId, err)
	}
	result.Id = created.Id
	// the link a caller hands a person, or stores: full ids, whatever the
	// request's ids shape or its spelling of the space (§1.4)
	result.Link = objectDeepLink(spaceId, created.Id)
	if result.Template != nil {
		// what the template put in the object, which the caller did not send
		// and would otherwise have to read the object back to see. A pointer
		// because zero is a real answer here — a template can carry nothing
		// but its header — and absent has to keep meaning "not known", which
		// is what a dry run leaves it as.
		blocks := created.TemplateBlocks
		result.Template.BlocksAdded = &blocks
	}

	// 6. etag read-back (best effort — the create already succeeded)
	if read, err := s.reader.ReadObject(ctx, spaceId, created.Id); err == nil {
		result.Etag = ComputeEtag(read.Heads)
	} else {
		result.Warnings = append(result.Warnings, v2model.Issue{
			Message: "created, but the etag read-back failed — GET the object for its etag",
		})
	}
	return result, nil
}

// documentHasBlocks reports whether a create document carries blocks of its
// own: an explicit blocks array, or the shortcut's markdown, which is blocks
// by the time the document path runs. It reads the document rather than the
// snapshot because the template is resolved before the import, whose
// resolvers may mint.
func documentHasBlocks(body []byte) bool {
	var doc struct {
		Blocks []json.RawMessage `json:"blocks"`
	}
	return json.Unmarshal(body, &doc) == nil && len(doc.Blocks) > 0
}

// countRequestBlocks counts the blocks the request's own document carries,
// which is every block of the create snapshot but its root.
func countRequestBlocks(snapshot *model.SmartBlockSnapshotBase) int {
	if snapshot == nil {
		return 0
	}
	var count int
	for _, block := range snapshot.Blocks {
		if block.GetSmartblock() == nil {
			count++
		}
	}
	return count
}

// rejectInvalidDocument maps AnyBlock validation failures onto the C6
// contract: path-addressed validation_failed, or version_unsupported when
// the document was produced by a newer format version (§8: on create an
// unparseable formatVersion must fail the write).
//
// A create body is held to the full grammar, not the authoring subset: a
// document read back from GET carries an etag, an id, warnings and block ids,
// and pasting one straight into POST has to keep creating a copy rather than
// demanding the caller hand-strip envelope fields. Those members are inert
// here — the create path strips them.
//
// The LEGENDS are not inert, which is why they are refused separately below:
// `property_internal_keys` rebinds a spelling to any stored key it names, so
// {"properties":{"Foo":"bar"},"property_internal_keys":{"Foo":"description"}}
// writes into the bundled description property instead of minting Foo. An
// export writes a legend to preserve a space's own bindings; a caller creating
// from nothing has no bindings to preserve, and the authoring subset excludes
// both legends for that reason.
func (s *Service) rejectInvalidDocument(body []byte, kind string) error {
	if err := rejectExportLegends(body); err != nil {
		return err
	}
	if err := rejectTypeInternalKey(body); err != nil {
		return err
	}
	if err := rejectMisplacedPropertyArray(body); err != nil {
		return err
	}
	err := anyblockjson.ValidateBeforeBinding(body)
	if err == nil {
		return nil
	}
	return mapUnmarshalError(body, err, kind)
}

// exportLegends are the root members that bind a document's spellings to a
// space's stored keys. They are an export's record of bindings that already
// existed; on create there is nothing to record, and honouring one lets a
// caller aim a property value at a stored key it never named in `properties`.
var exportLegends = []struct{ member, rebinds string }{
	{"property_internal_keys", "property spelling"},
	{"option_ids", "select option name"},
}

// rejectExportLegends refuses a legend on a create body, before the format
// validation, so the verdict names the member rather than a schema keyword.
func rejectExportLegends(body []byte) error {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil // malformed JSON is the format validation's verdict to give
	}
	issues := make([]v2model.Issue, 0, len(exportLegends))
	for _, legend := range exportLegends {
		if _, present := root[legend.member]; !present {
			continue
		}
		issues = append(issues, v2model.Issue{
			Path: "/" + legend.member,
			Message: fmt.Sprintf(
				"%s is an export legend, not an authoring member: it rebinds every %s in this document to the stored key it names",
				legend.member, legend.rebinds),
			Hint: "drop it — write the spelling you want in `properties` and the server resolves or mints the key",
		})
	}
	if len(issues) == 0 {
		return nil
	}
	return v2model.ValidationFailed("the document carries export legends", issues...)
}

// rejectTypeInternalKey refuses the stored-key twin of the envelope `type`.
//
// It is one of the members this API excludes from the document it serves and
// publishes (apiV2ExcludedMembers), and excluding it from the SCHEMA was not
// enough: the format's own validation still accepts it, and on import it wins
// over `type`. Everything this endpoint decides — the type gate, the
// restricted-type refusal, the removed-type check, the property keys it holds
// the document to, the type the result reports, and which template applies —
// reads `type`, so a body carrying both is validated as one type and created
// as another. Refusing is the fix rather than honouring it: a caller of this
// surface addresses a type by the api key `type` already carries.
func rejectTypeInternalKey(body []byte) error {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil // malformed JSON is the format validation's verdict to give
	}
	if _, present := root["type_internal_key"]; !present {
		return nil
	}
	return v2model.ValidationFailed("the document carries a stored type key",
		v2model.Issue{
			Path:    "/type_internal_key",
			Message: "type_internal_key is an export member, and on import it overrides type",
			Hint:    "drop it — name the type in `type`",
		})
}

// rejectDefinitionInternalKey refuses the root `internal_key` on an object
// created under the system types `object_type` and `relation`.
//
// The member is the stored key the new object's identity is derived from. On
// a type or property object it would let a caller create under a built-in's
// reserved key — `book`, `author` — which the type gate cannot see, since the
// document's type is the system's own. The definition endpoints mint keys.
// Any other object keeps the member as an export wrote it, so a read body
// still creates a copy.
func rejectDefinitionInternalKey(spaceId string, body []byte, envelope *docEnvelope) error {
	if envelope.Type != bundle.TypeKeyObjectType.String() && envelope.Type != bundle.TypeKeyRelation.String() {
		return nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil // malformed JSON is the format validation's verdict to give
	}
	if _, present := root["internal_key"]; !present {
		return nil
	}
	return v2model.ValidationFailed("the document carries a stored key",
		v2model.Issue{
			Path:    "/internal_key",
			Message: "internal_key is the stored key of a type or property definition, and an object create does not choose one",
		}.Hintf("drop it; define a type with %s or a property with %s, which return the key to use",
			v2model.RefCreateType(spaceId), v2model.RefCreateProperty(spaceId)))
}

// rejectBuiltInRelationKey refuses a property object created through the
// generic route under a built-in property's stored key: the object would
// answer to that key as if the space had the built-in, and nothing here
// installs one. POST /properties creates a property and returns its key.
func rejectBuiltInRelationKey(spaceId string, envelope *docEnvelope) error {
	if envelope.Type != bundle.TypeKeyRelation.String() {
		return nil
	}
	ownerKey := bundle.RelationKeyRelationKey.String()
	var term string
	if err := json.Unmarshal(envelope.Properties[ownerKey], &term); err != nil || term == "" {
		return nil // absent, or the document validator's to refuse
	}
	if !bundle.HasRelation(domain.RelationKey(term)) {
		return nil
	}
	return v2model.ValidationFailed("a property object cannot take a built-in property's key",
		v2model.Issue{
			Path:    propertiesPointer(bundle.ApiSlug(ownerKey)),
			Message: fmt.Sprintf("%q is the stored key of a built-in property, and the API does not add built-in properties to a space", term),
		}.Hintf("create a property of your own with %s and use the key it returns", v2model.RefCreateProperty(spaceId)))
}

// mapUnmarshalError converts anyblockjson validation errors into C6 errors.
// mapUnmarshalError is the C6 shape of a format error. kind names the
// schema that documents the whole document ("object", "type"), or is empty
// for a fragment, and steers the repairs documentIssues attaches.
func mapUnmarshalError(body []byte, err error, kind string) error {
	var validationErr *anyblockjson.ValidationError
	if !errors.As(err, &validationErr) {
		return v2model.ValidationFailed("invalid AnyBlock document", v2model.Issue{Message: err.Error()})
	}
	if validationErr.NewerFormat {
		docVersion, _, ok := anyblockjson.DetectFormat(body)
		if !ok {
			docVersion = "unknown"
		}
		return v2model.VersionUnsupported(docVersion, anyblockjson.FormatVersion)
	}
	// an enum verdict gets the did-you-mean, read back from body — `kind`
	// against what this endpoint takes, not the format's every kind
	doc := docLookup(body)
	issues := endpointKindIssues(documentIssues(kind, validationErr.Issues), doc, kind)
	return v2model.ValidationFailed("the document failed AnyBlock validation", enumTipIssues(issues, doc)...)
}

// documentCreateKinds are the document kinds POST objects and POST templates
// create: an instance (kind omitted or page) or a template. The discovery
// schema for kind object closes its kind vocabulary to this same set
// (apiV2KindNarrowings), so the two cannot drift.
var documentCreateKinds = map[string]bool{"": true, "page": true, "template": true}

// templateTypeMismatch refuses a template document whose type is not
// `template`. The creator builds an object of the type it is handed, so a
// template kind on a page type made a page, after its property names had
// resolved against the target as a template's do.
func templateTypeMismatch(spelledAs string) error {
	return v2model.ValidationFailed("not a template document",
		v2model.Issue{Path: "/type", Message: fmt.Sprintf("expected type \"template\", got %q", spelledAs)}.
			Hintf("a template's type is \"template\"; name the type it is for in template_for"))
}

// validateDocumentRefs is the R9 layer for object creates: kind and type
// gating, template target, items-on-collections, and property-key existence
// in the properties map (reject with did-you-mean — creating properties from
// a possibly hallucinated key is reserved for typeProperties and
// POST /properties). spellings maps canonicalized keys back to the caller's
// own spelling (canonicalizeDocumentKeys), so refusals address the request
// that was actually sent.
func (s *Service) validateDocumentRefs(ctx context.Context, spaceId string, envelope *docEnvelope, opts docCreateOptions, spellings map[string]string, sent sentTypeTerms) error {
	// the refusals below speak the request's key vocabulary (?keys — §4.3)
	v := errKeysFor(ctx)
	// a refusal quotes the type term as sent: by here a custom type's slug is
	// its stored key, a bson id the caller never wrote
	sentType := orDefault(sent.Type, envelope.Type)
	switch {
	case documentCreateKinds[envelope.Kind]:
	case envelope.Kind == "object_type":
		return v2model.ValidationFailed("type documents are created via their own endpoint",
			v2model.Issue{Path: "/kind", Message: "kind \"object_type\" is not accepted here"}.Hintf("create it with %s", v2model.RefCreateType(spaceId)))
	default:
		return v2model.ValidationFailed("unsupported document kind",
			v2model.Issue{Path: "/kind", Message: fmt.Sprintf("kind %q cannot be created through the API", envelope.Kind), Hint: "omit kind (page) or use type \"template\""})
	}
	// §2a's identity slots (`type_settings`, and the envelope `key` that
	// preceded it) are refused by the format itself, path-addressed and on
	// every kind — including the forged-identity case this layer used to
	// guard. One statement of the rule, in the validator.

	// the endpoint or the kind says template, and a template's type is
	// `template` (canonicalizeDocumentKeys holds the same line earlier, before
	// any property term resolves against the target)
	if opts.requireTemplate || envelope.Kind == "template" {
		if envelope.Type == "" {
			envelope.Type = string(bundle.TypeKeyTemplate)
		}
		if envelope.Type != string(bundle.TypeKeyTemplate) {
			return templateTypeMismatch(sentType)
		}
	}
	// a template must name its target type — the editor derives the layout
	// from it (SPEC §2 template_for); enforced on both endpoints
	if envelope.Type == string(bundle.TypeKeyTemplate) && envelope.TemplateFor == "" {
		if _, nested := envelope.Properties["template_for"]; nested {
			return v2model.ValidationFailed("template_for is required",
				v2model.Issue{Path: "/properties/template_for", Message: "template_for is a top-level member beside properties, not a property: move it up a level"})
		}
		return v2model.ValidationFailed("template_for is required",
			v2model.Issue{Path: "/template_for", Message: "a template document names its target type key"}.Hintf("list keys with %s", v2model.RefListTypes(spaceId)))
	}

	if envelope.Type != "" && envelope.Type != string(bundle.TypeKeyTemplate) {
		if !s.typeKeyExists(spaceId, envelope.Type) {
			return s.unknownTypeKeyErrorCtx(ctx, spaceId, envelope.Type, "/type", v)
		}
		if err := rejectRestrictedType(envelope.Type, sentType); err != nil {
			return err
		}
		// the bundled table answers for a type key forever, so existence alone
		// cannot see that this SPACE removed the type — without this check a
		// create landed a new object in a type whose route 404s, and a
		// reinstall lit it back up (§8.41; the type twin of the property
		// refusal below)
		if err := s.refuseRemovedType(ctx, spaceId, envelope.Type, sentType, "/type"); err != nil {
			return err
		}
	}
	if envelope.TemplateFor != "" {
		if !s.typeKeyExists(spaceId, envelope.TemplateFor) {
			return s.unknownTypeKeyErrorCtx(ctx, spaceId, envelope.TemplateFor, "/template_for", v)
		}
		if err := s.refuseRemovedType(ctx, spaceId, envelope.TemplateFor, orDefault(sent.TemplateFor, envelope.TemplateFor), "/template_for"); err != nil {
			return err
		}
	}

	// SPEC §2: collection_items requires a collection document.
	if len(envelope.Items) > 0 && envelope.Type != string(bundle.TypeKeyCollection) {
		return v2model.ValidationFailed("items on a non-collection document",
			v2model.Issue{Path: "/collection_items", Message: fmt.Sprintf("collection_items requires type \"collection\", got %q", sentType)}.Hintf("create a collection with %s", v2model.RefCreateCollection(spaceId)))
	}

	docScope := func() (map[string]bool, error) {
		return s.createPropertyScope(spaceId, envelope.Kind, envelope.Type, envelope.TemplateFor)
	}
	if err := s.validateQuerySource(ctx, spaceId, envelope.QuerySource, docScope, v); err != nil {
		return err
	}

	// property keys must exist — did-you-mean, never silent create (R9)
	return s.validatePropertyKeys(ctx, spaceId, envelope.Properties, spellings)
}

// canonicalizeOptionOwner resolves the property an option document belongs
// to. `relation_key` is a property reference carried as a VALUE, so the key
// passes never see it: it is resolved here to a property the space has live
// and rewritten to that property's stored key, the only spelling the option
// is found under. A property the space does not have — a built-in included,
// which nothing installs — is refused: the option would belong to nothing.
func (s *Service) canonicalizeOptionOwner(ctx context.Context, spaceId string, body []byte, envelope *docEnvelope) ([]byte, error) {
	ownerKey := bundle.RelationKeyRelationKey.String()
	raw, ok := envelope.Properties[ownerKey]
	if envelope.Type != bundle.TypeKeyRelationOption.String() || !ok {
		return body, nil
	}
	var term string
	if err := json.Unmarshal(raw, &term); err != nil || term == "" {
		return body, nil // the document validator owns a malformed value
	}
	v := errKeysFor(ctx)
	path := propertiesPointer(bundle.ApiSlug(ownerKey))
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return nil, err
	}
	stored := term
	if !propertyKeyInstalledIn(entries, term) {
		entry, resolved, ambiguous := s.resolvePropertyInput(term, entries)
		if len(ambiguous) > 0 {
			return nil, ambiguousKeyError(v.propertyWord(), term, path, ambiguous)
		}
		if !resolved || entry.Id == "" {
			return nil, v2model.ValidationFailed(fmt.Sprintf("unknown %s", v.propertyWord()),
				propertyRefusalIssue(entries, spaceId, term, path, v))
		}
		stored = entry.Key
	}
	if stored == term {
		return body, nil
	}
	fields, err := parseEnvelope(body)
	if err != nil {
		return nil, err
	}
	rewritten, err := rawJSON(stored)
	if err != nil {
		return nil, err
	}
	envelope.Properties[ownerKey] = rewritten
	if fields["properties"], err = rawJSON(envelope.Properties); err != nil {
		return nil, err
	}
	return encodeEnvelope(fields)
}

// validateQuerySource checks a full query document's source before the
// import: the same gates POST /queries applies. A source type that is a
// built-in the space does not have (or removed) is refused, and a source
// property is a lookup — it names a property the space has and never creates
// one. Both lists leave here as the import will store them: a type or a
// property the space has, matched by a spelling other than its stored key,
// is written as that key, so the import cannot read the spelling as
// something else (a type named "book" as the built-in key `book`). A
// property spelling several properties answer to is settled by the
// document's own type scope, docScope, or refused here, before the import
// writes anything.
func (s *Service) validateQuerySource(ctx context.Context, spaceId string, source *querySourceEnvelope, docScope func() (map[string]bool, error), v errKeys) error {
	if source == nil {
		return nil
	}
	if len(source.Types) > 0 {
		typeEntries, err := s.liveTypes(spaceId)
		if err != nil {
			return err
		}
		propertyEntries, err := s.liveProperties(spaceId)
		if err != nil {
			return err
		}
		for i, term := range source.Types {
			path := fmt.Sprintf("/query_source/types/%d", i)
			// 1. an exact address: a live type's id or stored key as it is,
			// its served key as the stored key it stands for, and the key of
			// a built-in the space has (a system type may have no row)
			if slices.ContainsFunc(typeEntries, func(e typeEntry) bool { return e.Id != "" && (e.Id == term || e.Key == term) }) {
				continue
			}
			if keys := liveTypeKeysBy(typeEntries, func(e typeEntry) bool { return e.Slug == term }); len(keys) > 0 {
				if len(keys) > 1 {
					return ambiguousKeyError(v.typeWord(), term, path, keys)
				}
				source.Types[i] = keys[0]
				source.rewritten = true
				continue
			}
			hasBuiltIn := func(key string) bool {
				return bundle.HasObjectTypeByKey(domain.TypeKey(key)) && !dormantBundledType(key, typeEntries)
			}
			if hasBuiltIn(term) {
				continue
			}
			if key, ok := bundle.TypeKeyByApiSlug(term); ok && hasBuiltIn(string(key)) {
				continue
			}
			// 2. an id form that decodes to a type the space has: the
			// reference the import stores
			ref := term
			for _, prefix := range []string{derivedTypeIdPrefix, addr.ObjectTypeKeyToIdPrefix, addr.BundledObjectTypeURLPrefix} {
				if bare, ok := strings.CutPrefix(term, prefix); ok && bare != "" {
					ref = bare
					break
				}
			}
			if ref != term && (hasBuiltIn(ref) ||
				slices.ContainsFunc(typeEntries, func(e typeEntry) bool { return e.Id != "" && (e.Id == ref || e.Key == ref) })) {
				continue
			}
			// 3. a display name, as the stored key of the one type it names:
			// left as a name, the import would read it as a built-in's key
			if keys := liveTypeKeysBy(typeEntries, func(e typeEntry) bool { return e.Name == term }); len(keys) > 0 {
				if len(keys) > 1 {
					return ambiguousKeyError(v.typeWord(), term, path, keys)
				}
				source.Types[i] = keys[0]
				source.rewritten = true
				continue
			}
			// 4. what the space does not have
			// a property in the type list would be stored as the source
			// verbatim: a query by a property this slot never resolved
			isProperty := func(id string) bool {
				return strings.HasPrefix(id, addr.RelationKeyToIdPrefix) || strings.HasPrefix(id, addr.BundledRelationURLPrefix) ||
					slices.ContainsFunc(propertyEntries, func(e propertyEntry) bool { return e.Id != "" && e.Id == id })
			}
			if isProperty(term) || isProperty(ref) {
				return queryTypeSlotHoldsProperty(term, path)
			}
			key, named := bundledTypeNamed(ref)
			if !named || !dormantBundledType(key, typeEntries) {
				continue
			}
			if err := s.refuseRemovedType(ctx, spaceId, key, term, path); err != nil {
				return err
			}
		}
	}
	if len(source.Properties) > 0 {
		entries, err := s.liveProperties(spaceId)
		if err != nil {
			return err
		}
		var issues []v2model.Issue
		for i, term := range source.Properties {
			// a property's object id: the import reads this slot as a KEY and
			// would create a property named after an id it does not know, so
			// the entry becomes the stored key of the property it names
			if at := slices.IndexFunc(entries, func(e propertyEntry) bool { return e.Id != "" && e.Id == term }); at >= 0 {
				source.Properties[i] = entries[at].Key
				source.rewritten = true
				continue
			}
			entry, ok, ambiguous := s.resolvePropertyInput(term, entries)
			path := fmt.Sprintf("/query_source/properties/%d", i)
			if len(ambiguous) > 0 {
				// the document's type decides, here: left to the import, the
				// refusal would come after it had written for other members
				scope, err := docScope()
				if err != nil {
					return err
				}
				scoped, settled, still := s.resolvePropertyInputIn(term, entries, scope)
				if len(still) > 0 || !settled || scoped.Id == "" {
					return ambiguousKeyError(v.propertyWord(), term, path, ambiguous)
				}
				source.Properties[i] = scoped.Key
				source.rewritten = true
				continue
			}
			if ok && !absentBuiltInProperty(entries, entry.Key) {
				if entry.Id != "" && entry.Key != term {
					// the import reads the stored key as it is, and cannot
					// find the spelling ambiguous where this chain did not
					source.Properties[i] = entry.Key
					source.rewritten = true
				}
				continue
			}
			issues = append(issues, propertyRefusalIssue(entries, spaceId, term, path, v))
		}
		if len(issues) > 0 {
			return v2model.ValidationFailed(fmt.Sprintf("unknown %s", v.propertiesWord()), issues...)
		}
	}
	return nil
}

// liveTypeKeysBy lists the stored keys of the live types that match, in
// entry order.
func liveTypeKeysBy(entries []typeEntry, match func(typeEntry) bool) []string {
	var keys []string
	for _, e := range entries {
		if e.Id != "" && match(e) {
			keys = append(keys, e.Key)
		}
	}
	return keys
}

// derivedTypeIdPrefix is the format's derived type id, `type-<key>`: one of
// the spellings a type-key slot is read in, beside the platform's `ot-<key>`.
const derivedTypeIdPrefix = "type-"

// queryTypeSlotHoldsProperty refuses a property identifier in a query
// source's type list.
func queryTypeSlotHoldsProperty(term, path string) error {
	return v2model.ValidationFailed("a property in the query source's type list",
		v2model.Issue{
			Path:    path,
			Message: fmt.Sprintf("%q is a property's id, and query_source.types lists types", term),
			Hint:    "to query by a property, name it by its key in query_source.properties",
		})
}

// withQuerySource writes a query source the validation rewrote back into the
// body the import reads.
func withQuerySource(body []byte, source *querySourceEnvelope) ([]byte, error) {
	if source == nil || !source.rewritten {
		return body, nil
	}
	fields, err := parseEnvelope(body)
	if err != nil {
		return nil, err
	}
	group := map[string][]string{}
	if len(source.Types) > 0 {
		group["types"] = source.Types
	}
	if len(source.Properties) > 0 {
		group["properties"] = source.Properties
	}
	if fields["query_source"], err = rawJSON(group); err != nil {
		return nil, err
	}
	return encodeEnvelope(fields)
}

// documentOptionSites addresses an option refusal on a create body at the
// member the caller wrote the name in, in the spelling written there: a
// properties value (the body is canonicalized by import time, so spellings
// maps each stored key back to what was sent), or a filter value or custom
// sort order inside a dataview block's views (read from the body as sent).
func (s *Service) documentOptionSites(spaceId string, sentBody []byte, props map[string]json.RawMessage, spellings map[string]string) (func(domain.RelationKey, string) *optionErrorSite, error) {
	kc, err := s.newKeyCanon(spaceId)
	if err != nil {
		return nil, fmt.Errorf("load the key vocabulary of space %s: %w", spaceId, err)
	}
	idx := newOptionSiteIndex(kc.canonKey)
	for _, key := range sortedKeys(props) {
		spelling := orDefault(spellings[key], key)
		idx.recordAs(key, spelling, props[key], propertiesPointer(spelling))
	}
	var doc struct {
		Blocks []struct {
			Views json.RawMessage `json:"views"`
		} `json:"blocks"`
	}
	if json.Unmarshal(sentBody, &doc) == nil {
		for j, block := range doc.Blocks {
			idx.views(block.Views, fmt.Sprintf("/blocks/%d/views", j))
		}
	}
	return idx.lookup, nil
}

// sentTypeTerms are a create body's type slots exactly as the caller wrote
// them.
type sentTypeTerms struct {
	Type        string `json:"type"`
	TemplateFor string `json:"template_for"`
}

// orDefault is value, or fallback when value is empty.
func orDefault(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// refuseRemovedType is the type-namespace removal gate for one canonicalized
// type slot (§8.41). Fails closed on any probe error: an unverifiable
// removal set must not read as "nothing was removed".
// spelledAs is the caller's own spelling of typeKey: canonicalization has
// already replaced it (`query` becomes the bundled `set`, a custom slug
// becomes its 24-hex stored key), and an error must quote what the caller
// wrote, never a key they never sent (F11).
func (s *Service) refuseRemovedType(ctx context.Context, spaceId, typeKey, spelledAs, path string) error {
	if spelledAs == "" {
		spelledAs = typeKey
	}
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return err
	}
	// the same typed 500 the custom-type resolution boundary answers: the
	// removal set could not be read, the request was not wrong
	removed, err := s.bundledTypeRemovalSet(spaceId)
	if err != nil {
		return unverifiableTypeError(spelledAs, spaceId, err)
	}
	isRemoved, err := s.bundledTypeRemoved(ctx, spaceId, entries, removed, typeKey)
	if err != nil {
		return unverifiableTypeError(spelledAs, spaceId, err)
	}
	v := errKeysFor(ctx)
	if isRemoved {
		return v2model.ValidationFailed(fmt.Sprintf("removed %s", v.typeWord()), removedTypeIssueAs(spaceId, spelledAs, path))
	}
	// a built-in type the space never had: nothing installs it
	// (dormantBundledType), so nothing is created in it, retyped to it or
	// queried by it
	if dormantBundledType(typeKey, entries) {
		builtIn := builtInType{Key: typeKey, Slug: bundle.TypeApiSlug(typeKey), Name: bundle.MustGetType(domain.TypeKey(typeKey)).Name}
		return v2model.ValidationFailed(
			fmt.Sprintf("type %q not found in space %q", spelledAs, spaceId),
			absentBuiltInTypeIssue(spaceId, spelledAs, builtIn, path, s.knownTypeKeys(spaceId, v), v))
	}
	return nil
}

// validatePropertyKeys is the R9 unknown-property loop over a document's
// properties map. One primed live set for the whole loop (§7.5a-2), failing
// closed on a load error.
//
// A LIVE property passes as an address. A key no live property claims but
// SOME relation object still holds — a UI-deleted or archived one, a
// "corpse" — passes as a round-trip tolerance
// (propertyKeyHeldByAnyRelation): an object holding values of such a
// relation exports that key, and create is the channel a read body is
// pasted into ("a pasted read body creates a copy", §3(b)). Refusing it
// would make the advertised clone loop fail on a document the API itself
// served, and would do so with a did-you-mean pointing at some unrelated
// live key that happens to be spelled nearby — moving a value onto the
// wrong property is worse than carrying a dormant one. The tolerance is a
// bare existence probe BY DESIGN — it cannot, and does not claim to,
// distinguish a pasted clone from a freshly authored value (see
// propertyKeyHeldByAnyRelation for why no provenance signal is worth its
// cost on a key that resolves nowhere).
//
// This tolerance is not create-specific special pleading: PATCH has the
// same escape by another route (stateops.go checkKey passes any key already
// present on the document). Both say the same thing — a document may keep a
// value it legitimately already carries; neither is an ADDRESS, because
// neither channel will resolve a corpse key to a property object.
//
// The ONE key class the tolerance does not cover is a BUNDLED relation this
// space removed (removedPropertyIssue; §8.41 widened "removed" from
// uninstalled to archived too, and to a tombstone an older build left): bundle.
// HasRelation answers for it forever, so without the explicit check a
// create lands new data on a property the user deleted, and the reinstall
// lights it back up.
//
// spellings maps a canonicalized key back to the caller's spelling —
// refusal paths must address the request as sent, not the rewrite
// (§8.41-10).
func (s *Service) validatePropertyKeys(ctx context.Context, spaceId string, props map[string]json.RawMessage, spellings map[string]string) error {
	if len(props) == 0 {
		return nil
	}
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return err
	}
	spelledAs := func(key string) string {
		if original, ok := spellings[key]; ok {
			return original
		}
		return key
	}
	v := errKeysFor(ctx)
	var issues []v2model.Issue
	var removedCount int
	var known []string
	// primed lazily and at most once (§7.5a-2), and only when a key reaches
	// the bundled arm at all
	var removedBundled map[string]bool
	for _, key := range sortedKeys(props) {
		if propertyKeyExistsIn(entries, key) {
			if !propertyKeyInstalledIn(entries, key) {
				if removedBundled == nil {
					if removedBundled, err = s.bundledRemovalSet(spaceId); err != nil {
						return err
					}
				}
				isRemoved, err := s.bundledPropertyRemoved(ctx, spaceId, entries, removedBundled, key)
				if err != nil {
					return err
				}
				if isRemoved {
					issues = append(issues, removedPropertyIssue(spaceId, key, spelledAs(key), propertiesPointer(spelledAs(key)), v))
					removedCount++
					continue
				}
				// a built-in the space never had: the API does not add it,
				// and a value must not land on a key no property holds
				if absentBuiltInProperty(entries, key) {
					if known == nil {
						known = knownPropertyKeysIn(entries, v)
					}
					issues = append(issues, propertyRefusalIssue(entries, spaceId, spelledAs(key), propertiesPointer(spelledAs(key)), v))
				}
			}
			continue
		}
		// a pasted read body creates a copy (cause3_test.go, §8.29): a key
		// SOME relation object holds — a removed one included — is carried,
		// under the stored key the read's slug canonicalized to. Create is
		// the channel a read body is pasted into; the closed channel for a
		// removed property is set_properties (stateops.go checkKey).
		if s.propertyKeyHeldByAnyRelation(ctx, spaceId, key) {
			continue
		}
		// a REMOVED space-minted property nothing holds any more (its corpse
		// row, by its slug): refused as removed, which is what happened to
		// it, rather than as unknown
		if entry, removed := s.removedCustomProperty(spaceId, key); removed {
			issues = append(issues, removedCustomPropertyIssue(spaceId, entry, spelledAs(key), propertiesPointer(spelledAs(key)), v))
			removedCount++
			continue
		}
		if known == nil {
			known = knownPropertyKeysIn(entries, v)
		}
		issues = append(issues, propertyRefusalIssue(entries, spaceId, spelledAs(key), propertiesPointer(spelledAs(key)), v))
	}
	if len(issues) > 0 {
		// the envelope names what actually happened: "unknown" on a key the
		// space knows and removed is a lie the issue text then contradicts
		switch {
		case removedCount == len(issues):
			return v2model.ValidationFailed(fmt.Sprintf("removed %s", v.propertiesWord()), issues...)
		case removedCount > 0:
			return v2model.ValidationFailed(fmt.Sprintf("unknown and removed %s", v.propertiesWord()), issues...)
		}
		return v2model.ValidationFailed(fmt.Sprintf("unknown %s", v.propertiesWord()), issues...)
	}
	return nil
}

// rejectRestrictedType blocks creation of system-managed types through the
// generic object path (mirrors createObjectInSpace's guards).
// The decision is made on the canonical typeKey; the refusal quotes sent,
// the term the caller wrote ("IMAGE", not "image").
func rejectRestrictedType(typeKey, sent string) error {
	key := domain.TypeKey(typeKey)
	if t, err := bundle.GetType(key); err == nil && t.RestrictObjectCreation {
		return v2model.ValidationFailed("this type cannot be created through the API",
			v2model.Issue{Path: "/type", Message: fmt.Sprintf("creation of %q objects is restricted", sent)})
	}
	switch key {
	case bundle.TypeKeyFile, bundle.TypeKeyImage, bundle.TypeKeyAudio, bundle.TypeKeyVideo:
		return v2model.ValidationFailed("file objects are created by upload",
			v2model.Issue{Path: "/type", Message: fmt.Sprintf("%q objects come from file uploads", sent)}.Hintf("upload one with %s", v2model.NewRef(v2model.OpUploadFile)))
	}
	return nil
}

// sortedKeys returns the map's keys in deterministic order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
