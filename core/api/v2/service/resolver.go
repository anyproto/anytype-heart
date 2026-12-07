package v2service

// resolver.go is the write-side resolver wiring: it bridges anyblockjson's
// OptionResolver/PropertyResolver
// to the objectstore (read side, via storeresolver) and to the create RPCs
// (write side) — unknown select option NAMES and unknown property KEYS are
// created on import, per SPEC §3 (options) and §2a (typeProperties).
//
// The create-vs-reject policy is explicit:
//   - select/multiSelect option names        → create-missing (SPEC §3)
//   - property keys in typeProperties        → create-missing (SPEC §2a)
//   - property keys in an object's properties → reject with did-you-mean
//   - type keys                              → reject with did-you-mean
// On a dry run (C9) nothing is created; would-be creations are recorded and
// reported in the result.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson/filterstring"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson/storeresolver"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"

	"github.com/gogo/protobuf/types"
)

type optionRef struct {
	property string
	name     string
}

// creatingResolvers implements anyblockjson.OptionResolver and
// anyblockjson.PropertyResolver with create-missing semantics over one
// space. Reads go through storeresolver; misses create the missing option/
// property via the middleware RPCs (or, on a dry run, only record the
// would-be creation). Instances are per-request and not safe for concurrent
// use — same contract as storeresolver.
type creatingResolvers struct {
	// v is the request's error vocabulary (?keys — §4.3), captured at
	// construction because the resolver callbacks run without a ctx.
	v       errKeys
	ctx     context.Context
	mw      apicore.ClientCommands
	svc     *Service
	spaceId string
	reads   *storeresolver.Resolvers
	// keys is the slug vocabulary over reads (apikeyvocab.go), built once
	// per resolver in Options().
	keys   *apiKeyVocab
	dryRun bool
	// previewing is the request's own mode, which words a refusal. It is
	// dryRun except for the pre-lock probe, which resolves dry for every
	// request and must still speak for a real one.
	previewing bool
	// createMissingOptions is the caller's explicit ?create_missing_options=true consent.
	// Without it an unmatched select NAME is a refusal, not a mint (A2).
	createMissingOptions bool

	// liveEntries is the once-per-resolver snapshot of the space's live
	// properties (keys.go) — the slug namespace the §7.5a-5 chain and the
	// mint-time union check resolve against; livePropsErr fails write paths
	// closed when the snapshot could not load
	liveEntries     []propertyEntry
	livePropsErr    error
	livePropsLoaded bool
	// scope is the ids of the properties the object's type lists, which
	// settle a key two properties answer to (resolvePropertyInputIn); nil
	// when no type is in view
	scope map[string]bool
	// patch is the PATCH's once-read view of the object (newPatchContext),
	// nil on every other write
	patch *patchContext
	// locked is set while a committing PATCH's set_properties decodes under
	// the object lock: every option it may need was minted by the prewarm,
	// so a miss there means the object moved since the plan (errPlanDrift)
	// and nothing is minted outside the counted limit
	locked bool
	// mintedSlugs are the slugs THIS request already minted (doc key by
	// slug): the live snapshot predates them, so without this a document
	// declaring two spellings of one key minted both (review cause 4)
	mintedSlugs map[string]string

	createdOptions map[optionRef]string
	// optionRuns place the options this request creates, per stored property
	// key, so they read back in the order the request listed them
	// (optionorder.go)
	optionRuns map[string]*optionOrderRun
	// freshOptionConsent is set while applyDeclaredOptionsAt creates the
	// vocabulary declared WITH a property this same request minted: those
	// names are the definition itself, not values that might be typos of an
	// existing option, so they need no ?create_missing_options consent
	freshOptionConsent bool
	// declaredColors carries the colour a type document states beside an
	// option name. OptionId doubles as the READ resolver's interface, so the
	// colour travels beside the call rather than in its signature.
	declaredColors map[optionRef]string
	// ambiguousOptions prevents repeated prewarm/apply resolution of the same
	// duplicate label from appending the identical resolver error twice.
	ambiguousOptions map[optionRef]bool
	// dryReported are option refs already reported as would-be-created on a
	// dry run, so resolving the same name twice (prewarm, then the op) does
	// not list it twice (review C′2).
	dryReported     map[optionRef]bool
	createdProps    map[string]anyblockjson.PropertyDefinition // key → created def
	createdPropIds  map[string]string                          // key → id
	createdPropKeys map[string]string                          // key → the STORED relation key the mint assigned
	// mintedSlugByKey maps every spelling a mint of THIS request is recorded
	// under (its document key, its stored key) to the served slug, for the
	// receipt: the vocabulary was built before the mint and cannot know it
	mintedSlugByKey map[string]string
	// plannedProps are the properties a DRY RUN would mint, by document key
	// and by served slug: a view op previewed in the same batch (update_type's
	// preflight) resolves them as the real run resolves the minted ones
	plannedProps map[string]anyblockjson.PropertyDefinition
	sideEffects  v2model.SideEffects
	errs         []error
	// definitionPaths locates each property_definitions entry by the term it
	// names its property with, for a refusal PropertyId raises on it
	// (definitionPathsOf); nil outside a type body.
	definitionPaths map[string]string
	// optionSite is the member being resolved right now — a set_properties
	// entry or a view filter leaf, in the PATCH prewarm or the op itself: an
	// option refusal is addressed to it, in the spelling the caller wrote.
	optionSite *optionErrorSite
	// siteFor locates the member a document create carries an option name
	// in, when no single entry is being resolved (the whole body imports at
	// once). Nil falls back to /properties/<served key>.
	siteFor func(key domain.RelationKey, name string) *optionErrorSite
	// pendingSpelling is the spelling each property was written under when
	// a dry pass recorded an option it would create, for the M5 refusal
	// that names the properties to check (stored key → as sent)
	pendingSpelling map[string]string

	// echoPropertyIds are relation object ids the PATCHed type's recommended
	// lists ALREADY carry (UpdateType primes them; empty on create). They are
	// the typeProperties twin of §8.17's in-document escape: a REMOVED bundled
	// key whose holder is already referenced resolves as an identity echo —
	// refusing it would turn the documented read-modify-write loop into a
	// forced deletion of the reference (§8.34) — while the same key on a type
	// that does NOT reference it is a new landing on a removed property and
	// refuses like every other channel (§8.41).
	echoPropertyIds map[string]bool

	// removedBundled is the space's bundled-removal set (bundledRemovalSet),
	// primed lazily and only when a bundled key actually reaches PropertyId.
	removedBundled       map[string]bool
	removedBundledLoaded bool
	removedBundledErr    error
}

// removedBundledKeys primes the resolver's removal-set snapshot once. Fails
// closed: an unreadable removal set must not read as "nothing was removed".
func (r *creatingResolvers) removedBundledKeys() (map[string]bool, error) {
	if !r.removedBundledLoaded {
		r.removedBundledLoaded = true
		r.removedBundled, r.removedBundledErr = r.svc.bundledRemovalSet(r.spaceId)
	}
	return r.removedBundled, r.removedBundledErr
}

func (s *Service) newCreatingResolvers(ctx context.Context, spaceId string, dryRun, createMissingOptions bool) *creatingResolvers {
	return &creatingResolvers{
		ctx:                  ctx,
		v:                    errKeysFor(ctx),
		mw:                   s.mw,
		svc:                  s,
		spaceId:              spaceId,
		reads:                storeresolver.New(s.store.SpaceIndex(spaceId)),
		dryRun:               dryRun,
		previewing:           dryRun,
		createMissingOptions: createMissingOptions,
		createdOptions:       map[optionRef]string{},
		optionRuns:           map[string]*optionOrderRun{},
		declaredColors:       map[optionRef]string{},
		ambiguousOptions:     map[optionRef]bool{},
		dryReported:          map[optionRef]bool{},
		createdProps:         map[string]anyblockjson.PropertyDefinition{},
		mintedSlugByKey:      map[string]string{},
		plannedProps:         map[string]anyblockjson.PropertyDefinition{},
		createdPropIds:       map[string]string{},
		createdPropKeys:      map[string]string{},
		mintedSlugs:          map[string]string{},
	}
}

// Options returns anyblockjson import options wired with the creating
// resolvers.
//
// `Keys` is the SAME vocabulary the read half exports with (storeresolver —
// the space's stored slugs over the bundled table, §7.5a-5 precedence
// included). Leaving it unset fell back to BundledKeyVocabulary, and a write
// half speaking a narrower vocabulary than the read half is not a degradation
// but a corruption: the slug of a BSON-keyed relation is unknown to the
// bundled table, so `manual_property` imported as the literal stored key
// `manual_property` — a dataview naming a relation key no relation object
// owns (columns unbind, filters read a key nothing carries, silently). In the other
// direction the bundled table over-reaches: a space holding a live relation
// STORED under `due_date` had that key rewritten to bundled `dueDate` and the
// value landed on the wrong property, even though canonicalizeDocumentKeys
// had already resolved it correctly at chain step 1. storeresolver.PropertyKey
// implements step 1 (an exact live stored key wins over the slug layer), which
// is exactly what makes it safe here.
//
// Every import channel of this service rides these Options: create.go's
// document import, schema_write.go's type import, and stateops.go's
// insert_blocks/replace_subtree fragments and whole-dataview re-import behind
// every view op.
// rememberCorpses teaches this write's vocabulary the slugs of the removed
// properties a type still references, so a definition echoing the slug the
// type's read served resolves to that very relation (through the bson key
// and the echoPropertyIds identity) instead of minting a namesake. A slug a
// live property claims stays with the live one — the vocabulary's live
// table is consulted first.
func (r *creatingResolvers) rememberCorpses(corpses []propertyEntry) {
	if len(corpses) == 0 {
		return
	}
	r.Options() // builds r.keys
	for _, e := range corpses {
		if e.Slug != "" && e.Slug != e.Key {
			r.keys.rememberCorpse(e.Slug, e.Key)
		}
	}
}

func (r *creatingResolvers) Options() anyblockjson.Options {
	if r.keys == nil {
		// D3: the write half's vocabulary is the read half's PLUS the slug
		// table (apikeyvocab.go) — a body carrying a non-fold-derivable
		// slug still lands on the relation that owns it
		r.keys = r.svc.apiKeys(r.spaceId, r.reads)
	}
	return anyblockjson.Options{
		ResolveFormat:     r.ResolveFormat,
		ResolveOptions:    r,
		ResolveProperties: r,
		Keys:              r.keys,
		// the space this write lands in, which is what the codec's import
		// half needs to rebuild a folded participant reference into the
		// composite the store holds. Without it unfoldParticipantRef
		// returns the folded form untouched and the detail keeps a string
		// that addresses nobody -- and silently, because a folded reference
		// is not CID-shaped, so the missing-reference rule never looks at it
		// and the next read serves it back looking exactly like a correct
		// fold.
		SpaceId: r.spaceId,
	}
}

// TypeKeyById and TypeIdByKey implement anyblockjson.TypeResolver, the
// optional capability the codec discovers on ResolveProperties by type
// assertion (SPEC 2d). They delegate to the read half, which already answers
// both against this space's index.
//
// Without them the write half is not a TypeResolver, and two things go wrong
// on every v2 import, both silently. A `type-<key>` reference stays written
// as the derived id where the store holds an object id. And `query_source`'s
// types list -- a type-KEY slot -- lands its bare KEY in the setOf detail
// instead of the type object's id, which is what querySourceFilters then
// fails to resolve when the query is run.
func (r *creatingResolvers) TypeKeyById(id string) (string, bool) {
	return r.reads.TypeKeyById(id)
}

func (r *creatingResolvers) TypeIdByKey(key string) (string, bool) {
	return r.reads.TypeIdByKey(key)
}

// err aggregates create failures hit during resolution; the resolver
// interfaces have no error channel, so Unmarshal callers must check it.
func (r *creatingResolvers) err() error {
	if len(r.errs) == 0 {
		return nil
	}
	return r.errs[0]
}

// created reports the side effects (real or would-be) for the response;
// nil when nothing was created.
func (r *creatingResolvers) created() *v2model.SideEffects {
	if len(r.sideEffects.Properties) == 0 && len(r.sideEffects.Options) == 0 {
		return nil
	}
	out := r.sideEffects
	// an option's property is recorded by its stored key at mint time; the
	// receipt spells it as every read does (R3-c: 53 hex ids in type
	// receipts where create_property served the slug). A property THIS
	// request minted is spelled from the mint's own record: the vocabulary
	// predates it. The vocabulary is built here when no import built it
	// (a type op that only adds options never calls Options()).
	if len(out.Options) > 0 {
		keys := r.keys
		if keys == nil {
			keys = r.svc.apiKeys(r.spaceId, r.reads.Options().Keys)
		}
		out.Options = append([]v2model.CreatedOption(nil), out.Options...)
		for i := range out.Options {
			if slug, minted := r.mintedSlugByKey[out.Options[i].Property]; minted {
				out.Options[i].Property = slug
				continue
			}
			out.Options[i].Property = keys.PropertySlug(out.Options[i].Property)
		}
	}
	return &out
}

// ResolveFormat implements anyblockjson.FormatResolver: properties created
// earlier in the same import resolve too.
func (r *creatingResolvers) ResolveFormat(key domain.RelationKey) (model.RelationFormat, bool) {
	if def, ok := r.createdProps[string(key)]; ok {
		return def.Format, true
	}
	if def, ok := r.plannedProps[string(key)]; ok {
		return def.Format, true
	}
	return r.reads.ResolveFormat(key)
}

// createdOptionsOf are the options this request created for the property
// stored under key, in creation order: the index can lag behind the create,
// and a later op of the same request must still find them.
func (r *creatingResolvers) createdOptionsOf(key string) []*model.RelationOption {
	var out []*model.RelationOption
	for _, option := range r.sideEffects.Options {
		if option.Property != key {
			continue
		}
		if id, ok := r.createdOptions[optionRef{property: key, name: option.Name}]; ok {
			out = append(out, &model.RelationOption{Id: id, Text: option.Name, RelationKey: key})
		}
	}
	return out
}

// plannedOptionNames are the options a dry run would create for the property
// a planned slug (or stored key) names, in the order they were planned.
func (r *creatingResolvers) plannedOptionNames(key string) []string {
	if !r.dryRun {
		return nil
	}
	var names []string
	for _, option := range r.sideEffects.Options {
		if option.Property == key || r.mintedSlugByKey[option.Property] == key {
			names = append(names, option.Name)
		}
	}
	return names
}

// plannedEntries are the properties a dry run would mint, as the property
// rows they will be once minted (served and addressed by their slug).
func (r *creatingResolvers) plannedEntries() []propertyEntry {
	var out []propertyEntry
	seen := map[string]bool{}
	for _, row := range r.sideEffects.Properties {
		def, planned := r.plannedProps[row.Key]
		if !planned || seen[row.Key] {
			continue
		}
		seen[row.Key] = true
		out = append(out, propertyEntry{Id: "planned:" + row.Key, Key: row.Key, Slug: row.Key, Name: def.Name, Format: def.Format})
	}
	return out
}

// OptionName implements anyblockjson.OptionResolver (export side; unused on
// import but required by the interface).
func (r *creatingResolvers) OptionName(key domain.RelationKey, id string) (string, bool) {
	return r.reads.OptionName(key, id)
}

// OptionId implements anyblockjson.OptionResolver with create-missing:
// unknown names become new options of the property (SPEC §3 — the CSV/Notion
// importer behavior).
// DeclareOptionColor records the colour a type document states for an option
// it declares, for OptionId to apply when it creates that option. Without it
// the colour was accepted, published in the schema, and dropped — the sibling
// POST /properties has honoured it all along.
func (r *creatingResolvers) DeclareOptionColor(key domain.RelationKey, name, color string) {
	if color == "" {
		return
	}
	r.declaredColors[optionRef{property: string(key), name: name}] = color
}

func (r *creatingResolvers) OptionId(key domain.RelationKey, name string) (string, bool) {
	ref := optionRef{property: string(key), name: name}
	if id, ok := r.createdOptions[ref]; ok {
		return id, true
	}
	matches := r.reads.OptionsNamed(key, name)
	switch len(matches) {
	case 1:
		return matches[0].Id, true
	case 0:
		// continue into the create-missing policy below
	default:
		r.recordOptionAmbiguity(key, name, matches)
		return "", false
	}
	if r.dryRun && r.dryReported[ref] {
		// planned already (declared with its property, or consented): the
		// real run creates it before this name is resolved
		return "", false
	}
	// consent is checked BEFORE the dry-run branch, or dry_run stops being a
	// preview: it used to report the option as creatable whatever the flag
	// said, so a caller got a green dry run and a refusal on the very same
	// body. A dry run that disagrees with the real run is worse than none,
	// because an agent dry-runs first precisely to avoid the refusal.
	if r.locked {
		if len(r.errs) == 0 || !errors.Is(r.errs[len(r.errs)-1], errPlanDrift) {
			r.errs = append(r.errs, errPlanDrift)
		}
		return "", false
	}
	if !r.createMissingOptions && !r.freshOptionConsent {
		// A2 backstop. The pre-lock guard (guardCreateMissing) is what a PATCH
		// caller actually hits, and it refuses with the whole pending list;
		// this catches the create paths, which have no such guard, and it
		// makes the rule true of the resolver itself rather than of one
		// caller. Refusing beats returning "unresolved": that would store the
		// NAME where an option id belongs — a value matching nothing that
		// reads as if it matched.
		servedKey := r.keys.PropertySlug(string(key))
		if site := r.siteOf(key, name); site != nil {
			r.errs = append(r.errs, optionConsentErrorAs(r.spaceId, site.spelling, servedKey, name, site.path, r.previewing))
		} else {
			r.errs = append(r.errs, optionConsentError(r.spaceId, servedKey, name, r.previewing))
		}
		return "", false
	}
	if r.dryRun {
		// consented, so the real run would create it: nothing is created here,
		// the name passes through verbatim in the discarded snapshot. Report
		// it once — prewarm and the op itself resolve the same name.
		if !r.dryReported[ref] {
			r.dryReported[ref] = true
			r.sideEffects.Options = append(r.sideEffects.Options, v2model.CreatedOption{Property: string(key), Name: name})
			if site := r.siteOf(key, name); site != nil {
				if r.pendingSpelling == nil {
					r.pendingSpelling = map[string]string{}
				}
				r.pendingSpelling[string(key)] = site.spelling
			}
		}
		return "", false
	}
	r.sideEffects.Options = append(r.sideEffects.Options, v2model.CreatedOption{Property: string(key), Name: name})
	// the request's options take the order it listed them in: resolution
	// walks a value list, a declared vocabulary, a filter or a custom order
	// front to back, so creation order IS the listed order
	run := r.optionRuns[string(key)]
	if run == nil {
		var err error
		if run, err = r.svc.newOptionOrderRun(r.spaceId, string(key)); err != nil {
			r.errs = append(r.errs, fmt.Errorf("create option %q of property %q: %w", name, key, err))
			return "", false
		}
		r.optionRuns[string(key)] = run
	}
	id, err := r.svc.createRelationOption(r.ctx, r.spaceId, string(key), name, r.declaredColors[ref], run.next())
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("create option %q of property %q: %w", name, key, err))
		return "", false
	}
	r.createdOptions[ref] = id
	return id, true
}

func (r *creatingResolvers) recordOptionAmbiguity(key domain.RelationKey, name string, matches []*model.RelationOption) {
	ref := optionRef{property: string(key), name: name}
	if r.ambiguousOptions[ref] {
		return
	}
	r.ambiguousOptions[ref] = true
	if r.keys == nil {
		r.Options() // prime the same served slug vocabulary as the document
	}
	served := r.keys.PropertySlug(string(key))
	spelling, path := served, propertiesPointer(served)
	if site := r.siteOf(key, name); site != nil {
		spelling, path = site.spelling, site.path
	}
	r.errs = append(r.errs, optionAmbiguityError(spelling, path, name, matches))
}

// siteOf is where an option refusal about key is addressed: the entry being
// resolved right now, else the member a create body carries the name in,
// else nil (the create channel's /properties/<served key>).
func (r *creatingResolvers) siteOf(key domain.RelationKey, name string) *optionErrorSite {
	if r.optionSite != nil {
		return r.optionSite
	}
	if r.siteFor != nil {
		return r.siteFor(key, name)
	}
	return nil
}

// optionAmbiguityError names the property as spelled at path, the member the
// caller wrote the ambiguous name in.
func optionAmbiguityError(spelling, path, name string, matches []*model.RelationOption) error {
	ordered := append([]*model.RelationOption(nil), matches...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Text != ordered[j].Text {
			return ordered[i].Text < ordered[j].Text
		}
		if ordered[i].Color != ordered[j].Color {
			return ordered[i].Color < ordered[j].Color
		}
		return ordered[i].Id < ordered[j].Id
	})
	descriptions := make([]string, 0, len(ordered))
	for _, option := range ordered {
		color := option.Color
		if color == "" {
			color = "no color"
		}
		descriptions = append(descriptions, fmt.Sprintf("%q (%s)", option.Text, color))
	}
	return v2model.AmbiguousInput(
		fmt.Sprintf("option name %q is ambiguous for property %q", name, spelling),
		v2model.Issue{
			Path:    path,
			Message: fmt.Sprintf("the name matches %d options: %s", len(matches), strings.Join(descriptions, ", ")),
			Hint:    "rename or remove one duplicate option before addressing it by name; v2 has no unambiguous bare-name choice",
		})
}

// optionConsentError is the one statement of the A2 refusal, shared by the
// pre-lock guard and the resolver backstop so the two cannot word the same
// rule differently.
// servedKey is the spelling the caller addresses the property by; the store's
// own key, for a space-minted property, is a bson id. The refusal names the
// served one throughout — path, message, and the URL it tells the caller to
// fetch. An error reporting the stored id makes the caller map it back to the
// field they wrote by hand.
func optionConsentError(spaceId, servedKey, name string, dryRun bool) error {
	return optionConsentErrorAt(spaceId, servedKey, name, propertiesPointer(servedKey), dryRun)
}

// optionConsentErrorAt is the same refusal addressed at the member the caller
// actually wrote. The type channel declares its options under
// property_definitions, and a body sent there has no `properties` member at
// all — the flat path rejects one by name — so the default path above would
// point at a field the caller could not have written. A dry run's resend
// carries dry_run itself: copied as a REST query in place of the request's,
// a bare create_missing_options=true would commit the write it previews.
func optionConsentErrorAt(spaceId, servedKey, name, path string, dryRun bool) error {
	return optionConsentErrorAs(spaceId, servedKey, servedKey, name, path, dryRun)
}

// optionConsentErrorAs is the refusal for a property the caller spelled
// differently from its served key: the message quotes the spelling (a
// display name under ?keys=name), while the options route keeps the served
// key, which is always a valid path segment.
func optionConsentErrorAs(spaceId, spelling, servedKey, name, path string, dryRun bool) error {
	repair, resend := "check the spelling against %s, or resend with %s to create it", v2model.Resend("create_missing_options", "true")
	if dryRun {
		repair, resend = "check the spelling against %s, or resend with %s to preview creating it", resend.With("dry_run", "true")
	}
	return v2model.ValidationFailed("option does not exist",
		v2model.Issue{
			Path:    path,
			Message: fmt.Sprintf("property %q has no option named %q, and this request did not ask to create one", spelling, name),
		}.Hintf(repair, v2model.RefListPropertyOptions(spaceId, servedKey), resend))
}

// optionErrorSite is the request member an option refusal is addressed to,
// and the spelling the caller gave its property there.
type optionErrorSite struct{ path, spelling string }

// prewarmCreateMissing resolves a PATCH's create-missing references BEFORE
// the object lock is taken (review B6/A6): the create surfaces in PATCH
// payloads are set_properties select/multiSelect option names and the option
// names an update_view filter or custom sort order carries, so those are
// resolved (and, on a real run, created) here; in-lock resolution then hits
// the resolver's cache and never fires a create-RPC while holding the edited
// object's lock. The M5 bound counts what this pass records, so a channel
// skipped here would also be a channel the too-many-options cap cannot see.
// The scan is deliberately lenient — every validation error still surfaces
// from the in-lock op pass, in unchanged order — and create failures ride
// resolvers.err(), exactly where the in-lock path checks them.
func (s *Service) prewarmCreateMissing(ops []json.RawMessage, resolvers *creatingResolvers) {
	// the apply resolves each op's keys in the scope the object has at that
	// op, so the prewarm walks the same order: a set_type moves the scope of
	// the ops after it, and the walk leaves the scope as it found it
	base := resolvers.scope
	defer func() { resolvers.scope = base }()
	var viewScope map[string]bool
	if resolvers.patch != nil {
		viewScope = resolvers.patch.viewScope
	}
	var typeEntries []typeEntry
	typeEntriesLoaded := false
	// the two references that move a scope, followed through the batch
	targetKey, setOfKey := bundle.RelationKeyTargetObjectType.String(), bundle.RelationKeySetOf.String()
	var targetIds, setOfIds []string
	if resolvers.patch != nil {
		targetIds = pbtypes.GetStringList(resolvers.patch.details, targetKey)
		setOfIds = pbtypes.GetStringList(resolvers.patch.details, setOfKey)
	}
	for i, raw := range ops {
		var probe struct {
			Op   string                     `json:"op"`
			Type string                     `json:"type"`
			Set  map[string]json.RawMessage `json:"set"`
			// add resolves option names with the same create-missing
			// semantics as set (v0.3.5), so it prewarms too — otherwise
			// option creation moves back inside the object lock
			Add    map[string]json.RawMessage `json:"add"`
			Remove map[string]json.RawMessage `json:"remove"`
			Unset  []string                   `json:"unset"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			continue
		}
		if probe.Op == "set_type" {
			if !typeEntriesLoaded {
				entries, err := s.liveTypes(resolvers.spaceId)
				if err != nil {
					// the type the object moves to is unknown, and so is
					// the scope of every op after this one
					resolvers.errs = append(resolvers.errs, fmt.Errorf("ops[%d]: list the space's types: %w", i, err))
					return
				}
				typeEntriesLoaded = true
				typeEntries = entries
			}
			props, err := resolvers.liveProps()
			if err != nil {
				props = nil
			}
			scope, ok, err := s.setTypeScope(resolvers.spaceId, probe.Type, typeEntries, props)
			if err != nil {
				// the ops after this one resolve in the new type's scope: with
				// that list unread, an option would be created on a property
				// of the type the object is leaving
				resolvers.errs = append(resolvers.errs, fmt.Errorf("ops[%d]: %w", i, err))
				return
			}
			if ok {
				resolvers.scope = scope
			}
			continue
		}
		if probe.Op == "update_view" || probe.Op == "insert_view" {
			// both carry the same set channel — the ONLY channel through which
			// a view op may introduce option names. Everything else a view op
			// serializes (untouched views, copy_from clones) is restored from
			// the live proto at commit and imported with a no-create resolver
			// (viewops.go commitDataviewBlock), so this prewarm is exhaustive:
			// a name it cannot see is a name the commit will not mint.
			s.prewarmViewOptionValues(probe.Set, fmt.Sprintf("ops[%d].set", i), resolvers, viewScope)
			continue
		}
		if probe.Op != "set_properties" {
			continue
		}
		// set, then add, each in key order: the first refusal recorded is the
		// one reported, so the walk must not depend on map iteration order
		for _, field := range []string{"set", "add"} {
			values := probe.Set
			if field == "add" {
				values = probe.Add
			}
			for _, rawKey := range sortedKeys(values) {
				rawValue := values[rawKey]
				// A key claimed by more than one field is rejected by the apply
				// path, so prewarming it would create an option for a PATCH
				// that cannot succeed. Skip it here and let the op error.
				if field == "add" {
					if _, alsoInSet := probe.Set[rawKey]; alsoInSet {
						continue
					}
				}
				// §7.5a-5: a slug-spelled term canonicalizes to its stored
				// key here too, or the prewarm would miss the channel AND a
				// later create would bind the option to the slug string
				key := resolvers.canonicalPropertyKey(rawKey)
				// a spelling that names both a built-in value the object
				// carries and a property its type does not list is refused
				// by the apply: say so before an option name is probed, or
				// the caller is steered to a consent that cannot help
				if resolvers.patch != nil {
					if entries, err := resolvers.liveProps(); err == nil {
						held := resolvers.patch.details.GetFields()
						b, collides := collidingBuiltIn(propertyBindings(entries, resolvers.scope), entries, key, rawKey,
							func(k string) bool { _, ok := held[k]; return ok })
						if collides {
							resolvers.errs = append(resolvers.errs, unlistedCollisionError(b, rawKey, fmt.Sprintf("ops[%d].%s.%s", i, field, rawKey)))
							return
						}
					}
				}
				format, err := bundle.GetRelationFormat(domain.RelationKey(key))
				if err != nil {
					var ok bool
					if format, ok = resolvers.ResolveFormat(domain.RelationKey(key)); !ok {
						continue
					}
				}
				if format != model.RelationFormat_status && format != model.RelationFormat_tag {
					continue
				}
				var value any
				if err := json.Unmarshal(rawValue, &value); err != nil {
					continue
				}
				// add always takes an array; a scalar is rejected by the apply
				// path, so prewarming it would orphan an option (v0.3.5 review).
				if field == "add" {
					if _, isList := value.([]any); !isList {
						continue
					}
				}
				// a refusal is addressed to this entry, in the caller's spelling:
				// the default /properties/<served key> names a member a PATCH
				// does not have, and under ?keys=name a spelling it did not use
				resolvers.optionSite = &optionErrorSite{path: fmt.Sprintf("ops[%d].%s.%s", i, field, rawKey), spelling: rawKey}
				anyblockjson.UnmarshalPropertyValue(key, value, resolvers.Options())
				resolvers.optionSite = nil
			}
		}
		// a retarget moves the scope of the ops after this one, as the
		// apply's does (v2StateApplier.retarget), and a new query source
		// moves the scope of the view ops after it (v2StateApplier.viewScope
		// reads the state as it stands)
		if ids, touched := detailEdit(resolvers, targetKey, targetIds, probe.Set, probe.Add, probe.Remove, probe.Unset); touched {
			targetIds = ids
			if scope, ok := s.retargetScope(resolvers, ids); ok {
				resolvers.scope = scope
			}
		}
		if ids, touched := detailEdit(resolvers, setOfKey, setOfIds, probe.Set, probe.Add, probe.Remove, probe.Unset); touched {
			setOfIds = ids
			viewScope = nil
			if len(ids) == 1 {
				viewScope = s.typePropertyScope(resolvers.spaceId, ids[0])
			}
		}
	}
}

// errPlanDrift is a committing PATCH finding the object moved between the
// read its plan was made from and the lock: another target, another type,
// or an option the prewarm did not mint. The caller retries against the
// object as it is now (PatchObject answers with the etag mismatch).
var errPlanDrift = errors.New("the object changed after this request read it")

// retargetScope is the scope a template takes on once a set_properties op
// leaves ids in its targetObjectType: the new target's, resolved as
// templateTargetOf resolves a stored one. ok=false: the object is not a
// template, or the target cannot be read here (the apply reads it again and
// fails closed).
func (s *Service) retargetScope(resolvers *creatingResolvers, ids []string) (map[string]bool, bool) {
	pc := resolvers.patch
	if pc == nil || !pc.template {
		return nil, false
	}
	var details *types.Struct
	if len(ids) > 0 {
		details = &types.Struct{Fields: map[string]*types.Value{bundle.RelationKeyTargetObjectType.String(): pbtypes.StringList(ids)}}
	}
	target, err := s.templateTargetOf(resolvers.spaceId, details, pc.typeKeys)
	if err != nil {
		return nil, false
	}
	scope, err := s.templateScope(resolvers.spaceId, target)
	if err != nil {
		return nil, false
	}
	return scope, true
}

// detailEdit is what one set_properties op leaves in an object-reference
// detail that held current: its four channels in the order the apply runs
// them (set, unset, add, remove), each value decoded as the apply decodes
// it, so a folded reference counts as the id it stands for. touched: the op
// edits the detail at all. Lenient like the rest of the prewarm: a value it
// cannot decode contributes no ids.
func detailEdit(resolvers *creatingResolvers, key string, current []string, set, add, remove map[string]json.RawMessage, unset []string) (ids []string, touched bool) {
	decode := func(raw json.RawMessage) []string {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil
		}
		decoded, err := anyblockjson.UnmarshalPropertyValueChecked(key, value, resolvers.Options())
		if err != nil || decoded == nil {
			return nil
		}
		return pbtypes.GetStringListValue(decoded)
	}
	edits := func(rawKey string) bool { return resolvers.canonicalPropertyKey(rawKey) == key }
	ids = current
	for rawKey, raw := range set {
		if edits(rawKey) {
			ids, touched = decode(raw), true
		}
	}
	for _, rawKey := range unset {
		if edits(rawKey) {
			ids, touched = nil, true
		}
	}
	for rawKey, raw := range add {
		if edits(rawKey) {
			for _, id := range decode(raw) {
				if !slices.Contains(ids, id) {
					ids = append(slices.Clone(ids), id)
				}
			}
			touched = true
		}
	}
	for rawKey, raw := range remove {
		if edits(rawKey) {
			drop := decode(raw)
			ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(drop, id) })
			touched = true
		}
	}
	return ids, touched
}

// viewFilterProbe decodes a §6.2 filter tree just deep enough to reach the
// select values a leaf may carry.
type viewFilterProbe struct {
	Property  string            `json:"property"`
	Condition string            `json:"condition"`
	Value     json.RawMessage   `json:"value"`
	Filters   []viewFilterProbe `json:"filters"`
}

// prewarmViewOptionValues resolves the option names an update_view's set
// channel carries — filter leaf values and custom sort orders on select
// properties, both of which the dataview import resolves with create-missing
// (SPEC §6.2/§3) — so the creates run before the object lock and the M5
// bound sees them. Same leniency contract as the set_properties pass.
//
// setPath is the op's set channel ("ops[2].set"): a consent refusal is
// addressed to the leaf or sort the caller wrote, in the property spelling
// written there — the default /properties/<served key> names a member a
// view op does not have.
func (s *Service) prewarmViewOptionValues(set map[string]json.RawMessage, setPath string, resolvers *creatingResolvers, viewScope map[string]bool) {
	resolveSelect := func(rawKey string, value json.RawMessage, path string) {
		// a view key is the query source's, as the apply resolves it
		// (canonicalViewKey), never the object's own type's
		key := resolvers.canonicalPropertyKeyIn(rawKey, viewScope)
		format, err := bundle.GetRelationFormat(domain.RelationKey(key))
		if err != nil {
			var ok bool
			if format, ok = resolvers.ResolveFormat(domain.RelationKey(key)); !ok {
				return
			}
		}
		if format != model.RelationFormat_status && format != model.RelationFormat_tag {
			return
		}
		var decoded any
		if err := json.Unmarshal(value, &decoded); err != nil || decoded == nil {
			return
		}
		resolvers.optionSite = &optionErrorSite{path: path, spelling: rawKey}
		anyblockjson.UnmarshalPropertyValue(key, decoded, resolvers.Options())
		resolvers.optionSite = nil
	}
	// base is the array the nodes sit in; a compact filter string has no
	// array the caller wrote, so every leaf it parses to is addressed at the
	// string itself
	var walkFilters func(nodes []viewFilterProbe, base string, compact bool)
	walkFilters = func(nodes []viewFilterProbe, base string, compact bool) {
		for j, node := range nodes {
			at := fmt.Sprintf("%s[%d]", base, j)
			if compact {
				at = base
			}
			if len(node.Filters) > 0 {
				nested := at + ".filters"
				if compact {
					nested = base
				}
				walkFilters(node.Filters, nested, compact)
				continue
			}
			// a presence leaf carries no meaningful value (§11) — resolving one
			// here would create an option the view never uses. The SAME
			// predicate the applier strips those values with
			// (stripValuelessConditionValues), or the wire spelling one of them
			// misses (not_empty) creates an option the other discards
			if presenceCondition(node.Condition) {
				continue
			}
			if node.Property != "" && len(node.Value) > 0 {
				leaf := at + ".value"
				if compact {
					leaf = base
				}
				resolveSelect(node.Property, node.Value, leaf)
			}
		}
	}
	if raw, ok := set["filters"]; ok {
		var nodes []viewFilterProbe
		if err := json.Unmarshal(raw, &nodes); err == nil {
			walkFilters(nodes, setPath+".filters", false)
		}
	}
	if raw, ok := set["filter"]; ok {
		// the compact string parses to the same structured array; parse errors
		// are the apply pass's to report — here they just mean nothing to warm
		var str string
		if err := json.Unmarshal(raw, &str); err == nil && str != "" {
			parsed, err := filterstring.Parse(str, filterstring.Options{
				ResolveFormat: s.formatNameResolver(resolvers.spaceId),
			})
			if err == nil {
				var nodes []viewFilterProbe
				if err := json.Unmarshal(parsed, &nodes); err == nil {
					walkFilters(nodes, setPath+".filter", true)
				}
			}
		}
	}
	if raw, ok := set["sorts"]; ok {
		var sorts []struct {
			Property    string          `json:"property"`
			CustomOrder json.RawMessage `json:"custom_order"`
		}
		if err := json.Unmarshal(raw, &sorts); err == nil {
			for j, sort := range sorts {
				if sort.Property != "" && len(sort.CustomOrder) > 0 {
					resolveSelect(sort.Property, sort.CustomOrder, fmt.Sprintf("%s.sorts[%d].custom_order", setPath, j))
				}
			}
		}
	}
}

// readOnlyOptionResolver is the no-create view of a creatingResolvers: names
// resolve through the prewarm's create cache and the store, and a miss
// passes through verbatim instead of creating. The view-op commit imports
// whole dataview blocks with it (§8.19-A): the block re-serializes content
// the op never authored — a dangling option reference exported as its raw
// id, a twin option's shared name — and a creating resolver there minted
// options UNDER THE OBJECT LOCK, past both halves of M5.
type readOnlyOptionResolver struct {
	r *creatingResolvers
}

func (ro readOnlyOptionResolver) OptionName(key domain.RelationKey, id string) (string, bool) {
	return ro.r.OptionName(key, id)
}

func (ro readOnlyOptionResolver) OptionId(key domain.RelationKey, name string) (string, bool) {
	if id, ok := ro.r.createdOptions[optionRef{property: string(key), name: name}]; ok {
		return id, true
	}
	return ro.r.reads.OptionId(key, name)
}

// ambiguityAwareReadOnlyOptionResolver is the remove-value resolver. Like
// readOnlyOptionResolver it never creates an option and an unknown name is a
// harmless miss, but duplicate names are not misses: accepting one would make
// remove depend on store order while set/add reject the same bare name.
type ambiguityAwareReadOnlyOptionResolver struct {
	r *creatingResolvers
}

func (ro ambiguityAwareReadOnlyOptionResolver) OptionName(key domain.RelationKey, id string) (string, bool) {
	return ro.r.OptionName(key, id)
}

func (ro ambiguityAwareReadOnlyOptionResolver) OptionId(key domain.RelationKey, name string) (string, bool) {
	if id, ok := ro.r.createdOptions[optionRef{property: string(key), name: name}]; ok {
		return id, true
	}
	matches := ro.r.reads.OptionsNamed(key, name)
	switch len(matches) {
	case 0:
		return "", false
	case 1:
		return matches[0].Id, true
	default:
		ro.r.recordOptionAmbiguity(key, name, matches)
		return "", false
	}
}

// PropertyById implements anyblockjson.PropertyResolver (export side).
func (r *creatingResolvers) PropertyById(id string) (anyblockjson.PropertyDefinition, bool) {
	return r.reads.PropertyById(id)
}

// PropertyId implements anyblockjson.PropertyResolver with create-missing:
// an unknown key in a type document's typeProperties creates the property
// (SPEC §2a). Resolution IS resolvePropertyInput — the same chain
// every other channel walks (exact stored key, live slug, bundled, fold),
// corpse-aware and ambiguity-loud — so this path can never diverge from
// the route/op channels again (the review's unification demand). Only a
// full chain miss creates. A built-in key the space does not have is such a
// miss too, unless it is the system's own (absentBuiltInProperty): only
// those keep the derived install path (convergence is the install
// mechanism, §2.4-1); a custom key mints a
// BSON internal key and the document's key becomes the apiObjectKey slug —
// never the stored relation key, whose derivation is what made concurrent
// same-key creates merge silently and delete-then-recreate a dead end.
func (r *creatingResolvers) PropertyId(def anyblockjson.PropertyDefinition) (string, bool) {
	docKey := string(def.Key)
	if id, ok := r.createdPropIds[docKey]; ok {
		return id, true
	}
	entries, err := r.liveProps()
	if err != nil {
		// fail closed: an unreadable namespace must not look empty to the
		// mint check (§7.5a-2's rule, inverted, is the fail-open bug)
		r.errs = append(r.errs, err)
		return "", false
	}
	entry, ok, ambiguous := r.svc.resolvePropertyInputIn(docKey, entries, r.scope)
	if len(ambiguous) > 0 {
		// a caller's term several properties answer to: the same typed 400
		// every channel gives, addressed at the definition that named it
		path, ok := r.definitionPaths[docKey]
		if !ok {
			path = "/type_settings/property_definitions"
		}
		r.errs = append(r.errs, ambiguousKeyError(r.v.propertyWord(), docKey, path, ambiguous))
		return "", false
	}
	if ok && entry.Id != "" {
		r.createdPropIds[docKey] = entry.Id
		return entry.Id, true
	}
	isBundled := ok && entry.Id == "" // bundled vocabulary, not installed
	if isBundled {
		// A bundled key that exists only through the table may exist that way
		// because this space REMOVED its relation — naming it in
		// typeProperties would point a recommended list at the corpse (or,
		// pre-§8.40, reinstall it outright). Same refusal every other write
		// channel makes (§8.41), with ONE escape: when the PATCHed type's
		// lists already reference the holder, the entry is the read's own
		// echo and resolves as an identity — see echoPropertyIds.
		removed, err := r.removedBundledKeys()
		if err != nil {
			r.errs = append(r.errs, err)
			return "", false
		}
		isRemoved, err := r.svc.bundledPropertyRemoved(r.ctx, r.spaceId, entries, removed, entry.Key)
		if err != nil {
			r.errs = append(r.errs, err)
			return "", false
		}
		if isRemoved {
			holderId, held, err := r.svc.relationObjectHoldingKey(r.ctx, r.spaceId, entry.Key)
			if err != nil {
				r.errs = append(r.errs, err)
				return "", false
			}
			if held && r.echoPropertyIds[holderId] {
				r.createdPropIds[docKey] = holderId
				return holderId, true
			}
			// spelledAs is the served slug: typeProperties documents spell
			// slugs, so that is the spelling the caller can actually remove
			r.errs = append(r.errs, v2model.ValidationFailed(fmt.Sprintf("removed %s", r.v.propertyWord()),
				removedPropertyIssue(r.spaceId, entry.Key, bundle.ApiSlug(entry.Key), "/type_settings/property_definitions", r.v)))
			return "", false
		}
		// A built-in the space never had is not installed for a reference:
		// the definition is treated like any other term nothing answers to,
		// and declares a property of the space's own under that spelling —
		// what creating a property with that name does in the app.
		if absentBuiltInProperty(entries, entry.Key) {
			isBundled = false
		}
	}
	if isBundled {
		// storeresolver still resolves system relations by their bundled
		// definition (synthetic listing entries) and legacy index gaps by
		// point lookup (anomaly #9) — prefer that to firing an install RPC
		// for a mere reference. Bundled identity is derived and invariant
		// (same key ⇒ same tree, §2.4), so this can never resolve to a
		// wrong object; custom corpse keys stay out — this branch is
		// bundled-only.
		if id, found := r.reads.PropertyId(anyblockjson.PropertyDefinition{Key: domain.RelationKey(entry.Key)}); found {
			r.createdPropIds[docKey] = id
			return id, true
		}
	}

	// The chain has missed, so nothing LIVE answers to this key — but a
	// relation object may still hold it: the type document's own read serves
	// corpses in typeProperties (GET resolves recommendedRelations BY ID,
	// which is unfiltered by design — a type must show the properties it
	// actually references), and the documented read-modify-write loop sends
	// that list straight back. Minting here produced a brand-new property
	// duplicating the corpse's name under a snake-cased-hex slug, once per
	// PATCH, forever. A stored key held by a relation object has never been a
	// legitimate mint request in either direction, so it resolves to its
	// holder instead: the id returned is the id the type already carries, the
	// round trip is an identity, and no value moves anywhere. This is the
	// typeProperties counterpart of the §8.29 create tolerance and it is
	// deliberately KEY-ONLY — the corpse's SLUG vacated the namespace and
	// still resolves to nothing here, so a re-minted slug can never re-aim
	// onto the corpse. The probe's error is a hard stop, not a fall-through
	// to the mint below: "could not look" must never mint a duplicate.
	holderId, held, err := r.svc.relationObjectHoldingKey(r.ctx, r.spaceId, docKey)
	if err != nil {
		r.errs = append(r.errs, err)
		return "", false
	}
	if held && holderId != "" {
		r.createdPropIds[docKey] = holderId
		return holderId, true
	}

	name, format := def.Name, def.Format
	if isBundled {
		if name == "" {
			name = entry.Name
		}
		if format == 0 {
			format = entry.Format
		}
	} else if ok && entry.Id == "" && name == "" {
		// a built-in the space does not have: the property of the space's
		// own takes its display name ("Due date", not the stored key), and
		// the format the definition states — text when it states none, as
		// for any other new property
		name = entry.Name
	}
	if name == "" {
		name = docKey
	}

	details := &types.Struct{Fields: map[string]*types.Value{
		bundle.RelationKeyName.String():           pbtypes.String(name),
		bundle.RelationKeyRelationFormat.String(): pbtypes.Int64(int64(format)),
		bundle.RelationKeyOrigin.String():         pbtypes.Int64(int64(model.ObjectOrigin_api)),
	}}
	reportedKey := docKey
	if isBundled {
		// bundled: keep the derived key — every device deriving rel-<key>
		// converges on the installed object, which is the intent
		details.Fields[bundle.RelationKeyRelationKey.String()] = pbtypes.String(entry.Key)
		reportedKey = entry.Key
	} else {
		// custom mint. Document keys pass no pattern check, so the derived
		// slug is sanitized to the key grammar; when normalization CHANGED
		// the spelling, the slug's own chain runs too — fold classes differ
		// when the key holds characters fold keeps (a space: "My Key" folds
		// to "my key", never reaching the my_key holder the minted slug
		// would shadow) — and any holder, live stored key included, refuses
		// the mint loudly (the union check ships WITH the mint, §7.6-3).
		slug := sanitizeApiSlug(bundle.ApiSlug(docKey))
		if slug != "" && slug != docKey {
			// the request is at fault in each refusal below, not the server:
			// a typed one, at the definition that named the key
			path, ok := r.definitionPaths[docKey]
			if !ok {
				path = "/type_settings/property_definitions"
			}
			if _, taken, amb := r.svc.resolvePropertyInput(slug, entries); len(amb) > 0 {
				r.errs = append(r.errs, v2model.AmbiguousInput(
					fmt.Sprintf("%s %q is ambiguous", r.v.propertyWord(), docKey),
					v2model.Issue{
						Path:    path,
						Message: fmt.Sprintf("%q would be created under the key %q, which matches %s", docKey, slug, strings.Join(amb, " and ")),
						Hint:    "reference the intended property by its exact key, or declare the new one under a different key",
					}))
				return "", false
			} else if holder, held := r.svc.propertySlugConflict(slug, entries); taken && held {
				// (a built-in the space does not have holds nothing:
				// propertySlugConflict)
				served := orDefault(holder.Served, slug)
				r.errs = append(r.errs, v2model.ValidationFailed("property key already exists",
					v2model.Issue{
						Path:    path,
						Message: fmt.Sprintf("%q would be created under the key %q, which %s %q of this space already holds", docKey, slug, holder.Kind, holder.Name),
						Hint:    fmt.Sprintf("reference the existing property as %q, or declare the new one under a different key", served),
					}))
				return "", false
			}
		}
		if slug != "" {
			// blind spot closed (review cause 4): the live snapshot predates
			// this request's own mints, so two spellings of one key in one
			// document would both reach here — the second is refused, not
			// silently minted as a permanent twin
			if prev, taken := r.mintedSlugs[slug]; taken {
				path, ok := r.definitionPaths[docKey]
				if !ok {
					path = "/type_settings/property_definitions"
				}
				r.errs = append(r.errs, v2model.ValidationFailed("one property declared twice",
					v2model.Issue{
						Path:    path,
						Message: fmt.Sprintf("%q and %q are two spellings of one key, %q", prev, docKey, slug),
						Hint:    "keep one of the two definitions",
					}))
				return "", false
			}
			r.mintedSlugs[slug] = docKey
			details.Fields[bundle.RelationKeyApiObjectKey.String()] = pbtypes.String(slug)
			reportedKey = slug
		}
	}

	r.sideEffects.Properties = append(r.sideEffects.Properties, v2model.PropertyRow{
		Key:    reportedKey,
		Name:   name,
		Format: anyblockjson.FormatName(format),
	})
	rowIndex := len(r.sideEffects.Properties) - 1
	r.mintedSlugByKey[docKey] = reportedKey
	if r.dryRun {
		planned := anyblockjson.PropertyDefinition{Key: domain.RelationKey(reportedKey), Name: name, Format: format}
		r.plannedProps[docKey], r.plannedProps[reportedKey] = planned, planned
		return "", false
	}
	resp := r.mw.ObjectCreateRelation(r.ctx, &pb.RpcObjectCreateRelationRequest{
		SpaceId: r.spaceId,
		Details: details,
	})
	if resp.Error != nil && resp.Error.Code != pb.RpcObjectCreateRelationResponseError_NULL {
		r.errs = append(r.errs, fmt.Errorf("create property %q: %s", def.Key, resp.Error.Description))
		return "", false
	}
	// cache under the DOCUMENT key: later references in the same import
	// resolve to the same relation whatever its stored key is
	r.createdProps[docKey] = anyblockjson.PropertyDefinition{Key: def.Key, Name: name, Format: format}
	r.createdPropIds[docKey] = resp.ObjectId
	// the STORED key the mint assigned, read back from the object it created.
	// Without it a property minted by THIS request has no address, and the
	// select vocabulary declared beside it could not be attached in the same
	// call.
	// the slug the mint STORED: the creator suffixes a slug a hidden holder
	// already occupies (the request namespace excludes hidden entries, the
	// mint does not), so the receipt and the option spelling follow the
	// stored one, never the proposal (TestCreateReturnsTheStoredKeyNotTheProposal)
	// An explicitly EMPTY stored slug is authoritative too: the mint's
	// suffix walk ran out and stored nothing, so the minted relation key is
	// the property's only address (CreateProperty reads it the same way).
	if !isBundled && resp.Details != nil {
		stored := storedApiKeyOf(resp.Details, reportedKey)
		if stored == "" {
			stored = resp.Key
		}
		if stored != "" && stored != reportedKey {
			reportedKey = stored
			r.sideEffects.Properties[rowIndex].Key = stored
			r.mintedSlugByKey[docKey] = stored
		}
	}
	// the stored key is the create's own answer; the index read-back is the
	// fallback for a response without one, and it can miss a row not yet
	// indexed, which leaves the property with no address for its options
	key := resp.Key
	if key == "" {
		key, _ = r.svc.storedRelationKeyById(r.ctx, r.spaceId, resp.ObjectId)
	}
	if key != "" {
		r.createdPropKeys[docKey] = key
		r.mintedSlugByKey[key] = reportedKey
	}
	return resp.ObjectId, true
}

// PropertyStoredKey resolves a document-facing property key to the STORED
// relation key, which is the address an option is created against. It walks the
// same chain as PropertyId, so the two cannot diverge.
func (r *creatingResolvers) PropertyStoredKey(docKey string) (string, bool) {
	if key, minted := r.createdPropKeys[docKey]; minted && key != "" {
		return key, true
	}
	if _, minted := r.createdProps[docKey]; minted {
		// minted, but its stored key could not be read back: refuse rather
		// than resolve to something else
		return "", false
	}
	entries, err := r.liveProps()
	if err != nil {
		r.errs = append(r.errs, err)
		return "", false
	}
	entry, ok, ambiguous := r.svc.resolvePropertyInputIn(docKey, entries, r.scope)
	if len(ambiguous) > 0 || !ok || entry.Key == "" {
		return "", false
	}
	if entry.Id == "" && absentBuiltInProperty(entries, entry.Key) {
		// a built-in the space does not have is nobody's stored key. The
		// definition that named it minted a property of the space's own,
		// cached under the canonical spelling the codec handed PropertyId;
		// a caller's other spelling of it (due_date for dueDate) lands
		// there, never on the built-in's key.
		if key, minted := r.createdPropKeys[entry.Key]; minted && key != "" {
			return key, true
		}
		return "", false
	}
	return entry.Key, true
}

// mintedAs is the spelling this request's mint of docKey is recorded under:
// docKey itself, or the canonical key the chain spells it as when that is a
// built-in the space does not have (PropertyStoredKey).
func (r *creatingResolvers) mintedAs(docKey string) string {
	if _, ok := r.mintedSlugByKey[docKey]; ok {
		return docKey
	}
	entries, err := r.liveProps()
	if err != nil {
		return docKey
	}
	if entry, ok, ambiguous := r.svc.resolvePropertyInputIn(docKey, entries, r.scope); ok && len(ambiguous) == 0 &&
		entry.Id == "" && absentBuiltInProperty(entries, entry.Key) {
		return entry.Key
	}
	return docKey
}

// CreateMissingConsent reports the caller's ?create_missing_options=true.
func (r *creatingResolvers) CreateMissingConsent() bool { return r.createMissingOptions }

// PlanOption records an option a real run would create, for a dry run whose
// property is itself being minted and so has no stored key yet. A dry run must
// preview what the real run does (review C'2); a refusal the real run would not
// give is a worse answer than the preview.
func (r *creatingResolvers) PlanOption(property, name string) {
	ref := optionRef{property: property, name: name}
	if r.dryReported[ref] {
		return
	}
	r.dryReported[ref] = true
	r.sideEffects.Options = append(r.sideEffects.Options, v2model.CreatedOption{Property: property, Name: name})
}

// MintingProperty reports whether this request is creating the property, so a
// caller can tell "has no stored key yet" from "does not resolve at all".
func (r *creatingResolvers) MintingProperty(docKey string) bool {
	docKey = r.mintedAs(docKey)
	if _, minted := r.createdProps[docKey]; minted {
		return true
	}
	if _, minted := r.mintedSlugByKey[docKey]; minted {
		return true // a dry run's planned mint included
	}
	for _, row := range r.sideEffects.Properties {
		if row.Key == docKey || row.Name == docKey {
			return true
		}
	}
	return false
}

// canonicalPropertyKey maps an inbound term to its canonical stored key for
// prewarm purposes, through the SAME chain the in-lock pass walks
// (resolvePropertyInput — fold included; the review's M5 bypass was
// exactly a fold the prewarm lacked and the in-lock pass had, letting a
// respelled key evade the create-missing bound). Ambiguity and misses pass
// through verbatim — the in-lock op pass owns the loud 400 — and a load
// error passes through too (the prewarm is best-effort; the in-lock pass
// fails closed on the same error).
func (r *creatingResolvers) canonicalPropertyKey(key string) string {
	return r.canonicalPropertyKeyIn(key, r.scope)
}

// canonicalPropertyKeyIn is canonicalPropertyKey in an explicit scope.
func (r *creatingResolvers) canonicalPropertyKeyIn(key string, scope map[string]bool) string {
	// a property this request minted, by the spelling it was declared with
	// or the slug it was minted under: its stored key, which the live
	// snapshot taken before the mint does not hold
	if stored := r.createdPropKeys[key]; stored != "" {
		return stored
	}
	for docKey, slug := range r.mintedSlugByKey {
		if slug == key {
			if stored := r.createdPropKeys[docKey]; stored != "" {
				return stored
			}
		}
	}
	if _, ok := r.createdProps[key]; ok {
		return key
	}
	entries, err := r.liveProps()
	if err != nil {
		return key
	}
	entry, ok, ambiguous := r.svc.resolvePropertyInputIn(key, entries, scope)
	if len(ambiguous) > 0 || !ok {
		return key
	}
	return entry.Key
}

// liveProps primes the live-property snapshot once per resolver instance
// to keep one bounded query per request. The
// load error is remembered with the snapshot: callers on write paths must
// fail closed on it.
func (r *creatingResolvers) liveProps() ([]propertyEntry, error) {
	if r.livePropsLoaded {
		return r.liveEntries, r.livePropsErr
	}
	r.livePropsLoaded = true
	r.liveEntries, r.livePropsErr = r.svc.liveProperties(r.spaceId)
	return r.liveEntries, r.livePropsErr
}

// definitionPathsOf maps each property_definitions entry's identifying term
// (property, else internal_key, else name — the order the format states) to
// the pointer of that member, first entry winning.
func definitionPathsOf(raw json.RawMessage) map[string]string {
	var defs []map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &defs) != nil {
		return nil
	}
	out := map[string]string{}
	for i, def := range defs {
		for _, member := range []string{"property", "internal_key", "name"} {
			if term, ok := def[member].(string); ok && term != "" {
				if _, seen := out[term]; !seen {
					out[term] = fmt.Sprintf("/type_settings/property_definitions/%d/%s", i, member)
				}
				break
			}
		}
	}
	return out
}

// optionSiteIndex records where a request carries each option name, by
// (stored key, name), with the property spelled as the caller wrote it —
// for a body that imports whole, where no single entry is being resolved
// when an option refusal fires.
type optionSiteIndex struct {
	sites map[optionRef]*optionErrorSite
	canon func(string) string
}

func newOptionSiteIndex(canon func(string) string) *optionSiteIndex {
	return &optionSiteIndex{sites: map[optionRef]*optionErrorSite{}, canon: canon}
}

// recordAs indexes the names a value carries (a string or a list of them)
// under key, at path, spelled as spelling. The first occurrence wins.
func (x *optionSiteIndex) recordAs(key, spelling string, value json.RawMessage, path string) {
	if key == "" || len(value) == 0 {
		return
	}
	var decoded any
	if json.Unmarshal(value, &decoded) != nil {
		return
	}
	var names []string
	switch v := decoded.(type) {
	case string:
		names = append(names, v)
	case []any:
		for _, item := range v {
			if name, ok := item.(string); ok {
				names = append(names, name)
			}
		}
	}
	for _, name := range names {
		ref := optionRef{property: key, name: name}
		if _, taken := x.sites[ref]; !taken {
			x.sites[ref] = &optionErrorSite{path: path, spelling: spelling}
		}
	}
}

func (x *optionSiteIndex) record(property string, value json.RawMessage, path string) {
	if property != "" {
		x.recordAs(x.canon(property), property, value, path)
	}
}

// filters walks a §6.2 filter tree at base; flat addresses every leaf at base
// itself (a compact string has no array of its own).
func (x *optionSiteIndex) filters(raw json.RawMessage, base string, flat bool) {
	var nodes []viewFilterProbe
	if len(raw) == 0 || json.Unmarshal(raw, &nodes) != nil {
		return
	}
	var walk func(nodes []viewFilterProbe, base string)
	walk = func(nodes []viewFilterProbe, base string) {
		for j, node := range nodes {
			at := fmt.Sprintf("%s/%d", base, j)
			if flat {
				at = base
			}
			if len(node.Filters) > 0 {
				nested := at + "/filters"
				if flat {
					nested = base
				}
				walk(node.Filters, nested)
				continue
			}
			leaf := at + "/value"
			if flat {
				leaf = base
			}
			x.record(node.Property, node.Value, leaf)
		}
	}
	walk(nodes, base)
}

func (x *optionSiteIndex) sorts(raw json.RawMessage, base string) {
	var list []struct {
		Property    string          `json:"property"`
		CustomOrder json.RawMessage `json:"custom_order"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &list) == nil {
		for j, sort := range list {
			x.record(sort.Property, sort.CustomOrder, fmt.Sprintf("%s/%d/custom_order", base, j))
		}
	}
}

// views walks a views array's filters and sorts at base.
func (x *optionSiteIndex) views(raw json.RawMessage, base string) {
	var views []struct {
		Filters json.RawMessage `json:"filters"`
		Sorts   json.RawMessage `json:"sorts"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &views) != nil {
		return
	}
	for j, view := range views {
		x.filters(view.Filters, fmt.Sprintf("%s/%d/filters", base, j), false)
		x.sorts(view.Sorts, fmt.Sprintf("%s/%d/sorts", base, j))
	}
}

func (x *optionSiteIndex) lookup(key domain.RelationKey, name string) *optionErrorSite {
	return x.sites[optionRef{property: string(key), name: name}]
}
