package adapter

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/block/importv2"
	"github.com/anyproto/anytype-heart/core/block/importv2/runstore"
	"github.com/anyproto/anytype-heart/core/block/process"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

func TestExecute_IntoAGrantLockedSpace(t *testing.T) {
	newRequest := func(t *testing.T, importType model.ImportType) *pb.RpcObjectImportRequest {
		return &pb.RpcObjectImportRequest{
			SpaceId: "space-1", Type: importType, NoProgress: true,
			Params: &pb.RpcObjectImportRequestParamsOfMarkdownParams{
				MarkdownParams: &pb.RpcObjectImportRequestMarkdownParams{Path: []string{t.TempDir()}},
			},
		}
	}

	for name, importType := range map[string]model.ImportType{
		"markdown": model.Import_Markdown,
		"notion":   model.Import_Notion,
	} {
		t.Run("locked: no run begins: "+name, func(t *testing.T) {
			// given: a space that takes no call but the question about its gate, and a
			// service with no engine, no run store and no planner
			spc := mock_clientspace.NewMockSpace(t)
			spc.EXPECT().WriteGate().Return(syncgrants.ErrWriteGrantRequired)
			s := &service{config: &config.Config{}, spaceService: &fakeSpaceGetter{spc: spc}}
			req := newRequest(t, importType)

			// when
			result := s.execute(context.Background(), req, process.NewNoOp())

			// then
			require.ErrorIs(t, result.Err, syncgrants.ErrWriteGrantRequired)
			require.ErrorIs(t, result.Err, list.ErrInsufficientPermissions)
			assert.False(t, result.Suspended)
			assert.False(t, result.Cancelled)
			assert.Zero(t, result.ObjectsCount())
			assert.Equal(t, model.Import_INSUFFICIENT_PERMISSIONS, errorCode(result.Err, req))
		})
	}
}

// The gate of a member's space follows the grants: an import begins while nothing is
// refused, also on a receipt that ended without a renewal.
func TestImport_EntryFollowsTheGrants(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(grants *syncgrantstest.Fixture)
		begins  bool
	}{
		"not enforced": {prepare: func(*syncgrantstest.Fixture) {}, begins: true},
		"a lapsed receipt": {prepare: func(grants *syncgrantstest.Fixture) {
			grants.SetWritable(authproto.Permission_SyncWrite, "space-1", false)
		}, begins: true},
		"refused by the coordinator": {prepare: func(grants *syncgrantstest.Fixture) {
			grants.SetWritable(authproto.Permission_SyncWrite, "space-1", false)
			grants.SetRefused(authproto.Permission_SyncWrite, "space-1", true)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			// given
			fx := newLifecycleFixture(t)
			grants := syncgrantstest.New(t)
			tc.prepare(grants)
			spc := mock_clientspace.NewMockSpace(t)
			spc.EXPECT().WriteGate().RunAndReturn(grants.WriteGate("space-1")).Maybe()
			fx.service.spaceService = &fakeSpaceGetter{spc: spc}
			var began atomic.Bool
			req := fx.script(func(context.Context, importv2.Request, importv2.Converter, clientspace.Space, *runLifecycle, process.Progress) *importv2.Result {
				began.Store(true)
				return &importv2.Result{}
			})

			// when
			fx.service.Import(req)
			fx.waitRuns()

			// then
			assert.Equal(t, tc.begins, began.Load())
			// an import that did not begin leaves the file events of other imports alone
			fileSync := fx.service.fileSync.(*fakeFileSync)
			fileSync.mu.Lock()
			defer fileSync.mu.Unlock()
			if tc.begins {
				assert.Equal(t, 1, fileSync.cleared)
			} else {
				assert.Zero(t, fileSync.cleared)
				assert.Zero(t, fileSync.sent)
			}
		})
	}
}

// A run that a start finds in a space that waits for a write grant is kept as it is: the
// space takes neither the rest of the run nor its cleanup, and none of its attempts is used.
func TestSweep_RunInAGrantLockedSpace(t *testing.T) {
	t.Run("a locked space is not available to the sweep, an open one is", func(t *testing.T) {
		// given
		locked := mock_clientspace.NewMockSpace(t)
		locked.EXPECT().WriteGate().Return(syncgrants.ErrWriteGrantRequired)

		// when / then
		assert.Equal(t, spaceUnknown, (&service{spaceService: &fakeSpaceGetter{spc: locked}}).probeSpace(context.Background(), "space-1"))
		assert.Equal(t, spaceOK, (&service{spaceService: &fakeSpaceGetter{spc: openSpace(t)}}).probeSpace(context.Background(), "space-1"))
	})

	t.Run("its run keeps its directory and its attempts, whatever state it is in", func(t *testing.T) {
		for _, state := range []runstore.State{runstore.StateRunning, runstore.StateSuspended, runstore.StateMaterializing} {
			// given
			root := t.TempDir()
			dir := makeRun(t, root, "locked", state, true)
			deleter := &sweepDeleter{}
			locked := mock_clientspace.NewMockSpace(t)
			locked.EXPECT().WriteGate().Return(syncgrants.ErrWriteGrantRequired)
			s := &service{spaceService: &fakeSpaceGetter{spc: locked}}
			var resumed resumeFn = func(context.Context, *runstore.Store, runstore.Manifest) sweepOutcome {
				t.Error("the run was resumed")
				return sweepOutcome{}
			}

			// when
			outcomes := sweepRuns(context.Background(), root, deleter, s.probeSpace, resumed, resumed)

			// then
			require.Len(t, outcomes, 1, state)
			assert.Equal(t, sweepSkippedSpaceUnavailable, outcomes[0].Action, state)
			assert.Empty(t, deleter.deleted, state)
			require.DirExists(t, dir, state)
			store, err := runstore.Open(context.Background(), dir)
			require.NoError(t, err)
			manifest, err := store.Manifest(context.Background())
			require.NoError(t, store.Close())
			require.NoError(t, err)
			assert.Equal(t, state, manifest.State, state)
			assert.Zero(t, manifest.ResumeAttempts, state)
			assert.Zero(t, manifest.CrawlResumeAttempts, state)
		}
	})
}

// Only a refusal for want of a write grant is an import that did not start. Any other
// failure of the space ends the import as it always did, the file events cleared with it.
func TestImport_FileEventsOfAnImportThatDoesNotBegin(t *testing.T) {
	events := func(fx *lifecycleFixture) (sent, cleared int) {
		fileSync := fx.service.fileSync.(*fakeFileSync)
		fileSync.mu.Lock()
		defer fileSync.mu.Unlock()
		return fileSync.sent, fileSync.cleared
	}
	noRun := func(context.Context, importv2.Request, importv2.Converter, clientspace.Space, *runLifecycle, process.Progress) *importv2.Result {
		t.Error("a run began")
		return &importv2.Result{}
	}

	t.Run("a space that cannot be got: the events left by earlier imports are cleared, none is sent", func(t *testing.T) {
		// given
		fx := newLifecycleFixture(t)
		fx.service.spaceService = &fakeSpaceGetter{err: errors.New("the space is not here")}
		req := fx.script(noRun)

		// when
		fx.service.Import(req)
		fx.waitRuns()

		// then
		sent, cleared := events(fx)
		assert.Zero(t, sent)
		assert.Equal(t, 1, cleared)
		assert.Equal(t, 1, fx.finishEvents())
	})

	t.Run("a locked space: the events of other imports stay", func(t *testing.T) {
		// given
		fx := newLifecycleFixture(t)
		locked := mock_clientspace.NewMockSpace(t)
		locked.EXPECT().WriteGate().Return(syncgrants.ErrWriteGrantRequired)
		fx.service.spaceService = &fakeSpaceGetter{spc: locked}
		req := fx.script(noRun)

		// when
		fx.service.Import(req)
		fx.waitRuns()

		// then
		sent, cleared := events(fx)
		assert.Zero(t, sent)
		assert.Zero(t, cleared)
		assert.Equal(t, 1, fx.finishEvents())
	})

	t.Run("a locked space while the account is closed: the import is suspended, and tells nothing", func(t *testing.T) {
		// given
		fx := newLifecycleFixture(t)
		locked := mock_clientspace.NewMockSpace(t)
		locked.EXPECT().WriteGate().Return(syncgrants.ErrWriteGrantRequired)
		fx.service.spaceService = &fakeSpaceGetter{spc: locked}
		req := fx.script(noRun)
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(importv2.ErrSuspended)

		// when
		result := fx.service.execute(ctx, req, process.NewNoOp())
		fx.service.settleRun(req, process.NewNoOp(), result)

		// then: no insufficient-permissions answer, no finish, and the events stay
		assert.True(t, result.Suspended)
		assert.True(t, result.NotStarted)
		assert.NotEqual(t, model.Import_INSUFFICIENT_PERMISSIONS, errorCode(result.Err, req))
		sent, cleared := events(fx)
		assert.Zero(t, sent)
		assert.Zero(t, cleared)
		assert.Zero(t, fx.finishEvents())
	})

	t.Run("a locked space while the user gives the import up: cancelled, finished, and the events stay", func(t *testing.T) {
		// given
		fx := newLifecycleFixture(t)
		locked := mock_clientspace.NewMockSpace(t)
		locked.EXPECT().WriteGate().Return(syncgrants.ErrWriteGrantRequired)
		fx.service.spaceService = &fakeSpaceGetter{spc: locked}
		req := fx.script(noRun)
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(nil)

		// when
		result := fx.service.execute(ctx, req, process.NewNoOp())
		fx.service.settleRun(req, process.NewNoOp(), result)

		// then: the answer is the cancellation, not the refusal; the import is finished
		// for the client, and the events of other imports are not this one's to clear
		assert.True(t, result.Cancelled)
		assert.False(t, result.Suspended)
		assert.True(t, result.NotStarted)
		assert.Equal(t, model.Import_IMPORT_IS_CANCELED, errorCode(result.Err, req))
		sent, cleared := events(fx)
		assert.Zero(t, sent)
		assert.Zero(t, cleared)
		assert.Equal(t, 1, fx.finishEvents())
	})
}
