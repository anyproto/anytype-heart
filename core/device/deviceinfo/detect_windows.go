//go:build windows && !gomobile

package deviceinfo

import (
	"context"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const defaultKind = model.DeviceStatus_Desktop

func detect(ctx context.Context) Info {
	info := Info{Chip: chip(ctx)}
	family, version := platform(ctx)
	info.OSVersion = version
	info.Model = biosProductName()
	info.Kind = desktopKind(isServerFamily(family), hasBattery())
	return info
}

func biosProductName() string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\BIOS`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	name, _, err := key.GetStringValue("SystemProductName")
	if err != nil {
		return ""
	}
	return cleanProductName(name)
}

// systemPowerStatus is SYSTEM_POWER_STATUS.
type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

const (
	batteryFlagNoBattery = 128
	batteryFlagUnknown   = 255
)

// hasBattery asks GetSystemPowerStatus whether the system has a battery.
func hasBattery() bool {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemPowerStatus")
	if err := proc.Find(); err != nil {
		return false
	}
	var status systemPowerStatus
	// the third value is the thread's last error, set whatever the call did;
	// the result is in ret
	ret, _, _ := proc.Call(uintptr(unsafe.Pointer(&status))) //nolint:errcheck
	if ret == 0 || status.BatteryFlag == batteryFlagUnknown {
		return false
	}
	return status.BatteryFlag&batteryFlagNoBattery == 0
}

// modelKind: a model name tells no kind on this system.
func modelKind(string) model.DeviceStatusKind {
	return model.DeviceStatus_Unknown
}
