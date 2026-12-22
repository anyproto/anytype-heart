package filesync

import (
	"context"
	"errors"
	"time"

	"github.com/anyproto/any-store/v2/query"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/files/filesync/filequeue"
)

func (s *fileSync) runLimitedUploader(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case update, ok := <-s.limitManager.updateCh:
			if !ok {
				return
			}
			// the room is of no use while the file node takes no writes of the account
			if !s.filesWritable() {
				continue
			}
			freeSpace := update.freeSpace()
			for {
				nextFreeSpace, err := s.getLimitedFile(ctx, update.spaceId, freeSpace)
				if err != nil {
					// a refused file ends the pass of its space like any failed one
					if !errors.Is(err, context.Canceled) &&
						!errors.Is(err, errFileWritesRefused) &&
						!errors.Is(err, filequeue.ErrNoRows) &&
						!errors.Is(err, filequeue.ErrClosed) {
						log.Error("get next limited file", zap.Error(err))
					}
					break
				}
				freeSpace = nextFreeSpace
			}
		}
	}
}

func (s *fileSync) getLimitedFile(ctx context.Context, spaceId string, freeSpace int) (int, error) {
	item, err := s.queue.GetNextScheduled(ctx, filequeue.GetNextScheduledRequest[FileInfo]{
		Subscribe: false, // Do not subscribe, just return error if no rows found
		StoreFilter: query.And{
			filterByState(FileStateLimited),
			filterBySpaceId(spaceId),
			filterByBytesToUpload(freeSpace),
		},
		StoreOrder: orderByScheduledAt(),
		Filter: func(info FileInfo) bool {
			return info.State == FileStateLimited && info.SpaceId == spaceId && info.BytesToUploadOrBind <= freeSpace
		},
		ScheduledAt: func(info FileInfo) time.Time {
			return info.ScheduledAt
		},
	})
	if errors.Is(err, filequeue.ErrNoRows) {
		return 0, err
	}
	if errors.Is(err, context.Canceled) {
		return 0, err
	}
	if err != nil {
		log.Error("process limited item", zap.Error(err))
	}

	next, err := s.processFilePendingUpload(ctx, item)
	if err == nil {
		freeSpace = max(0, freeSpace-item.BytesToUploadOrBind)
	}

	releaseErr := s.queue.ReleaseAndUpdate(item.ObjectId, next)
	if releaseErr != nil && errors.Is(err, errFileWritesRefused) {
		// the caller takes a refused file for no failure: the failed store is one
		log.Error("store a limited file whose upload is refused", zap.String("objectId", item.ObjectId), zap.Error(releaseErr))
	}

	return freeSpace, errors.Join(releaseErr, err)
}
