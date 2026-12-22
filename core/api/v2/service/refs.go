package v2service

// refs.go is the referential validation layer: on
// create, type and property references are validated against the space and
// rejected with path-addressed did-you-mean errors listing the actual keys —
// the schema-linking hallucination guard. Create-missing surfaces (select
// option names, typeProperties) are exempt by design; see resolver.go for
// the full policy table.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson/storeresolver"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
)

// maxListedKeys bounds how many actual keys an error message names.
const maxListedKeys = 15

//
// ---- the error vocabulary (?keys — APIV2_VOCABULARY.md §4.3) ----
//
// A referential refusal speaks the requesting surface's vocabulary: the
// known-key lists and did-you-mean suggestions a caller is told to retry
// with must be spellings that caller was taught. The slug default is the
// zero value, so every existing caller, client and test reads the exact
// bytes it always has; name mode exists only for a request that asked
// `?keys=name` — the same switch that already selects the served body
// vocabulary, extended to the errors because a repair hint in a vocabulary
// the caller never sees is unactionable (the tool wrapper is that caller).

// errKeys carries the vocabulary referential errors spell keys in.
type errKeys struct{ names bool }

// errKeysFor reads the request's ?keys choice (keyshape.go).
func errKeysFor(ctx context.Context) errKeys {
	return errKeys{names: nameKeysRequested(ctx)}
}

// propertiesWord / typesWord label a key LIST ("known <word>: ...").
func (v errKeys) propertiesWord() string {
	if v.names {
		return "properties"
	}
	return "property keys"
}

func (v errKeys) typesWord() string {
	if v.names {
		return "types"
	}
	return "type keys"
}

// propertyWord / typeWord label a single reference ("unknown <word> %q").
func (v errKeys) propertyWord() string {
	if v.names {
		return "property"
	}
	return "property key"
}

func (v errKeys) typeWord() string {
	if v.names {
		return "type"
	}
	return "type key"
}

// spell picks one entry's spelling: the display name in name mode (the
// served key standing in for an unnamed entry — an unnamed entry has no
// other spelling), the served key otherwise.
func (v errKeys) spell(served, name string) string {
	if v.names && name != "" {
		return name
	}
	return served
}

// typeIdInSpace resolves a type key to its object id when the type object
// exists in the space; ok is false otherwise.
func (s *Service) typeIdInSpace(spaceId, typeKey string) (string, bool) {
	uk, err := domain.NewUniqueKey(coresb.SmartBlockTypeObjectType, typeKey)
	if err != nil {
		return "", false
	}
	details, err := s.store.SpaceIndex(spaceId).GetObjectByUniqueKey(uk)
	if err != nil {
		return "", false
	}
	id := details.GetString(bundle.RelationKeyId)
	return id, id != ""
}

// typeKeyExists reports whether a type key resolves in the space: a live
// type, or one of the system's own types (resolveTypeInput). A built-in type
// the space does not have does not exist here, and nothing installs it.
// Corpse-aware and chain-aware: a UI-deleted type must not gate object
// or template creates through (review cause 2), and the served slug must
// resolve here like everywhere else. Fail closed on a load error.
func (s *Service) typeKeyExists(spaceId, typeKey string) bool {
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return false
	}
	_, ok, ambiguous, err := s.resolveTypeInput(spaceId, typeKey, entries)
	return err == nil && ok && len(ambiguous) == 0
}

// knownTypeKeys lists the space's LIVE type keys in their SERVED spelling
// (the address the input chain resolves right back) — a corpse must never
// be suggested as a remedy (§7.5-2), and a candidate list must never
// advertise a spelling the routes reject (review cause 3). Hint-only, so a
// load error degrades to an empty list rather than failing the request.
func (s *Service) knownTypeKeys(spaceId string, v errKeys) []string {
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return nil
	}
	keyTaken, slugHolders := servedTypeKeySets(entries)
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, v.spell(servedTypeKeyOf(entry.Key, entry.Slug, keyTaken, slugHolders), entry.Name))
	}
	return sortedDistinct(keys)
}

// unknownTypeKeyError is the R9 did-you-mean 400 for a type reference.
func (s *Service) unknownTypeKeyError(spaceId, typeKey, path string, v errKeys) error {
	// a caller without a request context: the probes below are bounded
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.unknownTypeKeyErrorCtx(ctx, spaceId, typeKey, path, v)
}

// unknownTypeKeyErrorCtx is unknownTypeKeyError under the request's context:
// telling a removed built-in from one the space never had reads the space,
// which may still be loading.
func (s *Service) unknownTypeKeyErrorCtx(ctx context.Context, spaceId, typeKey, path string, v errKeys) error {
	// the spelling a read served for a REMOVED space-minted type (its
	// objects keep it — R4-1): say removed, not unknown with a guess; and a
	// lookup that failed is neither — an infrastructure error, not a bad
	// input, with no guess attached
	issue, removed, err := s.removedTypeRefusal(spaceId, typeKey, path, v)
	if err != nil {
		return unverifiableTypeError(typeKey, spaceId, err)
	}
	if removed {
		return v2model.ValidationFailed(fmt.Sprintf("removed %s", v.typeWord()), issue)
	}
	known := s.knownTypeKeys(spaceId, v)
	builtIn, found, builtInRemoved, err := s.builtInTypeState(ctx, spaceId, typeKey)
	if err != nil {
		return unverifiableTypeError(typeKey, spaceId, err)
	}
	if found && builtInRemoved {
		// a built-in type this space removed: the same refusal every write
		// channel gives, rather than "does not have"
		return v2model.ValidationFailed(fmt.Sprintf("removed %s", v.typeWord()), removedTypeIssueAs(spaceId, typeKey, path))
	}
	if found {
		return v2model.ValidationFailed(
			fmt.Sprintf("type %q not found in space %q", typeKey, spaceId),
			absentBuiltInTypeIssue(spaceId, typeKey, builtIn, path, known, v))
	}
	return v2model.ValidationFailed(
		fmt.Sprintf("type %q not found in space %q", typeKey, spaceId),
		v2model.Issue{
			Path:    path,
			Message: fmt.Sprintf("unknown %s %q — %s", v.typeWord(), typeKey, listKnown(v.typesWord(), known)),
		}.WithHint(didYouMean(typeKey, known, v2model.Hintf("list all with %s", v2model.RefListTypes(spaceId)))))
}

// typeNotFoundError is the 404 for a type-KEY lookup miss on the routes that
// address a type directly (GET/PATCH/DELETE types/{type}). It lists the
// space's actual keys plus the nearest match — the same steering the R9
// create path gives (unknownTypeKeyError): a candidate-less tip is a dead
// end for a small model (§8.21 — given the bare "not found" text, a
// benchmarked 4B did not retry at all, while the key-listing property tip
// repaired on the first retry in the same run).
func (s *Service) typeNotFoundError(spaceId, typeKey string, v errKeys) error {
	// a type route addressed by the spelling its objects still serve: 404
	// still (the type is not addressable), but saying why (R4-1)
	issue, removed, err := s.removedTypeRefusal(spaceId, typeKey, "type", v)
	if err != nil {
		return unverifiableTypeError(typeKey, spaceId, err)
	}
	if removed {
		// the diagnosis once, in the message; the issue carries the
		// consequences and the live-type reference
		known := s.knownTypeKeys(spaceId, v)
		issue.Message = "existing objects keep this type; creating objects with it and filtering by it are unavailable"
		return v2model.NewError(http.StatusNotFound, v2model.CodeNotFound,
			fmt.Sprintf("type %q not found in space %q — it was removed; %s", typeKey, spaceId, listKnown(v.typesWord(), known)), issue)
	}
	// a built-in type the space has not installed: the key is right, the
	// type is just not here yet (the eval's get_type recipe after create_type
	// recipe was refused as reserved)
	if builtIn, found, removed, err := s.builtInTypeState(context.Background(), spaceId, typeKey); found && !removed && err == nil {
		message := fmt.Sprintf("type %q is the built-in type %q, not installed in space %q", typeKey, builtIn.Name, spaceId)
		switch builtInTypeUseOf(builtIn) {
		case builtInUseCreate:
			return v2model.NewError(http.StatusNotFound, v2model.CodeNotFound,
				fmt.Sprintf("type %q is the built-in type %q, which space %q does not have", typeKey, builtIn.Name, spaceId),
				v2model.Issue{Path: "type", Message: absentBuiltInTypeMessage(v, s.knownTypeKeys(spaceId, v))}.
					WithHint(absentBuiltInTypeHint(spaceId, builtIn.Slug)))
		case builtInUseUpload:
			return v2model.NewError(http.StatusNotFound, v2model.CodeNotFound, message,
				v2model.Issue{Message: fmt.Sprintf("%q objects come from file uploads", builtIn.Slug)}.
					Hintf("upload one with %s", v2model.RefUploadFile(spaceId)))
		}
		return v2model.NotFound(fmt.Sprintf("%s, and its objects cannot be created through the API", message))
	}
	return notFoundWithKeys(
		fmt.Sprintf("type %q not found in space %q", typeKey, spaceId),
		"type", typeKey, v.typesWord(), s.knownTypeKeys(spaceId, v),
		v2model.Hintf("list all with %s", v2model.RefListTypes(spaceId)))
}

// builtInType names a built-in (bundled) type: its stored key, the slug the
// API addresses it by, and its display name.
type builtInType struct {
	Key, Slug, Name string
}

// absentBuiltInTypeIssue is the refusal for a reference to a built-in type
// the space does not have. The API never adds a built-in type to a space, so
// the repair is local: one of the space's own types, or a new type of the
// caller's.
func absentBuiltInTypeIssue(spaceId, typeKey string, builtIn builtInType, path string, known []string, v errKeys) v2model.Issue {
	return v2model.Issue{
		Path: path,
		Message: fmt.Sprintf("%q is the built-in type %q, which this space does not have — %s",
			typeKey, builtIn.Name, absentBuiltInTypeMessage(v, known)),
	}.WithHint(absentBuiltInTypeHint(spaceId, builtIn.Slug))
}

func absentBuiltInTypeMessage(v errKeys, known []string) string {
	return "the API does not add built-in types to a space; " + listKnown(v.typesWord(), known)
}

// absentBuiltInTypeHint names the two repairs. What stays reserved is the
// built-in's KEY, not its name: a type of the caller's own may carry the
// same name under another key, and a different name derives one.
func absentBuiltInTypeHint(spaceId, builtInSlug string) v2model.Hint {
	return v2model.Hintf("use one of this space's types (%s), or create a type of your own with %s under a key other than %q, which stays the built-in's (a different name gives a different key)",
		v2model.RefListTypes(spaceId), v2model.RefCreateType(spaceId), builtInSlug)
}

// builtInCreateRefusal turns the create adapter's typed refusals into the
// 400 the resolvers give for the same cause, or nil for any other error. The
// resolvers refuse a built-in the space does not have before a document
// reaches the adapter; the adapter checks once more
// (apicore.BuiltInAbsentError), and the installer refuses a built-in whose
// key another property of the space answers to
// (domain.BundledPropertyKeyHeldError). Neither wrote anything, and neither
// is a server fault.
func (s *Service) builtInCreateRefusal(spaceId string, err error, v errKeys) error {
	var absent *apicore.BuiltInAbsentError
	if errors.As(err, &absent) {
		if absent.TypeKey != "" {
			key := string(absent.TypeKey)
			spelled := bundle.TypeApiSlug(key)
			builtIn := builtInType{Key: key, Slug: spelled, Name: bundle.MustGetType(absent.TypeKey).Name}
			return v2model.ValidationFailed(
				fmt.Sprintf("type %q not found in space %q", spelled, spaceId),
				absentBuiltInTypeIssue(spaceId, spelled, builtIn, "/type", s.knownTypeKeys(spaceId, v), v))
		}
		spelled := bundle.ApiSlug(absent.PropertyKey.String())
		return v2model.ValidationFailed(
			fmt.Sprintf("%s %q not found in space %q", v.propertyWord(), spelled, spaceId),
			s.propertyRefusalIssueOf(spaceId, spelled, "/properties", v))
	}
	var held *domain.BundledPropertyKeyHeldError
	if errors.As(err, &held) {
		spelled := bundle.ApiSlug(held.Key.String())
		return v2model.ValidationFailed(
			fmt.Sprintf("%s %q not found in space %q", v.propertyWord(), spelled, spaceId),
			v2model.Issue{
				Path: "/properties",
				Message: fmt.Sprintf("%q is a built-in %s this space does not have, and the API does not add it: %s %q of this space already answers to that key",
					spelled, v.propertyWord(), v.propertyWord(), held.HolderName),
			}.Hintf("use this space's own; list them with %s", v2model.RefListProperties(spaceId)))
	}
	return nil
}

// propertyRefusalIssueOf is propertyRefusalIssue with the live entries loaded.
func (s *Service) propertyRefusalIssueOf(spaceId, term, path string, v errKeys) v2model.Issue {
	entries, _ := s.liveProperties(spaceId) // hint-grade: no entries means no known list
	return propertyRefusalIssue(entries, spaceId, term, path, v)
}

// bundledTypeNamed finds the built-in type a term names, by key, api key or
// display name — the bundled vocabulary on its own, whatever the space has.
func bundledTypeNamed(term string) (string, bool) {
	if bundle.HasObjectTypeByKey(domain.TypeKey(term)) {
		return term, true
	}
	if key, ok := bundle.TypeKeyByApiSlug(term); ok {
		return string(key), true
	}
	if key, ok := anyblockjson.BundledTypeKeyByName(norm.NFC.String(term)); ok {
		return key, true
	}
	if keys := bundle.TypeKeysByApiFold(term); len(keys) == 1 {
		return string(keys[0]), true
	}
	if keys := anyblockjson.BundledTypeKeysByFold(term); len(keys) == 1 {
		return keys[0], true
	}
	return "", false
}

// bundledPropertyNamed is bundledTypeNamed for properties.
func bundledPropertyNamed(term string) (string, bool) {
	// a bundled key the vocabulary leaves out is named by nothing a caller sends
	if bundle.RelationInApiVocabulary(domain.RelationKey(term)) {
		return term, true
	}
	if key, ok := bundle.RelationKeyByApiSlug(term); ok {
		return string(key), true
	}
	if key, ok := anyblockjson.BundledPropertyKeyByName(norm.NFC.String(term)); ok {
		return key, true
	}
	if keys := bundle.RelationKeysByApiFold(term); len(keys) == 1 {
		return string(keys[0]), true
	}
	if keys := anyblockjson.BundledPropertyKeysByFold(term); len(keys) == 1 {
		return keys[0], true
	}
	return "", false
}

// builtInUse is how a built-in type the space does not have comes into use.
type builtInUse int

const (
	// builtInUseCreate: its objects are created like any other type's, once
	// the space has the type — which the API does not add
	builtInUseCreate builtInUse = iota
	// builtInUseUpload: its objects come from file uploads
	builtInUseUpload
	// builtInUseNone: create_object refuses its objects, and no other route
	// makes one
	builtInUseNone
)

// builtInTypeUseOf asks the check create_object runs (rejectRestrictedType),
// so a hint only offers a repair that endpoint accepts: image, for one, is a
// built-in whose objects come from uploads, and create_object refuses it.
func builtInTypeUseOf(builtIn builtInType) builtInUse {
	switch domain.TypeKey(builtIn.Key) {
	case bundle.TypeKeyFile, bundle.TypeKeyImage, bundle.TypeKeyAudio, bundle.TypeKeyVideo:
		return builtInUseUpload
	}
	if rejectRestrictedType(builtIn.Key, builtIn.Slug) != nil {
		return builtInUseNone
	}
	return builtInUseCreate
}

// builtInTypeState is what this space has of the built-in type a term names:
// found says the term names a built-in the space does NOT have live, and
// removed that the space removed it. Nothing adds such a type to the space
// (dormantBundledType).
func (s *Service) builtInTypeState(ctx context.Context, spaceId, term string) (builtIn builtInType, found, removed bool, err error) {
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return builtInType{}, false, false, err
	}
	key, ok := bundledTypeNamed(term)
	if !ok {
		return builtInType{}, false, false, nil
	}
	for _, entry := range entries {
		if entry.Key == key {
			return builtInType{}, false, false, nil
		}
	}
	builtIn = builtInType{Key: key, Slug: bundle.TypeApiSlug(key), Name: bundle.MustGetType(domain.TypeKey(key)).Name}
	removedSet, err := s.bundledTypeRemovalSet(spaceId)
	if err != nil {
		return builtIn, true, false, err
	}
	removed, err = s.bundledTypeRemoved(ctx, spaceId, entries, removedSet, key)
	return builtIn, true, removed, err
}

// builtInTypeKeyError refuses a create_type whose key (or the key its name
// derives) is a built-in type's. It used to say the key "is taken by bundled
// type 'Recipe' — it already exists", while the type was not installed:
// list_types did not show it and get_type answered not found, so the caller
// minted kitchen_recipe and a second type named "Contact" instead. The
// refusal now says whether the space has the built-in, and how to use it.
func (s *Service) builtInTypeKeyError(ctx context.Context, spaceId, submitted string, holder slugHolder, path string) error {
	builtIn, found, removed, err := s.builtInTypeState(ctx, spaceId, holder.Key)
	switch {
	case found && err == nil && !removed:
		issue := v2model.Issue{Path: path,
			Message: fmt.Sprintf("%q is the key of the built-in type %q, which this space has not installed yet", submitted, builtIn.Name),
		}
		switch builtInTypeUseOf(builtIn) {
		case builtInUseCreate:
			issue.Message = fmt.Sprintf("%q is the key of the built-in type %q, which this space does not have and the API does not add", submitted, builtIn.Name)
			// the KEY is what is reserved: the name may stay under a key of
			// the caller's own
			issue = issue.WithHint(v2model.Plain("give the type a key of its own (type_settings.api_key), or a name that derives a different key"))
		case builtInUseUpload:
			issue = issue.Hintf("its objects come from file uploads (%s); or choose another key and a name of its own", v2model.RefUploadFile(spaceId))
		default:
			issue = issue.WithHint(v2model.Plain("its objects cannot be created through the API; choose another key and a name of its own"))
		}
		return v2model.ValidationFailed("type key belongs to a built-in type", issue)
	case found && err == nil && removed:
		return v2model.ValidationFailed("type key belongs to a built-in type",
			v2model.Issue{Path: path,
				Message: fmt.Sprintf("%q is the key of the built-in type %q, which this space removed", submitted, builtIn.Name),
			}.WithHint(v2model.Plain("choose another key and a name of its own")))
	}
	return v2model.ValidationFailed("type key belongs to a built-in type",
		v2model.Issue{Path: path,
			Message: fmt.Sprintf("%q is the key of the built-in type %q", submitted, holder.Name),
		}.WithHint(v2model.Plain("choose another key and a name of its own")))
}

// propertyNotFoundError is typeNotFoundError's sibling for property-KEY
// routes (options listing, PATCH/DELETE properties/{key}).
func (s *Service) propertyNotFoundError(spaceId, propertyKey string, v errKeys) error {
	// a built-in property the space does not have: nothing adds it, and its
	// key is free for a property of the caller's own
	if entries, err := s.liveProperties(spaceId); err == nil {
		if key, ok := bundledPropertyNamed(propertyKey); ok && !propertyKeyInstalledIn(entries, key) {
			rel := bundle.MustGetRelation(domain.RelationKey(key))
			return v2model.NewError(http.StatusNotFound, v2model.CodeNotFound,
				fmt.Sprintf("property %q is the built-in property %q (format %s), which space %q does not have",
					propertyKey, rel.Name, anyblockjson.FormatName(rel.Format), spaceId),
				v2model.Issue{Path: "key", Message: "the API does not add built-in properties to a space"}.
					Hintf("create a property of your own with %s and use the key it returns, or list this space's with %s",
						v2model.RefCreateProperty(spaceId), v2model.RefListProperties(spaceId)))
		}
	}
	return notFoundWithKeys(
		fmt.Sprintf("property %q not found in space %q", propertyKey, spaceId),
		"key", propertyKey, v.propertiesWord(), s.knownPropertyKeys(spaceId, v),
		v2model.Hintf("%s lists user-visible properties only; hidden addressable properties are excluded and contribute to the total above", v2model.RefListProperties(spaceId)))
}

// notFoundWithKeys composes a 404 that is repairable from the error alone:
// subject, the known keys (capped), and a did-you-mean when a close key
// exists. The list operation rides along, as an issue on the path parameter
// `param`, only when the key list was truncated and no suggestion fired —
// the one case where the message alone cannot show every candidate.
func notFoundWithKeys(subject, param, input, what string, known []string, list v2model.Hint) error {
	msg := subject + " — " + listKnown(what, known)
	if hint := didYouMean(input, known, v2model.Hint{}); hint.Text != "" {
		return v2model.NotFound(msg + "; " + hint.Text)
	}
	if len(known) > maxListedKeys {
		return v2model.NotFound(msg,
			v2model.Issue{Path: param, Message: "not among the " + what + " listed"}.WithHint(list))
	}
	return v2model.NotFound(msg)
}

// propertyKeyExistsIn reports whether a property key resolves in a primed
// live set or the bundle. LIVE relations only (§7.5-2 corpse policy): a
// UI-deleted property must reject with did-you-mean, not resolve as a
// corpse. The primed form is the loop shape (§7.5a-2: one bounded query
// per request, never one per reference).
func propertyKeyExistsIn(entries []propertyEntry, key string) bool {
	return propertyKeyInstalledIn(entries, key) || bundle.RelationInApiVocabulary(domain.RelationKey(key))
}

// servedPropertyEntry finds the live property whose SERVED spelling is `key` —
// the api key a caller reads back from GET /properties and addresses a
// property by everywhere else on this surface.
//
// propertyKeyExistsIn is not enough on its own: it matches the STORED key, and
// a space-minted property stores a bson id while serving a slug. So a caller
// who sent the only spelling the API ever showed them was told the key was
// unknown — by an error that then listed that same slug among the known keys
// and suggested it back, because knownPropertyKeysIn lists served spellings.
// Matching here on the served spelling is what makes the check and the error
// speak one vocabulary.
//
// Hidden entries are skipped for the same reason they are invisible to the
// slug namespace everywhere else (propertyEntry.Hidden).
func servedPropertyEntry(entries []propertyEntry, key string) (propertyEntry, bool) {
	keyTaken, slugHolders := servedPropertyKeySets(entries)
	for _, entry := range entries {
		if entry.Hidden {
			continue
		}
		if servedKey(entry.Key, entry.Slug, keyTaken, slugHolders) == key {
			return entry, true
		}
	}
	return propertyEntry{}, false
}

// propertyKeyInstalledIn is the live-entry half of propertyKeyExistsIn: the
// key belongs to a relation object this space actually has. Split out
// because the BUNDLED half answers for keys with no object at all, and the
// two halves need different corpse verdicts (propertyKeyRemovedIn).
func propertyKeyInstalledIn(entries []propertyEntry, key string) bool {
	for _, entry := range entries {
		if entry.Key == key {
			return true
		}
	}
	return false
}

// propertyKeyRemovedIn reports whether a key that propertyKeyExistsIn just
// waved through only exists because of the BUNDLED table, while this space
// has explicitly uninstalled that bundled relation — the user deleted it.
// `removed` comes from uninstalledBundledKeys and holds bundled keys only,
// so a live entry is the sole thing that can outvote it.
func propertyKeyRemovedIn(entries []propertyEntry, removed map[string]bool, key string) bool {
	return removed[key] && !propertyKeyInstalledIn(entries, key)
}

// removedPropertyIssue refuses a write that names a bundled property the
// space removed. Asymmetric with the §8.29 corpse tolerance ON PURPOSE, and
// the asymmetry is in the entities, not the policy: a custom corpse's stored
// key is a BSON id that can never be reinstalled or re-derived, so a
// document value on it is inert freight the tolerance carries; a bundled
// corpse's key is reinstallable, so a value landing there resurrects into a
// property the user deleted the moment it comes back.
//
// The refusal names the repair that actually works, per §8.34 — and for the
// clone loop (§8.41: GET serves the key, POST of those bytes lands here) the
// working repair is REMOVING the key from the body, so the hint leads with
// it. `spelledAs` is the caller's own spelling — canonicalization runs
// before validation on these channels, and a hint naming a spelling the
// request never contained is unactionable; the message keeps the served
// slug, the one spelling every listing agrees on.
// removedCustomProperty finds the REMOVED space-minted property a key names
// — by the slug the surface serves for it or by its stored key — so a write
// to it can be refused as removed rather than as unknown (the served
// spelling must be understood back: a caller who read `gamma` off an object
// and writes `gamma` is told what happened to it). One bounded query, and
// only on the unknown-key path, which is rare.
func (s *Service) removedCustomProperty(spaceId, key string) (propertyEntry, bool) {
	removed, err := s.removedProperties(spaceId)
	if err != nil {
		return propertyEntry{}, false
	}
	for _, e := range removed {
		if e.Key == key || (e.Slug != "" && e.Slug == key) {
			return e, true
		}
	}
	return propertyEntry{}, false
}

// removedCustomPropertyIssue is removedPropertyIssue for a space-minted
// property: the same repair, with the spelling the surface serves for it.
func removedCustomPropertyIssue(spaceId string, entry propertyEntry, spelledAs, path string, v errKeys) v2model.Issue {
	spelling := entry.Slug
	if spelling == "" {
		spelling = entry.Key
	}
	if v.names && entry.Name != "" {
		spelling = entry.Name
	}
	return v2model.Issue{
		Path:    path,
		Message: fmt.Sprintf("property %q was removed from this space — set_properties gives no object that does not already hold a value of it one", spelling),
	}.Hintf("remove %q from the request — values objects already hold stay readable, and reappear if the property is restored; for a different property, list them with %s",
		spelledAs, v2model.RefListProperties(spaceId))
}

func removedPropertyIssue(spaceId, key, spelledAs, path string, v errKeys) v2model.Issue {
	slug := bundle.ApiSlug(key)
	spelling := slug
	if spelledAs != "" {
		// the term as written ("DESCRIPTION"): the decision is on the key,
		// the refusal is addressed to what the caller sent
		spelling = spelledAs
	} else if v.names {
		// a removed bundled property still has its bundled display name —
		// the spelling a name-mode caller was taught
		if rel, err := bundle.GetRelation(domain.RelationKey(key)); err == nil && rel.Name != "" {
			spelling = rel.Name
		}
	}
	return v2model.Issue{
		Path:    path,
		Message: fmt.Sprintf("property %q was removed from this space — set_properties gives no object that does not already hold a value of it one", spelling),
	}.Hintf("remove %q from the request — values objects already hold stay readable, and reappear if the property is restored; for a different property, list them with %s",
		spelledAs, v2model.RefListProperties(spaceId))
}

// removedTypeIssue is removedPropertyIssue for the TYPE namespace (§8.41):
// an uninstalled or archived bundled type stays a resolvable key through the
// bundled table forever, so without this a create landed a new object in a
// type the user deleted — GET /types/{key} 404ing beside it — and a
// reinstall lit the type back up with the new object already in it. The
// repair differs from the property one: a create cannot simply drop its
// type, so the hint steers to the live type list.
func removedTypeIssue(spaceId, key, path string, v errKeys) v2model.Issue {
	slug := bundle.TypeApiSlug(key)
	spelling := slug
	if v.names {
		if t, err := bundle.GetType(domain.TypeKey(key)); err == nil && t.Name != "" {
			spelling = t.Name
		}
	}
	return removedTypeIssueAs(spaceId, spelling, path)
}

// removedTypeIssueAs is removedTypeIssue quoting the spelling the caller
// sent, when there is one: the decision is made on the canonical key, the
// refusal is addressed to the term as written ("Task", not "task").
func removedTypeIssueAs(spaceId, spelling, path string) v2model.Issue {
	return v2model.Issue{
		Path:    path,
		Message: fmt.Sprintf("type %q was removed from this space — nothing new is created in a removed type", spelling),
	}.Hintf("use a live type instead — list them with %s", v2model.RefListTypes(spaceId))
}

// propertyKeyExists is the single-lookup form; loops prime entries once and
// use propertyKeyExistsIn.
func (s *Service) propertyKeyExists(spaceId, key string) bool {
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return false // fail closed: an unverifiable key is not "known good"
	}
	return propertyKeyExistsIn(entries, key)
}

// knownPropertyKeys lists the space's LIVE property keys in their SERVED
// spelling (see knownTypeKeys) — corpse-free, load-error-tolerant
// (hint-only).
func (s *Service) knownPropertyKeys(spaceId string, v errKeys) []string {
	entries, err := s.liveProperties(spaceId)
	if err != nil {
		return nil
	}
	return knownPropertyKeysIn(entries, v)
}

// knownPropertyKeysIn is knownPropertyKeys over a primed set.
func knownPropertyKeysIn(entries []propertyEntry, v errKeys) []string {
	keyTaken, slugHolders := servedPropertyKeySets(entries)
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, v.spell(servedKey(entry.Key, entry.Slug, keyTaken, slugHolders), entry.Name))
	}
	return sortedDistinct(keys)
}

// unknownPropertyIssue builds one path-addressed did-you-mean issue for an
// unknown property key.
func unknownPropertyIssue(key, path string, known []string, list v2model.Hint, v errKeys) v2model.Issue {
	return v2model.Issue{
		Path:    path,
		Message: fmt.Sprintf("unknown %s %q — %s", v.propertyWord(), key, listKnown(v.propertiesWord(), known)),
	}.WithHint(didYouMean(key, known, list))
}

// propertyRefusalIssue is the refusal of a property term a write cannot
// use: when the term names a built-in property this space really does not
// have (absentBuiltInProperty over the space's live entries), it says so —
// nothing adds it, and the repair is a property of the caller's own;
// anything else is the unknown-key did-you-mean.
func propertyRefusalIssue(entries []propertyEntry, spaceId, term, path string, v errKeys) v2model.Issue {
	known := knownPropertyKeysIn(entries, v)
	list := propertyListHint(spaceId)
	if builtIn, ok := bundledPropertyNamed(term); ok && absentBuiltInProperty(entries, builtIn) {
		return v2model.Issue{
			Path: path,
			Message: fmt.Sprintf("%q is the built-in property %q, which this space does not have — the API does not add built-in properties to a space; create one of your own and use the key it returns, or use one of this space's: %s",
				term, bundle.MustGetRelation(domain.RelationKey(builtIn)).Name, listKnown(v.propertiesWord(), known)),
		}.WithHint(didYouMean(term, known, list))
	}
	return unknownPropertyIssue(term, path, known, list, v)
}

// propertyListHint is the repair every unknown-property refusal ends on:
// list the space's properties, or create the missing one.
func propertyListHint(spaceId string) v2model.Hint {
	return v2model.Hintf("list all with %s, or create it with %s",
		v2model.RefListProperties(spaceId), v2model.RefCreateProperty(spaceId))
}

// listKnown renders "known <what>: a, b, c…" capped at maxListedKeys.
func listKnown(what string, known []string) string {
	if len(known) == 0 {
		return "the space has no " + what + " yet"
	}
	return "known " + what + ": " + joinCapped(known)
}

// joinCapped joins candidates for a message, capped at maxListedKeys: a
// hint names enough to pick from, and a property with hundreds of options
// or a dataview with hundreds of columns does not print them all.
func joinCapped(items []string) string {
	if len(items) <= maxListedKeys {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:maxListedKeys], ", ") + fmt.Sprintf(", … (%d total)", len(items))
}

// didYouMean picks the closest known keys for the hint; fallback steers to
// the discovery list, and rides along behind the guess — a guess is a
// question, and the caller whose answer is "no" needs the list as much as
// one who got no guess at all (round-two eval F6: the did-you-mean branch
// dropped the reference the list-all branch carried).
func didYouMean(input string, known []string, fallback v2model.Hint) v2model.Hint {
	suggestions := closestKeys(input, known, 3)
	if len(suggestions) == 0 {
		return fallback
	}
	guess := "did you mean " + strings.Join(suggestions, ", ") + "?"
	if fallback.Text == "" {
		return v2model.Plain(guess)
	}
	return v2model.Hint{Text: guess + " — if not, " + fallback.Text, Refs: fallback.Refs}
}

// closestKeys ranks known keys by simple similarity to input:
// case-insensitive equality, then prefix, then substring containment either
// way, then small edit distance (typos). Deterministic (rank, then
// alphabetical).
func closestKeys(input string, known []string, max int) []string {
	in := strings.ToLower(input)
	type scored struct {
		key  string
		rank int
	}
	var out []scored
	for _, k := range known {
		lk := strings.ToLower(k)
		switch {
		case lk == in:
			out = append(out, scored{k, 0})
		case strings.HasPrefix(lk, in) || strings.HasPrefix(in, lk):
			out = append(out, scored{k, 1})
		case strings.Contains(lk, in) || strings.Contains(in, lk):
			out = append(out, scored{k, 2})
		case editDistanceAtMost(lk, in, 2):
			out = append(out, scored{k, 3})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].rank != out[j].rank {
			return out[i].rank < out[j].rank
		}
		return out[i].key < out[j].key
	})
	if len(out) > max {
		out = out[:max]
	}
	keys := make([]string, len(out))
	for i, sc := range out {
		keys[i] = sc.key
	}
	return keys
}

// editDistanceAtMost reports whether the Levenshtein distance between a and
// b is ≤ bound. Inputs longer than 64 runes never match (cost guard; keys
// are short).
func editDistanceAtMost(a, b string, bound int) bool {
	ra, rb := []rune(a), []rune(b)
	if len(ra) > 64 || len(rb) > 64 {
		return false
	}
	if abs(len(ra)-len(rb)) > bound {
		return false
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = minInt(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)] <= bound
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func minInt(values ...int) int {
	out := values[0]
	for _, v := range values[1:] {
		if v < out {
			out = v
		}
	}
	return out
}

// typeRecommendedListKeys are the four recommended-relation lists a type
// object carries — the §2a typeProperties storage.
var typeRecommendedListKeys = []domain.RelationKey{
	bundle.RelationKeyRecommendedFeaturedRelations,
	bundle.RelationKeyRecommendedRelations,
	bundle.RelationKeyRecommendedFileRelations,
	bundle.RelationKeyRecommendedHiddenRelations,
}

// typePropertyKeys collects the property keys a type actually recommends
// (its four recommended-relation lists, resolved id→key) — the R9 reference
// set for set filters and sorts.
func (s *Service) typePropertyKeys(spaceId, typeId string) []string {
	keys, err := s.typePropertyKeysOf(spaceId, typeId)
	if err != nil {
		return nil
	}
	return keys
}

// typePropertyKeysOf is typePropertyKeys with the store error kept, so an
// unreadable list stays distinct from a type that lists nothing.
func (s *Service) typePropertyKeysOf(spaceId, typeId string) ([]string, error) {
	details, err := s.store.SpaceIndex(spaceId).GetDetails(typeId)
	if err != nil {
		return nil, fmt.Errorf("read type %s of space %s: %w", typeId, spaceId, err)
	}
	reads := storeresolver.New(s.store.SpaceIndex(spaceId))
	var out []string
	seen := map[string]bool{}
	for _, listKey := range typeRecommendedListKeys {
		for _, id := range details.GetStringList(listKey) {
			def, ok := reads.PropertyById(id)
			if !ok || def.Key == "" || seen[string(def.Key)] {
				continue
			}
			seen[string(def.Key)] = true
			out = append(out, string(def.Key))
		}
	}
	sort.Strings(out)
	return out, nil
}

// recommendedRelationIds reads the relation object ids a type's four
// recommended lists carry RIGHT NOW — the echo baseline for the
// typeProperties removal gate (creatingResolvers.echoPropertyIds): an entry
// already referenced resolves as an identity even when its relation is
// removed, because refusing the type's own read back would force-delete the
// reference (§8.34/§8.41). Hint-grade lookup: an unreadable type yields an
// empty baseline, and the write path then refuses rather than echoes —
// fail closed.
func (s *Service) recommendedRelationIds(spaceId, typeId string) map[string]bool {
	details, err := s.store.SpaceIndex(spaceId).GetDetails(typeId)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, listKey := range typeRecommendedListKeys {
		for _, id := range details.GetStringList(listKey) {
			out[id] = true
		}
	}
	return out
}

// offTypeJudgedType is the live type a document's off-type warnings judge
// against (offTypeJudge), found by its exact stored key: no slug step, which
// could land a missing type's key on another type that answers to it.
// found=false (an unknown target, a type with no live row) means no warning.
func (s *Service) offTypeJudgedType(spaceId, kind, typeKey, templateFor string) (judged liveType, forTemplate, found bool, err error) {
	key, forTemplate := offTypeJudge(kind, typeKey, templateFor)
	judged, found, err = s.liveTypeByKey(spaceId, key)
	if err != nil {
		return liveType{}, forTemplate, false, fmt.Errorf("resolve the type to judge properties against: %w", err)
	}
	return judged, forTemplate, found, nil
}

// listedProps is the property list one type carries, for F16 membership.
type listedProps struct {
	keys   map[string]bool // the stored keys of the live properties it lists
	ids    map[string]bool // the ids it lists
	derive func(key string) string
}

// has reports whether the list carries the property key names: by its live
// entry, or, for a built-in, by the id derived from its key, which a list
// carries before the property's own row has synced.
func (l *listedProps) has(key string) bool {
	if l.keys[key] {
		return true
	}
	if l.derive != nil && bundle.HasRelation(domain.RelationKey(key)) {
		if id := l.derive(key); id != "" && l.ids[id] {
			return true
		}
	}
	return false
}

// listedKeysOf is the property list one live type carries, compared by id,
// so no property definition has to be read to decide membership. nil: the
// type's row or the live properties could not be read, which is not a type
// listing nothing, so no warning may rest on it.
func (s *Service) listedKeysOf(spaceId, typeId string, props interface {
	liveProps() ([]propertyEntry, error)
}) *listedProps {
	if typeId == "" {
		return nil
	}
	ids, err := s.typePropertyScopeOf(spaceId, typeId)
	if err == nil && ids == nil {
		err = fmt.Errorf("type %s has no row", typeId)
	}
	var entries []propertyEntry
	if err == nil {
		entries, err = props.liveProps()
	}
	if err != nil {
		log.Warnf("api v2: read the property list of type %s in space %s: %v", typeId, spaceId, err)
		return nil
	}
	listed := &listedProps{keys: map[string]bool{}, ids: ids, derive: func(key string) string {
		id, err := s.creator.RelationIdByKey(context.Background(), spaceId, domain.RelationKey(key))
		if err != nil {
			return ""
		}
		return id
	}}
	for _, entry := range entries {
		if entry.Id != "" && ids[entry.Id] {
			listed.keys[entry.Key] = true
		}
	}
	return listed
}

// offTypeCandidate reports whether a stored property key is one the F16
// warning applies to: not a key every type's queries accept (name and the
// system query keys), and not a hidden bundled relation (icon, layout and
// the like — system fields, never listed on a type).
func offTypeCandidate(key string) bool {
	if key == bundle.RelationKeyName.String() || slices.Contains(v2SystemQueryKeys, key) {
		return false
	}
	if rel, err := bundle.GetRelation(domain.RelationKey(key)); err == nil && rel.Hidden {
		return false
	}
	return true
}

// offTypeJudge names the type the F16 warning judges a document's property
// values against, from the document's kind, type and template_for: its own
// type, or, for a template, the type the template is for. A template's
// values are what objects of that type start with, and the type `template`
// lists none of them, so judging them against it warned on every property
// the target does list (APIV2-035). A template whose target is not known is
// judged against nothing: the empty key, which typeListedKeys answers with
// nil, because a warning the code cannot substantiate is worse than none.
func offTypeJudge(kind, docType, templateFor string) (typeKey string, forTemplate bool) {
	if kind == "template" || docType == string(bundle.TypeKeyTemplate) || templateFor != "" {
		return templateFor, true
	}
	return docType, false
}

// scopeTypeKey names the type whose list settles a property term two
// properties answer to (resolvePropertyInputIn), by offTypeJudge's rule: a
// template is scoped by the type it is for, because its own type lists none
// of its properties. A template whose target is not known keeps its own
// type, as before. Callers fall back to docType too when the target has no
// row to read a list from.
func scopeTypeKey(kind, docType, templateFor string) string {
	if target, forTemplate := offTypeJudge(kind, docType, templateFor); forTemplate && target != "" {
		return target
	}
	return docType
}

// offTypePropertyIssue is the F16 warning: the value lands, but the type's
// own surfaces do not reach it. typeWord is the type in the request's
// vocabulary (offTypeTypeWord). On a template the type is the one the
// template is for, whose objects take the value from it. A preview (a dry
// run) says what the write would do.
func offTypePropertyIssue(spelling, typeWord, path string, forTemplate, preview bool) v2model.Issue {
	if forTemplate {
		take := "take"
		if preview {
			take = "would take"
		}
		return v2model.Issue{
			Path: path,
			Message: fmt.Sprintf("property %q is not on type %q, the type this template is for. "+
				"Objects created from the template %s the value. "+
				"That type's search and queries refuse the key. "+
				"Its default columns omit it.",
				spelling, typeWord, take),
		}.Hintf("list it on type %q with the add_property op (%s)", typeWord, v2model.RefGetOpSchema("add_property"))
	}
	stored := "is stored and served"
	if preview {
		stored = "would be stored and served"
	}
	return v2model.Issue{
		Path:    path,
		Message: fmt.Sprintf("property %q is not on type %q — the value %s on the object, but type-scoped search and queries over %q refuse the key and the type's default columns omit it", spelling, typeWord, stored, typeWord),
	}.Hintf("list it on the type with the add_property op (%s)", v2model.RefGetOpSchema("add_property"))
}

// offTypeTypeWord spells the type an off-type warning names in the request's
// vocabulary: its display name under ?keys=name, its served slug otherwise.
// It never spells the stored key of a type whose slug cannot serve it (none
// minted, or one a collision takes away): the display name stands in then,
// and when the live set cannot be read, too.
func (s *Service) offTypeTypeWord(spaceId string, judged liveType, names bool) string {
	if names && judged.Name != "" {
		return judged.Name
	}
	fallback := judged.Key
	if slug := bundle.TypeApiSlug(judged.Key); bundle.HasObjectTypeByKey(domain.TypeKey(judged.Key)) && slug != "" {
		fallback = slug
	} else if mintedKeyShape(judged.Key) && judged.Name != "" {
		fallback = judged.Name
	}
	entries, err := s.liveTypes(spaceId)
	if err != nil {
		return fallback
	}
	for _, entry := range entries {
		if entry.Id != judged.Id {
			continue
		}
		keyTaken, slugHolders := servedTypeKeySets(entries)
		served := servedTypeKeyOf(entry.Key, entry.Slug, keyTaken, slugHolders)
		wanted := entry.Slug
		if bundle.HasObjectTypeByKey(domain.TypeKey(entry.Key)) {
			wanted = bundle.TypeApiSlug(entry.Key)
		}
		// a stored key stands where its slug should: a minted one, or any
		// whose slug another type took
		displaced := wanted != "" && wanted != entry.Key
		if served == entry.Key && entry.Name != "" && (mintedKeyShape(entry.Key) || displaced) {
			return entry.Name
		}
		return served
	}
	return fallback
}

// mintedKeyShape reports whether a stored key is one the space minted (a
// 24-hex id): an internal key no caller sent and no response should quote,
// unlike a readable key that serves as its own address.
func mintedKeyShape(key string) bool {
	if len(key) != 24 {
		return false
	}
	for _, r := range key {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// removedTypeRefusal is the issue for a REMOVED space-minted type addressed
// by the spelling a read served for it. When a live type has since taken
// the removed one's slug, the caller addressed the old type by its stored
// key, and the refusal must not call the live slug removed.
func (s *Service) removedTypeRefusal(spaceId, input, path string, v errKeys) (v2model.Issue, bool, error) {
	entry, removed, err := s.removedTypeBySpelling(spaceId, input)
	if err != nil {
		return v2model.Issue{}, false, err
	}
	if !removed {
		return v2model.Issue{}, false, nil
	}
	spelling := entry.Slug
	if spelling == "" {
		spelling = entry.Key
	}
	if v.names && entry.Name != "" {
		spelling = entry.Name
	}
	if entry.Slug != "" && input != entry.Slug {
		// a live type OWNS the removed one's slug only when it is the one
		// visible holder and serves it unchanged (servedTypeKeyOf's guards)
		if live, err := s.liveTypes(spaceId); err == nil {
			keyTaken, holders := servedTypeKeySets(live)
			if owners := holders[entry.Slug]; len(owners) == 1 && servedTypeKeyOf(owners[0], entry.Slug, keyTaken, holders) == entry.Slug {
				return v2model.Issue{
					Path:    path,
					Message: fmt.Sprintf("type %q (formerly %q) was removed from this space, and %q now names a different type — the old type's objects keep it under its stored key; nothing new is created in it", input, entry.Slug, entry.Slug),
				}.Hintf("use a live type instead — list them with %s", v2model.RefListTypes(spaceId)), true, nil
			}
		}
	}
	return v2model.Issue{
		Path:    path,
		Message: fmt.Sprintf("type %q was removed from this space — its objects keep it, but nothing new is created in it and it is not filterable", spelling),
	}.Hintf("use a live type instead — list them with %s", v2model.RefListTypes(spaceId)), true, nil
}

// unverifiableTypeError is the answer when the removal lookup behind a type
// resolution failed: a server error, said as such, with no guess — the
// request was not wrong, the store could not be read.
func unverifiableTypeError(typeKey, spaceId string, err error) error {
	log.Warnf("api v2: verify type %q in space %s: %v", typeKey, spaceId, err)
	return v2model.NewError(http.StatusInternalServerError, v2model.CodeInternalError,
		fmt.Sprintf("could not verify type %q in space %q — retry", typeKey, spaceId),
		v2model.Issue{Message: "the space's index could not be read"})
}
