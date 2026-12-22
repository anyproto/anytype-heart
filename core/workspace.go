package core

import (
	"context"
	"errors"
	"time"

	"github.com/gogo/protobuf/types"

	"github.com/anyproto/anytype-heart/core/anytype/account"
	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/block"
	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/block/detailservice"
	"github.com/anyproto/anytype-heart/core/block/editor"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
)

func (mw *Middleware) WorkspaceCreate(cctx context.Context, req *pb.RpcWorkspaceCreateRequest) *pb.RpcWorkspaceCreateResponse {
	response := func(spaceId string, startingPageId string, code pb.RpcWorkspaceCreateResponseErrorCode, err error) *pb.RpcWorkspaceCreateResponse {
		m := &pb.RpcWorkspaceCreateResponse{SpaceId: spaceId, StartingObjectId: startingPageId, Error: &pb.RpcWorkspaceCreateResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}

		return m
	}

	var (
		spaceId        string
		startingPageId string
	)

	err := mw.doBlockService(func(bs *block.Service) (err error) {
		spaceId, startingPageId, err = bs.CreateWorkspace(cctx, req)
		return err
	})
	if err != nil {
		if errors.Is(err, detailservice.ErrHomepageChangeRestricted) {
			return response("", "", pb.RpcWorkspaceCreateResponseError_BAD_INPUT, err)
		}
		return response("", "", pb.RpcWorkspaceCreateResponseError_UNKNOWN_ERROR, err)
	}

	return response(spaceId, startingPageId, pb.RpcWorkspaceCreateResponseError_NULL, nil)
}

func (mw *Middleware) WorkspaceOpen(cctx context.Context, req *pb.RpcWorkspaceOpenRequest) *pb.RpcWorkspaceOpenResponse {
	// Helper to get backup paths for this space - always called, even on errors
	getBackupPaths := func() []string {
		storageService, err := getService[storage.ClientStorage](mw)
		if err != nil {
			return nil
		}
		var paths []string
		for _, b := range storageService.ListCorruptedBackups() {
			if b.SpaceId == req.SpaceId {
				paths = append(paths, b.BackupPath)
			}
		}
		return paths
	}

	response := func(info *model.AccountInfo, code pb.RpcWorkspaceOpenResponseErrorCode, err error) *pb.RpcWorkspaceOpenResponse {
		m := &pb.RpcWorkspaceOpenResponse{
			Info:                 info,
			CorruptedBackupPaths: getBackupPaths(), // Always included, even on error
			Error:                &pb.RpcWorkspaceOpenResponseError{Code: code},
		}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}
		return m
	}

	techSpaceId := mustService[objectstore.TechSpaceIdProvider](mw).TechSpaceId()
	if req.SpaceId == techSpaceId {
		return response(nil, pb.RpcWorkspaceOpenResponseError_FAILED_TO_LOAD, errors.New("cannot open tech space"))
	}

	ctx, cancel := context.WithTimeout(cctx, time.Second*10)
	defer cancel()
	info, err := mustService[account.Service](mw).GetSpaceInfo(ctx, req.SpaceId)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			cfg := mustService[*config.Config](mw)
			if cfg.IsLocalOnlyMode() {
				return response(nil, pb.RpcWorkspaceOpenResponseError_FAILED_TO_LOAD, errors.New("space is not ready: please try again later"))
			}
			return response(nil, pb.RpcWorkspaceOpenResponseError_FAILED_TO_LOAD, errors.New("space is not ready: check your internet connection and try again later"))
		}
		return response(info, pb.RpcWorkspaceOpenResponseError_UNKNOWN_ERROR, err)
	}

	err = mw.doBlockService(func(bs *block.Service) error {
		// in-memory read: spaceviews are permanently resident in the tech space object
		// cache (SpaceView.TryClose forbids eviction)
		var spaceType model.SpaceType
		err = cache.Do[*editor.SpaceView](bs, info.SpaceViewId, func(sv *editor.SpaceView) error {
			spaceType = sv.GetSpaceDescription().SpaceType
			return nil
		})
		if err != nil {
			return err
		}
		// the lastOpenedDate write competes for the single store write connection (busy
		// during the startup storm); nothing in the response depends on it, so it must
		// not block WorkspaceOpen
		go func() {
			err := cache.Do[*editor.SpaceView](bs, info.SpaceViewId, func(sv *editor.SpaceView) error {
				return sv.UpdateLastOpenedDate()
			})
			if err != nil {
				log.With("spaceViewId", info.SpaceViewId).With("error", err).Warn("failed to update last opened date")
			}
		}()
		if spaceType == model.SpaceType_SpaceTypeOneToOne {
			// migration for existing users
			err = bs.SpaceInitChat(cctx, req.SpaceId, false)
			if err != nil {
				log.With("spaceId", req.SpaceId).With("error", err).Warn("failed to init space level chat")
			}
		}
		return nil
	})

	if err != nil {
		return response(info, pb.RpcWorkspaceOpenResponseError_UNKNOWN_ERROR, err)
	}

	return response(info, pb.RpcWorkspaceOpenResponseError_NULL, nil)
}

func (mw *Middleware) WorkspaceSetInfo(cctx context.Context, req *pb.RpcWorkspaceSetInfoRequest) *pb.RpcWorkspaceSetInfoResponse {
	err := mustService[detailservice.Service](mw).SetSpaceInfo(cctx, req.SpaceId, domain.NewDetailsFromProto(req.Details))
	code := mapErrorCode[pb.RpcWorkspaceSetInfoResponseErrorCode](err)
	return &pb.RpcWorkspaceSetInfoResponse{
		Error: &pb.RpcWorkspaceSetInfoResponseError{
			Description: getErrorDescription(err),
			Code:        code,
		},
	}
}

func (mw *Middleware) WorkspaceSetHomepage(cctx context.Context, req *pb.RpcWorkspaceSetHomepageRequest) *pb.RpcWorkspaceSetHomepageResponse {
	err := mustService[detailservice.Service](mw).SetSpaceInfo(cctx, req.SpaceId, domain.NewDetailsFromMap(map[domain.RelationKey]domain.Value{
		bundle.RelationKeyHomepage: domain.String(req.Homepage),
	}))
	code := mapErrorCode[pb.RpcWorkspaceSetHomepageResponseErrorCode](err)
	return &pb.RpcWorkspaceSetHomepageResponse{
		Error: &pb.RpcWorkspaceSetHomepageResponseError{
			Description: getErrorDescription(err),
			Code:        code,
		},
	}
}

func (mw *Middleware) WorkspaceSelect(cctx context.Context, req *pb.RpcWorkspaceSelectRequest) *pb.RpcWorkspaceSelectResponse {
	response := func(code pb.RpcWorkspaceSelectResponseErrorCode, err error) *pb.RpcWorkspaceSelectResponse {
		m := &pb.RpcWorkspaceSelectResponse{Error: &pb.RpcWorkspaceSelectResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}

		return m
	}

	err := mw.doBlockService(func(bs *block.Service) error {
		return bs.SelectWorkspace(req)
	})
	if err != nil {
		return response(pb.RpcWorkspaceSelectResponseError_UNKNOWN_ERROR, err)
	}

	return response(pb.RpcWorkspaceSelectResponseError_NULL, nil)
}

func (mw *Middleware) WorkspaceGetAll(cctx context.Context, req *pb.RpcWorkspaceGetAllRequest) *pb.RpcWorkspaceGetAllResponse {
	response := func(workspaceIds []string, code pb.RpcWorkspaceGetAllResponseErrorCode, err error) *pb.RpcWorkspaceGetAllResponse {
		m := &pb.RpcWorkspaceGetAllResponse{WorkspaceIds: workspaceIds, Error: &pb.RpcWorkspaceGetAllResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}

		return m
	}

	var workspaceIds []string
	err := mw.doBlockService(func(bs *block.Service) (err error) {
		workspaceIds, err = bs.GetAllWorkspaces(req)
		return
	})
	if err != nil {
		return response([]string{}, pb.RpcWorkspaceGetAllResponseError_UNKNOWN_ERROR, err)
	}

	return response(workspaceIds, pb.RpcWorkspaceGetAllResponseError_NULL, nil)
}

func (mw *Middleware) WorkspaceGetCurrent(cctx context.Context, req *pb.RpcWorkspaceGetCurrentRequest) *pb.RpcWorkspaceGetCurrentResponse {
	response := func(workspaceId string, code pb.RpcWorkspaceGetCurrentResponseErrorCode, err error) *pb.RpcWorkspaceGetCurrentResponse {
		m := &pb.RpcWorkspaceGetCurrentResponse{WorkspaceId: workspaceId, Error: &pb.RpcWorkspaceGetCurrentResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}

		return m
	}

	var workspaceId string
	err := mw.doBlockService(func(bs *block.Service) (err error) {
		workspaceId, err = bs.GetCurrentWorkspace(req)
		return
	})
	if err != nil {
		return response("", pb.RpcWorkspaceGetCurrentResponseError_UNKNOWN_ERROR, err)
	}

	return response(workspaceId, pb.RpcWorkspaceGetCurrentResponseError_NULL, nil)
}

// WorkspaceObjectListAdd is unused
func (mw *Middleware) WorkspaceObjectListAdd(cctx context.Context, req *pb.RpcWorkspaceObjectListAddRequest) *pb.RpcWorkspaceObjectListAddResponse {
	response := func(ids []string, code pb.RpcWorkspaceObjectListAddResponseErrorCode, err error) *pb.RpcWorkspaceObjectListAddResponse {
		m := &pb.RpcWorkspaceObjectListAddResponse{ObjectIds: ids, Error: &pb.RpcWorkspaceObjectListAddResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}

		return m
	}

	var (
		ids []string
	)

	if err := mw.spaceWriteGate(cctx, req.SpaceId); err != nil {
		return response(nil, pb.RpcWorkspaceObjectListAddResponseError_UNKNOWN_ERROR, err)
	}
	err := mw.doBlockService(func(bs *block.Service) (err error) {
		ids, _, err = bs.SpaceInstallBundledObjects(cctx, req.SpaceId, req.ObjectIds)
		return
	})

	if err != nil {
		return response(ids, pb.RpcWorkspaceObjectListAddResponseError_UNKNOWN_ERROR, err)
	}

	return response(ids, pb.RpcWorkspaceObjectListAddResponseError_NULL, nil)
}

func (mw *Middleware) WorkspaceObjectAdd(cctx context.Context, req *pb.RpcWorkspaceObjectAddRequest) *pb.RpcWorkspaceObjectAddResponse {
	response := func(id string, details *types.Struct, code pb.RpcWorkspaceObjectAddResponseErrorCode, err error) *pb.RpcWorkspaceObjectAddResponse {
		m := &pb.RpcWorkspaceObjectAddResponse{ObjectId: id, Details: details, Error: &pb.RpcWorkspaceObjectAddResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}

		return m
	}

	if err := mw.spaceWriteGate(cctx, req.SpaceId); err != nil {
		return response("", nil, pb.RpcWorkspaceObjectAddResponseError_UNKNOWN_ERROR, err)
	}
	var (
		id      string
		details *domain.Details
	)

	err := mw.doBlockService(func(bs *block.Service) (err error) {
		id, details, err = bs.SpaceInstallBundledObject(cctx, req.SpaceId, req.ObjectId)
		return
	})

	if err != nil {
		return response(id, nil, pb.RpcWorkspaceObjectAddResponseError_UNKNOWN_ERROR, err)
	}

	return response(id, details.ToProto(), pb.RpcWorkspaceObjectAddResponseError_NULL, nil)
}

func (mw *Middleware) WorkspaceObjectListRemove(cctx context.Context, req *pb.RpcWorkspaceObjectListRemoveRequest) *pb.RpcWorkspaceObjectListRemoveResponse {
	response := func(ids []string, code pb.RpcWorkspaceObjectListRemoveResponseErrorCode, err error) *pb.RpcWorkspaceObjectListRemoveResponse {
		m := &pb.RpcWorkspaceObjectListRemoveResponse{Ids: ids, Error: &pb.RpcWorkspaceObjectListRemoveResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}

		return m
	}

	if err := mw.objectWriteGate(cctx, req.ObjectIds...); err != nil {
		return response([]string{}, pb.RpcWorkspaceObjectListRemoveResponseError_UNKNOWN_ERROR, err)
	}
	err := mw.doBlockService(func(bs *block.Service) (err error) {
		return bs.DeleteArchivedObjects(cctx, req.ObjectIds)
	})
	if err != nil {
		return response([]string{}, pb.RpcWorkspaceObjectListRemoveResponseError_UNKNOWN_ERROR, err)
	}
	return response(req.ObjectIds, 0, nil)
}

// WorkspaceExport is unused now, it must be fixed if someone wants to use it
func (mw *Middleware) WorkspaceExport(cctx context.Context, req *pb.RpcWorkspaceExportRequest) *pb.RpcWorkspaceExportResponse {
	return &pb.RpcWorkspaceExportResponse{
		Error: &pb.RpcWorkspaceExportResponseError{
			Code:        pb.RpcWorkspaceExportResponseError_NULL,
			Description: "Not implemented",
		},
	}
}
