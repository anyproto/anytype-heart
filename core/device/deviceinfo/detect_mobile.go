//go:build gomobile || ios || android

package deviceinfo

import (
	"context"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// A mobile client that sends no kind is a phone. Bare ios and android builds
// are named next to gomobile: the tag is added by the mobile makefiles, not
// by the toolchain.
const defaultKind = model.DeviceStatus_Phone

// detect reads nothing on mobile: the IORegistry is restricted by the iOS
// sandbox, and the client knows the model. It passes it in
// InitialSetParameters.
func detect(context.Context) Info {
	return Info{}
}

// modelKind: a model name tells no kind on this system.
func modelKind(string) model.DeviceStatusKind {
	return model.DeviceStatus_Unknown
}
