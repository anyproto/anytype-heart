package filedownloader

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cheggaaa/mb/v3"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/core/subscription/objectsubscription"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

type downloadTask struct {
	backedUp bool
	objectId string
	spaceId  string
	fileId   domain.FileId
}

type downloadJob struct {
	task   downloadTask
	ctx    context.Context
	cancel context.CancelFunc
}
type result struct {
	job downloadJob
	err error
}

type downloader struct {
	routes    *peerstore.AccountRoutes
	wake      chan struct{}
	completed chan result
	ctx       context.Context
	ctxCancel context.CancelFunc

	crossSpaceSubService crossspacesub.Service
	objectGetter         cache.ObjectGetter

	sizeLimitBytes int64

	eventsQueue *mb.MB[*pb.EventMessage]

	handleTask        func(ctx context.Context, t downloadTask) error
	filesSubscription *objectsubscription.ObjectSubscription[downloadTask]

	requestTaskCh   chan chan downloadJob
	addTaskCh       chan downloadTask
	removeTaskCh    chan string
	waitingRequests []chan downloadJob

	lock  sync.Mutex
	tasks map[string]downloadTask
}

func (s *service) newDownloader(sizeLimitBytes int64) *downloader {
	ctx, ctxCancel := context.WithCancel(s.ctx)
	return &downloader{
		ctx:       ctx,
		ctxCancel: ctxCancel,
		routes:    s.routes, wake: make(chan struct{}, 1), completed: make(chan result),
		crossSpaceSubService: s.crossSpaceSubService,
		objectGetter:         s.objectGetter,
		sizeLimitBytes:       sizeLimitBytes,
		handleTask: func(ctx context.Context, t downloadTask) error {
			return s.DownloadToLocalStore(ctx, t.spaceId, t.fileId, 0)
		},
		requestTaskCh: make(chan chan downloadJob),
		addTaskCh:     make(chan downloadTask),
		removeTaskCh:  make(chan string),
		lock:          sync.Mutex{},
		tasks:         map[string]downloadTask{},
	}
}

func (s *downloader) close() {
	s.lock.Lock()
	defer s.lock.Unlock()

	if s.eventsQueue != nil {
		err := s.eventsQueue.Close()
		if err != nil {
			log.Error("close events queue", zap.Error(err))
		}
	}
	if s.filesSubscription != nil {
		s.filesSubscription.Close()
	}
}

func (s *downloader) stop() {
	s.ctxCancel()
}

func (s *downloader) start() {
	for range 5 {
		go s.runDownloadWorker()
	}

	go func() {
		err := s.runSubscription()
		if err != nil {
			log.Error("run subscription", zap.Error(err))
		}
	}()

	go s.runManager()
}

func (s *downloader) runSubscription() error {
	s.lock.Lock()
	if s.ctx.Err() != nil {
		s.lock.Unlock()
		return nil
	}
	s.eventsQueue = mb.New[*pb.EventMessage](0)
	s.lock.Unlock()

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
	}
	if s.routes == nil {
		filters = append(filters, database.FilterRequest{RelationKey: bundle.RelationKeyFileBackupStatus, Condition: model.BlockContentDataviewFilter_Equal, Value: domain.Int64(filesyncstatus.Synced)})
	}
	// Only add size filter when a positive limit is set (not unlimited)
	if s.sizeLimitBytes > 0 {
		filters = append(filters, database.FilterRequest{
			RelationKey: bundle.RelationKeySizeInBytes,
			Condition:   model.BlockContentDataviewFilter_LessOrEqual,
			Value:       domain.Int64(s.sizeLimitBytes),
		})
	}

	resp, err := s.crossSpaceSubService.Subscribe(subscription.SubscribeRequest{
		SubId:         CName,
		InternalQueue: s.eventsQueue,
		Filters:       filters,
		Keys: []string{
			bundle.RelationKeyId.String(),
			bundle.RelationKeyFileId.String(),
			bundle.RelationKeyFileBackupStatus.String(),
			bundle.RelationKeySpaceId.String(),
		},
		NoDepSubscription: true,
	}, crossspacesub.NoOpPredicate())
	if err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	detailsToTask := func(details *domain.Details) (string, downloadTask) {
		id := details.GetString(bundle.RelationKeyId)
		spaceId := details.GetString(bundle.RelationKeySpaceId)
		fileId := domain.FileId(details.GetString(bundle.RelationKeyFileId))
		return id, downloadTask{
			objectId: id,
			backedUp: details.GetInt64(bundle.RelationKeyFileBackupStatus) == int64(filesyncstatus.Synced),
			spaceId:  spaceId,
			fileId:   fileId,
		}
	}

	for _, rec := range resp.Records {
		_, task := detailsToTask(rec)
		select {
		case <-s.ctx.Done():
			return nil
		case s.addTaskCh <- task:
		}
	}

	s.lock.Lock()
	if s.ctx.Err() != nil {
		s.lock.Unlock()
		return nil
	}
	s.filesSubscription = objectsubscription.NewFromQueue(s.eventsQueue, objectsubscription.SubscriptionParams[downloadTask]{
		SetDetails: detailsToTask,
		UpdateKeys: func(keyValues []objectsubscription.RelationKeyValue, curEntry downloadTask) (updatedEntry downloadTask) {
			for _, v := range keyValues {
				switch v.Key {
				case bundle.RelationKeyFileBackupStatus.String():
					curEntry.backedUp = v.Value.Int64() == int64(filesyncstatus.Synced)
				case bundle.RelationKeyFileId.String():
					curEntry.fileId = domain.FileId(v.Value.String())
				}
			}
			s.enqueue(curEntry)
			return curEntry
		},
		RemoveKeys: func(keys []string, curEntry downloadTask) (updatedEntry downloadTask) {
			return curEntry
		},
		OnAdded: func(id string, entry downloadTask) {
			s.enqueue(entry)
		},
		OnRemoved: func(id string, entry downloadTask) {
			select {
			case s.removeTaskCh <- id:
			case <-s.ctx.Done():
			}
		},
	}, resp.Records)
	s.lock.Unlock()

	err = s.filesSubscription.Run()
	if err != nil {
		return fmt.Errorf("run subscription: %w", err)
	}

	return nil
}

func (s *downloader) enqueue(t downloadTask) {
	select {
	case s.addTaskCh <- t:
	case <-s.ctx.Done():
	}
}
func (s *downloader) eligible(t downloadTask) bool {
	if t.fileId == "" {
		return false
	}
	if s.routes == nil || t.backedUp {
		return true
	}
	peers, _ := s.routes.Peers(t.spaceId, false)
	return len(peers) > 0
}
func (s *downloader) runManager() {
	active := map[string]downloadJob{}
	retry := map[string]time.Time{}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	defer s.close()
	for {
		select {
		case <-s.ctx.Done():
			return
		case req := <-s.requestTaskCh:
			s.waitingRequests = append(s.waitingRequests, req)
		case task := <-s.addTaskCh:
			s.tasks[task.objectId] = task
		case id := <-s.removeTaskCh:
			delete(s.tasks, id)
			delete(retry, id)
		case res := <-s.completed:
			id := res.job.task.objectId
			delete(active, id)
			res.job.cancel()
			if res.err == nil && s.tasks[id] == res.job.task {
				delete(s.tasks, id)
				delete(retry, id)
			} else if _, ok := s.tasks[id]; ok {
				retry[id] = time.Now().Add(30 * time.Second)
			}
		case <-s.wake:
			clear(retry)
		case <-ticker.C:
		}
		for id, job := range active {
			if t, ok := s.tasks[id]; !ok || t != job.task || !s.eligible(t) {
				job.cancel()
			}
		}
		for id, t := range s.tasks {
			if len(s.waitingRequests) == 0 {
				break
			}
			if _, ok := active[id]; ok || time.Now().Before(retry[id]) || !s.eligible(t) {
				continue
			}
			ctx, cancel := context.WithCancel(s.ctx)
			job := downloadJob{task: t, ctx: ctx, cancel: cancel}
			active[id] = job
			last := len(s.waitingRequests) - 1
			s.waitingRequests[last] <- job
			s.waitingRequests = s.waitingRequests[:last]
		}
	}
}

func (s *downloader) runDownloadWorker() {
	for {
		job, ok := s.getNextTask()
		if !ok {
			return
		}
		task := job.task
		err := s.handleTask(job.ctx, task)
		if err == nil && job.ctx.Err() == nil {
			err = cache.Do(s.objectGetter, task.objectId, func(sb smartblock.SmartBlock) error {
				if !s.eligible(task) {
					return context.Canceled
				}
				if err := job.ctx.Err(); err != nil {
					return err
				}
				st := sb.NewState()
				st.SetDetailAndBundledRelation(bundle.RelationKeyFileAvailableOffline, domain.Bool(true))
				return sb.Apply(st)
			})
		}
		if err != nil && job.ctx.Err() == nil {
			log.Debug("auto download file", zap.String("objectId", task.objectId), zap.Error(err))
		}
		select {
		case s.completed <- result{job, err}:
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *downloader) getNextTask() (downloadJob, bool) {
	getTaskCh := make(chan downloadJob, 1)

	select {
	case <-s.ctx.Done():
		return downloadJob{}, false
	case s.requestTaskCh <- getTaskCh:
	}

	select {
	case <-s.ctx.Done():
		return downloadJob{}, false
	case task := <-getTaskCh:
		return task, true
	}
}
