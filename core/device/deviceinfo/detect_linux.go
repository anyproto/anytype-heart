//go:build linux && !android && !gomobile

package deviceinfo

import (
	"context"
	"os"
	"path/filepath"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const defaultKind = model.DeviceStatus_Desktop

func detect(ctx context.Context) Info {
	info := Info{Chip: chip(ctx)}
	family, version := platform(ctx)
	info.OSVersion = version
	if name, err := os.ReadFile("/sys/class/dmi/id/product_name"); err == nil {
		info.Model = cleanProductName(string(name))
	}
	batteries, _ := filepath.Glob("/sys/class/power_supply/BAT*")
	info.Kind = desktopKind(isServerFamily(family), len(batteries) > 0)
	return info
}

// modelKind: a model name tells no kind on this system.
func modelKind(string) model.DeviceStatusKind {
	return model.DeviceStatus_Unknown
}
