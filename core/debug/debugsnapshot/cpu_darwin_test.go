//go:build darwin && !ios

package debugsnapshot

import "testing"

func TestGetCPUModel(t *testing.T) {
	if getCPUModel() == "" {
		t.Fatal("expected a CPU model on macOS")
	}
}
