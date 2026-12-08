package fileobject

import (
	"fmt"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files"
	"github.com/anyproto/anytype-heart/core/files/fileobject/filemodels"
	"github.com/anyproto/anytype-heart/core/files/filestorage/rpcstore"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

var log = logging.Logger("anytype-mw-editor-fileobject")

type FileObject interface {
	GetFile() (files.File, error)
	GetImage() (files.Image, error)
	GetFullFileId() domain.FullFileId
}

type fileObject struct {
	smartblock.SmartBlock
	fileService files.Service
}

func NewFileObject(sb smartblock.SmartBlock, fileService files.Service) FileObject {
	return &fileObject{
		SmartBlock:  sb,
		fileService: fileService,
	}
}

func (f *fileObject) GetFullFileId() domain.FullFileId {
	return domain.FullFileId{
		SpaceId: f.SpaceID(),
		FileId:  domain.FileId(f.Details().GetString(bundle.RelationKeyFileId)),
	}
}

func (f *fileObject) GetFile() (files.File, error) {
	infos, err := filemodels.GetFileInfosFromDetails(f.Details())
	if err != nil {
		return nil, fmt.Errorf("get file infos from details: %w", err)
	}
	return files.NewFile(f.fileService, f.GetFullFileId(), infos, files.WithBackupState(f.backupState()))
}

// backupState reads the file object's backup status for the block reads of
// its file. The status is a synced detail: it starts as Queued when the file
// object is created, only devices of the account that created the file upload
// it and write the later values, and every other device receives them with
// the object's tree. So it can lag behind an upload that just finished.
func (f *fileObject) backupState() rpcstore.BackupState {
	return BackupStateOf(filesyncstatus.Status(f.Details().GetInt64(bundle.RelationKeyFileBackupStatus)))
}

// BackupStateOf maps a file backup status to what it means for reading the
// file's blocks. Unknown and the legacy value say nothing, which reads as
// backed up, the order before own devices existed.
func BackupStateOf(status filesyncstatus.Status) rpcstore.BackupState {
	switch status {
	case filesyncstatus.Synced:
		return rpcstore.BackedUp
	case filesyncstatus.Queued, filesyncstatus.Syncing, filesyncstatus.Limited:
		return rpcstore.NotBackedUp
	case filesyncstatus.Unknown, filesyncstatus.SyncedLegacy:
		return rpcstore.BackupUnknown
	}
	return rpcstore.BackupUnknown
}

func (f *fileObject) GetImage() (files.Image, error) {
	infos, err := filemodels.GetFileInfosFromDetails(f.Details())
	if err != nil {
		return nil, fmt.Errorf("get file infos from details: %w", err)
	}
	return files.NewImage(f.fileService, f.GetFullFileId(), infos, files.WithBackupState(f.backupState())), nil
}
