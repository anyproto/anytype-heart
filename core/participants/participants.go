// Package participants owns writes of participant object records.
//
// Participants are store-only objects: the per-space object index is their only
// persistence, no smartblock is involved. Subscription events fire from the store
// merge itself, and fulltext indexing is enqueued when name or description change
// (the only participant keys producing fulltext docs).
package participants

import (
	"context"
	"fmt"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// AclHeadMarkerId keys the per-space "last processed ACL head" marker in the
// object index heads-hash collection. While the marker equals the current ACL head,
// participant records in the store are up to date and per-member ACL reprocessing
// is skipped on space load. It must be cleared whenever participant records are
// wiped (see indexer.RemoveAclIndexes).
const AclHeadMarkerId = "_participants_acl_head"

// ModifyDetails merges newDetails into the participant record in the per-space
// object index. A missing record is created from baseDetails; when baseDetails is
// nil the call is update-only and a missing record is left absent. An existing
// record gets the baseDetails keys it lacks and keeps its own values for the rest,
// so a key added to baseDetails reaches the records written before.
//
// The space-id binding and the fulltext enqueue are committed BEFORE the merge:
// if they fail, the record stays unchanged and the caller's replay (ACL-head
// marker / identity profile cache not advanced) re-runs the whole write. The
// reverse order would lose them forever, because a replayed merge is a no-op and
// would never reach the side effects again. A spurious enqueue from a lost race
// is harmless: the fulltext consumer diffs against the index.
func ModifyDetails(ctx context.Context, store objectstore.ObjectStore, spaceId, id string, baseDetails, newDetails *domain.Details) error {
	spaceIndex := store.SpaceIndex(spaceId)
	current, err := spaceIndex.GetDetails(id)
	if err != nil {
		return fmt.Errorf("get current participant details: %w", err)
	}
	missing := current.Len() <= 1
	merged, ok := mergeDetails(current, baseDetails, newDetails)
	if !ok || merged.Equal(current) {
		return nil
	}
	if missing {
		err = store.BindSpaceId(ctx, spaceId, id)
		if err != nil {
			return fmt.Errorf("bind space id: %w", err)
		}
	}
	ftChanged := missing ||
		merged.GetString(bundle.RelationKeyName) != current.GetString(bundle.RelationKeyName) ||
		merged.GetString(bundle.RelationKeyDescription) != current.GetString(bundle.RelationKeyDescription)
	if ftChanged {
		// name and description are the only participant keys producing fulltext docs
		_, _, err = store.AddToIndexQueue(ctx, domain.FullID{SpaceID: spaceId, ObjectID: id})
		if err != nil {
			return fmt.Errorf("enqueue fulltext indexing: %w", err)
		}
	}
	// the merge is recomputed inside the store write to stay atomic against
	// concurrent participant writers (ACL vs identity paths)
	err = spaceIndex.ModifyObjectDetails(id, func(current *domain.Details) (*domain.Details, bool, error) {
		merged, ok := mergeDetails(current, baseDetails, newDetails)
		if !ok || merged.Equal(current) {
			return nil, false, nil
		}
		return merged, true, nil
	}, baseDetails != nil)
	if err != nil {
		return fmt.Errorf("modify participant details: %w", err)
	}
	return nil
}

// BuildIdentityDetails returns the participant details derived from an identity profile.
func BuildIdentityDetails(profile *model.IdentityProfile) *domain.Details {
	details := domain.NewDetails()
	details.SetString(bundle.RelationKeyName, profile.Name)
	details.SetString(bundle.RelationKeyDescription, profile.Description)
	details.SetString(bundle.RelationKeyIconImage, profile.IconCid)
	details.SetString(bundle.RelationKeyGlobalName, profile.GlobalName)
	return details
}

// mergeDetails returns the participant record with newDetails applied, or false when there is
// nothing to write: the record is missing and the call is update-only (no baseDetails). A missing
// record arrives as an id-only document. baseDetails fill the keys the record lacks; the record
// keeps its own values for the rest. A record whose role is not Writer or Admin loses the grant
// flag (SetWriteGrantRequired)
func mergeDetails(current, baseDetails, newDetails *domain.Details) (*domain.Details, bool) {
	var merged *domain.Details
	if baseDetails == nil {
		if current.Len() <= 1 {
			return nil, false
		}
		merged = current.Merge(newDetails)
	} else {
		merged = baseDetails.Merge(current).Merge(newDetails)
	}
	if merged.Has(bundle.RelationKeyParticipantWriteGrantRequired) && !mayBeFlagged(merged) {
		// the grant flag goes with the role, in the write that changes the role
		merged.Delete(bundle.RelationKeyParticipantWriteGrantRequired)
	}
	return merged, true
}

// mayBeFlagged reports whether a participant record with these details may carry the grant
// flag: only a member who may write and does not own the space is ever flagged.
func mayBeFlagged(details *domain.Details) bool {
	switch details.GetInt64(bundle.RelationKeyParticipantPermissions) {
	case int64(model.ParticipantPermissions_Writer), int64(model.ParticipantPermissions_Admin):
		return true
	default:
		return false
	}
}

// SetWriteGrantRequired puts the flag on the account's own participant record of a space
// while this device makes no changes in the space until the account has a write grant, and
// takes it off again. The flag is of this device: participant records are store-only, so
// it is written to the index of the space alone and nothing is synced. The writer of the
// grant flags of the space service is the only caller.
//
// The role is read with the record, inside the write: the flag is set only on a record
// whose role is Writer or Admin, so a verdict taken before a demotion sets nothing on the
// demoted record (ModifyDetails takes the flag off with the role).
//
// The key is removed, not set to false: a record that is not flagged is the record it
// always was, and one that never was flagged is not written at all. A record that is not
// there is not made (the ACL of the space was not processed on this device yet). A record
// that cannot be read is an error, never "not flagged": after a nil error and required
// false, the record has no flag.
//
// The caller gives the index of the space. It must not get it from the accessor that makes
// an index (ObjectStore.SpaceIndex): the space may have been offloaded since the caller
// saw it loaded, and its deleted index would come back (ObjectStore.OpenedSpaceIndex).
func SetWriteGrantRequired(spaceIndex spaceindex.Store, id string, required bool) error {
	current, err := spaceIndex.GetDetails(id)
	if err != nil {
		return fmt.Errorf("get participant details: %w", err)
	}
	if _, changed := withWriteGrantRequired(current, required); !changed {
		// nothing to set or to take off: no write transaction is opened
		return nil
	}
	err = spaceIndex.ModifyObjectDetails(id, func(current *domain.Details) (*domain.Details, bool, error) {
		updated, changed := withWriteGrantRequired(current, required)
		return updated, changed, nil
	}, false)
	if err != nil {
		return fmt.Errorf("modify participant write grant flag: %w", err)
	}
	return nil
}

// withWriteGrantRequired returns the record with the flag as it is to be: set when it is
// required and the role of the record may be flagged, absent otherwise. changed is false
// when the record says that already; a record that is not there has no role.
func withWriteGrantRequired(current *domain.Details, required bool) (updated *domain.Details, changed bool) {
	want := required && mayBeFlagged(current)
	if want == current.GetBool(bundle.RelationKeyParticipantWriteGrantRequired) {
		return nil, false
	}
	updated = current.Copy()
	if want {
		updated.SetBool(bundle.RelationKeyParticipantWriteGrantRequired, true)
	} else {
		updated.Delete(bundle.RelationKeyParticipantWriteGrantRequired)
	}
	return updated, true
}
