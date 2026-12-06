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
	return s.checkBundledPropertyKeysFree(space.Id(), keys)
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
		return err
	}
	if len(held) > 0 {
		return held[0]
	}
	return nil
}

// heldBundledProperties returns a refusal for each of keys that is a built-in
// property not live in the space while a live property of the space's own
// holds its key or api key.
//
// Only a built-in that gives its key up while uninstalled can be held
// (bundle.RelationKeepsApiSlug is false for it); the others are skipped
// without reading the index.
func (s *service) heldBundledProperties(spaceId string, keys []domain.RelationKey) ([]*domain.BundledPropertyKeyHeldError, error) {
	var candidates []domain.RelationKey
	for _, key := range keys {
		if bundle.HasRelation(key) && !bundle.RelationKeepsApiSlug(key) {
			candidates = append(candidates, key)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	records, err := s.liveApiKeyRecords(spaceId, apiKeyKindRelation)
	if err != nil {
		return nil, fmt.Errorf("read property keys: %w", err)
	}
	live := make(map[string]struct{}, len(records))
	holders := make(map[string]*domain.Details)
	for _, record := range records {
		stored := record.Details.GetString(bundle.RelationKeyRelationKey)
		if stored == "" {
			continue
		}
		live[stored] = struct{}{}
		if bundle.HasRelation(domain.RelationKey(stored)) {
			// a built-in holds only its own key
			continue
		}
		for _, name := range []string{stored, record.Details.GetString(bundle.RelationKeyApiObjectKey)} {
			if _, ok := holders[name]; name != "" && !ok {
				holders[name] = record.Details
			}
		}
	}
	var held []*domain.BundledPropertyKeyHeldError
	for _, key := range candidates {
		if _, ok := live[key.String()]; ok {
			continue
		}
		for _, name := range []string{key.String(), bundle.ApiSlug(key.String())} {
			if holder, ok := holders[name]; ok {
				held = append(held, &domain.BundledPropertyKeyHeldError{
					Key:        key,
					HolderId:   holder.GetString(bundle.RelationKeyId),
					HolderKey:  holder.GetString(bundle.RelationKeyRelationKey),
					HolderName: holder.GetString(bundle.RelationKeyName),
				})
				break
			}
		}
	}
	return held, nil
}

// dropHeldRecommendedRelations removes from a new type's default property
// lists the built-in properties the guard would refuse to install, so that a
// default nobody asked for neither fails the type's creation nor installs a
// built-in over the space's own property. It returns the keys left to install.
func (s *service) dropHeldRecommendedRelations(ctx context.Context, space clientspace.Space, object *domain.Details, keys []domain.RelationKey) ([]domain.RelationKey, error) {
	if skipBundledInstallGuard(ctx) {
		return keys, nil
	}
	held, err := s.heldBundledProperties(space.Id(), keys)
	if err != nil {
		return nil, err
	}
	if len(held) == 0 {
		return keys, nil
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
		log.With("spaceID", space.Id()).Warnf("new type: default property %s left out: %v", h.Key, h)
	}
	for _, list := range []domain.RelationKey{
		bundle.RelationKeyRecommendedRelations,
		bundle.RelationKeyRecommendedFeaturedRelations,
		bundle.RelationKeyRecommendedFileRelations,
		bundle.RelationKeyRecommendedHiddenRelations,
	} {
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
