package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConfig_GetSpace(t *testing.T) {
	t.Run("the read-only sync period is 200 seconds, ten sync periods", func(t *testing.T) {
		// when
		got := (&Config{}).GetSpace()

		// then
		assert.Equal(t, 200, got.ReadOnlySyncPeriod)
		assert.Equal(t, 10*got.SyncPeriod, got.ReadOnlySyncPeriod)
	})
}
