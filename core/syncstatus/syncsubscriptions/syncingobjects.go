package syncsubscriptions

import (
	"fmt"
	"sync"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/objectsubscription"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/slice"
)

type syncingObjects struct {
	objectSubscription         *objectsubscription.ObjectSubscription[struct{}]
	limitedFilesSubscription   *objectsubscription.ObjectSubscription[struct{}]
	uploadingFilesSubscription *objectsubscription.ObjectSubscription[struct{}]
	// withheldSubscription is started on its own and may be nil; withheldMu
	// guards it and closed
	withheldSubscription *objectsubscription.ObjectSubscription[struct{}]
	withheldMu           sync.Mutex
	closed               bool
	subscriptionService  subscription.Service
	spaceId              string
	myParticipantId      string
}

func newSyncingObjects(spaceId string, subService subscription.Service, myParticipantId string) *syncingObjects {
	return &syncingObjects{
		subscriptionService: subService,
		spaceId:             spaceId,
		myParticipantId:     myParticipantId,
	}
}

// SyncingObjectsFilters selects the objects not in sync with the backup
// node: syncing, queued or failed, except the ones too big to ever sync and
// the ones whose changes the node does not take without a write grant.
func SyncingObjectsFilters() []database.FilterRequest {
	return []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeySyncStatus,
			Condition:   model.BlockContentDataviewFilter_In,
			Value: domain.Int64List([]int64{
				int64(domain.ObjectSyncStatusSyncing),
				int64(domain.ObjectSyncStatusQueued),
				int64(domain.ObjectSyncStatusError),
			}),
		},
		{
			RelationKey: bundle.RelationKeySyncError,
			Condition:   model.BlockContentDataviewFilter_NotIn,
			Value: domain.Int64List([]int64{
				int64(domain.SyncErrorOversized),
				int64(domain.SyncErrorGrantRequired),
			}),
		},
	}
}

// WithheldObjectsFilters selects the objects with a change the node does not
// take without a write grant. An archived one is among them: the first round
// after the grant confirms it like any other.
func WithheldObjectsFilters() []database.FilterRequest {
	return []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeySyncStatus,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(domain.ObjectSyncStatusError),
		},
		{
			RelationKey: bundle.RelationKeySyncError,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(domain.SyncErrorGrantRequired),
		},
		{
			// named so that the query does not add its own "not archived"
			RelationKey: bundle.RelationKeyIsArchived,
			Condition:   model.BlockContentDataviewFilter_None,
		},
	}
}

// LimitedFilesFilters selects the files the uploader refused for the
// storage limit.
func LimitedFilesFilters() []database.FilterRequest {
	return []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyFileBackupStatus,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(filesyncstatus.Limited),
		},
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.Int64List(domain.FileLayouts),
		},
	}
}

// UploadingFilesFilters selects the files participantId added that still
// upload.
func UploadingFilesFilters(participantId string) []database.FilterRequest {
	return []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyCreator,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.String(participantId),
		},
		{
			RelationKey: bundle.RelationKeyFileBackupStatus,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.Int64List([]filesyncstatus.Status{filesyncstatus.Syncing, filesyncstatus.Queued}),
		},
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.Int64List(domain.FileLayouts),
		},
	}
}

// SyncingObjectsCount is the app's count of objects not in sync: the ones
// ids lists, and the ones the node holds that this device has not
// downloaded yet (missing) and ids does not list.
func SyncingObjectsCount(ids, missing []string) int {
	_, added := slice.DifferenceRemovedAdded(ids, missing)
	return len(ids) + len(added)
}

func (s *syncingObjects) Run() (err error) {
	// a subscription that ran is closed and unregistered again when a later one
	// fails: closing stops only its reader, and the registration must not outlive
	// a SyncSubscription that was never returned
	var (
		started    []*objectsubscription.ObjectSubscription[struct{}]
		startedIds []string
	)
	defer func() {
		if err == nil {
			return
		}
		for _, sub := range started {
			sub.Close()
		}
		if unsubErr := s.subscriptionService.Unsubscribe(startedIds...); unsubErr != nil {
			log.Warnf("unsubscribe the sync subscriptions of space %s: %s", s.spaceId, unsubErr)
		}
	}()
	run := func(subId string, filters []database.FilterRequest) (*objectsubscription.ObjectSubscription[struct{}], error) {
		sub := s.newIdSubscription(subId, filters)
		if runErr := sub.Run(); runErr != nil {
			return nil, runErr
		}
		started = append(started, sub)
		startedIds = append(startedIds, s.subscriptionId(subId))
		return sub, nil
	}
	if s.objectSubscription, err = run("spacestatus.objects", SyncingObjectsFilters()); err != nil {
		return fmt.Errorf("error running syncing objects: %w", err)
	}
	if s.limitedFilesSubscription, err = run("spacestatus.notSyncedFiles", LimitedFilesFilters()); err != nil {
		return fmt.Errorf("run not synced files sub: %w", err)
	}
	if s.uploadingFilesSubscription, err = run("spacestatus.uploadingFiles", UploadingFilesFilters(s.myParticipantId)); err != nil {
		return fmt.Errorf("run uploading files sub: %w", err)
	}
	// The withheld objects are tracked next to the three above and never instead
	// of them: if this subscription cannot start, the space still counts what is
	// syncing, and the next reader of the withheld ids tries again.
	s.startWithheld()
	return nil
}

func (s *syncingObjects) newIdSubscription(subId string, filters []database.FilterRequest) *objectsubscription.ObjectSubscription[struct{}] {
	return objectsubscription.NewIdSubscription(s.subscriptionService, subscription.SubscribeRequest{
		SpaceId:           s.spaceId,
		SubId:             s.subscriptionId(subId),
		Internal:          true,
		NoDepSubscription: true,
		Keys:              []string{bundle.RelationKeyId.String()},
		Filters:           filters,
	})
}

func (s *syncingObjects) subscriptionId(subId string) string {
	return fmt.Sprintf("%s.%s", subId, s.spaceId)
}

// startWithheld starts the subscription of the withheld objects unless it runs
// or the owner is closed, and returns it; nil if it could not start.
func (s *syncingObjects) startWithheld() *objectsubscription.ObjectSubscription[struct{}] {
	s.withheldMu.Lock()
	defer s.withheldMu.Unlock()
	if s.withheldSubscription != nil || s.closed {
		return s.withheldSubscription
	}
	sub := s.newIdSubscription("spacestatus.withheld", WithheldObjectsFilters())
	if err := sub.Run(); err != nil {
		// a subscription whose Run failed holds nothing; Close settles its state
		sub.Close()
		log.Warnf("run withheld objects sub of space %s: %s", s.spaceId, err)
		return nil
	}
	s.withheldSubscription = sub
	return sub
}

func (s *syncingObjects) Close() {
	s.objectSubscription.Close()
	s.limitedFilesSubscription.Close()
	s.uploadingFilesSubscription.Close()
	s.withheldMu.Lock()
	defer s.withheldMu.Unlock()
	s.closed = true
	if s.withheldSubscription != nil {
		s.withheldSubscription.Close()
		s.withheldSubscription = nil
	}
}

// WithheldIds returns the objects with a change the node does not take
// without a write grant; none while their subscription cannot start.
func (s *syncingObjects) WithheldIds() []string {
	sub := s.startWithheld()
	if sub == nil {
		return nil
	}
	ids := make([]string, 0, sub.Len())
	sub.Iterate(func(id string, _ struct{}) bool {
		ids = append(ids, id)
		return true
	})
	return ids
}

func (s *syncingObjects) GetObjectSubscription() *objectsubscription.ObjectSubscription[struct{}] {
	return s.objectSubscription
}

func (s *syncingObjects) LimitedFilesCount() int {
	return s.limitedFilesSubscription.Len()
}

func (s *syncingObjects) UploadingFilesCount() int {
	return s.uploadingFilesSubscription.Len()
}

func (s *syncingObjects) SyncingObjectsCount(missing []string) int {
	ids := make([]string, 0, s.objectSubscription.Len())
	s.objectSubscription.Iterate(func(id string, _ struct{}) bool {
		ids = append(ids, id)
		return true
	})
	return SyncingObjectsCount(ids, missing)
}
