package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace/keyvalueservice"
)

// Every device of the account writes one row under reportKey in the Tech
// Space's key-value store: what it is, and when it last synced with the
// cloud. any-sync keeps one row per key and writer, signed by the device key
// and the account key, so a row is a device's own claim and nobody else can
// write it. A row is what puts a device on the device list, and what makes a
// peer id an own device for the direct sync state.
const reportKey = "devices/report/v1"

const (
	// reportMinInterval is how often a row is rewritten for nothing but a
	// newer cloud sync time
	reportMinInterval = 15 * time.Minute
	// reportMaxAge is when a row is rewritten although nothing changed, so
	// that its timestamp says the device is in use
	reportMaxAge = 24 * time.Hour
	// reportSubscription names the service's subscription to reportKey
	reportSubscription = "deviceList"
	// maxTextLen bounds, in characters, every text a device list row shows:
	// the fields of a report and a nickname. A row is written by a device of
	// the account, but that is no reason to hand a megabyte to every client.
	maxTextLen = 128
)

// deviceReport is the value of a row. It is JSON: a reader ignores the fields
// it does not know.
type deviceReport struct {
	Model     string `json:"model,omitempty"`
	Chip      string `json:"chip,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Hostname  string `json:"hostname,omitempty"`
	Platform  string `json:"platform,omitempty"`
	OSVersion string `json:"osVersion,omitempty"`
	// AppVersion is the client's version, as it passed it at start
	AppVersion string `json:"appVersion,omitempty"`
	// LastCloudSyncAt is the unix time of the device's latest equal
	// comparison with a responsible node in a content space, by its own
	// clock; 0 until the first one
	LastCloudSyncAt int64 `json:"lastCloudSyncAt,omitempty"`
}

// sameDevice reports whether two reports say the same about the device,
// whatever their cloud sync time.
func (r deviceReport) sameDevice(other deviceReport) bool {
	r.LastCloudSyncAt, other.LastCloudSyncAt = 0, 0
	return r == other
}

// bounded returns the report with every text cut to maxTextLen and a time
// that cannot be one set to zero.
func (r deviceReport) bounded() deviceReport {
	r.Model = clip(r.Model)
	r.Chip = clip(r.Chip)
	r.Kind = clip(r.Kind)
	r.Hostname = clip(r.Hostname)
	r.Platform = clip(r.Platform)
	r.OSVersion = clip(r.OSVersion)
	r.AppVersion = clip(r.AppVersion)
	if r.LastCloudSyncAt < 0 {
		r.LastCloudSyncAt = 0
	}
	return r
}

// clip cuts a text to maxTextLen characters.
func clip(s string) string {
	if len(s) <= maxTextLen {
		// at most maxTextLen bytes is at most maxTextLen characters
		return s
	}
	if utf8.RuneCountInString(s) <= maxTextLen {
		return s
	}
	return string([]rune(s)[:maxTextLen])
}

var errReportNotObject = errors.New("device report is not a JSON object")

// decodeReport reads the value of a row written by another device.
func decodeReport(data []byte) (deviceReport, error) {
	// "null" and a bare number decode into a struct without an error
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return deviceReport{}, errReportNotObject
	}
	var report deviceReport
	if err := json.Unmarshal(data, &report); err != nil {
		return deviceReport{}, fmt.Errorf("decode device report: %w", err)
	}
	return report.bounded(), nil
}

var kindNames = map[model.DeviceStatusKind]string{
	model.DeviceStatus_Phone:   "phone",
	model.DeviceStatus_Tablet:  "tablet",
	model.DeviceStatus_Laptop:  "laptop",
	model.DeviceStatus_Desktop: "desktop",
	model.DeviceStatus_Server:  "server",
}

func kindName(kind model.DeviceStatusKind) string {
	if name, ok := kindNames[kind]; ok {
		return name
	}
	return "unknown"
}

func kindFromName(name string) model.DeviceStatusKind {
	for kind, kindName := range kindNames {
		if kindName == name {
			return kind
		}
	}
	return model.DeviceStatus_Unknown
}

// reportStore is the part of the Tech Space's key-value service the reports
// need.
type reportStore interface {
	Get(ctx context.Context, key string) ([]keyvalueservice.Value, error)
	Set(ctx context.Context, key string, value []byte) error
	SubscribeForKey(key string, subscriptionName string, observerFunc keyvalueservice.ObserverFunc) error
	UnsubscribeFromKey(key string, subscriptionName string) error
}

// localReportLocked is what this device reports of itself right now.
func (d *devices) localReportLocked() deviceReport {
	return deviceReport{
		Model:           d.local.Model,
		Chip:            d.local.Chip,
		Kind:            kindName(d.local.Kind),
		Hostname:        d.local.Hostname,
		Platform:        d.platform,
		OSVersion:       d.local.OSVersion,
		AppVersion:      d.appVersion,
		LastCloudSyncAt: d.cloudSyncAt,
	}.bounded()
}

// reportRow is a row that was decoded and found to be a report of this
// account.
type reportRow struct {
	peerId string
	// ts is the row's timestamp in microseconds, by its writer's clock
	ts     int64
	report deviceReport
}

// decodeRows turns rows into reports, outside the mutex: decoding and the
// log line for a row that cannot be read must not hold up a local change.
// news says whether a row is worth decoding: a row that is no newer than the
// one already known is skipped, which is nearly every row of a periodic
// read.
//
// A row that is not a valid report of this account is dropped: any-sync
// verifies the signatures of a row, not that its signer may write to the
// space.
func (d *devices) decodeRows(rows []keyvalueservice.Value, news func(peerId string, ts int64) bool) []reportRow {
	decoded := make([]reportRow, 0, len(rows))
	for _, row := range rows {
		if row.PeerId == "" || row.Identity != d.accountId || !news(row.PeerId, row.TimestampMicro) {
			continue
		}
		report, err := decodeReport(row.Data)
		if err != nil {
			log.Warnf("skip device report of %s: %v", row.PeerId, err)
			continue
		}
		decoded = append(decoded, reportRow{peerId: row.PeerId, ts: row.TimestampMicro, report: report})
	}
	return decoded
}

// newsLocked reports whether a row with this timestamp would change what is
// known of its writer.
func (d *devices) newsLocked(peerId string, ts int64) bool {
	if peerId == d.localPeerId {
		return !d.ownReportKnown || ts > d.ownReportTs
	}
	dev, known := d.devices[peerId]
	return !known || dev.report == nil || ts > dev.reportTs
}

// readReports reads every row and merges it into the roster. It is also how
// a row that could not be decrypted or parsed before gets in: it is called
// on every tick.
func (d *devices) readReports(ctx context.Context, store reportStore) error {
	rows, err := store.Get(ctx, reportKey)
	if err != nil {
		return fmt.Errorf("read device reports: %w", err)
	}
	// what is known now, to decide outside the lock which rows to decode
	type version struct {
		ts     int64
		report bool
	}
	d.mu.Lock()
	known := make(map[string]version, len(d.devices))
	for peerId, dev := range d.devices {
		known[peerId] = version{ts: dev.reportTs, report: dev.report != nil}
	}
	ownTs, ownKnown := d.ownReportTs, d.ownReportKnown
	d.mu.Unlock()

	decoded := d.decodeRows(rows, func(peerId string, ts int64) bool {
		if peerId == d.localPeerId {
			return !ownKnown || ts > ownTs
		}
		v, ok := known[peerId]
		return !ok || !v.report || ts > v.ts
	})
	d.mergeReports(ctx, decoded, true)
	return nil
}

// onReport is the subscription's callback: one row was written, here or on
// another device.
func (d *devices) onReport(_ string, row keyvalueservice.Value) {
	decoded := d.decodeRows([]keyvalueservice.Value{row}, func(string, int64) bool { return true })
	d.mergeReports(context.Background(), decoded, false)
}

// mergeReports takes decoded rows into the roster. complete says that they
// come from a read of all rows, after which the roster counts as loaded.
func (d *devices) mergeReports(ctx context.Context, rows []reportRow, complete bool) {
	now := d.now()
	changed := false
	var admitted []string
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	for _, row := range rows {
		// the state may have moved on while the rows were decoded
		if !d.newsLocked(row.peerId, row.ts) {
			continue
		}
		rowChanged, isNew := d.mergeReportLocked(row, now)
		changed = changed || rowChanged
		if isNew {
			admitted = append(admitted, row.peerId)
		}
	}
	if complete && !d.rosterLoaded {
		d.rosterLoaded = true
		changed = true
	}
	d.mu.Unlock()

	// A device can be connected before its report is read: its connection
	// event was then dropped as a stranger's. With a report that is old, it
	// would be listed as inactive and get no pending changes although it is
	// here. So a device that joins the roster is looked up in the pool.
	for _, peerId := range admitted {
		if d.online(ctx, peerId) {
			d.mu.Lock()
			if dev, ok := d.devices[peerId]; ok && !d.closed {
				d.stampConnectedLocked(peerId, dev, d.now())
			}
			d.mu.Unlock()
		}
	}
	if changed {
		d.notify()
	}
}

// mergeReportLocked takes one row into the roster. It reports whether a row
// of the device list changed, and whether the device is new to the roster.
// Rows are ordered by the raw timestamp their writer signed.
func (d *devices) mergeReportLocked(row reportRow, now time.Time) (changed, isNew bool) {
	if row.peerId == d.localPeerId {
		d.ownReport, d.ownReportTs, d.ownReportKnown = row.report, row.ts, true
		// what this device published before a restart: without it, a start
		// offline would publish "never synced" over a good time
		if at := min(row.report.LastCloudSyncAt, now.Unix()); at > d.cloudSyncAt {
			d.cloudSyncAt = at
			d.markSelfDirtyLocked()
		}
		// the own row is built from what this device is, not from what it
		// wrote
		return false, false
	}
	dev, known := d.devices[row.peerId]
	if !known {
		dev = newDeviceState()
		d.devices[row.peerId] = dev
	}
	if row.ts > dev.reportTs || dev.reportSeenAt == 0 {
		// The effective time of a row is the earlier of what its writer
		// signed and when it was first seen here. It is kept: a row dated
		// in the future must not look fresh again at every start.
		d.beforeEvidenceLocked(row.peerId, dev, now)
		dev.reportTs = row.ts
		dev.reportSeenAt = min(row.ts/int64(time.Second/time.Microsecond), now.Unix())
		d.afterEvidenceLocked(row.peerId, dev, now)
		d.markDeviceDirtyLocked(row.peerId)
	}
	report := row.report
	dev.report = &report
	return true, !known
}

// reportDue decides whether this device's row is written now.
func reportDue(stored deviceReport, storedKnown bool, storedAt time.Time, current deviceReport, now time.Time) bool {
	switch {
	case !storedKnown:
		return true
	case !stored.sameDevice(current):
		return true
	case now.Sub(storedAt) >= reportMaxAge:
		return true
	case stored.LastCloudSyncAt == current.LastCloudSyncAt:
		return false
	case stored.LastCloudSyncAt == 0:
		// the first cloud sync is news at once: a device that runs for a
		// minute must not stay "unknown" on its siblings for days
		return true
	}
	return now.Sub(storedAt) >= reportMinInterval
}

// writeReport writes this device's row when it is due. The roster must have
// been read first: the stored row decides.
func (d *devices) writeReport(ctx context.Context, store reportStore) error {
	now := d.now()
	d.mu.Lock()
	if d.closed || !d.rosterLoaded {
		d.mu.Unlock()
		return nil
	}
	current := d.localReportLocked()
	storedAt := time.UnixMicro(d.ownReportTs)
	due := reportDue(d.ownReport, d.ownReportKnown, storedAt, current, now)
	d.mu.Unlock()
	if !due {
		return nil
	}
	data, err := json.Marshal(current)
	if err != nil {
		return fmt.Errorf("encode device report: %w", err)
	}
	if err = store.Set(ctx, reportKey, data); err != nil {
		return fmt.Errorf("write device report: %w", err)
	}
	d.mu.Lock()
	// the subscription delivers the row as well, with the timestamp it was
	// signed with; until then this stops a second write
	if ts := now.UnixMicro(); ts > d.ownReportTs || !d.ownReportKnown {
		d.ownReport, d.ownReportTs, d.ownReportKnown = current, ts, true
	}
	d.mu.Unlock()
	return nil
}
