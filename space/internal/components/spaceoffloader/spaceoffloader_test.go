package spaceoffloader

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/anyproto/any-sync/app/ocache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/space/deletioncontroller/mock_deletioncontroller"
	"github.com/anyproto/anytype-heart/space/internal/components/dependencies/mock_dependencies"
	"github.com/anyproto/anytype-heart/space/internal/components/spacestatus/mock_spacestatus"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/mock_storage"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

type fileOffloaderStub struct {
	offloaded    []string
	ctxErrs      []error
	hasDeadlines []bool
	record       func(string)
}

func (f *fileOffloaderStub) FileSpaceOffload(ctx context.Context, spaceId string, _ bool) (int, uint64, error) {
	f.offloaded = append(f.offloaded, spaceId)
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	_, hasDeadline := ctx.Deadline()
	f.hasDeadlines = append(f.hasDeadlines, hasDeadline)
	if f.record != nil {
		f.record("offload files")
	}
	return 0, 0, nil
}

type spaceLoaderStub struct {
	forbidden map[string]bool
	closeErr  error
	closed    []string
	record    func(string)
}

func newSpaceLoaderStub() *spaceLoaderStub {
	return &spaceLoaderStub{forbidden: map[string]bool{}}
}

func (s *spaceLoaderStub) ForbidLoad(id string) {
	if s.record != nil {
		s.record("forbid load")
	}
	s.forbidden[id] = true
}

func (s *spaceLoaderStub) IsLoadForbidden(id string) bool { return s.forbidden[id] }

func (s *spaceLoaderStub) CloseSpace(_ context.Context, id string) error {
	if s.record != nil {
		s.record("close space")
	}
	if s.closeErr != nil {
		return s.closeErr
	}
	s.closed = append(s.closed, id)
	return nil
}

// backups lists two backups of space1's corrupted storage the storage service made, one the user
// renamed to keep, and one of space2's
var backups = []storage.CorruptedBackup{
	{SpaceId: "space1", BackupPath: "/spacestore/space1_backup1"},
	{SpaceId: "space2", BackupPath: "/spacestore/space2_backup1"},
	{SpaceId: "space1", BackupPath: "/spacestore/space1_backup_keep"},
	{SpaceId: "space1", BackupPath: "/spacestore/space1_backup01"}, // not as the writer spells it
	{SpaceId: "space1", BackupPath: "/spacestore/space1_backup2"},
}

func TestOffloadRemovesTheStorageBackupsOfTheSpace(t *testing.T) {
	// given
	ctx := context.Background()
	clientStorage := mock_storage.NewMockClientStorage(t)
	indexer := mock_dependencies.NewMockSpaceIndexer(t)
	var calls []string
	record := func(call string) { calls = append(calls, call) }
	files := &fileOffloaderStub{record: record}
	loader := newSpaceLoaderStub()
	loader.record = record
	o := &spaceOffloader{storageService: clientStorage, indexer: indexer, fileOffloader: files, spaceLoader: loader}
	var storageDeadline bool
	clientStorage.EXPECT().DeleteSpaceStorage(mock.Anything, "space1").RunAndReturn(func(ctx context.Context, _ string) error {
		_, storageDeadline = ctx.Deadline()
		record("delete storage")
		return nil
	})
	clientStorage.EXPECT().ListCorruptedBackups().Return(backups)
	clientStorage.EXPECT().DeleteBackup(mock.Anything).RunAndReturn(func(path string) error {
		record("delete " + path)
		return nil
	})
	indexer.EXPECT().RemoveIndexes("space1").RunAndReturn(func(string) error {
		record("remove indexes")
		return nil
	})

	// when
	err := o.offload(ctx, "space1")

	// then: the space is closed before its storage goes; the space's generated backups go after its
	// storage; the renamed one and the other space's stay; the files are offloaded with a live
	// context, the indexes go last
	require.NoError(t, err)
	assert.Equal(t, []string{
		"close space",
		"delete storage",
		"delete /spacestore/space1_backup1",
		"delete /spacestore/space1_backup2",
		"offload files",
		"remove indexes",
	}, calls)
	assert.Equal(t, []string{"space1"}, loader.closed)
	assert.Equal(t, []string{"space1"}, files.offloaded)
	assert.Equal(t, []error{nil}, files.ctxErrs)
	// the timeout bounds the waits for the space's cache entry and for the storage lock, not the file
	// cleanup
	assert.True(t, storageDeadline)
	assert.Equal(t, []bool{false}, files.hasDeadlines)
}

func TestOffloadGoesOnWhenABackupCannotBeDeleted(t *testing.T) {
	// given: a backup that cannot be deleted (no permission, say)
	clientStorage := mock_storage.NewMockClientStorage(t)
	indexer := mock_dependencies.NewMockSpaceIndexer(t)
	files := &fileOffloaderStub{}
	o := &spaceOffloader{storageService: clientStorage, indexer: indexer, fileOffloader: files, spaceLoader: newSpaceLoaderStub()}
	clientStorage.EXPECT().DeleteSpaceStorage(mock.Anything, "space1").Return(nil)
	clientStorage.EXPECT().ListCorruptedBackups().Return(backups)
	clientStorage.EXPECT().DeleteBackup("/spacestore/space1_backup1").Return(errors.New("permission denied"))
	clientStorage.EXPECT().DeleteBackup("/spacestore/space1_backup2").Return(nil)
	indexer.EXPECT().RemoveIndexes("space1").Return(nil)

	// when
	err := o.offload(context.Background(), "space1")

	// then: the offload completes; the backup is tried again at the next start
	require.NoError(t, err)
	assert.Equal(t, []string{"space1"}, files.offloaded)
}

func TestRunOfAnOffloadedSpaceRemovesItsStorageBackups(t *testing.T) {
	// given: a space a version that kept the backups offloaded
	clientStorage := mock_storage.NewMockClientStorage(t)
	status := mock_spacestatus.NewMockSpaceStatus(t)
	deletion := mock_deletioncontroller.NewMockDeletionController(t)
	loader := newSpaceLoaderStub()
	o := &spaceOffloader{storageService: clientStorage, status: status, delController: deletion, spaceLoader: loader}
	o.ctx, o.cancel = context.WithCancel(context.Background())
	status.EXPECT().GetLocalStatus().Return(spaceinfo.LocalStatusMissing)
	status.EXPECT().SpaceId().Return("space1")
	deletion.EXPECT().AddSpaceToDelete("space1").Return()
	clientStorage.EXPECT().ListCorruptedBackups().Return(backups)
	var deleted []string
	clientStorage.EXPECT().DeleteBackup(mock.Anything).RunAndReturn(func(path string) error {
		deleted = append(deleted, path)
		return nil
	})

	// when
	require.NoError(t, o.Run(context.Background()))
	require.NoError(t, o.WaitOffload(context.Background()))

	// then: the backups go; the status is not written again
	assert.True(t, o.offloaded.Load())
	assert.Equal(t, []string{"/spacestore/space1_backup1", "/spacestore/space1_backup2"}, deleted)
	require.NoError(t, o.Close(context.Background()))
}

func TestOffloadGoesOnWhenTheSpaceIsNotLoaded(t *testing.T) {
	// given: the space was closed when the space left the loading mode, nothing loaded it since
	clientStorage := mock_storage.NewMockClientStorage(t)
	indexer := mock_dependencies.NewMockSpaceIndexer(t)
	files := &fileOffloaderStub{}
	loader := newSpaceLoaderStub()
	loader.closeErr = ocache.ErrNotExists
	o := &spaceOffloader{storageService: clientStorage, indexer: indexer, fileOffloader: files, spaceLoader: loader}
	clientStorage.EXPECT().DeleteSpaceStorage(mock.Anything, "space1").Return(nil)
	clientStorage.EXPECT().ListCorruptedBackups().Return(nil)
	indexer.EXPECT().RemoveIndexes("space1").Return(nil)

	// when
	err := o.offload(context.Background(), "space1")

	// then
	require.NoError(t, err)
	assert.Equal(t, []string{"space1"}, files.offloaded)
}

func TestOffloadKeepsTheStorageWhenTheSpaceDoesNotClose(t *testing.T) {
	// given: a peer's request is loading the space, and the load outlasts the wait
	clientStorage := mock_storage.NewMockClientStorage(t)
	loader := newSpaceLoaderStub()
	loader.closeErr = context.DeadlineExceeded
	o := &spaceOffloader{storageService: clientStorage, spaceLoader: loader}

	// when
	err := o.offload(context.Background(), "space1")

	// then: the storage the space holds is not deleted under it; the next try closes it
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestOffloadGoesOnWhenALoadWasRefused(t *testing.T) {
	// given: a peer's request started a load after Run forbade it, and the close waited for its refusal
	clientStorage := mock_storage.NewMockClientStorage(t)
	indexer := mock_dependencies.NewMockSpaceIndexer(t)
	files := &fileOffloaderStub{}
	loader := newSpaceLoaderStub()
	loader.closeErr = fmt.Errorf("load space: %w", spacecore.ErrSpaceOffloaded)
	o := &spaceOffloader{storageService: clientStorage, indexer: indexer, fileOffloader: files, spaceLoader: loader}
	clientStorage.EXPECT().DeleteSpaceStorage(mock.Anything, "space1").Return(nil)
	clientStorage.EXPECT().ListCorruptedBackups().Return(nil)
	indexer.EXPECT().RemoveIndexes("space1").Return(nil)

	// when
	err := o.offload(context.Background(), "space1")

	// then: the storage goes on the first try
	require.NoError(t, err)
	assert.Equal(t, []string{"space1"}, files.offloaded)
}

func TestRunOfAnOffloadedSpace(t *testing.T) {
	for _, tc := range []struct {
		name         string
		allowedAgain bool
		wantClosed   []string
	}{
		// a peer's request at this start may have loaded the space before Run forbade loading it
		{name: "the space is closed", wantClosed: []string{"space1"}},
		// a one-to-one chat created again with the same identity
		{name: "the space is not closed when it may load again", allowedAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given: the local data of the space went with an offload at an earlier start, or a
			// failed load left the space Missing
			clientStorage := mock_storage.NewMockClientStorage(t)
			status := mock_spacestatus.NewMockSpaceStatus(t)
			deletion := mock_deletioncontroller.NewMockDeletionController(t)
			loader := newSpaceLoaderStub()
			o := &spaceOffloader{storageService: clientStorage, status: status, delController: deletion, spaceLoader: loader}
			o.ctx, o.cancel = context.WithCancel(context.Background())
			status.EXPECT().GetLocalStatus().Return(spaceinfo.LocalStatusMissing)
			status.EXPECT().SpaceId().Return("space1")
			deletion.EXPECT().AddSpaceToDelete("space1").Return()
			clientStorage.EXPECT().ListCorruptedBackups().RunAndReturn(func() []storage.CorruptedBackup {
				if tc.allowedAgain {
					delete(loader.forbidden, "space1")
				}
				return nil
			})

			// when
			require.NoError(t, o.Run(context.Background()))
			require.NoError(t, o.WaitOffload(context.Background()))

			// then: the storage, files and indexes, and the status are left as they are (the mock
			// storage fails on any other call)
			assert.Equal(t, tc.wantClosed, loader.closed)
			assert.True(t, o.offloaded.Load())
			require.NoError(t, o.Close(context.Background()))
		})
	}
}

func TestRunOfANewlyDeletedSpace(t *testing.T) {
	// given
	clientStorage := mock_storage.NewMockClientStorage(t)
	status := mock_spacestatus.NewMockSpaceStatus(t)
	deletion := mock_deletioncontroller.NewMockDeletionController(t)
	indexer := mock_dependencies.NewMockSpaceIndexer(t)
	var calls []string
	record := func(call string) { calls = append(calls, call) }
	files := &fileOffloaderStub{record: record}
	loader := newSpaceLoaderStub()
	loader.record = record
	o := &spaceOffloader{storageService: clientStorage, status: status, delController: deletion, indexer: indexer, fileOffloader: files, spaceLoader: loader}
	o.ctx, o.cancel = context.WithCancel(context.Background())
	status.EXPECT().GetLocalStatus().Return(spaceinfo.LocalStatusOk)
	status.EXPECT().SpaceId().Return("space1")
	status.EXPECT().SetLocalStatus(spaceinfo.LocalStatusMissing).Return(nil)
	deletion.EXPECT().AddSpaceToDelete("space1").Return()
	clientStorage.EXPECT().DeleteSpaceStorage(mock.Anything, "space1").RunAndReturn(func(context.Context, string) error {
		record("delete storage")
		return nil
	})
	clientStorage.EXPECT().ListCorruptedBackups().Return(nil)
	indexer.EXPECT().RemoveIndexes("space1").RunAndReturn(func(string) error {
		record("remove indexes")
		return nil
	})

	// when
	require.NoError(t, o.Run(context.Background()))
	require.NoError(t, o.WaitOffload(context.Background()))

	// then: loading is forbidden before the space is closed and its data removed
	assert.Equal(t, []string{"forbid load", "close space", "delete storage", "offload files", "remove indexes"}, calls)
	assert.Equal(t, []string{"space1"}, loader.closed)
	require.NoError(t, o.Close(context.Background()))
}

func TestSpaceDoesNotLoadAfterOffloading(t *testing.T) {
	// given
	clientStorage := mock_storage.NewMockClientStorage(t)
	status := mock_spacestatus.NewMockSpaceStatus(t)
	deletion := mock_deletioncontroller.NewMockDeletionController(t)
	loader := newSpaceLoaderStub()
	o := &spaceOffloader{storageService: clientStorage, status: status, delController: deletion, spaceLoader: loader}
	o.ctx, o.cancel = context.WithCancel(context.Background())
	status.EXPECT().GetLocalStatus().Return(spaceinfo.LocalStatusMissing)
	status.EXPECT().SpaceId().Return("space1")
	deletion.EXPECT().AddSpaceToDelete("space1").Return()
	clientStorage.EXPECT().ListCorruptedBackups().Return(nil)

	// when: the space is offloaded, and the app stops
	require.NoError(t, o.Run(context.Background()))
	require.NoError(t, o.Close(context.Background()))

	// then: it is still not loaded, until the space builder loads it to be used
	assert.Equal(t, map[string]bool{"space1": true}, loader.forbidden)
}
