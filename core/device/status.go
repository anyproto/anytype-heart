package device

import (
	"context"
	"sort"
	"time"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// List composes the device list from what is known right now. It waits for
// nothing: before the reports are read it returns this device's row and the
// devices of the saved state. Whether a device is online is asked from the
// connection pool here, after the state was read and with no lock held.
func (d *devices) List(ctx context.Context) ([]*model.DeviceStatus, model.DeviceStatusSyncMode) {
	now := d.now()
	mode := model.DeviceStatus_P2P
	if d.hosted {
		mode = model.DeviceStatus_Hosted
	}

	d.mu.Lock()
	rows := make([]*listRow, 0, len(d.devices)+1)
	rows = append(rows, &listRow{status: d.ownStatusLocked()})
	for peerId, dev := range d.devices {
		rows = append(rows, d.rowLocked(peerId, dev, now))
	}
	d.mu.Unlock()

	statuses := make([]*model.DeviceStatus, 0, len(rows))
	for _, row := range rows {
		status := row.status
		if !status.IsCurrent {
			// Every device is asked for, also one without evidence for
			// ninety days: it can be connected with its report still on
			// its way. A device that is here is active.
			status.Online = d.online(ctx, status.Id)
			status.Active = status.Active || status.Online
		}
		status.Syncing = status.Online && row.differs
		if !status.Active {
			// an inactive device is not tracked: its warning is on its way
			// out with the next tick
			status.PendingSince = 0
		}
		status.LastCloudSyncAt = sinceRelease(status.LastCloudSyncAt)
		status.LastSyncedAt = sinceRelease(status.LastSyncedAt)
		status.PendingSince = sinceRelease(status.PendingSince)
		statuses = append(statuses, status)
	}
	sort.SliceStable(statuses, func(i, j int) bool {
		a, b := statuses[i], statuses[j]
		if a.IsCurrent != b.IsCurrent {
			return a.IsCurrent
		}
		if a.Active != b.Active {
			return a.Active
		}
		return a.Id < b.Id
	})
	return statuses, mode
}

// releaseCutoff is the day the device list was released, 2026-12-11 UTC, as
// unix seconds. No time the list returns can truly be earlier: one that is
// comes from a wrong clock or a broken row, and is returned as unknown (0), so
// that the panel never says "synced 20000 days ago".
const releaseCutoff int64 = 1796947200

// sinceRelease returns a time of the list, or 0 when it is before the
// release.
func sinceRelease(at int64) int64 {
	if at < releaseCutoff {
		return 0
	}
	return at
}

// listRow is a row on its way out of the lock: differs says that the latest
// comparison of some content space on the current connection found a
// difference, which shows as syncing only while the device is online.
type listRow struct {
	status  *model.DeviceStatus
	differs bool
}

// ownStatusLocked is the row of this device. It is built from what the
// device is, not from its stored report, so it is there before the first
// report is written. It is never hidden: a device hidden from another one
// still lists itself.
func (d *devices) ownStatusLocked() *model.DeviceStatus {
	report := d.localReportLocked()
	status := statusOfReport(d.localPeerId, &report)
	status.Nickname = d.settings[d.localPeerId].Name
	status.IsCurrent = true
	status.Online = true
	status.Active = true
	status.LastCloudSyncAt = d.cloudSyncAt
	return status
}

func (d *devices) rowLocked(peerId string, dev *deviceState, now time.Time) *listRow {
	status := statusOfReport(peerId, dev.report)
	settings := d.settings[peerId]
	status.Nickname = settings.Name
	status.Hidden = settings.Hidden
	status.Active = dev.active(now)
	if dev.report != nil {
		// the writer's clock: never later than the row was seen here
		status.LastCloudSyncAt = min(dev.report.LastCloudSyncAt, dev.reportSeenAt)
	}
	// what follows is only what this device observed itself
	status.LastSyncedAt = dev.lastSyncedAt
	if !d.hosted {
		status.PendingSince = dev.pendingSince()
	}
	return &listRow{status: status, differs: len(dev.differing) > 0}
}

func statusOfReport(peerId string, report *deviceReport) *model.DeviceStatus {
	status := &model.DeviceStatus{Id: peerId}
	if report == nil {
		return status
	}
	status.Model = report.Model
	status.Chip = report.Chip
	status.Kind = kindFromName(report.Kind)
	status.Hostname = report.Hostname
	status.Platform = report.Platform
	status.OsVersion = report.OSVersion
	status.AppVersion = report.AppVersion
	return status
}

// online reports whether the pool holds a live connection to the device, LAN
// or iroh. Pick never dials.
func (d *devices) online(ctx context.Context, peerId string) bool {
	if d.pool == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, pickTimeout)
	defer cancel()
	p, err := d.pool.Pick(ctx, peerId)
	return err == nil && p != nil && !p.IsClosed()
}
