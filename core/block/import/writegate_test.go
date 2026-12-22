package importer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/import/common"
	"github.com/anyproto/anytype-heart/core/block/import/common/mock_common"
	"github.com/anyproto/anytype-heart/core/block/import/common/objectcreator/mock_objectcreator"
	"github.com/anyproto/anytype-heart/core/block/import/common/objectid/mock_objectid"
	"github.com/anyproto/anytype-heart/core/block/import/web"
	"github.com/anyproto/anytype-heart/core/block/process"
	"github.com/anyproto/anytype-heart/core/domain/objectorigin"
	"github.com/anyproto/anytype-heart/core/files/filesync/mock_filesync"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/mock_space"
)

const importSpaceId = "space1"

// refusedGrants are grants under which the coordinator has refused the account's sync
// writes to the space of the import.
func refusedGrants(t *testing.T) syncgrants.Service {
	grants := syncgrantstest.New(t)
	grants.SetWritable(authproto.Permission_SyncWrite, importSpaceId, false)
	grants.SetRefused(authproto.Permission_SyncWrite, importSpaceId, true)
	return grants
}

// spacesWithGate is a space service whose spaces answer gate when asked for their write gate.
func spacesWithGate(t *testing.T, gate error) space.Service {
	spc := mock_clientspace.NewMockSpace(t)
	spc.EXPECT().WriteGate().Return(gate)
	spaces := mock_space.NewMockService(t)
	spaces.EXPECT().Get(mock.Anything, importSpaceId).Return(spc, nil)
	return spaces
}

// openDeps are the dependencies of an import while nothing is refused: the space of the
// import is not looked up before the import begins, as it never was.
func openDeps(t *testing.T) *Dependencies {
	return &Dependencies{grants: syncgrants.Nop{}}
}

// lockedDeps are the dependencies of an import into a space that waits for a write grant.
func lockedDeps(t *testing.T) *Dependencies {
	return &Dependencies{grants: refusedGrants(t), spaceService: spacesWithGate(t, syncgrants.ErrWriteGrantRequired)}
}

func lockedImportRequest() *ImportRequest {
	return &ImportRequest{
		RpcObjectImportRequest: &pb.RpcObjectImportRequest{
			Params:     &pb.RpcObjectImportRequestParamsOfPbParams{PbParams: &pb.RpcObjectImportRequestPbParams{Path: []string{"test"}}},
			SpaceId:    importSpaceId,
			NoProgress: true,
		},
		Origin: objectorigin.Import(model.Import_Notion),
		IsSync: true,
	}
}

func TestImport_IntoAGrantLockedSpace(t *testing.T) {
	t.Run("locked: no snapshot is converted and no object is created", func(t *testing.T) {
		// given: a converter and a creator that take no call
		i := Import{deps: lockedDeps(t)}
		i.deps.converters = map[string]common.Converter{"Notion": mock_common.NewMockConverter(t)}
		i.deps.objectCreator = mock_objectcreator.NewMockService(t)
		i.deps.idProvider = mock_objectid.NewMockIdAndKeyProvider(t)
		// a file sync that takes no call: the import made no file event and clears none
		fileSync := mock_filesync.NewMockFileSync(t)
		i.deps.fileSync = fileSync

		// when
		res := i.Import(context.Background(), lockedImportRequest())

		// then
		require.ErrorIs(t, res.Err, syncgrants.ErrWriteGrantRequired)
		require.ErrorIs(t, res.Err, list.ErrInsufficientPermissions)
		require.ErrorIs(t, res.Err, ErrImportNotStarted)
		assert.Equal(t, model.Import_INSUFFICIENT_PERMISSIONS, common.GetImportNotificationErrorCode(res.Err))
		assert.Zero(t, res.ObjectsCount)
	})

	t.Run("locked: a web import parses nothing", func(t *testing.T) {
		// given
		i := Import{deps: lockedDeps(t)}
		i.deps.converters = map[string]common.Converter{web.Name: mock_common.NewMockConverter(t)}
		req := lockedImportRequest()
		req.Progress = process.NewNoOp()

		// when
		_, _, err := i.ImportWeb(context.Background(), req)

		// then
		require.ErrorIs(t, err, syncgrants.ErrWriteGrantRequired)
	})

	converterFails := func(t *testing.T, i *Import) {
		converter := mock_common.NewMockConverter(t)
		converterErr := common.NewError(0)
		converterErr.Add(errors.New("converter error"))
		converter.EXPECT().GetSnapshots(mock.Anything, mock.Anything, mock.Anything).Return(nil, converterErr).Once()
		i.deps.converters = map[string]common.Converter{"Notion": converter}
		fileSync := mock_filesync.NewMockFileSync(t)
		fileSync.EXPECT().ClearImportEvents().Return().Once()
		i.deps.fileSync = fileSync
	}

	t.Run("refused, but the space is not locked (its owner, a one-to-one space): the import goes on", func(t *testing.T) {
		// given
		i := Import{deps: &Dependencies{grants: refusedGrants(t), spaceService: spacesWithGate(t, nil)}}
		converterFails(t, &i)

		// when
		res := i.Import(context.Background(), lockedImportRequest())

		// then
		require.Error(t, res.Err)
		assert.Contains(t, res.Err.Error(), "converter error")
	})

	t.Run("nothing is refused (not enforced, a lapsed receipt): the space is not looked up", func(t *testing.T) {
		// given: a space service that takes no call; a lookup could wait for a space that is
		// not here, and an import never waited for one before it began
		lapsed := syncgrantstest.New(t)
		lapsed.SetWritable(authproto.Permission_SyncWrite, importSpaceId, false)
		for name, grants := range map[string]syncgrants.Service{
			"not enforced":     syncgrantstest.New(t),
			"a lapsed receipt": lapsed,
			"no grants":        syncgrants.Nop{},
		} {
			i := Import{deps: &Dependencies{grants: grants, spaceService: mock_space.NewMockService(t)}}
			converterFails(t, &i)

			// when
			res := i.Import(context.Background(), lockedImportRequest())

			// then
			require.Error(t, res.Err, name)
			assert.Contains(t, res.Err.Error(), "converter error", name)
		}
	})

	t.Run("nothing is refused (not enforced, a lapsed receipt): a web import goes on to parse, and the space is not looked up", func(t *testing.T) {
		lapsed := syncgrantstest.New(t)
		lapsed.SetWritable(authproto.Permission_SyncWrite, importSpaceId, false)
		for name, grants := range map[string]syncgrants.Service{
			"not enforced":     syncgrantstest.New(t),
			"a lapsed receipt": lapsed,
		} {
			// given: a space service that takes no call, and a converter that is asked once
			i := Import{deps: &Dependencies{grants: grants, spaceService: mock_space.NewMockService(t)}}
			converter := mock_common.NewMockConverter(t)
			converterErr := common.NewError(0)
			converterErr.Add(errors.New("converter error"))
			converter.EXPECT().GetSnapshots(mock.Anything, mock.Anything, mock.Anything).Return(nil, converterErr).Once()
			i.deps.converters = map[string]common.Converter{web.Name: converter}
			req := lockedImportRequest()
			req.Progress = process.NewNoOp()

			// when
			_, _, err := i.ImportWeb(context.Background(), req)

			// then
			require.Error(t, err, name)
			assert.Contains(t, err.Error(), "converter error", name)
		}
	})

	t.Run("refused and the space cannot be got: nothing is converted", func(t *testing.T) {
		// given: a converter that takes no call
		errSpace := errors.New("the space is not here")
		spaces := mock_space.NewMockService(t)
		spaces.EXPECT().Get(mock.Anything, importSpaceId).Return(nil, errSpace)
		i := Import{deps: &Dependencies{grants: refusedGrants(t), spaceService: spaces}}
		i.deps.converters = map[string]common.Converter{"Notion": mock_common.NewMockConverter(t)}
		// a file sync that takes no call: the import made no file event and clears none
		fileSync := mock_filesync.NewMockFileSync(t)
		i.deps.fileSync = fileSync

		// when
		res := i.Import(context.Background(), lockedImportRequest())

		// then
		require.ErrorIs(t, res.Err, errSpace)
		require.ErrorIs(t, res.Err, ErrImportNotStarted)
	})

	t.Run("refused and the import is canceled while the space is looked up: nothing is converted", func(t *testing.T) {
		// given: a space that does not come, and a converter that takes no call
		looking := make(chan struct{})
		spaces := mock_space.NewMockService(t)
		spaces.EXPECT().Get(mock.Anything, importSpaceId).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			close(looking)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		i := Import{deps: &Dependencies{grants: refusedGrants(t), spaceService: spaces}}
		i.deps.converters = map[string]common.Converter{"Notion": mock_common.NewMockConverter(t)}
		// a file sync that takes no call: the import made no file event and clears none
		fileSync := mock_filesync.NewMockFileSync(t)
		i.deps.fileSync = fileSync
		req := lockedImportRequest()
		req.Progress = process.NewProgress(&pb.ModelProcessMessageOfImport{Import: &pb.ModelProcessImport{}})
		done := make(chan *ImportResponse, 1)

		// when
		go func() { done <- i.Import(context.Background(), req) }()
		<-looking
		require.NoError(t, req.Progress.Cancel())

		// then
		select {
		case res := <-done:
			require.ErrorIs(t, res.Err, common.ErrCancel)
		case <-time.After(10 * time.Second):
			t.Fatal("the import did not end when it was canceled")
		}
	})

	t.Run("refused and the caller stops waiting while the space is looked up: nothing is converted", func(t *testing.T) {
		// given
		ctx, cancel := context.WithCancel(context.Background())
		spaces := mock_space.NewMockService(t)
		spaces.EXPECT().Get(mock.Anything, importSpaceId).RunAndReturn(func(ctx context.Context, _ string) (clientspace.Space, error) {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		})
		i := Import{deps: &Dependencies{grants: refusedGrants(t), spaceService: spaces}}
		i.deps.converters = map[string]common.Converter{"Notion": mock_common.NewMockConverter(t)}
		// a file sync that takes no call: the import made no file event and clears none
		fileSync := mock_filesync.NewMockFileSync(t)
		i.deps.fileSync = fileSync

		// when
		res := i.Import(ctx, lockedImportRequest())

		// then
		require.ErrorIs(t, res.Err, context.Canceled)
	})
}
