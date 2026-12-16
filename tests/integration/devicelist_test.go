package integration

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block"
	"github.com/anyproto/anytype-heart/core/device"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/techspace"
)

// The device list of a real account with one device: the wiring of the
// service into the app, a report written to the real Tech Space, a nickname
// written to the real account Object. What happens between two devices is not
// covered here.
func TestDeviceList(t *testing.T) {
	ctx := context.Background()
	app := createAccountAndStartApp(t, pb.RpcObjectImportUseCaseRequest_GET_STARTED_PRIVATE)
	devices := getService[device.Service](app)

	// ownRow is this device's row, nil when the list is not the one row
	// expected. It asserts nothing, so it can be polled.
	ownRow := func() *model.DeviceStatus {
		statuses, mode := devices.List(ctx)
		// the account is local-only: there are no nodes to sync through
		if mode != model.DeviceStatus_P2P || len(statuses) != 1 {
			return nil
		}
		return statuses[0]
	}
	own := ownRow()
	require.NotNil(t, own)
	ownId := own.Id
	// storedSettings reads the device's settings from the account object
	// itself, past the service.
	storedSettings := func(t *testing.T) domain.DeviceSettings {
		var settings map[string]domain.DeviceSettings
		err := getService[space.Service](app).TechSpace().DoAccountObject(ctx, func(accountObject techspace.AccountObject) error {
			var err error
			if settings, err = accountObject.DeviceSettings(ctx); err != nil {
				return fmt.Errorf("read device settings: %w", err)
			}
			return nil
		})
		require.NoError(t, err)
		return settings[ownId]
	}

	t.Run("this device is listed", func(t *testing.T) {
		assert.True(t, own.IsCurrent)
		assert.True(t, own.Online)
		assert.True(t, own.Active)
		assert.False(t, own.Hidden)
		// platform and app version come from InitialSetParameters, which
		// this harness does not call
	})

	t.Run("its report is written to the tech space", func(t *testing.T) {
		techSpace, err := getService[space.Service](app).GetTechSpace(ctx)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			rows, err := techSpace.KeyValueService().Get(ctx, "devices/report/v1")
			return err == nil && len(rows) == 1 && rows[0].PeerId == ownId
		}, 30*time.Second, 100*time.Millisecond)
	})

	t.Run("a change made on a one-device account is pending for nobody", func(t *testing.T) {
		blockService := getService[*block.Service](app)
		_, _, _, err := blockService.UploadFile(ctx, app.personalSpaceId(), block.FileUploadRequest{
			RpcFileUploadRequest: pb.RpcFileUploadRequest{LocalPath: "./devicelist_test.go"},
		})
		require.NoError(t, err)

		got := ownRow()
		require.NotNil(t, got)
		assert.Zero(t, got.PendingSince)
		assert.Zero(t, got.LastSyncedAt)
		assert.False(t, got.Syncing)
	})

	t.Run("a nickname with quotes is kept in the account object", func(t *testing.T) {
		name := `Sam's "work" laptop`
		require.NoError(t, devices.UpdateName(ctx, ownId, name))

		assert.Equal(t, name, storedSettings(t).Name)
		require.Eventually(t, func() bool {
			row := ownRow()
			return row != nil && row.Nickname == name
		}, 10*time.Second, 50*time.Millisecond)
	})

	t.Run("this device stays unhidden for itself", func(t *testing.T) {
		// given: the flag is stored
		require.NoError(t, devices.SetHidden(ctx, ownId, true))
		require.True(t, storedSettings(t).Hidden)

		// when: a rename made after the hide has reached the list, so the
		// settings the list shows were read with the flag set
		require.NoError(t, devices.UpdateName(ctx, ownId, "After the hide"))
		require.Eventually(t, func() bool {
			row := ownRow()
			return row != nil && row.Nickname == "After the hide"
		}, 10*time.Second, 50*time.Millisecond)

		// then
		got := ownRow()
		require.NotNil(t, got)
		assert.False(t, got.Hidden)
	})

	t.Run("an unknown device is refused", func(t *testing.T) {
		// an unknown id is told from "not ready yet" once the reports have
		// been read
		var err error
		require.Eventually(t, func() bool {
			err = devices.UpdateName(ctx, "12D3KooWunknown", "name")
			return !errors.Is(err, device.ErrNotReady)
		}, 30*time.Second, 100*time.Millisecond)

		require.ErrorIs(t, err, device.ErrUnknownDevice)
	})
}
