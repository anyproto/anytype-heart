package helper

import (
	"time"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// syncStatusLayouts are the layouts whose sync status the details updater maintains.
// The indexer reads the same list: a status it gave another layout would never change.
var syncStatusLayouts = map[model.ObjectTypeLayout]struct{}{
	model.ObjectType_basic:          {},
	model.ObjectType_profile:        {},
	model.ObjectType_todo:           {},
	model.ObjectType_set:            {},
	model.ObjectType_objectType:     {},
	model.ObjectType_relation:       {},
	model.ObjectType_file:           {},
	model.ObjectType_image:          {},
	model.ObjectType_note:           {},
	model.ObjectType_bookmark:       {},
	model.ObjectType_relationOption: {},
	model.ObjectType_collection:     {},
	model.ObjectType_audio:          {},
	model.ObjectType_video:          {},
	model.ObjectType_pdf:            {},
	model.ObjectType_chatDeprecated: {},
	model.ObjectType_spaceView:      {},
	model.ObjectType_chatDerived:    {},
	model.ObjectType_discussion:     {},
}

// IsLayoutSuitableForSyncRelations reports whether the details updater maintains the
// sync status of an object with these details.
func IsLayoutSuitableForSyncRelations(details *domain.Details) bool {
	//nolint:gosec
	layout := model.ObjectTypeLayout(details.GetInt64(bundle.RelationKeyResolvedLayout))
	_, ok := syncStatusLayouts[layout]
	return ok
}

func InjectsSyncDetails(details *domain.Details, status domain.ObjectSyncStatus, syncError domain.SyncError) *domain.Details {
	if details == nil {
		details = domain.NewDetails()
	}
	if !details.Has(bundle.RelationKeySyncStatus) {
		details.SetInt64(bundle.RelationKeySyncStatus, int64(status))
	}
	if !details.Has(bundle.RelationKeySyncDate) {
		details.SetInt64(bundle.RelationKeySyncDate, time.Now().Unix())
	}
	if !details.Has(bundle.RelationKeySyncError) {
		details.SetInt64(bundle.RelationKeySyncError, int64(syncError))
	}
	return details
}

func SyncRelationsSmartblockTypes() []smartblock.SmartBlockType {
	return []smartblock.SmartBlockType{
		smartblock.SmartBlockTypeObjectType,
		smartblock.SmartBlockTypeRelation,
		smartblock.SmartBlockTypeRelationOption,
		smartblock.SmartBlockTypeFileObject,

		smartblock.SmartBlockTypePage,
		smartblock.SmartBlockTypeTemplate,
		smartblock.SmartBlockTypeProfilePage,
		smartblock.SmartBlockTypeChatDerivedObject,
		smartblock.SmartBlockTypeDiscussionObject,
		smartblock.SmartBlockTypeChatObjectDeprecated,
		smartblock.SmartBlockTypeSpaceView,
	}
}
