package bundle

//go:generate go run ./generator

import (
	"fmt"
	"strings"

	"golang.org/x/exp/slices"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

var (
	internalRelationsMap  = makeInternalRelationsMap()
	systemRelationsMap    = makeSystemRelationsMap()
	internalTypesTypesMap = makeInternalTypesTypesMap()
)

func makeInternalRelationsMap() map[domain.RelationKey]struct{} {
	res := make(map[domain.RelationKey]struct{}, len(RequiredInternalRelations))
	for _, k := range RequiredInternalRelations {
		res[k] = struct{}{}
	}
	return res
}

func makeSystemRelationsMap() map[domain.RelationKey]struct{} {
	res := make(map[domain.RelationKey]struct{}, len(SystemRelations))
	for _, k := range SystemRelations {
		res[k] = struct{}{}
	}
	return res
}

func makeInternalTypesTypesMap() map[domain.TypeKey]struct{} {
	res := make(map[domain.TypeKey]struct{}, len(SystemTypes))
	for _, k := range InternalTypes {
		res[k] = struct{}{}
	}
	return res
}

func IsInternalRelation(relationKey domain.RelationKey) bool {
	_, ok := internalRelationsMap[relationKey]
	return ok
}

func IsSystemRelation(relationKey domain.RelationKey) bool {
	_, ok := systemRelationsMap[relationKey]
	return ok
}

// RelationKeepsApiSlug reports whether a bundled relation holds its key and
// derived api slug in a space that has not installed it: the system's own
// relations, read-only record keeping and hidden machinery. Any other bundled
// relation yields both to a relation of the space's own until it is installed.
func RelationKeepsApiSlug(key domain.RelationKey) bool {
	rel, ok := relations[key]
	if !ok || noApiSlug(key) {
		return false
	}
	return IsSystemRelation(key) || rel.ReadOnly || rel.Hidden
}

// IsDerivedAttribution reports whether a relation says how an object's latest
// change was AUTHORED and is derived from that change alone (the local-API
// app today; the authoring device belongs here too). Nothing a caller
// supplies may set or clear such a detail — not a details write, not a block
// bound to the key, not a document — or the object would show an authorship
// its signed history contradicts. Every write guard asks this one predicate.
func IsDerivedAttribution(key domain.RelationKey) bool {
	return key == RelationKeyLastModifiedVia
}

func IsInternalType(typeKey domain.TypeKey) bool {
	_, ok := internalTypesTypesMap[typeKey]
	return ok
}

// IsSystemType reports whether a type is one of the system's own
// (SystemTypes): the internal types and the ones every space is provisioned
// with and cannot remove.
func IsSystemType(typeKey domain.TypeKey) bool {
	for _, key := range SystemTypes {
		if key == typeKey {
			return true
		}
	}
	return false
}

var typeKeyByName = make(map[string]domain.TypeKey)

// filled in init
var LocalRelationsKeys []domain.RelationKey   // stored only in localstore
var DerivedRelationsKeys []domain.RelationKey // derived
var LocalAndDerivedRelationKeys []domain.RelationKey

var ErrNotFound = fmt.Errorf("not found")

func init() {
	// extras must join the bundle before the key lists below are derived from it. This is the only
	// init in the package, so ordering against the generated relations map is guaranteed: package
	// level vars are initialized before any init runs.
	if paths := extraRelationsPaths(); len(paths) > 0 {
		if err := loadExtraRelations(paths, relations); err != nil {
			panic(fmt.Errorf("%s: %w", envExtraRelations, err))
		}
	}
	for _, r := range relations {
		if r.DataSource == model.Relation_account || r.DataSource == model.Relation_local {
			LocalRelationsKeys = append(LocalRelationsKeys, domain.RelationKey(r.Key))
		} else if r.DataSource == model.Relation_derived {
			DerivedRelationsKeys = append(DerivedRelationsKeys, domain.RelationKey(r.Key))
		}
	}
	LocalAndDerivedRelationKeys = slices.Clone(DerivedRelationsKeys)
	LocalAndDerivedRelationKeys = append(LocalAndDerivedRelationKeys, LocalRelationsKeys...)
	for key, t := range types {
		typeKeyByName[strings.ToLower(t.Name)] = key
	}
}

func HasObjectTypeID(id string) bool {
	if !strings.HasPrefix(id, TypePrefix) {
		return false
	}
	tk := domain.TypeKey(strings.TrimPrefix(id, TypePrefix))
	_, exists := types[tk]
	return exists
}

// GetTypeByUrl is deprecated, use GetType instead
func GetTypeByUrl(u string) (*model.ObjectType, error) {
	if !strings.HasPrefix(u, TypePrefix) {
		return nil, fmt.Errorf("invalid url with no bundled type prefix")
	}
	tk := domain.TypeKey(strings.TrimPrefix(u, TypePrefix))
	if v, exists := types[tk]; exists {
		t := pbtypes.CopyObjectType(v)
		t.Key = tk.String()
		return t, nil
	}

	return nil, ErrNotFound
}

func GetTypeKeyByName(name string) (domain.TypeKey, error) {
	if tk, exists := typeKeyByName[strings.ToLower(name)]; exists {
		return tk, nil
	}
	return "", fmt.Errorf("type with name %s not found", name)
}

func GetType(tk domain.TypeKey) (*model.ObjectType, error) {
	if v, exists := types[tk]; exists {
		t := pbtypes.CopyObjectType(v)
		t.Key = tk.String()
		return t, nil
	}

	return nil, ErrNotFound
}

// MustGetType returns built-in object type by predefined TypeKey constant
// PANICS IN CASE RELATION KEY IS NOT EXISTS – DO NOT USE WITH ARBITRARY STRING
func MustGetType(tk domain.TypeKey) *model.ObjectType {
	if v, exists := types[tk]; exists {
		t := pbtypes.CopyObjectType(v)
		t.Key = tk.String()
		return t
	}

	// we can safely panic in case TypeKey is a generated constant
	panic(ErrNotFound)
}

// MustGetRelation returns built-in relation by predefined RelationKey constant
// PANICS IN CASE RELATION KEY IS NOT EXISTS – DO NOT USE WITH ARBITRARY STRING
func MustGetRelation(rk domain.RelationKey) *model.Relation {
	if v, exists := relations[rk]; exists {
		d := pbtypes.CopyRelation(v)
		d.Id = addr.BundledRelationURLPrefix + d.Key
		return d
	}

	// we can safely panic in case RelationKey is a generated constant
	panic(ErrNotFound)
}

// MustGetRelation returns built-in relation by predefined RelationKey constant
// PANICS IN CASE RELATION KEY IS NOT EXISTS – DO NOT USE WITH ARBITRARY STRING
func MustGetRelationLink(rk domain.RelationKey) *model.RelationLink {
	if v, exists := relations[rk]; exists {
		return &model.RelationLink{Key: v.Key, Format: v.Format}
	}

	// we can safely panic in case RelationKey is a generated constant
	panic(ErrNotFound)
}

func GetRelation(rk domain.RelationKey) (*model.Relation, error) {
	if v, exists := relations[rk]; exists {
		v := pbtypes.CopyRelation(v)
		v.Id = addr.BundledRelationURLPrefix + v.Key
		return v, nil
	}

	return nil, ErrNotFound
}

func GetRelationFormat(rk domain.RelationKey) (model.RelationFormat, error) {
	if v, exists := relations[rk]; exists {
		return v.Format, nil
	}

	return model.RelationFormat(-1), ErrNotFound
}

// PickRelation returns relation without copy by key, or nil if not found
// you must NEVER modify it without copying
func PickRelation(rk domain.RelationKey) (*model.Relation, error) {
	if v, exists := relations[rk]; exists {
		return v, nil
	}

	return nil, ErrNotFound
}

func GetLayout(lk model.ObjectTypeLayout) (*model.Layout, error) {
	if v, exists := Layouts[lk]; exists {
		return pbtypes.CopyLayout(&v), nil
	}

	return nil, ErrNotFound
}

func ListRelationsUrls() []string {
	var keys []string
	for k, _ := range relations {
		keys = append(keys, addr.BundledRelationURLPrefix+k.String())
	}

	return keys
}

func HasRelation(key domain.RelationKey) bool {
	_, exists := relations[key]

	return exists
}

func HasObjectTypeByKey(key domain.TypeKey) bool {
	_, exists := types[key]

	return exists
}

func ListTypesKeys() []domain.TypeKey {
	var keys []domain.TypeKey
	for k, _ := range types {
		keys = append(keys, k)
	}

	return keys
}

func TypeKeyFromUrl(url string) (domain.TypeKey, error) {
	if strings.HasPrefix(url, addr.BundledObjectTypeURLPrefix) {
		return domain.TypeKey(strings.TrimPrefix(url, addr.BundledObjectTypeURLPrefix)), nil
	}

	if strings.HasPrefix(url, addr.ObjectTypeKeyToIdPrefix) {
		return domain.TypeKey(strings.TrimPrefix(url, addr.ObjectTypeKeyToIdPrefix)), nil
	}

	return "", fmt.Errorf("invalid type url: no prefix found")
}

func RelationKeyFromID(id string) (domain.RelationKey, error) {
	if strings.HasPrefix(id, addr.BundledRelationURLPrefix) {
		return domain.RelationKey(strings.TrimPrefix(id, addr.BundledRelationURLPrefix)), nil
	}

	if strings.HasPrefix(id, addr.RelationKeyToIdPrefix) {
		return domain.RelationKey(strings.TrimPrefix(id, addr.RelationKeyToIdPrefix)), nil
	}

	return "", fmt.Errorf("invalid type url: no prefix found")
}

// ListRelationsKeys returns every bundled relation key, in map order — the
// relation half of ListTypesKeys, for callers that build their own tables
// over the whole bundled population (sort before deriving anything
// order-sensitive).
func ListRelationsKeys() []domain.RelationKey {
	keys := make([]domain.RelationKey, 0, len(relations))
	for k := range relations {
		keys = append(keys, k)
	}
	return keys
}
