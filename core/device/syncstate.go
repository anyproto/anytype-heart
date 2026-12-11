package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	anystore "github.com/anyproto/any-store/v2"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/util/keyvaluestore"
)

// The direct sync state is what this device observed itself about each of
// the account's other devices: when a comparison last found the two equal,
// when they were last connected, and which trees this device changed that
// the other one has not been seen to have. It never leaves the device.
//
// It mirrors the object sync status, which keeps the same for the
// responsible node: a local change makes a tree pending (TreeChanged), and a
// completed comparison with a device confirms every tree it did not list as
// different (RoundDone).
//
// Everything is kept in maps under the service's one mutex. The mutex is a
// leaf: nothing is read from disk, sent or called back while it is held, and
// no other lock is taken under it. Both hooks run on hot paths: TreeChanged
// under the lock of the tree that changed, on every local change.

const (
	// syncCollection is the collection of the account's common database
	// that keeps the state. "devices" was the retired cache's name.
	syncCollection = "device_sync"
	// retiredCollection is the cache of the old devices list
	retiredCollection = "devices"

	// maxPendingPerSpace bounds the trees kept for one device in one space,
	// and maxPendingTotal the trees kept in all. Past either a set is
	// replaced by "everything since".
	maxPendingPerSpace = 2000
	maxPendingTotal    = 20000

	// activeWindow is how long a device stays active without evidence of it
	activeWindow = 90 * 24 * time.Hour
	// stampInterval is how far a timestamp must move to be saved again:
	// rounds come every twenty seconds, and nobody needs them on disk
	stampInterval = time.Minute
	// stateFlushInterval is how often changed documents are written
	stateFlushInterval = 10 * time.Second
	// stateFlushTimeout bounds a periodic flush and the last one
	stateFlushTimeout = 10 * time.Second
	// backgroundFlushTimeout bounds the flush made when the app goes to the
	// background, which the OS may give little time. It covers the wait for
	// a flush that is under way.
	backgroundFlushTimeout = 2 * time.Second

	selfDocId        = "self"
	deviceDocPrefix  = "d/"
	pendingDocSep    = "/"
	pendingDocPrefix = "p/"
)

// deviceState is what is known about one other device of the account.
type deviceState struct {
	// report is the device's latest valid report, nil when the device is
	// known only from the saved state and its row has not been read yet
	report *deviceReport
	// reportTs is the row's own timestamp in microseconds, by its writer's
	// clock; reportSeenAt is its effective unix time (mergeReportLocked)
	reportTs     int64
	reportSeenAt int64

	// lastSyncedAt is the unix time of the latest comparison with the
	// device that found a content space equal
	lastSyncedAt int64
	// lastConnectedAt is when the device was last seen connected, or
	// compared with
	lastConnectedAt int64
	// savedSyncedAt and savedConnectedAt are the values last marked to be
	// saved (stampInterval)
	savedSyncedAt    int64
	savedConnectedAt int64

	// differing holds the content spaces whose latest comparison on the
	// current connection found a difference. Memory only, and only kept
	// without hosted sync.
	differing map[string]struct{}
	// pending holds, per content space, the trees this device changed and
	// the device was not seen to have
	pending map[string]*pendingSet

	// wasActive is the active state the last tick saw
	wasActive bool
}

func newDeviceState() *deviceState {
	return &deviceState{
		differing: map[string]struct{}{},
		pending:   map[string]*pendingSet{},
	}
}

// pendingSet is the pending trees of one device in one space.
type pendingSet struct {
	// trees maps a tree to the unix time of its first unconfirmed change
	trees map[string]int64
	// allSince, when set, says "every tree of the space, since then": the
	// set outgrew its bound
	allSince int64
}

func (p *pendingSet) empty() bool {
	return p.allSince == 0 && len(p.trees) == 0
}

// since is the earliest unconfirmed change of the set, 0 when it is empty.
func (p *pendingSet) since() int64 {
	since := p.allSince
	for _, at := range p.trees {
		if since == 0 || at < since {
			since = at
		}
	}
	return since
}

// lastEvidence is the unix time of the latest evidence of the device: its
// report, a connection, a comparison. 0 when there is none.
func (dev *deviceState) lastEvidence() int64 {
	return max(dev.reportSeenAt, dev.lastSyncedAt, dev.lastConnectedAt)
}

// active reports whether there is evidence of the device within the active
// window. A report that arrived through a third device counts. Being active
// decides only where the device is listed and whether its pending changes
// are tracked.
func (dev *deviceState) active(now time.Time) bool {
	last := dev.lastEvidence()
	return last > 0 && now.Sub(time.Unix(last, 0)) < activeWindow
}

// expired reports whether the device was heard of, and not within the active
// window. A device nothing is known of yet is neither active nor expired.
func (dev *deviceState) expired(now time.Time) bool {
	last := dev.lastEvidence()
	return last > 0 && now.Sub(time.Unix(last, 0)) >= activeWindow
}

// pendingSince is the earliest change the device may lack, 0 for none.
func (dev *deviceState) pendingSince() int64 {
	var since int64
	for _, set := range dev.pending {
		if at := set.since(); at != 0 && (since == 0 || at < since) {
			since = at
		}
	}
	return since
}

// beforeEvidenceLocked is called before fresh evidence of a device is
// recorded. A device that had left the active window was not tracked
// meanwhile: what was pending for it before says nothing true any more, and
// must not come back to life with the device.
func (d *devices) beforeEvidenceLocked(peerId string, dev *deviceState, now time.Time) {
	if dev.expired(now) {
		d.dropAllPendingLocked(peerId, dev)
	}
}

// afterEvidenceLocked is called after the evidence of a device changed: it
// keeps the set of tracked devices, the ones a local change is pending for.
func (d *devices) afterEvidenceLocked(peerId string, dev *deviceState, now time.Time) {
	// the tick announces a device that left the window by the passing of
	// time; a change by evidence is announced by whoever recorded it
	dev.wasActive = dev.active(now)
	if dev.wasActive {
		d.tracked[peerId] = dev
	} else {
		delete(d.tracked, peerId)
	}
}

// syncDoc is one document of the saved state. Local is the peer id of the
// device that wrote it: heart regenerates a lost device key in place, and
// the new device has no history with anybody.
type syncDoc struct {
	Local string `json:"l"`
	Peer  string `json:"p,omitempty"`
	Space string `json:"s,omitempty"`

	// of a device
	LastSyncedAt    int64 `json:"synced,omitempty"`
	LastConnectedAt int64 `json:"connected,omitempty"`
	ReportTs        int64 `json:"reportTs,omitempty"`
	ReportSeenAt    int64 `json:"reportSeen,omitempty"`
	// Name and Hidden are the device's settings as last read from the
	// account Object, so that a row shows them from the start of a run (in
	// the "self" document: this device's nickname)
	Name   string `json:"name,omitempty"`
	Hidden bool   `json:"hidden,omitempty"`

	// of this device
	LastCloudSyncAt int64 `json:"cloud,omitempty"`

	// of a device's pending set in a space
	AllSince int64            `json:"all,omitempty"`
	Trees    map[string]int64 `json:"trees,omitempty"`
}

func deviceDocId(peerId string) string {
	return deviceDocPrefix + peerId
}

func pendingDocId(peerId, spaceId string) string {
	return pendingDocPrefix + peerId + pendingDocSep + spaceId
}

// TreeChanged is called for every change this device makes to a tree
// (objectsyncstatus.LocalChangeObserver). The tree becomes pending for every
// tracked device.
func (d *devices) TreeChanged(spaceId, treeId string) {
	if d.hosted || spaceId == "" || treeId == "" {
		// with hosted sync the node delivers the change, and no device is
		// warned about
		return
	}
	changed := false
	d.mu.Lock()
	// The Tech Space is left out: heart writes there on its own (the inbox
	// offset, space views, a device's nickname), and none of that is the
	// user's work.
	if !d.closed && spaceId != d.techSpaceId {
		// only the tracked devices: an account can have hundreds of rows
		// of installs that are long gone
		at := d.now().Unix()
		for peerId, dev := range d.tracked {
			if d.addPendingLocked(peerId, dev, spaceId, treeId, at) {
				changed = true
			}
		}
	}
	d.mu.Unlock()
	if changed {
		d.notify()
	}
}

// addPendingLocked makes the tree pending for the device and reports whether
// the device had nothing pending before.
func (d *devices) addPendingLocked(peerId string, dev *deviceState, spaceId, treeId string, at int64) (first bool) {
	set := dev.pending[spaceId]
	if set != nil {
		if set.allSince != 0 {
			return false
		}
		if _, known := set.trees[treeId]; known {
			// the common case while typing: nothing changes, nothing is
			// written
			return false
		}
	}
	first = len(dev.pending) == 0
	if set == nil {
		set = &pendingSet{trees: map[string]int64{}}
		dev.pending[spaceId] = set
	}
	if len(set.trees) >= maxPendingPerSpace || d.pendingTotal >= maxPendingTotal {
		// too many to keep one by one: from here on the whole space counts
		// as pending, since its earliest change
		since := set.since()
		if since == 0 {
			since = at
		}
		d.pendingTotal -= len(set.trees)
		set.trees, set.allSince = nil, since
	} else {
		set.trees[treeId] = at
		d.pendingTotal++
	}
	d.dirty[pendingDocId(peerId, spaceId)] = struct{}{}
	return first
}

// dropPendingLocked forgets the device's pending set of a space.
func (d *devices) dropPendingLocked(peerId string, dev *deviceState, spaceId string) {
	set, ok := dev.pending[spaceId]
	if !ok {
		return
	}
	d.pendingTotal -= len(set.trees)
	delete(dev.pending, spaceId)
	d.dirty[pendingDocId(peerId, spaceId)] = struct{}{}
}

func (d *devices) dropAllPendingLocked(peerId string, dev *deviceState) {
	for spaceId := range dev.pending {
		d.dropPendingLocked(peerId, dev, spaceId)
	}
}

// RoundDone is called when a head-sync comparison with a peer completed
// (treesyncer.RoundObserver): existing are the trees that differ or that the
// peer lacks, missing the ones this device lacks. Only the transfers are
// queued at that point.
//
// The peer can be anybody: a node, an own device, another member's device on
// the LAN. Only a device of the roster changes the state of a device.
func (d *devices) RoundDone(spaceId, peerId string, responsible bool, existing, missing []string) {
	equal := len(existing) == 0 && len(missing) == 0
	if responsible {
		d.cloudRound(spaceId, equal)
		return
	}
	d.mu.Lock()
	dev, own := d.devices[peerId]
	// The list of differing trees is needed only to confirm pending trees:
	// with none pending for the space, the round's result is all that counts.
	needDiffers := own && len(existing) > 0 && dev.pending[spaceId] != nil
	d.mu.Unlock()
	if !own {
		return
	}
	// built outside the lock: a comparison of a large space can list
	// thousands of trees
	var differs map[string]struct{}
	if needDiffers {
		differs = make(map[string]struct{}, len(existing))
		for _, id := range existing {
			differs[id] = struct{}{}
		}
	}

	changed := false
	d.mu.Lock()
	if dev, own := d.devices[peerId]; own && !d.closed {
		// With trees differing and no list of them, nothing can be
		// confirmed: a set that appeared since the check above waits for
		// the next round.
		confirm := len(existing) == 0 || differs != nil
		changed = d.applyRoundLocked(spaceId, peerId, dev, differs, confirm, equal)
	}
	d.mu.Unlock()
	if changed {
		d.notify()
	}
}

// applyRoundLocked records a completed comparison with an own device and
// reports whether its row changed in a way a client is told about.
func (d *devices) applyRoundLocked(spaceId, peerId string, dev *deviceState, differs map[string]struct{}, confirm, equal bool) (changed bool) {
	now := d.now()
	// a comparison is a connection: the active window does not depend on
	// the connection events alone
	d.stampConnectedLocked(peerId, dev, now)
	wasPending, wasSyncing := len(dev.pending) > 0, len(dev.differing) > 0
	if set, ok := dev.pending[spaceId]; ok && confirm {
		d.confirmLocked(peerId, dev, spaceId, set, differs)
	}
	// "Last synced" is about the user's content. A device that only compared
	// the Tech Space has none of it yet.
	switch {
	case spaceId == d.techSpaceId:
	case equal:
		delete(dev.differing, spaceId)
		dev.lastSyncedAt = now.Unix()
		if dev.lastSyncedAt-dev.savedSyncedAt >= int64(stampInterval/time.Second) {
			dev.savedSyncedAt = dev.lastSyncedAt
			d.markDeviceDirtyLocked(peerId)
		}
	case !d.hosted:
		// with hosted sync "syncing" with a device is never shown
		dev.differing[spaceId] = struct{}{}
	}
	return wasPending != (len(dev.pending) > 0) || wasSyncing != (len(dev.differing) > 0)
}

// confirmLocked drops from the device's pending set of a space every tree
// the comparison did not list as different: the device has those.
func (d *devices) confirmLocked(peerId string, dev *deviceState, spaceId string, set *pendingSet, differs map[string]struct{}) {
	if len(differs) == 0 {
		// nothing differs: also "everything since" is confirmed
		d.dropPendingLocked(peerId, dev, spaceId)
		return
	}
	removed := false
	for treeId := range set.trees {
		if _, stillDiffers := differs[treeId]; !stillDiffers {
			delete(set.trees, treeId)
			d.pendingTotal--
			removed = true
		}
	}
	if set.empty() {
		d.dropPendingLocked(peerId, dev, spaceId)
		return
	}
	if removed {
		d.dirty[pendingDocId(peerId, spaceId)] = struct{}{}
	}
}

// cloudRound records a comparison with a responsible node: an equal one in a
// content space is this device's cloud sync time.
func (d *devices) cloudRound(spaceId string, equal bool) {
	if !equal {
		return
	}
	first := false
	d.mu.Lock()
	if !d.closed && spaceId != d.techSpaceId {
		now := d.now().Unix()
		first = d.cloudSyncAt == 0
		d.cloudSyncAt = now
		if now-d.savedCloudSyncAt >= int64(stampInterval/time.Second) {
			d.markSelfDirtyLocked()
		}
	}
	d.mu.Unlock()
	if first {
		// the first cloud sync is reported at once (reportDue)
		d.signal(d.reportNow)
		d.notify()
	}
}

// stampConnectedLocked records that the device is connected now.
func (d *devices) stampConnectedLocked(peerId string, dev *deviceState, now time.Time) {
	d.beforeEvidenceLocked(peerId, dev, now)
	dev.lastConnectedAt = now.Unix()
	d.afterEvidenceLocked(peerId, dev, now)
	if dev.lastConnectedAt-dev.savedConnectedAt >= int64(stampInterval/time.Second) {
		dev.savedConnectedAt = dev.lastConnectedAt
		d.markDeviceDirtyLocked(peerId)
	}
}

// markStampsDirty marks every time that moved since it was last marked. The
// times move with every round and are saved at most once per stampInterval;
// when the account stops or the app goes to the background, the exact values
// are saved.
func (d *devices) markStampsDirty() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for peerId, dev := range d.devices {
		if dev.lastSyncedAt != dev.savedSyncedAt || dev.lastConnectedAt != dev.savedConnectedAt {
			dev.savedSyncedAt, dev.savedConnectedAt = dev.lastSyncedAt, dev.lastConnectedAt
			d.markDeviceDirtyLocked(peerId)
		}
	}
	if d.cloudSyncAt != d.savedCloudSyncAt {
		d.markSelfDirtyLocked()
	}
}

func (d *devices) markDeviceDirtyLocked(peerId string) {
	d.dirty[deviceDocId(peerId)] = struct{}{}
}

func (d *devices) markSelfDirtyLocked() {
	d.savedCloudSyncAt = d.cloudSyncAt
	d.dirty[selfDocId] = struct{}{}
}

// docLocked builds the document with the given id from the current state;
// ok is false when the state no longer has it and the document is deleted.
func (d *devices) docLocked(id string) (doc syncDoc, ok bool) {
	doc.Local = d.localPeerId
	switch {
	case id == selfDocId:
		doc.LastCloudSyncAt = d.cloudSyncAt
		doc.Name = d.settings[d.localPeerId].Name
		return doc, true
	case strings.HasPrefix(id, deviceDocPrefix):
		peerId := strings.TrimPrefix(id, deviceDocPrefix)
		dev, known := d.devices[peerId]
		if !known {
			return doc, false
		}
		doc.Peer = peerId
		doc.LastSyncedAt, doc.LastConnectedAt = dev.lastSyncedAt, dev.lastConnectedAt
		doc.ReportTs, doc.ReportSeenAt = dev.reportTs, dev.reportSeenAt
		doc.Name, doc.Hidden = d.settings[peerId].Name, d.settings[peerId].Hidden
		return doc, true
	case strings.HasPrefix(id, pendingDocPrefix):
		peerId, spaceId, valid := strings.Cut(strings.TrimPrefix(id, pendingDocPrefix), pendingDocSep)
		if !valid {
			return doc, false
		}
		dev, known := d.devices[peerId]
		if !known {
			return doc, false
		}
		set, has := dev.pending[spaceId]
		if !has || set.empty() {
			return doc, false
		}
		doc.Peer, doc.Space, doc.AllSince = peerId, spaceId, set.allSince
		// a copy: the document is written after the lock is released
		doc.Trees = make(map[string]int64, len(set.trees))
		for treeId, at := range set.trees {
			doc.Trees[treeId] = at
		}
		return doc, true
	}
	return doc, false
}

// docWrite is one document of a flush: written, or deleted when the state no
// longer has it.
type docWrite struct {
	id     string
	doc    syncDoc
	exists bool
}

// flush writes the documents that changed.
//
// One flush runs at a time, from taking its copy of the state to the commit:
// two that overlap could commit in the wrong order, an older copy over a
// newer one, and both would report success. A caller waits for the flush
// under way within its own deadline; the one made when the app goes to the
// background has two seconds for all of it.
//
// The changed documents are copied and their marks cleared under the state
// mutex; the writing happens outside it, in one transaction, so that a flush
// is saved whole or not at all. A change made meanwhile sets its mark again
// and is written by the next flush. When the flush fails or runs out of
// time, every document of it is marked again.
func (d *devices) flush(ctx context.Context) error {
	if d.store == nil || d.stateLost {
		return nil
	}
	select {
	case d.flushing <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("wait for the flush under way: %w", ctx.Err())
	}
	defer func() { <-d.flushing }()

	d.mu.Lock()
	writes := make([]docWrite, 0, len(d.dirty))
	for id := range d.dirty {
		doc, exists := d.docLocked(id)
		writes = append(writes, docWrite{id: id, doc: doc, exists: exists})
	}
	clear(d.dirty)
	d.mu.Unlock()
	if len(writes) == 0 {
		return nil
	}

	if err := d.writeDocs(ctx, writes); err != nil {
		d.mu.Lock()
		for _, w := range writes {
			d.dirty[w.id] = struct{}{}
		}
		d.mu.Unlock()
		return fmt.Errorf("save device sync state: %w", err)
	}
	return nil
}

// writeDocs writes the documents in one transaction.
func (d *devices) writeDocs(ctx context.Context, writes []docWrite) (err error) {
	tx, err := d.store.WriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	for _, w := range writes {
		// checked between documents: a deadline that passed must not be
		// run over by the documents that are left
		if err = ctx.Err(); err != nil {
			return fmt.Errorf("out of time: %w", err)
		}
		if !w.exists {
			if err = d.store.Delete(tx.Context(), w.id); err != nil {
				return fmt.Errorf("delete %s: %w", w.id, err)
			}
			continue
		}
		data, marshalErr := json.Marshal(w.doc)
		if marshalErr != nil {
			return fmt.Errorf("encode %s: %w", w.id, marshalErr)
		}
		if err = d.store.Set(tx.Context(), w.id, data); err != nil {
			return fmt.Errorf("write %s: %w", w.id, err)
		}
	}
	// the last document may have used up what was left: a commit is not
	// started past the deadline
	if err = ctx.Err(); err != nil {
		return fmt.Errorf("out of time: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// savedDoc is a document as it was read.
type savedDoc struct {
	id  string
	doc syncDoc
}

// readDocs reads the saved documents. One that cannot be decoded is skipped
// and logged: it must not cost the others.
func (d *devices) readDocs(ctx context.Context) ([]savedDoc, error) {
	var saved []savedDoc
	iterator := d.store.Iterator(ctx)
	for id, data := range iterator.All() {
		var doc syncDoc
		if err := json.Unmarshal(data, &doc); err != nil {
			log.Warnf("skip saved device sync document %s: %v", id, err)
			continue
		}
		saved = append(saved, savedDoc{id: id, doc: doc})
	}
	if err := iterator.Err(); err != nil {
		return nil, fmt.Errorf("read saved state: %w", err)
	}
	return saved, nil
}

// loadState reads the saved state. It runs in Init, before any space runs,
// so that a change made before the reports are read is still recorded for
// the devices known in the last session.
//
// When the state cannot be read at all, the run goes on without it and saves
// nothing: what is on disk may be good, and is not to be overwritten by a
// state that started empty.
func (d *devices) loadState(ctx context.Context) error {
	saved, err := d.readDocs(ctx)
	if err != nil {
		d.stateLost = true
		return fmt.Errorf("load device sync state: %w", err)
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	// stale documents are deleted by the first flush
	var stale []string
	var pending []savedDoc
	for _, s := range saved {
		id, doc := s.id, s.doc
		switch {
		case doc.Local != d.localPeerId:
			// written under another device key of this repository
			stale = append(stale, id)
		case id == selfDocId:
			d.cloudSyncAt, d.savedCloudSyncAt = doc.LastCloudSyncAt, doc.LastCloudSyncAt
			if doc.Name != "" {
				d.settings[d.localPeerId] = domain.DeviceSettings{Name: clip(doc.Name)}
			}
		case strings.HasPrefix(id, deviceDocPrefix) && doc.Peer != "" && doc.Peer != d.localPeerId:
			dev := d.loadedDeviceLocked(doc.Peer)
			dev.lastSyncedAt, dev.savedSyncedAt = doc.LastSyncedAt, doc.LastSyncedAt
			dev.lastConnectedAt, dev.savedConnectedAt = doc.LastConnectedAt, doc.LastConnectedAt
			dev.reportTs, dev.reportSeenAt = doc.ReportTs, doc.ReportSeenAt
			if doc.Name != "" || doc.Hidden {
				d.settings[doc.Peer] = domain.DeviceSettings{Name: clip(doc.Name), Hidden: doc.Hidden}
			}
		case strings.HasPrefix(id, pendingDocPrefix) && doc.Peer != "" && doc.Peer != d.localPeerId && doc.Space != "":
			pending = append(pending, s)
		default:
			stale = append(stale, id)
		}
	}
	for _, p := range pending {
		if d.hosted {
			// with hosted sync nothing is pending for anybody
			stale = append(stale, p.id)
			continue
		}
		// A pending set whose device has no document of its own keeps its
		// device: the set is the user's warning, and the device's report
		// will say the rest.
		dev := d.loadedDeviceLocked(p.doc.Peer)
		set := &pendingSet{trees: p.doc.Trees, allSince: p.doc.AllSince}
		if set.trees == nil {
			set.trees = map[string]int64{}
		}
		dev.pending[p.doc.Space] = set
		d.pendingTotal += len(set.trees)
	}
	for _, id := range stale {
		d.dirty[id] = struct{}{}
	}
	// Before anything of this run is recorded: a device that left the
	// active window while heart was not running loses what was pending for
	// it, as it would have at the tick.
	for peerId, dev := range d.devices {
		d.beforeEvidenceLocked(peerId, dev, now)
		d.afterEvidenceLocked(peerId, dev, now)
	}
	return nil
}

func (d *devices) loadedDeviceLocked(peerId string) *deviceState {
	dev, known := d.devices[peerId]
	if !known {
		dev = newDeviceState()
		d.devices[peerId] = dev
	}
	return dev
}

// openStore opens the collection of the saved state and drops the cache of
// the retired devices list. The documents are kept as raw JSON, decoded one
// by one (readDocs).
func openStore(ctx context.Context, db anystore.DB) (keyvaluestore.Store[[]byte], error) {
	retired, err := db.OpenCollection(ctx, retiredCollection)
	switch {
	case err == nil:
		if err = retired.Drop(ctx); err != nil {
			log.Warnf("drop the retired devices cache: %v", err)
		}
	case !errors.Is(err, anystore.ErrCollectionNotFound):
		log.Warnf("open the retired devices cache: %v", err)
	}
	store, err := keyvaluestore.New(db, syncCollection, keyvaluestore.BytesMarshal, keyvaluestore.BytesUnmarshal)
	if err != nil {
		return nil, fmt.Errorf("open device sync collection: %w", err)
	}
	return store, nil
}
