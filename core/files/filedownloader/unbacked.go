package filedownloader

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cheggaaa/mb/v3"
	"github.com/ipfs/go-cid"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/core/subscription/objectsubscription"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// A file that is not backed up is on no file node: only a device that has it
// can serve it, and most of the time none is connected. Such files are
// therefore never handed to the download workers directly. They wait in a
// parked set, and a prober asks the connected own devices which of them they
// hold (BlocksCheck on the root block). Only a file a device reported becomes
// a task. A file no source holds costs one cid in a request now and then, and
// never a worker.
//
// A download that fails goes back to the parked set with a backoff of its
// own, and needs a fresh positive answer to be tried again.

const (
	// unbackedProbeInterval is the pace of the prober without a wake-up.
	unbackedProbeInterval = 5 * time.Minute
	// unbackedProbeBatch bounds the cids of one request.
	unbackedProbeBatch = 200
	// unbackedBackoffMin / unbackedBackoffMax bound the backoff of a file
	// whose download failed.
	unbackedBackoffMin = time.Minute
	unbackedBackoffMax = time.Hour
)

// deviceBlocks asks the connected own devices which blocks they hold. It is
// implemented by the rpcstore service; asked is how many devices answered.
type deviceBlocks interface {
	DevicesHaveBlocks(ctx context.Context, spaceId string, cids []cid.Cid) (have []cid.Cid, asked int, err error)
}

type parkedFile struct {
	task     downloadTask
	attempts int
	// nextTry is when the file may be probed again after a failed download
	nextTry time.Time
	// queued: a device reported the file and its task is with the workers
	queued bool
}

type unbackedLane struct {
	d              *downloader
	devices        deviceBlocks
	sizeLimitBytes int64
	now            func() time.Time

	probe chan struct{}

	mu           sync.Mutex
	parked       map[string]*parkedFile
	eventsQueue  *mb.MB[*pb.EventMessage]
	subscription *objectsubscription.ObjectSubscription[downloadTask]
}

func newUnbackedLane(d *downloader, devices deviceBlocks, sizeLimitBytes int64) *unbackedLane {
	return &unbackedLane{
		d:              d,
		devices:        devices,
		sizeLimitBytes: sizeLimitBytes,
		now:            time.Now,
		probe:          make(chan struct{}, 1),
		parked:         map[string]*parkedFile{},
	}
}

// wake asks for a probe now: a device connected, or a file was parked.
func (u *unbackedLane) wake() {
	select {
	case u.probe <- struct{}{}:
	default:
	}
}

// close stops the subscription. The lock is not held while it closes: Close
// waits for the subscription's reader, and the reader's callbacks (park,
// unpark) take the lock.
func (u *unbackedLane) close() {
	u.mu.Lock()
	queue, sub := u.eventsQueue, u.subscription
	u.mu.Unlock()
	if queue != nil {
		if err := queue.Close(); err != nil {
			log.Error("close events queue of files that are not backed up", zap.Error(err))
		}
	}
	if sub != nil {
		sub.Close()
	}
}

func (u *unbackedLane) park(task downloadTask) {
	task.notBackedUp = true
	u.mu.Lock()
	if _, ok := u.parked[task.objectId]; !ok {
		u.parked[task.objectId] = &parkedFile{task: task}
	}
	u.mu.Unlock()
	u.wake()
}

// unpark forgets a file that left the subscription: downloaded, backed up
// meanwhile (the other subscription takes it), or deleted.
func (u *unbackedLane) unpark(objectId string) {
	u.mu.Lock()
	delete(u.parked, objectId)
	u.mu.Unlock()
}

// failed returns a file whose download failed to the parked set. The failure
// counts against the file only when a device was there to serve it: a download
// cut off because every device went away (the endpoint closed, the app went to
// the background) says nothing about the file.
func (u *unbackedLane) failed(task downloadTask) {
	counted := true
	if root, err := cid.Parse(task.fileId.String()); err == nil {
		ctx, cancel := context.WithTimeout(u.d.ctx, 15*time.Second)
		_, asked, checkErr := u.devices.DevicesHaveBlocks(ctx, task.spaceId, []cid.Cid{root})
		cancel()
		counted = checkErr == nil && asked > 0
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	p, ok := u.parked[task.objectId]
	if !ok {
		return
	}
	p.queued = false
	if !counted {
		return
	}
	p.attempts++
	p.nextTry = u.now().Add(unbackedBackoff(p.attempts))
}

func unbackedBackoff(attempts int) time.Duration {
	d := unbackedBackoffMin
	for i := 1; i < attempts && d < unbackedBackoffMax; i++ {
		d *= 2
	}
	return min(d, unbackedBackoffMax)
}

// due lists, per space, the parked files that may be probed now.
func (u *unbackedLane) due() map[string][]downloadTask {
	now := u.now()
	u.mu.Lock()
	defer u.mu.Unlock()
	bySpace := map[string][]downloadTask{}
	for _, p := range u.parked {
		if p.queued || p.nextTry.After(now) {
			continue
		}
		bySpace[p.task.spaceId] = append(bySpace[p.task.spaceId], p.task)
	}
	return bySpace
}

func (u *unbackedLane) runProber() {
	ticker := time.NewTicker(unbackedProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-u.d.ctx.Done():
			return
		case <-u.probe:
		case <-ticker.C:
		}
		u.probeOnce(u.d.ctx)
	}
}

// probeOnce asks the connected devices about every due file and hands the
// ones they reported to the workers.
func (u *unbackedLane) probeOnce(ctx context.Context) {
	for spaceId, tasks := range u.due() {
		for start := 0; start < len(tasks); start += unbackedProbeBatch {
			batch := tasks[start:min(start+unbackedProbeBatch, len(tasks))]
			if err := u.probeBatch(ctx, spaceId, batch); err != nil {
				log.Debug("probe devices for files that are not backed up", zap.String("spaceId", spaceId), zap.Error(err))
				break
			}
			if ctx.Err() != nil {
				return
			}
		}
	}
}

func (u *unbackedLane) probeBatch(ctx context.Context, spaceId string, tasks []downloadTask) error {
	roots := make([]cid.Cid, 0, len(tasks))
	byRoot := make(map[cid.Cid]downloadTask, len(tasks))
	for _, task := range tasks {
		root, err := cid.Parse(task.fileId.String())
		if err != nil {
			continue
		}
		roots = append(roots, root)
		byRoot[root] = task
	}
	have, asked, err := u.devices.DevicesHaveBlocks(ctx, spaceId, roots)
	if err != nil {
		return fmt.Errorf("check devices: %w", err)
	}
	if asked == 0 {
		// no device connected: nothing learned, the next wake-up asks again
		return nil
	}
	for _, root := range have {
		task := byRoot[root]
		u.mu.Lock()
		p, ok := u.parked[task.objectId]
		eligible := ok && !p.queued
		if eligible {
			p.queued = true
		}
		u.mu.Unlock()
		if !eligible {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case u.d.addTaskCh <- task:
		}
	}
	return nil
}

func (u *unbackedLane) runSubscription() error {
	u.mu.Lock()
	u.eventsQueue = mb.New[*pb.EventMessage](0)
	u.mu.Unlock()

	filters := []database.FilterRequest{
		{
			RelationKey: bundle.RelationKeyFileAvailableOffline,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Bool(false),
		},
		{
			RelationKey: bundle.RelationKeyResolvedLayout,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.Int64List(domain.FileLayouts),
		},
		{
			RelationKey: bundle.RelationKeyFileBackupStatus,
			Condition:   model.BlockContentDataviewFilter_In,
			Value:       domain.Int64List([]filesyncstatus.Status{filesyncstatus.Queued, filesyncstatus.Syncing, filesyncstatus.Limited}),
		},
	}
	if u.sizeLimitBytes > 0 {
		filters = append(filters, database.FilterRequest{
			RelationKey: bundle.RelationKeySizeInBytes,
			Condition:   model.BlockContentDataviewFilter_LessOrEqual,
			Value:       domain.Int64(u.sizeLimitBytes),
		})
	}

	resp, err := u.d.crossSpaceSubService.Subscribe(subscription.SubscribeRequest{
		SubId:         CName + ".notBackedUp",
		InternalQueue: u.eventsQueue,
		Filters:       filters,
		Keys: []string{
			bundle.RelationKeyId.String(),
			bundle.RelationKeyFileId.String(),
			bundle.RelationKeySpaceId.String(),
		},
		NoDepSubscription: true,
	}, crossspacesub.NoOpPredicate())
	if err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	detailsToTask := func(details *domain.Details) (string, downloadTask) {
		id := details.GetString(bundle.RelationKeyId)
		return id, downloadTask{
			objectId: id,
			spaceId:  details.GetString(bundle.RelationKeySpaceId),
			fileId:   domain.FileId(details.GetString(bundle.RelationKeyFileId)),
		}
	}
	for _, rec := range resp.Records {
		_, task := detailsToTask(rec)
		u.park(task)
	}

	u.mu.Lock()
	u.subscription = objectsubscription.NewFromQueue(u.eventsQueue, objectsubscription.SubscriptionParams[downloadTask]{
		SetDetails: detailsToTask,
		UpdateKeys: func(_ []objectsubscription.RelationKeyValue, curEntry downloadTask) downloadTask {
			return curEntry
		},
		RemoveKeys: func(_ []string, curEntry downloadTask) downloadTask {
			return curEntry
		},
		OnAdded: func(_ string, entry downloadTask) {
			u.park(entry)
		},
		OnRemoved: func(id string, _ downloadTask) {
			// The task, if it is queued, is left alone: a file that became
			// backed up is the other subscription's task under the same id
			// by now, and removing it here would drop that one.
			u.unpark(id)
		},
	}, resp.Records)
	// the subscription knows the initial files too: a file that leaves it
	// later (deleted, backed up meanwhile) is reported as removed and unparked
	u.mu.Unlock()

	if err = u.subscription.Run(); err != nil {
		return fmt.Errorf("run subscription: %w", err)
	}
	return nil
}
