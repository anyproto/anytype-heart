//go:build !darwin

package debugsnapshot

import "github.com/shirou/gopsutil/v4/cpu"

func getCPUModel() string {
	infos, err := cpu.Info()
	if err != nil || len(infos) == 0 {
		return ""
	}
	return infos[0].ModelName
}
