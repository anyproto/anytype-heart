package objectcreator

// install_guard.go — a built-in property is not installed over a property of
// the space's own that already answers to its key.
//
// A built-in property the space has not installed leaves its key and api key
// to a property of the space's own (apikey.go). Installing the built-in
// afterwards would put two live properties on one key, and everything that
// saved the key would start addressing a different property. So the two
// places that install a built-in property — InstallBundledObjects and the
// bundled branch of createRelation — check first and refuse, naming the
// holder. The check covers a whole batch, including the properties the
// requested types bring with them, before the first write.
//
// The check reads the index once and takes no locks: a property created
// concurrently with the install, or a built-in synced in from another device,
// is not caught.

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/space/clientspace"
)

type bundledInstallCheckedKey struct{}

// withBundledInstallChecked marks the installs made further down this context
// as already covered by a batch check.
func withBundledInstallChecked(ctx context.Context) context.Context {
	return context.WithValue(ctx, bundledInstallCheckedKey{}, true)
}

func skipBundledInstallGuard(ctx context.Context) bool {
	if checked, _ := ctx.Value(bundledInstallCheckedKey{}).(bool); checked {
		return true
	}
	return domain.BundledInstallPolicyFromContext(ctx) == domain.KeepBundledIdentity
}

// guardBundledInstall refuses the batch when it would install a built-in
// property whose key a live property of the space's own holds. It considers
// the properties named in sourceObjectIds and the ones each requested type
// that is not live yet would install as its dependencies.
func (s *service) guardBundledInstall(ctx context.Context, marketplaceSpace, space clientspace.Space, sourceObjectIds []string) error {
	if skipBundledInstallGuard(ctx) {
		return nil
	}
	var (
		keys    []domain.RelationKey
		typeIds []string
	)
	for _, id := range sourceObjectIds {
		switch {
		case strings.HasPrefix(id, addr.BundledRelationURLPrefix):
			keys = append(keys, domain.RelationKey(strings.TrimPrefix(id, addr.BundledRelationURLPrefix)))
		case strings.HasPrefix(id, addr.BundledObjectTypeURLPrefix):
			typeIds = append(typeIds, id)
		}
	}
	if len(typeIds) > 0 {
		installed, err := s.listInstalledObjects(space, typeIds)
		if err != nil {
			return fmt.Errorf("list installed types: %w", err)
		}
		for _, id := range typeIds {
			if _, ok := installed[id]; ok {
				continue
			}
			deps, err := bundledTypeDependencies(ctx, marketplaceSpace, space, id)
			if err != nil {
				return fmt.Errorf("list properties of type %s: %w", id, err)
			}
			keys = append(keys, deps...)
		}
	}
	if err := s.checkBundledPropertyKeysFree(space.Id(), keys); err != nil {
		return fmt.Errorf("check property keys: %w", err)
	}
	return nil
}

// bundledTypeDependencies lists the properties installing a built-in type
// installs with it (prepareDetailsForInstallingObject), writing nothing.
func bundledTypeDependencies(ctx context.Context, marketplaceSpace, space clientspace.Space, sourceObjectId string) ([]domain.RelationKey, error) {
	var details *domain.Details
	err := marketplaceSpace.Do(sourceObjectId, func(b smartblock.SmartBlock) error {
		details = b.CombinedDetails().Copy()
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("get details from source space: %w", err)
	}
	uk, err := domain.UnmarshalUniqueKey(details.GetString(bundle.RelationKeyUniqueKey))
	if err != nil {
		return nil, fmt.Errorf("unmarshal unique key: %w", err)
	}
	keys, _, err := relationutils.FillRecommendedRelations(ctx, space, details, domain.TypeKey(uk.InternalKey()))
	if err != nil {
		return nil, fmt.Errorf("fill recommended relations: %w", err)
	}
	return keys, nil
}

// checkBundledPropertyKeysFree returns the first refusal of
// heldBundledProperties for keys, or nil.
func (s *service) checkBundledPropertyKeysFree(spaceId string, keys []domain.RelationKey) error {
	held, err := s.heldBundledProperties(spaceId, keys)
	if err != nil {
		return fmt.Errorf("find held properties: %w", err)
	}
	if len(held) > 0 {
		return held[0]
	}
	return nil
}

// propertyHolders is the space's live properties by every key they answer
// to: the stored key and the stored api key of each row, a built-in's
// included, since a built-in can be created under an api key of the
// caller's.
type propertyHolders struct {
	live    map[string]struct{}          // keys of the built-ins that are live as themselves
	answers map[string][]*domain.Details // key or api key -> rows answering to it
}

// isBuiltInRow reports whether a live property row is the built-in its
// stored key names, by identity: a built-in is derived from its key, so its
// unique key is rel-<key>. Another object can carry a built-in's stored key
// (one made from a document that stated it), and that one is a holder of the
// key, not the built-in. A row that has no unique key at all is the built-in
// when it was installed from the built-in's library object.
func isBuiltInRow(row *domain.Details) bool {
	stored := row.GetString(bundle.RelationKeyRelationKey)
	if stored == "" || !bundle.HasRelation(domain.RelationKey(stored)) {
		return false
	}
	if uniqueKey := row.GetString(bundle.RelationKeyUniqueKey); uniqueKey != "" {
		return uniqueKey == domain.RelationKey(stored).URL()
	}
	return row.GetString(bundle.RelationKeySourceObject) == domain.RelationKey(stored).BundledURL()
}

func (s *service) loadPropertyHolders(spaceId string) (*propertyHolders, error) {
	records, err := s.liveApiKeyRecords(spaceId, apiKeyKindRelation)
	if err != nil {
		return nil, fmt.Errorf("read property keys: %w", err)
	}
	h := &propertyHolders{
		live:    make(map[string]struct{}, len(records)),
		answers: make(map[string][]*domain.Details, len(records)),
	}
	for _, record := range records {
		stored := record.Details.GetString(bundle.RelationKeyRelationKey)
		if stored == "" {
			continue
		}
		if isBuiltInRow(record.Details) {
			h.live[stored] = struct{}{}
		}
		h.answers[stored] = append(h.answers[stored], record.Details)
		if apiKey := record.Details.GetString(bundle.RelationKeyApiObjectKey); apiKey != "" && apiKey != stored {
			h.answers[apiKey] = append(h.answers[apiKey], record.Details)
		}
	}
	return h, nil
}

// holderOf returns a live property other than the built-in key itself that
// answers to one of names.
func (h *propertyHolders) holderOf(key domain.RelationKey, names ...string) *domain.Details {
	for _, name := range names {
		if name == "" {
			continue
		}
		for _, row := range h.answers[name] {
			if row.GetString(bundle.RelationKeyRelationKey) != key.String() || !isBuiltInRow(row) {
				return row
			}
		}
	}
	return nil
}

// bundledPropertySpellings are the keys a built-in property answers to once
// installed: its key, its derived api key, and the api key the mint stores
// with it (they differ for a key the api grammar does not admit as it is).
func bundledPropertySpellings(key domain.RelationKey) []string {
	return []string{key.String(), bundle.ApiSlug(key.String()), bundle.MintApiSlug(key.String())}
}

// heldBundledProperties returns a refusal for each of keys that is a built-in
// property not live in the space while another live property answers to one
// of its spellings. Every built-in is checked: a system or hidden one never
// gives its key up at mint time, but a row written before that check, or by a
// raw details write, can still answer to it.
func (s *service) heldBundledProperties(spaceId string, keys []domain.RelationKey) ([]*domain.BundledPropertyKeyHeldError, error) {
	var candidates []domain.RelationKey
	for _, key := range keys {
		if bundle.HasRelation(key) {
			candidates = append(candidates, key)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	holders, err := s.loadPropertyHolders(spaceId)
	if err != nil {
		return nil, fmt.Errorf("load property holders: %w", err)
	}
	var held []*domain.BundledPropertyKeyHeldError
	for _, key := range candidates {
		if _, ok := holders.live[key.String()]; ok {
			continue
		}
		if holder := holders.holderOf(key, bundledPropertySpellings(key)...); holder != nil {
			held = append(held, heldBy(key, holder))
		}
	}
	return held, nil
}

func heldBy(key domain.RelationKey, holder *domain.Details) *domain.BundledPropertyKeyHeldError {
	return &domain.BundledPropertyKeyHeldError{
		Key:        key,
		HolderId:   holder.GetString(bundle.RelationKeyId),
		HolderKey:  holder.GetString(bundle.RelationKeyRelationKey),
		HolderName: holder.GetString(bundle.RelationKeyName),
	}
}

// checkBundledPropertyApiKeyFree refuses to create the built-in property key
// under an api key another live property of the space already answers to. A
// built-in's api key is derived and skips the mint's uniqueness check
// (apikey.go), so a caller-supplied one would otherwise be written as it is.
func (s *service) checkBundledPropertyApiKeyFree(spaceId string, key domain.RelationKey, apiKey string) error {
	if apiKey == "" || slices.Contains(bundledPropertySpellings(key), apiKey) {
		return nil
	}
	holders, err := s.loadPropertyHolders(spaceId)
	if err != nil {
		return fmt.Errorf("load property holders: %w", err)
	}
	if holder := holders.holderOf(key, apiKey); holder != nil {
		return heldBy(key, holder)
	}
	// a live built-in answers to its derived api key whether or not its row
	// stores one
	if other, ok := bundle.RelationKeyByApiSlug(apiKey); ok && other != key {
		if rows := holders.answers[other.String()]; len(rows) > 0 {
			return heldBy(key, rows[0])
		}
	}
	return nil
}

// explicitRecommendedRelations are the built-in properties the caller of a
// type creation named itself by their built-in ids, read off the four lists
// as they were sent: relationutils.FillRecommendedRelations reads only the
// regular list, overwrites the others, and skips a list that starts with an
// id of the space, so afterwards an explicit entry is either gone or looks
// like a default.
func explicitRecommendedRelations(details *domain.Details) []domain.RelationKey {
	var keys []domain.RelationKey
	for key := range explicitRecommendedRelationSet(details) {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func explicitRecommendedRelationSet(details *domain.Details) map[domain.RelationKey]struct{} {
	explicit := map[domain.RelationKey]struct{}{}
	for _, list := range recommendedRelationLists {
		for _, id := range details.GetStringList(list) {
			if strings.HasPrefix(id, addr.BundledRelationURLPrefix) {
				explicit[domain.RelationKey(strings.TrimPrefix(id, addr.BundledRelationURLPrefix))] = struct{}{}
			}
		}
	}
	return explicit
}

var recommendedRelationLists = []domain.RelationKey{
	bundle.RelationKeyRecommendedRelations,
	bundle.RelationKeyRecommendedFeaturedRelations,
	bundle.RelationKeyRecommendedFileRelations,
	bundle.RelationKeyRecommendedHiddenRelations,
}

// dropHeldRecommendedRelations removes from a new type's property lists the
// built-in properties the guard would refuse to install. By the time it runs
// the ones the caller named have been checked (createObjectType), so what is
// held here is a default: a default nobody asked for neither fails the
// type's creation nor installs a built-in over another property. It returns
// the keys left to install.
func (s *service) dropHeldRecommendedRelations(
	ctx context.Context, space clientspace.Space, object *domain.Details, keys []domain.RelationKey,
) ([]domain.RelationKey, error) {
	if skipBundledInstallGuard(ctx) {
		return keys, nil
	}
	held, err := s.heldBundledProperties(space.Id(), keys)
	if err != nil {
		return nil, fmt.Errorf("find held properties: %w", err)
	}
	heldKeys := make(map[domain.RelationKey]struct{}, len(held))
	heldIds := make(map[string]struct{}, len(held))
	for _, h := range held {
		id, err := space.GetRelationIdByKey(ctx, h.Key)
		if err != nil {
			return nil, fmt.Errorf("get relation id by key %s: %w", h.Key, err)
		}
		heldKeys[h.Key] = struct{}{}
		heldIds[id] = struct{}{}
		log.With("spaceID", space.Id(), "key", h.Key.String(), "holderId", h.HolderId).
			Warnf("new type: default property left out, its key is held by a property of the space")
	}
	if len(heldKeys) == 0 {
		return keys, nil
	}
	for _, list := range recommendedRelationLists {
		if !object.Has(list) {
			continue
		}
		object.SetStringList(list, slices.DeleteFunc(object.GetStringList(list), func(id string) bool {
			_, drop := heldIds[id]
			return drop
		}))
	}
	return slices.DeleteFunc(slices.Clone(keys), func(key domain.RelationKey) bool {
		_, drop := heldKeys[key]
		return drop
	}), nil
}
