package detailsupdater

/*
AI generated

Name: Object Sync Status Details Writer
Scope: global

## Responsibility
- Writes sync status (SyncStatus, SyncError, SyncDate) to object details
- Batches status updates with 500ms intervals to avoid excessive writes
- Reconciles local sync state with subscription state (UpdateSpaceDetails)
- Combines file backup status with object sync status for file objects

## Background Tasks
- processEvents: processes batched sync status updates from queue

## Documentation
Update flow:
1. objectsyncstatus calls UpdateDetails with new status
2. Status queued in batcher (deduped by objectId, latest status wins)
3. processEvents drains queue every 500ms
4. For each object: tries direct store update, falls back to smartblock.Apply if object is in cache;
   a status of a space removed from the device (deleted, left) is dropped
5. After each update: triggers SpaceStatusUpdater.Refresh to recalculate space-level status

While the nodes refuse the sync writes of the account to a space (syncgrants.CanWrite is
false), the worker decides what it writes where it holds the object:
- Syncing is written as Error with SyncErrorGrantRequired, and stays until the grant;
- Synced is dropped, except the one a node's delivery of a tree gives an object without a status;
- a gated head sync round marks its withheld objects; nothing confirms an object.
The start of a space and every change of the grants run one job per space (spacejob.go).
What the grants add for a space that is not ready goes through that job, and an entry the
job made never waits for its space without a bound.
*/

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/treesyncer"
	"github.com/cheggaaa/mb/v3"

	"github.com/anyproto/anytype-heart/core/anytype/account"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncstatus/detailsupdater/helper"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/core/syncstatus/syncsubscriptions"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/util/slice"
)

var log = logging.Logger(CName)

const CName = "core.syncstatus.objectsyncstatus.updater"

// batchTime is the least time between two batches of the worker; a variable for the tests
var batchTime = 500 * time.Millisecond

type syncStatusDetails struct {
	objectId string
	status   domain.ObjectSyncStatus
	spaceId  string
	// hasStatus tells that status was queued by a caller; an entry without it carries
	// a mark only
	hasStatus bool
	// overAbsent marks the Synced of a tree a node has just delivered: while the space
	// is refused it is written only over an absent status
	overAbsent bool
	// mark is what the job of the space asks for the object
	mark statusMark
	// run is the run of the space in which the mark, or the bounded entry, was made:
	// either is void once the space has stopped
	run uint64
	// bounded tells that the job of the space made the entry (a mark alone, or the
	// confirmation of a withheld object). Its space was ready then, so the worker does
	// not wait for it: an entry whose space does not answer goes back to the job.
	bounded bool
}

// statusMark is a request of a space's job to give an object the status of a refused
// space. A mark is no status: it applies only if the space is still refused where the
// worker holds the object, and it never stands in for a status a caller queued.
type statusMark int

const (
	// markSwept: the sweep found the object syncing; it applies if it still is.
	// The zero value is no mark.
	markSwept statusMark = iota + 1
	// markChanged: this side has a change of the object the node lacks (an arrival from
	// a peer that is no node, an object a gated round listed withheld)
	markChanged
)

type Updater interface {
	app.ComponentRunnable
	UpdateSpaceDetails(existing, missing []string, spaceId string)
	// UpdateSpaceDetailsGated takes a head sync round with a node that refuses the
	// writes of the account: its withheld objects get the status, nothing is confirmed
	UpdateSpaceDetailsGated(spaceId string, round treesyncer.GatedRound)
	UpdateDetails(objectId string, status domain.ObjectSyncStatus, spaceId string)
	// ReceivedFromNode tells that a node has delivered the tree of the object
	ReceivedFromNode(objectId, spaceId string)
	// ChangedByPeer tells that a peer which is no node has brought a change of the
	// object while the space is refused
	ChangedByPeer(objectId, spaceId string)
	// SweepSpace asks for the sweep of a refused space, and hands over the objects to
	// which a change arrived from a peer that is no node
	SweepSpace(spaceId string, arrived []string)
	// SpaceStarted tells that the sync of the space has started
	SpaceStarted(spaceId string)
	// SpaceStopped tells that the space is closed: what is kept for it is dropped
	SpaceStopped(spaceId string)
}

type SpaceStatusUpdater interface {
	app.Component
	Refresh(spaceId string)
	UpdateMissingIds(spaceId string, ids []string)
}

type syncStatusUpdater struct {
	objectStore       objectstore.ObjectStore
	ctx               context.Context
	ctxCancel         context.CancelFunc
	batcher           *mb.MB[string]
	spaceService      space.Service
	spaceSyncStatus   SpaceStatusUpdater
	syncSubscriptions syncsubscriptions.SyncSubscriptions
	accountService    account.Service
	grants            syncgrants.Service
	myIdentity        string

	entries map[string]*syncStatusDetails
	// jobs holds the pending job of each space, ready the spaces a job has resolved
	jobs  map[string]*spaceJob
	ready map[string]struct{}
	// spaceRuns counts the stops of each space: a job that began before a stop is void.
	// retryTimers holds the one pending retry of each space's job.
	spaceRuns   map[string]uint64
	retryTimers map[string]retryTimer
	// afterFunc starts the timer of a retry; time.AfterFunc outside the tests
	afterFunc func(d time.Duration, f func()) retryTimer
	// querySyncing lists the objects of a space whose stored status is syncing
	querySyncing func(spaceId string) ([]string, error)
	lock         sync.Mutex

	// finish is made by Run and closed when processEvents is over
	finish chan struct{}
}

func New() Updater {
	u := &syncStatusUpdater{
		batcher:     mb.New[string](0),
		entries:     make(map[string]*syncStatusDetails, 0),
		jobs:        make(map[string]*spaceJob),
		ready:       make(map[string]struct{}),
		spaceRuns:   make(map[string]uint64),
		retryTimers: make(map[string]retryTimer),
		afterFunc:   func(d time.Duration, f func()) retryTimer { return time.AfterFunc(d, f) },
		grants:      syncgrants.Nop{},
	}
	u.querySyncing = u.syncingObjectIds
	return u
}

func (u *syncStatusUpdater) Run(ctx context.Context) (err error) {
	u.ctx, u.ctxCancel = context.WithCancel(context.Background())
	u.myIdentity = u.accountService.AccountID()
	u.finish = make(chan struct{})
	go u.processEvents()
	return nil
}

func (u *syncStatusUpdater) Close(ctx context.Context) (err error) {
	if u.ctxCancel != nil {
		u.ctxCancel()
	}
	// nil when Run did not run: the app closes a component whose Init ran when a later Init fails
	if u.finish != nil {
		<-u.finish
	}
	// after the worker: a job that failed while it ended may still have set one
	u.stopRetryTimers()
	return u.batcher.Close()
}

func (u *syncStatusUpdater) Init(a *app.App) (err error) {
	u.objectStore = app.MustComponent[objectstore.ObjectStore](a)
	u.spaceService = app.MustComponent[space.Service](a)
	u.spaceSyncStatus = app.MustComponent[SpaceStatusUpdater](a)
	u.syncSubscriptions = app.MustComponent[syncsubscriptions.SyncSubscriptions](a)
	u.accountService = app.MustComponent[account.Service](a)
	u.grants = syncgrants.FromApp(a)
	return nil
}

func (u *syncStatusUpdater) Name() (name string) {
	return CName
}

func (u *syncStatusUpdater) UpdateDetails(objectId string, status domain.ObjectSyncStatus, spaceId string) {
	err := u.addToQueue(&syncStatusDetails{
		objectId: objectId,
		status:   status,
		spaceId:  spaceId,
	})
	if err != nil {
		log.Errorf("failed to add sync details update to queue: %s", err)
	}
}

func (u *syncStatusUpdater) addToQueue(details *syncStatusDetails) error {
	details.hasStatus = true
	u.lock.Lock()
	queued, ok := u.entries[details.objectId]
	if ok {
		// the newest status wins, but a mark of the space's job stays with the object,
		// with its run: which of the two is written is decided where the worker holds it
		details.mark, details.run = queued.mark, queued.run
	}
	u.entries[details.objectId] = details
	if job := u.jobs[details.spaceId]; job != nil {
		// a status queued now is newer than what a round confirmed for the job
		delete(job.confirmed, details.objectId)
	}
	u.lock.Unlock()
	if !ok {
		return u.batcher.TryAdd(details.objectId)
	}
	return nil
}

func (u *syncStatusUpdater) processEvents() {
	defer close(u.finish)

	for {
		objectIds, err := u.batcher.Wait(u.ctx)
		if err != nil {
			return
		}
		now := time.Now()
		for _, key := range objectIds {
			u.process(key)
		}

		sleepDuration := batchTime - time.Since(now)
		if sleepDuration <= 0 {
			continue
		}
		time.Sleep(sleepDuration)
	}
}

// process handles one key of the queue: the job of a space or the status of an object.
func (u *syncStatusUpdater) process(key string) {
	if spaceId, isJob := strings.CutPrefix(key, spaceJobKeyPrefix); isJob {
		u.runSpaceJob(spaceId)
		return
	}
	u.updateSpecificObject(key)
}

// ReceivedFromNode queues Synced for a tree a node has just delivered.
func (u *syncStatusUpdater) ReceivedFromNode(objectId, spaceId string) {
	err := u.addToQueue(&syncStatusDetails{
		objectId:   objectId,
		status:     domain.ObjectSyncStatusSynced,
		spaceId:    spaceId,
		overAbsent: true,
	})
	if err != nil {
		log.Errorf("failed to add sync details update to queue: %s", err)
	}
}

func (u *syncStatusUpdater) updateSpecificObject(objectId string) {
	u.lock.Lock()
	objectStatus, ok := u.entries[objectId]
	delete(u.entries, objectId)
	requeue := false
	if ok {
		ok, requeue = u.admitLocked(objectStatus)
	}
	u.lock.Unlock()
	if requeue {
		u.queueSpaceJob(objectStatus.spaceId)
	}

	if ok {
		err := u.updateObjectDetails(objectStatus, objectId)
		if err != nil {
			log.Errorf("failed to update details %s", err)
		}
	}
}

// dropStaleLocked takes from the entry what a run of its space that has ended left on
// it: the mark, and the whole of a bounded entry. The lock is held.
func (u *syncStatusUpdater) dropStaleLocked(entry *syncStatusDetails) {
	run := u.spaceRuns[entry.spaceId]
	if entry.run == run {
		return
	}
	entry.mark = 0
	if entry.bounded {
		entry.hasStatus = false
	}
	entry.run = run
}

// admitLocked decides whether the worker writes the entry it took from the queue. What
// an ended run of the space left is dropped, and a bounded entry of a space that is
// not ready goes back to the job of the space: jobToQueue tells to queue that job. The
// lock is held.
func (u *syncStatusUpdater) admitLocked(entry *syncStatusDetails) (write, jobToQueue bool) {
	u.dropStaleLocked(entry)
	if !entry.hasStatus && entry.mark == 0 {
		return false, false
	}
	if !entry.bounded {
		return true, false
	}
	if _, ready := u.ready[entry.spaceId]; ready {
		return true, false
	}
	u.returnToJobLocked(entry)
	return false, true
}

// returnToJobLocked gives the work of a bounded entry back to the job of its space. The
// lock is held.
func (u *syncStatusUpdater) returnToJobLocked(entry *syncStatusDetails) {
	job := u.jobs[entry.spaceId]
	if job == nil {
		job = &spaceJob{}
		u.jobs[entry.spaceId] = job
	}
	switch entry.mark {
	case markSwept:
		job.sweep = true
	case markChanged:
		job.merge(false, []string{entry.objectId})
	}
	// a status queued for the object meanwhile is newer than the round that confirmed
	if queued := u.entries[entry.objectId]; entry.hasStatus && (queued == nil || !queued.hasStatus) {
		job.confirm([]string{entry.objectId})
	}
}

// unanswered takes a bounded entry whose space did not answer in time: the space is
// not ready after all, and the job of the space, whose wait is bounded too, keeps the
// work of the entry.
func (u *syncStatusUpdater) unanswered(entry *syncStatusDetails) {
	u.lock.Lock()
	if entry.run != u.spaceRuns[entry.spaceId] {
		u.lock.Unlock()
		return
	}
	delete(u.ready, entry.spaceId)
	u.returnToJobLocked(entry)
	u.lock.Unlock()
	u.queueSpaceJob(entry.spaceId)
}

// spaceOf resolves the space of an entry. An entry a caller queued waits for it as
// ever; a bounded one waits no longer than the job of the space does.
func (u *syncStatusUpdater) spaceOf(entry *syncStatusDetails) (clientspace.Space, error) {
	if !entry.bounded {
		return u.spaceService.Get(u.ctx, entry.spaceId)
	}
	ctx, cancel := context.WithTimeout(u.ctx, spaceJobWait)
	defer cancel()
	return u.spaceService.Get(ctx, entry.spaceId)
}

func (u *syncStatusUpdater) UpdateSpaceDetails(existing, missing []string, spaceId string) {
	u.spaceSyncStatus.UpdateMissingIds(spaceId, missing)
	ids, withheld := u.getTrackedObjects(spaceId)

	// removed contains ids that are not yet marked as syncing
	removed, _ := slice.DifferenceRemovedAdded(existing, ids)
	// added contains ids that were syncing, but appeared as synced, because they are not in existing list
	_, added := slice.DifferenceRemovedAdded(existing, ids)
	// After a grant the round also clears the withheld objects: one that still differs is in removed
	// above and turns syncing, an equal one is confirmed here. That confirmation is no entry of the
	// queue like the others: it never waits for its space without a bound.
	var equalWithheld []string
	if len(withheld) > 0 {
		_, equalWithheld = slice.DifferenceRemovedAdded(slices.Concat(existing, ids), withheld)
	}
	u.confirmWithheld(spaceId, equalWithheld)
	if len(removed)+len(added) == 0 {
		u.spaceSyncStatus.Refresh(spaceId)
		return
	}
	for _, id := range added {
		err := u.addToQueue(&syncStatusDetails{
			objectId: id,
			status:   domain.ObjectSyncStatusSynced,
			spaceId:  spaceId,
		})
		if err != nil {
			log.Errorf("failed to add sync details update to queue: %s", err)
		}
	}
	for _, id := range removed {
		err := u.addToQueue(&syncStatusDetails{
			objectId: id,
			status:   domain.ObjectSyncStatusSyncing,
			spaceId:  spaceId,
		})
		if err != nil {
			log.Errorf("failed to add sync details update to queue: %s", err)
		}
	}
}

// UpdateSpaceDetailsGated marks the objects of which this side has something the node
// would refuse. The node lacks a change of each, so nothing here is ever a confirmation:
// the existing objects of the round are being read and keep their status.
func (u *syncStatusUpdater) UpdateSpaceDetailsGated(spaceId string, round treesyncer.GatedRound) {
	u.spaceSyncStatus.UpdateMissingIds(spaceId, round.Missing)
	_, withheld := u.getTrackedObjects(spaceId)
	unmarked, _ := slice.DifferenceRemovedAdded(round.Withheld, withheld)
	if len(unmarked) == 0 {
		u.spaceSyncStatus.Refresh(spaceId)
		return
	}
	u.markChanged(spaceId, unmarked)
}

// ChangedByPeer marks an object of a refused space to which a change came from a peer
// that is no node.
func (u *syncStatusUpdater) ChangedByPeer(objectId, spaceId string) {
	u.markChanged(spaceId, []string{objectId})
}

// markChanged marks objects of which this side has a change the node lacks. A mark can
// come before the space is ready (its sync starts before its load ends), and an entry
// of such a space would hold the worker of every space: the marks then wait in the
// space's job, whose wait is bounded.
func (u *syncStatusUpdater) markChanged(spaceId string, ids []string) {
	if !u.markObjects(spaceId, ids) {
		u.requestSpaceJob(spaceId, false, ids)
	}
}

// getTrackedObjects returns the objects the space's subscriptions hold: the ones not in
// sync, and the ones a write grant is required for.
func (u *syncStatusUpdater) getTrackedObjects(spaceId string) (syncing, withheld []string) {
	sub, err := u.syncSubscriptions.GetSubscription(spaceId)
	if err != nil {
		return nil, nil
	}
	syncing = make([]string, 0, sub.GetObjectSubscription().Len())
	sub.GetObjectSubscription().Iterate(func(id string, _ struct{}) bool {
		syncing = append(syncing, id)
		return true
	})
	return syncing, sub.WithheldIds()
}

// decide is what the worker asks the status writer for an entry, where the writer holds
// the object.
func (u *syncStatusUpdater) decide(entry *syncStatusDetails, view helper.StatusView) helper.StatusDecision {
	status, syncError, action := u.resolveStatus(entry, view.Stored)
	if action == helper.StatusSkip {
		return helper.StatusDecision{}
	}
	return helper.StatusDecision{Action: action, Status: status, SyncError: syncError, Tell: true}
}

// resolveStatus decides what the worker writes for an entry. It is called where the
// worker holds the object, so a refusal that came after the entry was queued counts.
func (u *syncStatusUpdater) resolveStatus(entry *syncStatusDetails, stored helper.StoredStatus) (status domain.ObjectSyncStatus, syncError domain.SyncError, action helper.StatusAction) {
	// the space may have stopped since the worker took the entry, and the object held
	// here may be of its next run
	u.lock.Lock()
	u.dropStaleLocked(entry)
	u.lock.Unlock()
	if !entry.hasStatus && entry.mark == 0 {
		return entry.status, domain.SyncErrorNull, helper.StatusSkip
	}
	refused := !u.grants.CanWrite(authproto.Permission_SyncWrite, entry.spaceId)
	if refused && entry.markApplies(stored) {
		// the node lacks a change of the object: the status stays until the grant
		return domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired, helper.StatusWrite
	}
	// nothing writes: but a mark of an object that has the status already still asks
	// that what a loaded object shows is also stored
	skip := func() (domain.ObjectSyncStatus, domain.SyncError, helper.StatusAction) {
		if refused && entry.mark != 0 && stored.Withheld() {
			return domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired, helper.StatusVerify
		}
		return entry.status, domain.SyncErrorNull, helper.StatusSkip
	}
	if !entry.hasStatus {
		// a mark that does not apply: the space takes writes again, or the object is
		// no longer what the sweep found
		return skip()
	}
	if !refused {
		return entry.status, domain.SyncErrorNull, helper.StatusWrite
	}
	switch entry.status {
	case domain.ObjectSyncStatusSyncing:
		// the node does not take the change: the status stays until the grant
		return domain.ObjectSyncStatusError, domain.SyncErrorGrantRequired, helper.StatusWrite
	case domain.ObjectSyncStatusSynced:
		// nothing is confirmed while refused. A tree the node has just delivered has no
		// status to keep: it gets Synced, unless a change was queued behind this entry.
		if entry.overAbsent && !stored.Has && !u.hasQueuedChange(entry) {
			return domain.ObjectSyncStatusSynced, domain.SyncErrorNull, helper.StatusWrite
		}
		return skip()
	}
	return entry.status, domain.SyncErrorNull, helper.StatusWrite
}

// markApplies reports whether the mark of the entry asks for the status of a refused
// space, given what the object has stored.
func (e *syncStatusDetails) markApplies(stored helper.StoredStatus) bool {
	if stored.Withheld() {
		// it has the status already
		return false
	}
	switch e.mark {
	case markChanged:
		return true
	case markSwept:
		return stored.Has && stored.Status == domain.ObjectSyncStatusSyncing
	}
	return false
}

// hasQueuedChange reports whether a status or a mark of the entry's object waits behind
// it: in the queue, or in the job of the space.
func (u *syncStatusUpdater) hasQueuedChange(entry *syncStatusDetails) bool {
	u.lock.Lock()
	defer u.lock.Unlock()
	if _, queued := u.entries[entry.objectId]; queued {
		return true
	}
	if job := u.jobs[entry.spaceId]; job != nil {
		_, marked := job.changed[entry.objectId]
		return marked
	}
	return false
}

func (u *syncStatusUpdater) updateObjectDetails(syncStatusDetails *syncStatusDetails, objectId string) error {
	spc, err := u.spaceOf(syncStatusDetails)
	if err != nil {
		if space.IsRemoved(err) {
			// the space was deleted or left after the status was queued
			log.Debugw("skip sync status of an object of a removed space", "objectId", objectId, "spaceId", syncStatusDetails.spaceId, "error", err)
			return nil
		}
		if syncStatusDetails.bounded && u.ctx.Err() == nil {
			u.unanswered(syncStatusDetails)
			return nil
		}
		return fmt.Errorf("get space: %w", err)
	}
	defer u.spaceSyncStatus.Refresh(syncStatusDetails.spaceId)
	// the one writer of a status, for an object that is loaded and for one that is not
	writer := helper.StatusWriter{
		Space: spc,
		Index: func() helper.StatusIndex { return u.objectStore.SpaceIndex(syncStatusDetails.spaceId) },
		Decide: func(view helper.StatusView) helper.StatusDecision {
			return u.decide(syncStatusDetails, view)
		},
		// for a file object: the status of its upload
		FileStatus: func(status domain.ObjectSyncStatus, syncError domain.SyncError, view helper.StatusView) (domain.ObjectSyncStatus, domain.SyncError) {
			return u.tryUpdateFromFileBackupStatus(status, syncError, view.LocalDetails, view.Details, syncStatusDetails.spaceId)
		},
	}
	return writer.Write(u.ctx, objectId)
}

func (u *syncStatusUpdater) tryUpdateFromFileBackupStatus(status domain.ObjectSyncStatus, syncError domain.SyncError, localDetails *domain.Details, details *domain.Details, spaceId string) (domain.ObjectSyncStatus, domain.SyncError) {
	if status == domain.ObjectSyncStatusError && syncError == domain.SyncErrorGrantRequired {
		// the complete pair, for everyone: the file mapping would replace the error, and
		// the object would be neither syncing nor withheld
		return status, syncError
	}
	if fileStatus, ok := details.TryFloat64(bundle.RelationKeyFileBackupStatus); ok {
		fStatus, fSyncError := getSyncStatusForFile(status, syncError, filesyncstatus.Status(int(fileStatus)))

		// Show oversized error for everyone
		if fSyncError == domain.SyncErrorOversized {
			return fStatus, fSyncError
		}

		// Show detailed sync status only for the current user
		if localDetails.GetString(bundle.RelationKeyCreator) == domain.NewParticipantId(spaceId, u.myIdentity) {
			return fStatus, fSyncError
		}
	}

	return status, syncError
}

func getSyncStatusForFile(objectStatus domain.ObjectSyncStatus, objectSyncError domain.SyncError, fileStatus filesyncstatus.Status) (domain.ObjectSyncStatus, domain.SyncError) {
	statusFromFile, errFromFile := mapFileStatus(fileStatus)
	// If file status is synced, then prioritize object's status, otherwise pick file status
	if statusFromFile != domain.ObjectSyncStatusSynced {
		objectStatus = statusFromFile
	}
	if errFromFile != domain.SyncErrorNull {
		objectSyncError = errFromFile
	}
	return objectStatus, objectSyncError
}

func mapFileStatus(status filesyncstatus.Status) (domain.ObjectSyncStatus, domain.SyncError) {
	switch status {
	case filesyncstatus.Syncing:
		return domain.ObjectSyncStatusSyncing, domain.SyncErrorNull
	case filesyncstatus.Queued:
		return domain.ObjectSyncStatusQueued, domain.SyncErrorNull
	case filesyncstatus.Limited:
		return domain.ObjectSyncStatusError, domain.SyncErrorOversized
	case filesyncstatus.Unknown:
		return domain.ObjectSyncStatusError, domain.SyncErrorNetworkError
	default:
		return domain.ObjectSyncStatusSynced, domain.SyncErrorNull
	}
}
