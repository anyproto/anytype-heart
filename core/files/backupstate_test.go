package files

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/filestorage/rpcstore"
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
