//go:build darwin

package debugsnapshot

import (
	"runtime"
	"syscall"
)

func getCPUModel() string {
	// On iOS and some macOS Apple Silicon systems, gopsutil's cpu.Info()
	// reaches into IOKit (AppleARMIODevice / IORegistryEntryCreateCFProperty)
	// to read CPU frequency, which can return NULL and crash in
	// CFDataGetLength(NULL) with SIGSEGV.
	if runtime.GOOS == "ios" {
		return ""
	}
	model, err := syscall.Sysctl("machdep.cpu.brand_string")
	if err != nil {
		return ""
	}
	return model
}
