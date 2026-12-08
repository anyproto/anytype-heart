package filedownloader

import (
	"context"
	"fmt"
	"sync"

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
)

type downloadTask struct {
	objectId string
	spaceId  string
	fileId   domain.FileId
	// notBackedUp marks a file the file node does not hold: it comes from
	// the parked set, after a connected own device reported it (unbacked.go)
	notBackedUp bool
}

type downloader struct {
	ctx       context.Context
	ctxCancel context.CancelFunc

	crossSpaceSubService crossspacesub.Service
	objectGetter         cache.ObjectGetter

	sizeLimitBytes int64

	eventsQueue *mb.MB[*pb.EventMessage]

	handleTask        func(ctx context.Context, t downloadTask) error
	filesSubscription *objectsubscription.ObjectSubscription[downloadTask]

	requestTaskCh   chan chan downloadTask
	addTaskCh       chan downloadTask
	removeTaskCh    chan string
	waitingRequests []chan downloadTask

	lock  sync.Mutex
	tasks map[string]downloadTask
	// inFlight holds the files a worker is downloading right now: a file
	// whose backup status changes while it is downloaded shows up in the
	// other subscription under the same id, and must not get a second worker
	inFlight map[string]struct{}

	unbacked *unbackedLane
}

func (s *service) newDownloader(sizeLimitBytes int64) *downloader {
	ctx, ctxCancel := context.WithCancel(s.ctx)
	d := &downloader{
		ctx:                  ctx,
		ctxCancel:            ctxCancel,
		crossSpaceSubService: s.crossSpaceSubService,
		objectGetter:         s.objectGetter,
		sizeLimitBytes:       sizeLimitBytes,
		handleTask: func(ctx context.Context, t downloadTask) error {
			if t.notBackedUp {
				return s.downloadNotBackedUp(ctx, t.spaceId, t.fileId)
			}
			return s.DownloadToLocalStore(ctx, t.spaceId, t.fileId, 0)
		},
		requestTaskCh: make(chan chan downloadTask),
		addTaskCh:     make(chan downloadTask),
		removeTaskCh:  make(chan string),
		lock:          sync.Mutex{},
		tasks:         map[string]downloadTask{},
		inFlight:      map[string]struct{}{},
	}
	if s.deviceBlocks != nil {
		d.unbacked = newUnbackedLane(d, s.deviceBlocks, sizeLimitBytes)
	}
	return d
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
	if s.unbacked != nil {
		s.unbacked.close()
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

	if s.unbacked != nil {
		go func() {
			if err := s.unbacked.runSubscription(); err != nil {
				log.Error("run subscription of files that are not backed up", zap.Error(err))
			}
		}()
		go s.unbacked.runProber()
	}
}

func (s *downloader) runSubscription() error {
	s.lock.Lock()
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
		{
			RelationKey: bundle.RelationKeyFileBackupStatus,
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       domain.Int64(filesyncstatus.Synced),
		},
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
	s.filesSubscription = objectsubscription.NewFromQueue(s.eventsQueue, objectsubscription.SubscriptionParams[downloadTask]{
		SetDetails: detailsToTask,
		UpdateKeys: func(keyValues []objectsubscription.RelationKeyValue, curEntry downloadTask) (updatedEntry downloadTask) {
			return curEntry
		},
		RemoveKeys: func(keys []string, curEntry downloadTask) (updatedEntry downloadTask) {
			return curEntry
		},
		OnAdded: func(id string, entry downloadTask) {
			s.addTaskCh <- entry
		},
		OnRemoved: func(id string, entry downloadTask) {
			s.removeTaskCh <- id
		},
	}, nil)
	s.lock.Unlock()

	err = s.filesSubscription.Run()
	if err != nil {
		return fmt.Errorf("run subscription: %w", err)
	}

	return nil
}

func (s *downloader) runManager() {
	for {
		select {
		case <-s.ctx.Done():
			s.close()
			return

		case req := <-s.requestTaskCh:
			if len(s.tasks) > 0 {
				// Take any task
				for _, task := range s.tasks {
					delete(s.tasks, task.objectId)
					req <- task
					break
				}
			} else {
				s.waitingRequests = append(s.waitingRequests, req)
			}
		case add := <-s.addTaskCh:
			if len(s.waitingRequests) > 0 {
				req := s.waitingRequests[len(s.waitingRequests)-1]
				s.waitingRequests = s.waitingRequests[:len(s.waitingRequests)-1]
				req <- add
			} else {
				s.tasks[add.objectId] = add
			}
		case id := <-s.removeTaskCh:
			delete(s.tasks, id)
		}
	}
}

func (s *downloader) runDownloadWorker() {
	for {
		task, ok := s.getNextTask()
		if !ok {
			return
		}
		if !s.begin(task.objectId) {
			// another worker has this file
			continue
		}
		err := s.handleTask(s.ctx, task)
		s.end(task.objectId)
		if err != nil {
			log.Error("auto download file", zap.String("objectId", task.objectId), zap.Error(err))
			if task.notBackedUp && s.unbacked != nil {
				s.unbacked.failed(task)
			}
			continue
		}
		err = cache.Do(s.objectGetter, task.objectId, func(sb smartblock.SmartBlock) error {
			st := sb.NewState()
			st.SetDetailAndBundledRelation(bundle.RelationKeyFileAvailableOffline, domain.Bool(true))
			return sb.Apply(st)
		})
		if err != nil {
			log.Error("mark file as available offline", zap.String("objectId", task.objectId), zap.Error(err))
			if task.notBackedUp && s.unbacked != nil {
				// still parked: let it be probed again
				s.unbacked.failed(task)
			}
		}
	}
}

// begin claims a file for a worker; false when another worker has it.
func (s *downloader) begin(objectId string) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	if _, busy := s.inFlight[objectId]; busy {
		return false
	}
	s.inFlight[objectId] = struct{}{}
	return true
}

func (s *downloader) end(objectId string) {
	s.lock.Lock()
	delete(s.inFlight, objectId)
	s.lock.Unlock()
}

func (s *downloader) getNextTask() (downloadTask, bool) {
	getTaskCh := make(chan downloadTask, 1)

	select {
	case <-s.ctx.Done():
		return downloadTask{}, false
	case s.requestTaskCh <- getTaskCh:
	}

	select {
	case <-s.ctx.Done():
		return downloadTask{}, false
	case task := <-getTaskCh:
		return task, true
	}
}
