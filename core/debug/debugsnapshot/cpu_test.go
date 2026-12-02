package debugsnapshot

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetCPUModel(t *testing.T) {
	model := getCPUModel()
	if runtime.GOOS == "darwin" {
		assert.NotEmpty(t, model)
	}
}
