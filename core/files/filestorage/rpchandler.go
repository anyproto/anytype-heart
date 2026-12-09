package filestorage

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/anyproto/any-sync/commonfile/fileblockstore"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"

	"github.com/anyproto/anytype-heart/space/spacecore/storage"
)

var errFileStoreNotReady = errors.New("file store is not ready yet")

const (
	// maxBlocksCheckCids bounds the blocks one BlocksCheck asks about: each
	// one costs a lookup in the store.
	maxBlocksCheckCids = 4096
	// maxBlocksCheckCidLen bounds one cid of a BlocksCheck. A cid of a file
	// block is under 40 bytes; an identity cid may carry more.
	maxBlocksCheckCidLen = 256
)

type rpcHandler struct {
	// store is published once, by Run. The handler is registered at Init,
	// so a peer can call while Run is still opening the store.
	store        atomic.Pointer[flatStore]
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
	store := r.store.Load()
	if store == nil {
		// the handler is registered at Init, the store opens at Run: a peer
		// that connects in between gets an error, not a nil store
		return nil, errFileStoreNotReady
	}
	if err = beforeBlockRead(ctx); err != nil {
		return nil, err
	}
	b, err := store.Get(fileblockstore.CtxWithSpaceId(ctx, req.SpaceId), c)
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
	// the bounds come before anything is parsed or allocated for the answer
	if len(req.Cids) > maxBlocksCheckCids {
		return nil, fmt.Errorf("blocks check asks about %d blocks, at most %d are answered", len(req.Cids), maxBlocksCheckCids)
	}
	for _, cd := range req.Cids {
		if len(cd) > maxBlocksCheckCidLen {
			return nil, fmt.Errorf("blocks check names a cid of %d bytes, at most %d are accepted", len(cd), maxBlocksCheckCidLen)
		}
	}
	store := r.store.Load()
	if store == nil {
		return nil, errFileStoreNotReady
	}
	cids := make([]cid.Cid, 0, len(req.Cids))
	for _, cd := range req.Cids {
		c, err := cid.Cast(cd)
		if err == nil {
			cids = append(cids, c)
		}
	}
	availability, err := store.BlockAvailability(ctx, cids)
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
