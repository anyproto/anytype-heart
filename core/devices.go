package core

import (
	"context"
	"errors"

	"github.com/anyproto/anytype-heart/core/device"
	"github.com/anyproto/anytype-heart/pb"
)

func (mw *Middleware) DeviceSetName(cctx context.Context, req *pb.RpcDeviceSetNameRequest) *pb.RpcDeviceSetNameResponse {
	response := func(code pb.RpcDeviceSetNameResponseErrorCode, err error) *pb.RpcDeviceSetNameResponse {
		m := &pb.RpcDeviceSetNameResponse{Error: &pb.RpcDeviceSetNameResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}
		return m
	}
	err := mustService[device.Service](mw).UpdateName(cctx, req.DeviceId, req.Name)
	if errors.Is(err, device.ErrUnknownDevice) {
		return response(pb.RpcDeviceSetNameResponseError_BAD_INPUT, err)
	}
	if err != nil {
		return response(pb.RpcDeviceSetNameResponseError_UNKNOWN_ERROR, err)
	}
	return response(pb.RpcDeviceSetNameResponseError_NULL, nil)
}

func (mw *Middleware) DeviceSetHidden(cctx context.Context, req *pb.RpcDeviceSetHiddenRequest) *pb.RpcDeviceSetHiddenResponse {
	response := func(code pb.RpcDeviceSetHiddenResponseErrorCode, err error) *pb.RpcDeviceSetHiddenResponse {
		m := &pb.RpcDeviceSetHiddenResponse{Error: &pb.RpcDeviceSetHiddenResponseError{Code: code}}
		if err != nil {
			m.Error.Description = getErrorDescription(err)
		}
		return m
	}
	err := mustService[device.Service](mw).SetHidden(cctx, req.DeviceId, req.Hidden)
	if errors.Is(err, device.ErrUnknownDevice) {
		return response(pb.RpcDeviceSetHiddenResponseError_BAD_INPUT, err)
	}
	if err != nil {
		return response(pb.RpcDeviceSetHiddenResponseError_UNKNOWN_ERROR, err)
	}
	return response(pb.RpcDeviceSetHiddenResponseError_NULL, nil)
}

// DeviceList returns the devices of the account with their sync state. The
// old devices field stays empty: that list is retired.
func (mw *Middleware) DeviceList(cctx context.Context, _ *pb.RpcDeviceListRequest) *pb.RpcDeviceListResponse {
	statuses, mode := mustService[device.Service](mw).List(cctx)
	return &pb.RpcDeviceListResponse{
		Error:    &pb.RpcDeviceListResponseError{Code: pb.RpcDeviceListResponseError_NULL},
		Statuses: statuses,
		SyncMode: mode,
	}
}
