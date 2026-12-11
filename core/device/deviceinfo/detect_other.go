//go:build !gomobile && !ios && !android && !darwin && !linux && !windows

package deviceinfo

import (
	"context"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const defaultKind = model.DeviceStatus_Unknown

func detect(context.Context) Info {
	return Info{}
}

// modelKind: a model name tells no kind on this system.
func modelKind(string) model.DeviceStatusKind {
	return model.DeviceStatus_Unknown
}
