//go:build integration

package accountp2p_test

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// hostedSyncEnv turns the device list to its P2P mode: the scenario's
// network has a node, which nothing ever reaches.
const hostedSyncEnv = "ANYTYPE_HOSTED_SYNC"

const phoneNickname = `Sam's "travel" phone`

// laptopState is what the laptop knew when it stopped.
type laptopState struct {
	// PhonePendingSince is since when the phone may lack the laptop's edit
	PhonePendingSince int64
	// PhoneSyncedAt and TabletSyncedAt are the laptop's last equal
	// comparisons with the two
	PhoneSyncedAt, TabletSyncedAt int64
}

// deviceList is the device list as the client gets it.
func (d *device) deviceList() []*model.DeviceStatus {
	d.t.Helper()
	resp := d.mw.DeviceList(d.ctx, &pb.RpcDeviceListRequest{})
	require.Equal(d.t, pb.RpcDeviceListResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
	require.Equal(d.t, model.DeviceStatus_P2P, resp.SyncMode)
	return resp.Statuses
}

// row is the list's row of a device, nil when it is not listed. It asserts
// nothing, so it can be polled.
func (d *device) row(peerId string) *model.DeviceStatus {
	resp := d.mw.DeviceList(d.ctx, &pb.RpcDeviceListRequest{})
	for _, status := range resp.GetStatuses() {
		if status.Id == peerId {
			return status
		}
	}
	return nil
}

// awaitRow waits until the row of a device is as wanted.
func (d *device) awaitRow(peerId, what string, wanted func(row *model.DeviceStatus) bool) *model.DeviceStatus {
	d.t.Helper()
	var row *model.DeviceStatus
	ok := assert.Eventually(d.t, func() bool {
		row = d.row(peerId)
		return row != nil && wanted(row)
	}, stepTimeout, 200*time.Millisecond)
	require.True(d.t, ok, "the row of %s never was %q; the last one: %v", peerId, what, d.row(peerId))
	return row
}

func (d *device) setDeviceName(peerId, name string) {
	d.t.Helper()
	resp := d.mw.DeviceSetName(d.ctx, &pb.RpcDeviceSetNameRequest{DeviceId: peerId, Name: name})
	require.Equal(d.t, pb.RpcDeviceSetNameResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
}

// TestAccountP2PDeviceList: three devices of one account, a laptop, a phone
// and a tablet, with no node reachable at any time, over real transport and
// real head sync. Every assertion is made through the device list a client
// gets.
//
//   - Each device lists the other two, from their reports.
//   - The phone goes offline and the laptop edits: the laptop warns that the
//     phone may lack the change, and stops warning about the tablet once a
//     comparison with it finds the two equal.
//   - The laptop names the phone; the tablet and the phone show the name.
//   - The phone gets the laptop's edit from the tablet, with the laptop off.
//     The laptop does not know: back alone, it still warns about the phone,
//     and its last sync with the tablet is where it left it. Nothing reached
//     it through a third device.
//   - Only the tablet comes back, with what it made meanwhile and with the
//     phone's state: the laptop syncs with it and still warns about the phone.
//   - The phone comes back: a comparison finds the two equal, and the warning
//     is gone.
func TestAccountP2PDeviceList(t *testing.T) {
	role, ok := isDevice()
	if !ok {
		t.Setenv(hostedSyncEnv, "0")
		fx := newFixture(t, false)
		fx.wait(map[string]<-chan error{
			"laptop": fx.start("laptop"),
			"phone":  fx.start("phone"),
			"tablet": fx.start("tablet"),
		})
		return
	}
	require.Equal(t, "0", os.Getenv(hostedSyncEnv))
	d := newDevice(t, role)
	var acc, phone, tablet account
	var edit sharedObjects
	// listed: the other device is there with its report, and a comparison
	// has found the two equal
	listed := func(row *model.DeviceStatus) bool {
		return row.Platform == "integration-test" && row.AppVersion == "1.0.0" && !row.IsCurrent && row.LastSyncedAt > 0
	}
	switch role {
	case "laptop":
		acc = d.createAccount(true)
		d.put("account.json", acc)
		d.await("phone.json", &phone)
		d.await("tablet.json", &tablet)

		d.stage("the phone and the tablet are listed and in sync")
		d.awaitRow(phone.PeerId, "listed and synced", listed)
		d.awaitRow(tablet.PeerId, "listed and synced", listed)
		require.Len(t, d.deviceList(), 3)
		own := d.row(acc.PeerId)
		require.NotNil(t, own)
		require.True(t, own.IsCurrent)
		require.Zero(t, own.PendingSince)

		d.stage("the phone goes offline")
		d.put("phone.stop", true)
		d.await("phone.stopped", nil)
		d.awaitRow(phone.PeerId, "offline", func(row *model.DeviceStatus) bool { return !row.Online })

		d.stage("an edit with the phone offline")
		// The warning starts with the edit: nothing is pending before it, and
		// the creation is bracketed, however long it takes.
		edited := time.Now().Unix()
		require.Zero(t, d.row(phone.PeerId).PendingSince, "nothing is pending for the phone before the edit")
		edit.Object = d.createObject(acc.Space, "made with the phone offline")
		created := time.Now().Unix()
		d.put("edit.json", edit)
		pending := d.awaitRow(phone.PeerId, "may lack the edit", func(row *model.DeviceStatus) bool { return row.PendingSince != 0 })
		require.GreaterOrEqual(t, pending.PendingSince, edited, "the warning starts with the edit")
		require.LessOrEqual(t, pending.PendingSince, created, "the warning starts with the edit")
		// the tablet is online: a comparison finds it equal again
		d.await("tablet.has-edit", nil)
		d.awaitRow(tablet.PeerId, "has the edit", func(row *model.DeviceStatus) bool {
			return row.PendingSince == 0 && row.LastSyncedAt >= edited
		})
		require.NotZero(t, d.row(phone.PeerId).PendingSince, "the tablet's sync says nothing of the phone")

		d.stage("name the phone")
		d.setDeviceName(phone.PeerId, phoneNickname)
		d.awaitRow(phone.PeerId, "named", func(row *model.DeviceStatus) bool { return row.Nickname == phoneNickname })
		d.put("phone.named", true)
		d.await("tablet.saw-name", nil)

		d.stage("the laptop stops")
		state := laptopState{
			PhonePendingSince: d.row(phone.PeerId).PendingSince,
			PhoneSyncedAt:     d.row(phone.PeerId).LastSyncedAt,
			TabletSyncedAt:    d.row(tablet.PeerId).LastSyncedAt,
		}
		d.stop()
		stoppedAt := time.Now().Unix()
		d.put("laptop.stopped", true)

		// meanwhile the phone gets the edit from the tablet
		d.await("phone.has-edit", nil)
		d.await("phone.stopped-again", nil)
		d.await("tablet.stopped", nil)

		d.stage("the laptop is back, alone")
		d.recoverAccount(acc, true)
		alone := d.awaitRow(phone.PeerId, "listed after the restart", func(row *model.DeviceStatus) bool { return row.Nickname == phoneNickname })
		// The phone has the edit by now, from the tablet. The laptop was
		// not there and is not told: its warning and its times are its own.
		require.Equal(t, state.PhonePendingSince, alone.PendingSince, "the warning survived the restart, and no third device cleared it")
		require.Equal(t, state.PhoneSyncedAt, alone.LastSyncedAt)
		require.False(t, alone.Online)
		tabletRow := d.row(tablet.PeerId)
		require.NotNil(t, tabletRow)
		// The tablet was connected until the laptop stopped: a comparison
		// after the sample may have moved the time once more, and no later.
		require.GreaterOrEqual(t, tabletRow.LastSyncedAt, state.TabletSyncedAt, "the sync time with the tablet survived the restart")
		require.LessOrEqual(t, tabletRow.LastSyncedAt, stoppedAt, "what the tablet did with the phone is not the laptop's sync with the tablet")
		require.False(t, tabletRow.Online)
		// and with the tablet offline it stays where it is
		time.Sleep(3 * time.Second)
		require.Equal(t, tabletRow.LastSyncedAt, d.row(tablet.PeerId).LastSyncedAt)
		d.put("laptop.alone-checked", true)

		d.stage("only the tablet comes back")
		// The tablet has the phone's state: it synced with the phone while
		// the laptop was off. What it made meanwhile reaches the laptop, and
		// a comparison finds the two equal. None of that is the phone's sync
		// with the laptop.
		var fresh sharedObjects
		d.await("tablet-edit.json", &fresh)
		d.awaitObject(acc.Space, fresh.Object)
		d.awaitRow(tablet.PeerId, "in sync again", func(row *model.DeviceStatus) bool {
			return row.Online && row.LastSyncedAt > tabletRow.LastSyncedAt && !row.Syncing
		})
		relayed := d.row(phone.PeerId)
		require.NotNil(t, relayed)
		require.Equal(t, state.PhonePendingSince, relayed.PendingSince, "the tablet's sync does not confirm the phone's")
		require.Equal(t, state.PhoneSyncedAt, relayed.LastSyncedAt)
		require.False(t, relayed.Online)
		d.put("laptop.relay-checked", true)

		d.stage("the phone comes back")
		d.await("phone.back", nil)
		d.awaitRow(phone.PeerId, "in sync again", func(row *model.DeviceStatus) bool {
			return row.Online && row.PendingSince == 0 && row.LastSyncedAt > state.PhoneSyncedAt && !row.Syncing
		})
		d.put("laptop.done", true)
		d.stop()
	case "phone":
		d.await("account.json", &acc)
		d.recoverAccount(acc, true)
		d.put("phone.json", account{PeerId: d.peerId()})
		d.stage("the laptop is listed and in sync")
		d.awaitRow(acc.PeerId, "listed and synced", listed)
		d.put("phone.ready", true)

		d.await("phone.stop", nil)
		d.stop()
		d.put("phone.stopped", true)

		d.await("laptop.stopped", nil)
		d.stage("the phone is back, with only the tablet there")
		d.recoverAccount(acc, true)
		d.await("edit.json", &edit)
		d.awaitObject(acc.Space, edit.Object)
		// its own name, given by the laptop, came with the tablet too
		d.awaitRow(d.peerId(), "named", func(row *model.DeviceStatus) bool { return row.Nickname == phoneNickname && row.IsCurrent })
		// and the tablet, which restored after the phone, is on its list
		d.await("tablet.json", &tablet)
		d.awaitRow(tablet.PeerId, "listed", func(row *model.DeviceStatus) bool { return row.Platform == "integration-test" && !row.IsCurrent })
		d.put("phone.has-edit", true)
		d.await("tablet.stopped", nil)
		d.stop()
		d.put("phone.stopped-again", true)

		d.await("laptop.relay-checked", nil)
		d.stage("the phone meets the laptop again")
		d.recoverAccount(acc, true)
		d.put("phone.back", true)
		d.await("laptop.done", nil)
		d.stop()
	case "tablet":
		d.await("account.json", &acc)
		// One device restores at a time. Two that restore together can pull
		// a space from each other while neither has its content, and the one
		// that did stays without it for minutes: its row of the laptop then
		// says "syncing", truthfully, and the scenario is about something
		// else.
		d.await("phone.ready", nil)
		d.recoverAccount(acc, true)
		d.put("tablet.json", account{PeerId: d.peerId()})
		d.await("phone.json", &phone)
		d.stage("the laptop and the phone are listed")
		d.awaitRow(acc.PeerId, "listed and synced", listed)
		d.awaitRow(phone.PeerId, "listed", func(row *model.DeviceStatus) bool { return row.Platform == "integration-test" })

		d.stage("the laptop's edit arrives")
		d.await("edit.json", &edit)
		d.awaitObject(acc.Space, edit.Object)
		d.put("tablet.has-edit", true)

		d.stage("the phone's name arrives")
		d.await("phone.named", nil)
		d.awaitRow(phone.PeerId, "named", func(row *model.DeviceStatus) bool { return row.Nickname == phoneNickname })
		d.put("tablet.saw-name", true)

		d.stage("the phone gets the edit from here")
		d.await("phone.has-edit", nil)
		// made with the laptop off: what the laptop gets when only the
		// tablet comes back
		var fresh sharedObjects
		fresh.Object = d.createObject(acc.Space, "made with the laptop off")
		d.stop()
		d.put("tablet.stopped", true)

		d.await("laptop.alone-checked", nil)
		d.stage("the tablet meets the laptop again, without the phone")
		d.recoverAccount(acc, true)
		d.put("tablet-edit.json", fresh)
		d.await("laptop.done", nil)
		d.stop()
	}
}
