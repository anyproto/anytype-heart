package domain

import (
	"context"
	"fmt"
)

type BundledObjectId struct {
	SourceId        string
	DerivedObjectId string
}

type BundledObjectIds []BundledObjectId

func (b BundledObjectIds) Len() int {
	return len(b)
}

func (b BundledObjectIds) SourceIds() []string {
	ids := make([]string, 0, len(b))
	for _, bo := range b {
		ids = append(ids, bo.SourceId)
	}
	return ids
}

func (b BundledObjectIds) DerivedObjectIds() []string {
	ids := make([]string, 0, len(b))
	for _, bo := range b {
		ids = append(ids, bo.DerivedObjectId)
	}
	return ids
}

func (b BundledObjectIds) Filter(f func(bo BundledObjectId) bool) BundledObjectIds {
	res := make([]BundledObjectId, 0, len(b))
	for _, bo := range b {
		if f(bo) {
			res = append(res, bo)
		}
	}
	return res
}

// BundledInstallPolicy says how an install of built-in types and properties
// treats a built-in property whose key a property of the space's own already
// holds. The zero value guards: such an install is refused before anything is
// written. Callers that must reproduce an exact identity state the other
// policy explicitly through the context.
type BundledInstallPolicy int

const (
	// GuardBundledInstall refuses to install a built-in property while a live
	// property of the space's own holds its key or api key.
	GuardBundledInstall BundledInstallPolicy = iota
	// KeepBundledIdentity installs the exact built-in identity regardless of
	// other holders: space provisioning, and native import and restore.
	KeepBundledIdentity
)

type bundledInstallPolicyKey struct{}

func WithBundledInstallPolicy(ctx context.Context, policy BundledInstallPolicy) context.Context {
	return context.WithValue(ctx, bundledInstallPolicyKey{}, policy)
}

func BundledInstallPolicyFromContext(ctx context.Context) BundledInstallPolicy {
	policy, _ := ctx.Value(bundledInstallPolicyKey{}).(BundledInstallPolicy)
	return policy
}

// BundledPropertyKeyHeldError is the refusal of GuardBundledInstall: the
// built-in property Key was not installed because a live property of the
// space's own answers to its key, or to the api key it was to be created
// under. Nothing was written.
type BundledPropertyKeyHeldError struct {
	Key        RelationKey // the built-in property that was not installed
	HolderId   string
	HolderKey  string // the holder's stored key
	HolderName string
}

func (e *BundledPropertyKeyHeldError) Error() string {
	return fmt.Sprintf("built-in property %q is not installed: property %q (key %q, id %s) of this space already answers to its key",
		e.Key, e.HolderName, e.HolderKey, e.HolderId)
}
