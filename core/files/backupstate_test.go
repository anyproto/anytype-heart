package files

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/filestorage/rpcstore"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pkg/lib/crypto/symmetric"
	"github.com/anyproto/anytype-heart/pkg/lib/mill"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/storage"
)

// readerRecorder is a file service that records the backup state the block
// reads of a content reader would see.
type readerRecorder struct {
	Service
	states []rpcstore.BackupState
}

func (r *readerRecorder) GetContentReader(ctx context.Context, _ string, _ string, _ string) (symmetric.ReadSeekCloser, error) {
	r.states = append(r.states, rpcstore.BackupStateFromContext(ctx))
	return nil, nil
}

func TestReadersCarryTheBackupState(t *testing.T) {
	id := domain.FullFileId{SpaceId: "space", FileId: "file"}
	variants := []*storage.FileInfo{{Mill: mill.BlobId, Hash: "hash"}}

	t.Run("a file built without a state reads as unknown", func(t *testing.T) {
		// given
		service := &readerRecorder{}
		f, err := NewFile(service, id, variants)
		require.NoError(t, err)
		want := []rpcstore.BackupState{rpcstore.BackupUnknown}

		// when
		_, err = f.Reader(context.Background())

		// then
		require.NoError(t, err)
		assert.Equal(t, want, service.states)
	})
	t.Run("a file carries the state of its file object", func(t *testing.T) {
		// given
		service := &readerRecorder{}
		f, err := NewFile(service, id, variants, WithBackupState(rpcstore.NotBackedUp))
		require.NoError(t, err)
		want := []rpcstore.BackupState{rpcstore.NotBackedUp}

		// when
		_, err = f.Reader(context.Background())

		// then
		require.NoError(t, err)
		assert.Equal(t, want, service.states)
	})
	t.Run("the variants of an image carry it too", func(t *testing.T) {
		// given
		service := &readerRecorder{}
		img := NewImage(service, id, variants, WithBackupState(rpcstore.NotBackedUp))
		want := []rpcstore.BackupState{rpcstore.NotBackedUp, rpcstore.NotBackedUp}

		// when
		original, err := img.GetOriginalFile()
		require.NoError(t, err)
		_, err = original.Reader(context.Background())
		require.NoError(t, err)
		forWidth, err := img.GetFileForWidth(100)
		require.NoError(t, err)
		_, err = forWidth.Reader(context.Background())

		// then
		require.NoError(t, err)
		assert.Equal(t, want, service.states)
	})
}

// The read of a file's variants, while its object is initialized or
// indexed, carries the object's backup status like the readers do: a file
// that is not backed up and has no indexed variants is on an own device.
func TestContextWithBackupStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		status filesyncstatus.Status
		want   rpcstore.BackupState
	}{
		"queued for upload": {filesyncstatus.Queued, rpcstore.NotBackedUp},
		"uploading":         {filesyncstatus.Syncing, rpcstore.NotBackedUp},
		"over the limit":    {filesyncstatus.Limited, rpcstore.NotBackedUp},
		"uploaded":          {filesyncstatus.Synced, rpcstore.BackedUp},
		"no status":         {filesyncstatus.Unknown, rpcstore.BackupUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			// when
			ctx := ContextWithBackupStatus(context.Background(), tc.status)

			// then
			assert.Equal(t, tc.want, rpcstore.BackupStateFromContext(ctx))
		})
	}
}
