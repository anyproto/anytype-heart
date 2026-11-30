package spaceoffloader

/*
AI generated

Name: Local Space Data Offloader
Scope: space

## Responsibility
- Deletes local space storage, files, and indexes when space is being removed
- Keeps the space from loading in space core from Run on, until the space builder loads it to be
  used again: a sync node's request for the space would load it again, and space core never closes a
  space by itself

## Background Tasks
- offloadRetry: Retries offload operation every 20s until success or context cancellation
*/

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/app/ocache"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/space/deletioncontroller"
	"github.com/anyproto/anytype-heart/space/internal/components/dependencies"
	"github.com/anyproto/anytype-heart/space/internal/components/spacestatus"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/mode"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

const CName = "client.components.spaceoffloader"

var log = logger.NewNamed(CName)

const deleteStorageLockTimeout = time.Second * 10

type SpaceOffloader interface {
	app.ComponentRunnable
	WaitOffload(ctx context.Context) (err error)
}

func New() SpaceOffloader {
	return &spaceOffloader{}
}

// spaceLoader is the part of space core that loads and closes spaces
type spaceLoader interface {
	ForbidLoad(id string)
	IsLoadForbidden(id string) bool
	CloseSpace(ctx context.Context, id string) error
}

type spaceOffloader struct {
	status         spacestatus.SpaceStatus
	spaceLoader    spaceLoader
	offloading     *offloadingSpace
	fileOffloader  dependencies.FileOffloader
	storageService storage.ClientStorage
	indexer        dependencies.SpaceIndexer
	delController  deletioncontroller.DeletionController
	ctx            context.Context
	cancel         context.CancelFunc
	offloaded      atomic.Bool
	// offloadedBefore: the space has the Missing local status of an earlier offload (or a failed
	// load); its local data is left as it is
	offloadedBefore bool
}

func (o *spaceOffloader) Init(a *app.App) (err error) {
	o.status = app.MustComponent[spacestatus.SpaceStatus](a)
	o.fileOffloader = app.MustComponent[dependencies.FileOffloader](a)
	o.storageService = app.MustComponent[storage.ClientStorage](a)
	o.indexer = app.MustComponent[dependencies.SpaceIndexer](a)
	o.delController = app.MustComponent[deletioncontroller.DeletionController](a)
	o.spaceLoader = app.MustComponent[spacecore.SpaceCoreService](a)
	o.ctx, o.cancel = context.WithCancel(context.Background())
	return nil
}

func (o *spaceOffloader) Name() (name string) {
	return CName
}

func (o *spaceOffloader) Run(ctx context.Context) (err error) {
	// also after Close, through the app's stop, until the space builder loads the space again: a
	// space loaded on a peer's request while its data is removed, or after, would sync a space that
	// is gone for as long as the app runs
	o.spaceLoader.ForbidLoad(o.status.SpaceId())
	localStatus := o.status.GetLocalStatus()
	o.delController.AddSpaceToDelete(o.status.SpaceId())
	if localStatus == spaceinfo.LocalStatusMissing {
		o.offloadedBefore = true
		// a version that offloaded the space kept the backups of its corrupted storage
		if err := removeStorageBackups(o.storageService, o.status.SpaceId()); err != nil {
			log.Warn("remove storage backups of an offloaded space", zap.String("spaceId", o.status.SpaceId()), zap.Error(err))
		}
	}
	o.offloading = newOffloadingSpace(o.ctx, o.status.SpaceId(), o)
	return nil
}

func (o *spaceOffloader) Close(ctx context.Context) (err error) {
	o.cancel()
	ol := o.offloading
	if ol != nil {
		<-ol.loadCh
	}
	return nil
}

func (o *spaceOffloader) CanTransition(next mode.Mode) bool {
	return false
}

func (o *spaceOffloader) onOffload(id string, offloadErr error) {
	if offloadErr != nil {
		log.Warn("offload error", zap.Error(offloadErr), zap.String("spaceId", id))
		return
	}
	if !o.offloadedBefore {
		if err := o.status.SetLocalStatus(spaceinfo.LocalStatusMissing); err != nil {
			log.Debug("set status error", zap.Error(err), zap.String("spaceId", id))
		}
	}
	o.offloaded.Store(true)
}

func (o *spaceOffloader) WaitOffload(ctx context.Context) (err error) {
	if o.offloaded.Load() {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.offloading.loadCh:
		return o.offloading.loadErr
	}
}

func (o *spaceOffloader) offload(ctx context.Context, id string) (err error) {
	// the timeout bounds the waits for a load or another close of the space to end and for the
	// storage's lock, not the close of the space itself; the file cleanup below gets ctx
	lockCtx, cancel := context.WithTimeout(ctx, deleteStorageLockTimeout)
	if o.offloadedBefore {
		defer cancel()
		// a peer's request at this start may have loaded the space before Run forbade loading it.
		// Not when loading it is allowed again by now: a one-to-one chat created again with the same
		// identity
		if !o.spaceLoader.IsLoadForbidden(id) {
			return nil
		}
		if err = o.spaceLoader.CloseSpace(lockCtx, id); err != nil && !isNotLoaded(err) {
			return fmt.Errorf("close space: %w", err)
		}
		return nil
	}
	// a peer's request may have loaded the space before Run forbade loading it, and it holds the
	// storage
	if err = o.spaceLoader.CloseSpace(lockCtx, id); err != nil && !isNotLoaded(err) {
		cancel()
		return fmt.Errorf("close space: %w", err)
	}
	err = o.storageService.DeleteSpaceStorage(lockCtx, id)
	cancel()
	if err != nil {
		return
	}
	// The space is left or removed: a backup of its storage, moved aside when it was found corrupted
	// for the space to be fetched again, is of no use any more. A backup that can't be deleted holds
	// back nothing else; the start after the offload tries again.
	if err = removeStorageBackups(o.storageService, id); err != nil {
		log.Warn("remove storage backups of an offloaded space", zap.String("spaceId", id), zap.Error(err))
	}
	_, _, err = o.fileOffloader.FileSpaceOffload(ctx, id, true)
	if err != nil {
		return err
	}
	return o.indexer.RemoveIndexes(id)
}

// storageBackups lists and deletes the backups of corrupted space storage (storage.ClientStorage).
type storageBackups interface {
	ListCorruptedBackups() []storage.CorruptedBackup
	DeleteBackup(backupPath string) error
}

// removeStorageBackups deletes every backup of the space's storage the storage service made: a
// directory named <spaceId>_backup<timestamp>. Another directory that only looks like one (a backup
// the user renamed to keep it, say) stays.
func removeStorageBackups(backups storageBackups, spaceId string) error {
	var errs []error
	for _, backup := range backups.ListCorruptedBackups() {
		if backup.SpaceId != spaceId || !isGeneratedBackupName(filepath.Base(backup.BackupPath), spaceId) {
			continue
		}
		if err := backups.DeleteBackup(backup.BackupPath); err != nil {
			errs = append(errs, fmt.Errorf("delete backup %s: %w", backup.BackupPath, err))
		}
	}
	return errors.Join(errs...)
}

// isGeneratedBackupName reports whether name is <spaceId>_backup<unix seconds> spelled as the storage
// service writes it, the seconds in canonical decimal (no leading zeros).
func isGeneratedBackupName(name, spaceId string) bool {
	timestamp, ok := strings.CutPrefix(name, spaceId+"_backup")
	if !ok {
		return false
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	return err == nil && strconv.FormatInt(seconds, 10) == timestamp
}

// isNotLoaded reports whether err from CloseSpace means there was no space to close: none in the
// cache, or a load that started after ForbidLoad, which the cache drops
func isNotLoaded(err error) bool {
	return errors.Is(err, ocache.ErrNotExists) || errors.Is(err, spacecore.ErrSpaceOffloaded)
}
