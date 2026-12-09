package fileobject

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/core/files/filestorage/rpcstore"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
)

func TestBackupStateOf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status filesyncstatus.Status
		want   rpcstore.BackupState
	}{
		{"synced is backed up", filesyncstatus.Synced, rpcstore.BackedUp},
		{"queued is not backed up", filesyncstatus.Queued, rpcstore.NotBackedUp},
		{"syncing is not backed up", filesyncstatus.Syncing, rpcstore.NotBackedUp},
		{"over the limit is not backed up", filesyncstatus.Limited, rpcstore.NotBackedUp},
		{"unknown says nothing", filesyncstatus.Unknown, rpcstore.BackupUnknown},
		{"the legacy synced value says nothing", filesyncstatus.SyncedLegacy, rpcstore.BackupUnknown},
		{"a value from the future says nothing", filesyncstatus.Status(99), rpcstore.BackupUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, BackupStateOf(tc.status))
		})
	}
}
