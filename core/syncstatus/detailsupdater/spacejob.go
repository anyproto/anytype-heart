package detailsupdater

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
)

// spaceJobKeyPrefix makes the queue key of a space's job. The worker is one for the
// account and its queue is keyed by object id: no object id begins with a zero byte.
const spaceJobKeyPrefix = "\x00space/"

var (
	// spaceJobWait bounds the wait for a space in its job: a space whose load does not
	// end must not hold the statuses of every other space
	spaceJobWait = 5 * time.Second
	// spaceJobRetry is the time after which a job that could not do its work runs again
	spaceJobRetry = 30 * time.Second
)

// spaceJob is the work the start of a space, a change of the grants and a gated round of
// a space that is not ready ask for. It is level-triggered: requests for a space whose
// job waits merge into it.
type spaceJob struct {
	// changed are the objects of which this side has a change the node lacks
	changed map[string]struct{}
	// confirmed are the withheld objects the last writable round found equal to the
	// node's, kept while the space is not ready
	confirmed map[string]struct{}
	// sweep asks to give the objects still syncing the status of a refused space
	sweep bool
	// queued tells that the key of the job is in the queue
	queued bool
}

// retryTimer is the pending retry of a job.
type retryTimer interface {
	Stop() bool
}

func (j *spaceJob) merge(sweep bool, changed []string) {
	j.sweep = j.sweep || sweep
	if len(changed) > 0 && j.changed == nil {
		j.changed = make(map[string]struct{}, len(changed))
	}
	for _, id := range changed {
		j.changed[id] = struct{}{}
	}
}

func (j *spaceJob) confirm(ids []string) {
	if len(ids) > 0 && j.confirmed == nil {
		j.confirmed = make(map[string]struct{}, len(ids))
	}
	for _, id := range ids {
		j.confirmed[id] = struct{}{}
	}
}

func (u *syncStatusUpdater) SweepSpace(spaceId string, arrived []string) {
	u.requestSpaceJob(spaceId, true, arrived)
}

func (u *syncStatusUpdater) SpaceStarted(spaceId string) {
	u.requestSpaceJob(spaceId, false, nil)
}

// SpaceStopped drops what is kept for the space. A job of the space that is under way
// belongs to the run that has ended: whatever its wait for the space ends with, it marks
// nothing, is not kept for a retry and does not make the space ready. The marks and the
// entries it has queued already are of that run too: the worker drops them.
func (u *syncStatusUpdater) SpaceStopped(spaceId string) {
	u.lock.Lock()
	defer u.lock.Unlock()
	delete(u.jobs, spaceId)
	delete(u.ready, spaceId)
	u.spaceRuns[spaceId]++
	u.stopRetryTimerLocked(spaceId)
}

// requestSpaceJob merges the work into the job of the space and queues the job.
func (u *syncStatusUpdater) requestSpaceJob(spaceId string, sweep bool, changed []string) {
	u.lock.Lock()
	job := u.jobs[spaceId]
	if job == nil {
		job = &spaceJob{}
		u.jobs[spaceId] = job
	}
	job.merge(sweep, changed)
	u.lock.Unlock()
	u.queueSpaceJob(spaceId)
}

// queueSpaceJob puts the key of the space's job into the queue, once.
func (u *syncStatusUpdater) queueSpaceJob(spaceId string) {
	u.lock.Lock()
	job := u.jobs[spaceId]
	add := job != nil && !job.queued
	if add {
		job.queued = true
	}
	u.lock.Unlock()
	if !add {
		return
	}
	if err := u.batcher.TryAdd(spaceJobKeyPrefix + spaceId); err != nil {
		log.Errorf("failed to add the job of a space to queue: %s", err)
	}
}

// runSpaceJob does the work kept for the space once the space resolves. It waits for
// the space for a bounded time and comes back later with its work if that is not
// enough, or if the sweep could not read the store.
func (u *syncStatusUpdater) runSpaceJob(spaceId string) {
	u.lock.Lock()
	job := u.jobs[spaceId]
	delete(u.jobs, spaceId)
	run := u.spaceRuns[spaceId]
	u.lock.Unlock()
	if job == nil {
		return
	}
	swept, err := u.resolveSpaceJob(spaceId, job)
	if err != nil {
		if u.ctx.Err() != nil || space.IsRemoved(err) {
			return
		}
		log.Debugw("the job of a space comes back later", "spaceId", spaceId, "error", err)
		u.retrySpaceJob(spaceId, run, job)
		return
	}
	u.lock.Lock()
	if u.spaceRuns[spaceId] != run {
		// the space stopped while the job waited for it
		u.lock.Unlock()
		return
	}
	u.ready[spaceId] = struct{}{}
	added := u.addMarksLocked(spaceId, slices.Collect(maps.Keys(job.changed)), markChanged)
	added = append(added, u.addMarksLocked(spaceId, swept, markSwept)...)
	// a status queued meanwhile is newer than the round that confirmed
	added = append(added, u.addConfirmationsLocked(spaceId, slices.Collect(maps.Keys(job.confirmed)), false)...)
	u.lock.Unlock()
	u.queueKeys(added)
}

// resolveSpaceJob waits for the space, for a bounded time, and reads what the sweep of
// a refused space is to mark.
func (u *syncStatusUpdater) resolveSpaceJob(spaceId string, job *spaceJob) (swept []string, err error) {
	ctx, cancel := context.WithTimeout(u.ctx, spaceJobWait)
	defer cancel()
	if _, err = u.spaceService.Get(ctx, spaceId); err != nil {
		return nil, fmt.Errorf("get space: %w", err)
	}
	if !job.sweep || u.grants.CanWrite(authproto.Permission_SyncWrite, spaceId) {
		return nil, nil
	}
	if swept, err = u.querySyncing(spaceId); err != nil {
		// a sweep that read nothing is no empty sweep
		return nil, fmt.Errorf("query syncing objects: %w", err)
	}
	return swept, nil
}

// retrySpaceJob keeps the work of a job that could not be done and queues the job again
// after spaceJobRetry, unless the space stopped meanwhile. A request that comes sooner
// runs it sooner. A space has one pending retry: the one of its last failure.
func (u *syncStatusUpdater) retrySpaceJob(spaceId string, run uint64, job *spaceJob) {
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.spaceRuns[spaceId] != run {
		return
	}
	job.queued = false
	// a status queued while the job waited is newer than the round that confirmed
	maps.DeleteFunc(job.confirmed, func(id string, _ struct{}) bool {
		entry := u.entries[id]
		return entry != nil && entry.hasStatus
	})
	if newer := u.jobs[spaceId]; newer != nil {
		newer.merge(job.sweep, slices.Collect(maps.Keys(job.changed)))
		if newer.confirmed == nil {
			// no round came meanwhile
			newer.confirmed = job.confirmed
		}
	} else {
		u.jobs[spaceId] = job
	}
	u.stopRetryTimerLocked(spaceId)
	u.retryTimers[spaceId] = u.afterFunc(spaceJobRetry, func() {
		if u.ctx.Err() == nil {
			u.queueSpaceJob(spaceId)
		}
	})
}

func (u *syncStatusUpdater) stopRetryTimerLocked(spaceId string) {
	if timer := u.retryTimers[spaceId]; timer != nil {
		timer.Stop()
		delete(u.retryTimers, spaceId)
	}
}

func (u *syncStatusUpdater) stopRetryTimers() {
	u.lock.Lock()
	defer u.lock.Unlock()
	for spaceId := range u.retryTimers {
		u.stopRetryTimerLocked(spaceId)
	}
}

// markObjects marks the objects of a ready space and reports whether the space is ready.
func (u *syncStatusUpdater) markObjects(spaceId string, ids []string) (ready bool) {
	u.lock.Lock()
	if _, ready = u.ready[spaceId]; !ready {
		u.lock.Unlock()
		return false
	}
	added := u.addMarksLocked(spaceId, ids, markChanged)
	u.lock.Unlock()
	u.queueKeys(added)
	return true
}

// addMarksLocked puts the mark on the queued entry of each object, or queues an entry
// that carries the mark alone. A queued status is kept: the mark never replaces it, and
// which of the two is written is decided where the worker holds the object. A mark is
// of the current run of the space. It returns the ids that are new to the queue. The
// lock is held.
func (u *syncStatusUpdater) addMarksLocked(spaceId string, ids []string, mark statusMark) (added []string) {
	run := u.spaceRuns[spaceId]
	for _, id := range ids {
		if entry, queued := u.entries[id]; queued {
			u.dropStaleLocked(entry)
			entry.mark = max(entry.mark, mark)
			continue
		}
		u.entries[id] = &syncStatusDetails{objectId: id, spaceId: spaceId, mark: mark, run: run, bounded: true}
		added = append(added, id)
	}
	return added
}

// confirmWithheld takes the withheld objects a writable round found equal to the
// node's: each gets Synced. In a ready space they are queued, as bounded entries of
// the current run; otherwise the job of the space keeps them, and those of the newest
// round replace the ones of an earlier round.
func (u *syncStatusUpdater) confirmWithheld(spaceId string, ids []string) {
	u.lock.Lock()
	job := u.jobs[spaceId]
	if job != nil {
		job.confirmed = nil
	}
	_, ready := u.ready[spaceId]
	if ready {
		added := u.addConfirmationsLocked(spaceId, ids, true)
		u.lock.Unlock()
		u.queueKeys(added)
		return
	}
	// a status that waits in the queue waits for the space anyway: the round is newer
	var kept []string
	for _, id := range ids {
		if entry := u.entries[id]; entry != nil {
			// what an ended run left on the entry is no status to replace
			u.dropStaleLocked(entry)
			if entry.hasStatus {
				entry.setConfirmed()
				continue
			}
		}
		kept = append(kept, id)
	}
	if len(kept) > 0 {
		if job == nil {
			job = &spaceJob{}
			u.jobs[spaceId] = job
		}
		job.confirm(kept)
	}
	u.lock.Unlock()
	if len(kept) > 0 {
		u.queueSpaceJob(spaceId)
	}
}

func (e *syncStatusDetails) setConfirmed() {
	e.status, e.hasStatus, e.overAbsent = domain.ObjectSyncStatusSynced, true, false
}

// addConfirmationsLocked queues Synced for each object, on the entry it has in the
// queue or as a bounded entry of the current run. newest tells that the confirmation
// is newer than a status that waits in the queue, and replaces it. A mark stays on its
// entry. It returns the ids that are new to the queue. The lock is held.
func (u *syncStatusUpdater) addConfirmationsLocked(spaceId string, ids []string, newest bool) (added []string) {
	run := u.spaceRuns[spaceId]
	for _, id := range ids {
		entry, queued := u.entries[id]
		if queued {
			u.dropStaleLocked(entry)
		} else {
			entry = &syncStatusDetails{objectId: id, spaceId: spaceId, run: run, bounded: true}
			u.entries[id] = entry
			added = append(added, id)
		}
		if entry.hasStatus && !newest {
			continue
		}
		entry.setConfirmed()
	}
	return added
}

func (u *syncStatusUpdater) queueKeys(keys []string) {
	for _, key := range keys {
		if err := u.batcher.TryAdd(key); err != nil {
			log.Errorf("failed to add sync details update to queue: %s", err)
		}
	}
}

// syncingObjectIds returns the objects of the space whose stored status is syncing,
// archived ones included.
func (u *syncStatusUpdater) syncingObjectIds(spaceId string) ([]string, error) {
	ids, _, err := u.objectStore.SpaceIndex(spaceId).QueryObjectIds(database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeySyncStatus,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.Int64(domain.ObjectSyncStatusSyncing),
			},
			{
				// named so that the query does not add its own "not archived"
				RelationKey: bundle.RelationKeyIsArchived,
				Condition:   model.BlockContentDataviewFilter_None,
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("query object ids: %w", err)
	}
	return ids, nil
}
