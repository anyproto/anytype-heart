package block

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver/mock_idresolver"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/fileuploader"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
)

const gateSpaceId = "space1"

// What the handlers call after their entry check asks nobody: these are also the steps of
// operations that have begun (an import's uploads and its cleanup, the cleanup after a
// deleted message), and what has begun is finished.
func TestService_BodiesAskNobody(t *testing.T) {
	ctx := context.Background()
	errStopped := errors.New("stopped by the test")
	// a space service that takes no call: nothing looks the space up to ask it
	locked := func(t *testing.T) *Service {
		return &Service{spaceService: mock_space.NewMockService(t)}
	}
	uploads := func(t *testing.T) fileuploader.Service {
		uploader := fileuploader.NewMockUploader(t)
		uploader.EXPECT().SetStyle(mock.Anything).Return(uploader).Maybe()
		uploader.EXPECT().SetAdditionalDetails(mock.Anything).Return(uploader).Maybe()
		uploader.EXPECT().SetFile(mock.Anything).Return(uploader).Maybe()
		uploader.EXPECT().SetPreloadId("preload1").Return(uploader).Maybe()
		uploader.EXPECT().Upload(mock.Anything).Return(fileuploader.UploadResult{Err: errStopped}).Maybe()
		uploader.EXPECT().Preload(mock.Anything).Return("", errStopped).Maybe()
		service := fileuploader.NewMockService(t)
		service.EXPECT().NewUploader(gateSpaceId, mock.Anything).Return(uploader).Once()
		return service
	}
	request := func(preloadOnly bool) FileUploadRequest {
		return FileUploadRequest{RpcFileUploadRequest: pb.RpcFileUploadRequest{LocalPath: "/tmp/file.txt", PreloadOnly: preloadOnly}}
	}

	t.Run("UploadFile", func(t *testing.T) {
		s := locked(t)
		s.fileUploaderService = uploads(t)
		_, _, _, err := s.UploadFile(ctx, gateSpaceId, request(false))
		require.ErrorIs(t, err, errStopped)
	})
	t.Run("PreloadFile", func(t *testing.T) {
		s := locked(t)
		s.fileUploaderService = uploads(t)
		_, _, err := s.PreloadFile(ctx, gateSpaceId, request(true))
		require.ErrorIs(t, err, errStopped)
	})
	t.Run("CreateObjectFromPreloadedFile", func(t *testing.T) {
		s := locked(t)
		s.fileUploaderService = uploads(t)
		_, _, _, err := s.CreateObjectFromPreloadedFile(ctx, gateSpaceId, "preload1", request(false))
		require.ErrorIs(t, err, errStopped)
	})
	t.Run("DropFiles", func(t *testing.T) {
		s := locked(t)
		req := pb.RpcFileDropRequest{SpaceId: gateSpaceId, LocalFilePaths: []string{"/tmp/file.txt"}}
		service := fileuploader.NewMockService(t)
		service.EXPECT().DropFiles(req).Return(1, nil).Once()
		s.fileUploaderService = service
		count, err := s.DropFiles(req)
		require.NoError(t, err)
		assert.Equal(t, 1, count)
	})
	t.Run("DeleteObjectByFullID", func(t *testing.T) {
		// given: a space that takes no question about its gate
		spc := mock_clientspace.NewMockSpace(t)
		spc.EXPECT().Do("object1", mock.Anything).Return(errStopped)
		spaces := mock_space.NewMockService(t)
		spaces.EXPECT().Get(mock.Anything, gateSpaceId).Return(spc, nil)
		s := &Service{spaceService: spaces}

		// when / then
		require.ErrorIs(t, s.DeleteObjectByFullID(domain.FullID{SpaceID: gateSpaceId, ObjectID: "object1"}), errStopped)
	})
	t.Run("the deletions of a rollback: each reaches its object and no space is asked", func(t *testing.T) {
		// given: a space that takes no question about its gate, and a resolver for both objects
		spc := mock_clientspace.NewMockSpace(t)
		var reached []string
		spc.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(id string, _ func(smartblock.SmartBlock) error) error {
			reached = append(reached, id)
			return errStopped
		}).Twice()
		spaces := mock_space.NewMockService(t)
		spaces.EXPECT().Get(mock.Anything, gateSpaceId).Return(spc, nil).Twice()
		resolver := mock_idresolver.NewMockResolver(t)
		resolver.EXPECT().ResolveSpaceID(mock.Anything).Return(gateSpaceId, nil).Twice()
		s := &Service{spaceService: spaces, resolver: resolver}

		// when
		require.ErrorIs(t, s.DeleteObject("object1"), errStopped)
		err := s.DeleteObject("object2")

		// then: the second deletion reaches its object, as the first did
		require.ErrorIs(t, err, errStopped)
		assert.Equal(t, []string{"object1", "object2"}, reached)
	})
}
