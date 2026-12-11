//go:build !gomobile && !ios && !android && (darwin || linux || windows)

package deviceinfo

import (
	"context"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
)

// chip is the CPU model name, e.g. "Apple M2".
func chip(ctx context.Context) string {
	infos, err := cpu.InfoWithContext(ctx)
	if err != nil || len(infos) == 0 {
		return ""
	}
	return infos[0].ModelName
}

// platform returns the OS family and version. PlatformInformation is used,
// not host.Info: that one also computes the boot time, the host id and the
// virtualization, none of which is needed.
func platform(ctx context.Context) (family, version string) {
	_, family, version, err := host.PlatformInformationWithContext(ctx)
	if err != nil {
		return "", ""
	}
	return family, version
}
