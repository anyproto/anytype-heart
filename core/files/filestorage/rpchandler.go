package filestorage

import (
	"context"
	"errors"
	"fmt"

	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"

	"github.com/anyproto/anytype-heart/space/spacecore/storage"
)

var errFileStoreNotReady = errors.New("file store is not ready yet")

// maxBlocksCheckCids bounds the blocks one BlocksCheck asks about: each one
// costs a lookup in the store.
const maxBlocksCheckCids = 4096

type rpcHandler struct {
	store        *flatStore
	spaceStorage storage.ClientStorage
}

func (r *rpcHandler) BlockPushMany(ctx context.Context, request *fileproto.BlockPushManyRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) BlockPush(ctx context.Context, request *fileproto.BlockPushRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) BlocksBind(ctx context.Context, request *fileproto.BlocksBindRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) FilesGet(request *fileproto.FilesGetRequest, stream fileproto.DRPCFile_FilesGetStream) error {
	return fileprotoerr.ErrForbidden
}

func (r *rpcHandler) AccountLimitSet(ctx context.Context, request *fileproto.AccountLimitSetRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) SpaceLimitSet(ctx context.Context, request *fileproto.SpaceLimitSetRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) FilesDelete(ctx context.Context, request *fileproto.FilesDeleteRequest) (*fileproto.FilesDeleteResponse, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) BlockDeleteUnbound(ctx context.Context, request *fileproto.BlockDeleteUnboundRequest) (*fileproto.Ok, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) FilesInfo(ctx context.Context, request *fileproto.FilesInfoRequest) (*fileproto.FilesInfoResponse, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) SpaceInfo(ctx context.Context, request *fileproto.SpaceInfoRequest) (*fileproto.SpaceInfoResponse, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) AccountInfo(ctx context.Context, request *fileproto.AccountInfoRequest) (*fileproto.AccountInfoResponse, error) {
	return nil, fileprotoerr.ErrForbidden
}

func (r *rpcHandler) BlockGet(ctx context.Context, req *fileproto.BlockGetRequest) (resp *fileproto.BlockGetResponse, err error) {
	resp = &fileproto.BlockGetResponse{
		Cid: req.Cid,
	}
	c, err := cid.Cast(req.Cid)
	if err != nil {
		return nil, err
	}
	if r.store == nil {
		// the handler is registered at Init, the store opens at Run: a peer
		// that connects in between gets an error, not a nil store
		return nil, errFileStoreNotReady
	}
	if err = beforeBlockRead(ctx); err != nil {
		return nil, err
	}
	b, err := r.store.Get(fileblockstore.CtxWithSpaceId(ctx, req.SpaceId), c)
	if format.IsNotFound(err) {
		// the answer a reader recognizes as "this peer does not have the
		// block", as a file node gives it
		return nil, fileprotoerr.ErrCIDNotFound
	}
	if err != nil {
		return nil, err
	} else {
		resp.Data = b.RawData()
	}
	return
}

func (r *rpcHandler) BlocksCheck(ctx context.Context, req *fileproto.BlocksCheckRequest) (*fileproto.BlocksCheckResponse, error) {
	cids := make([]cid.Cid, 0, len(req.Cids))
	for _, cd := range req.Cids {
		c, err := cid.Cast(cd)
		if err == nil {
			cids = append(cids, c)
		}
	}
	if r.store == nil {
		return nil, errFileStoreNotReady
	}
	if len(cids) > maxBlocksCheckCids {
		return nil, fmt.Errorf("blocks check asks about %d blocks, at most %d are answered", len(cids), maxBlocksCheckCids)
	}
	availability, err := r.store.BlockAvailability(ctx, cids)
	if err != nil {
		return nil, err
	}
	return &fileproto.BlocksCheckResponse{
		BlocksAvailability: availability,
	}, nil
}

func (r *rpcHandler) Check(ctx context.Context, request *fileproto.CheckRequest) (resp *fileproto.CheckResponse, err error) {
	resp = &fileproto.CheckResponse{
		AllowWrite: false,
	}
	resp.SpaceIds, err = r.spaceStorage.AllSpaceIds()
	return
}
