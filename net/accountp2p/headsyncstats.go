package accountp2p

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"go.uber.org/zap"
)

const HeadSyncStatsCName = "net.accountp2p.headsync"

// headSyncLogInterval is the pace of the summary log line.
const headSyncLogInterval = 10 * time.Minute

// HeadSyncStats counts what head sync with own devices over iroh costs, per
// space and device. Two devices that both lack a node diff each other in both
// directions, and nothing deduplicates that yet: these numbers are there to
// decide whether it is worth it. They are a debug stat and a low-rate log
// line, not telemetry.
type HeadSyncStats struct {
	stats debugstat.StatService

	mu      sync.Mutex
	entries map[headSyncKey]*headSyncEntry
	dirty   bool

	now    func() time.Time
	cancel context.CancelFunc
	done   chan struct{}
}

// sameRoundGap tells the two whole-range requests of one round apart from two
// rounds: a round that finds a difference asks for the whole range twice in a
// row (the hash check, then the diff's first step), and two rounds are a
// head-sync period apart.
const sameRoundGap = 5 * time.Second

type headSyncKey struct {
	spaceId string
	peerId  string
}

type headSyncEntry struct {
	// initiated rounds: this device asked. A round is one diff with the
	// device; a round of a single request found the space hashes equal.
	initiated       int64
	initiatedNoDiff int64
	initiatedFailed int64
	updated         time.Time
	initiatedRPCs   int64
	initiatedSent   int64
	initiatedRecv   int64
	treesSynced     int64

	// received rounds: the device asked. A round starts with the request for
	// the whole key range; its length is known only once the next one starts.
	received       int64
	receivedNoDiff int64
	receivedRPCs   int64
	receivedSent   int64
	receivedRecv   int64
	openRoundRPCs  int
	openRoundStart time.Time
}

// HeadSyncStat is one row of the debug stat.
type HeadSyncStat struct {
	SpaceId string `json:"spaceId"`
	PeerId  string `json:"peerId"`

	InitiatedRounds       int64 `json:"initiatedRounds"`
	InitiatedNoDifference int64 `json:"initiatedNoDifference"`
	// InitiatedFailed counts the rounds in which a diff request failed;
	// they are neither "no difference" nor a completed diff
	InitiatedFailed        int64 `json:"initiatedFailed"`
	InitiatedRPCs          int64 `json:"initiatedRpcs"`
	InitiatedBytesSent     int64 `json:"initiatedBytesSent"`
	InitiatedBytesReceived int64 `json:"initiatedBytesReceived"`
	// TreesHandedToSync counts the trees the rounds handed to tree sync. The
	// sync queue merges a tree that is already waiting, and a request can
	// still fail, so this is an upper bound of the trees synced.
	TreesHandedToSync int64 `json:"treesHandedToSync"`

	ReceivedRounds        int64 `json:"receivedRounds"`
	ReceivedNoDifference  int64 `json:"receivedNoDifference"`
	ReceivedRPCs          int64 `json:"receivedRpcs"`
	ReceivedBytesSent     int64 `json:"receivedBytesSent"`
	ReceivedBytesReceived int64 `json:"receivedBytesReceived"`
}

func NewHeadSyncStats() *HeadSyncStats {
	return &HeadSyncStats{entries: map[headSyncKey]*headSyncEntry{}, now: time.Now}
}

func (h *HeadSyncStats) Name() string { return HeadSyncStatsCName }

func (h *HeadSyncStats) Init(a *app.App) error {
	if stats, err := app.GetComponent[debugstat.StatService](a); err == nil {
		h.stats = stats
		stats.AddProvider(h)
	}
	return nil
}

func (h *HeadSyncStats) Run(context.Context) error {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan struct{})
	go func() {
		defer close(h.done)
		ticker := time.NewTicker(headSyncLogInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.logSummary()
			}
		}
	}()
	return nil
}

func (h *HeadSyncStats) Close(context.Context) error {
	if h.stats != nil {
		h.stats.RemoveProvider(h)
	}
	if h.cancel != nil {
		h.cancel()
		<-h.done
	}
	return nil
}

func (h *HeadSyncStats) entryLocked(spaceId, peerId string) *headSyncEntry {
	key := headSyncKey{spaceId, peerId}
	e, ok := h.entries[key]
	if !ok {
		if len(h.entries) >= maxHeadSyncEntries {
			h.evictOldestLocked()
		}
		e = &headSyncEntry{}
		h.entries[key] = e
	}
	e.updated = h.now()
	h.dirty = true
	return e
}

// maxHeadSyncEntries bounds the space and device pairs kept: a debug
// counter must not grow with every device and space a long session sees.
const maxHeadSyncEntries = 512

// evictOldestLocked drops the pair that was counted longest ago.
func (h *HeadSyncStats) evictOldestLocked() {
	var (
		oldestKey headSyncKey
		oldest    time.Time
		found     bool
	)
	for key, e := range h.entries {
		if !found || e.updated.Before(oldest) {
			oldestKey, oldest, found = key, e.updated, true
		}
	}
	if found {
		delete(h.entries, oldestKey)
	}
}

// Initiated records one diff round this device ran against a device: rpcs is
// the number of diff requests, failed how many of them failed, sent and
// received their payload bytes. A round of a single request that was answered
// found the space hashes equal; a round with a failed request, or one that
// was cut short by its deadline (the caller reports it as failed), found
// nothing.
func (h *HeadSyncStats) Initiated(spaceId, peerId string, rpcs, failed int, sent, received int64) {
	if h == nil || rpcs == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entryLocked(spaceId, peerId)
	e.initiated++
	switch {
	case failed > 0:
		e.initiatedFailed++
	case rpcs == 1:
		e.initiatedNoDiff++
	}
	e.initiatedRPCs += int64(rpcs)
	e.initiatedSent += sent
	e.initiatedRecv += received
}

// TreesHandedToSync records the trees an initiated round handed to tree sync.
func (h *HeadSyncStats) TreesHandedToSync(spaceId, peerId string, trees int) {
	if h == nil || trees == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entryLocked(spaceId, peerId).treesSynced += int64(trees)
}

// Received records one diff request a device sent us. wholeRange marks a
// request for the whole key range: every round opens with one. The receiving
// side does not see where a round ends, so a round is counted as "no
// difference" once the next one starts and it had a single request.
func (h *HeadSyncStats) Received(spaceId, peerId string, wholeRange bool, received, sent int64) {
	if h == nil {
		return
	}
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entryLocked(spaceId, peerId)
	// the diff's first step repeats the whole-range request of the hash check
	sameRound := e.openRoundRPCs == 1 && now.Sub(e.openRoundStart) < sameRoundGap
	if wholeRange && !sameRound {
		e.openRoundStart = now
		if e.openRoundRPCs == 1 {
			e.receivedNoDiff++
		}
		e.received++
		e.openRoundRPCs = 0
	}
	e.openRoundRPCs++
	e.receivedRPCs++
	e.receivedRecv += received
	e.receivedSent += sent
}

func (h *HeadSyncStats) snapshot() []HeadSyncStat {
	// copied under the lock, sorted outside it: the lock is on the path of
	// every head-sync request
	h.mu.Lock()
	out := make([]HeadSyncStat, 0, len(h.entries))
	for key, e := range h.entries {
		out = append(out, HeadSyncStat{
			SpaceId:                key.spaceId,
			PeerId:                 key.peerId,
			InitiatedRounds:        e.initiated,
			InitiatedNoDifference:  e.initiatedNoDiff,
			InitiatedFailed:        e.initiatedFailed,
			InitiatedRPCs:          e.initiatedRPCs,
			InitiatedBytesSent:     e.initiatedSent,
			InitiatedBytesReceived: e.initiatedRecv,
			TreesHandedToSync:      e.treesSynced,
			ReceivedRounds:         e.received,
			ReceivedNoDifference:   e.receivedNoDiff,
			ReceivedRPCs:           e.receivedRPCs,
			ReceivedBytesSent:      e.receivedSent,
			ReceivedBytesReceived:  e.receivedRecv,
		})
	}
	h.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].SpaceId != out[j].SpaceId {
			return out[i].SpaceId < out[j].SpaceId
		}
		return out[i].PeerId < out[j].PeerId
	})
	return out
}

func (h *HeadSyncStats) ProvideStat() any { return h.snapshot() }
func (h *HeadSyncStats) StatId() string   { return HeadSyncStatsCName }
func (h *HeadSyncStats) StatType() string { return HeadSyncStatsCName }

// logSummary writes the totals, only when something was counted since the
// last line.
func (h *HeadSyncStats) logSummary() {
	h.mu.Lock()
	dirty := h.dirty
	h.dirty = false
	h.mu.Unlock()
	if !dirty {
		return
	}
	var total HeadSyncStat
	rows := h.snapshot()
	for _, r := range rows {
		total.InitiatedRounds += r.InitiatedRounds
		total.InitiatedNoDifference += r.InitiatedNoDifference
		total.InitiatedBytesSent += r.InitiatedBytesSent
		total.InitiatedBytesReceived += r.InitiatedBytesReceived
		total.InitiatedFailed += r.InitiatedFailed
		total.TreesHandedToSync += r.TreesHandedToSync
		total.ReceivedRounds += r.ReceivedRounds
		total.ReceivedNoDifference += r.ReceivedNoDifference
		total.ReceivedBytesSent += r.ReceivedBytesSent
		total.ReceivedBytesReceived += r.ReceivedBytesReceived
	}
	log.Info("head sync with own devices over iroh",
		zap.Int("spacePeerPairs", len(rows)),
		zap.Int64("initiatedRounds", total.InitiatedRounds),
		zap.Int64("initiatedNoDifference", total.InitiatedNoDifference),
		zap.Int64("initiatedBytesSent", total.InitiatedBytesSent),
		zap.Int64("initiatedBytesReceived", total.InitiatedBytesReceived),
		zap.Int64("initiatedFailed", total.InitiatedFailed),
		zap.Int64("treesHandedToSync", total.TreesHandedToSync),
		zap.Int64("receivedRounds", total.ReceivedRounds),
		zap.Int64("receivedNoDifference", total.ReceivedNoDifference),
		zap.Int64("receivedBytesSent", total.ReceivedBytesSent),
		zap.Int64("receivedBytesReceived", total.ReceivedBytesReceived),
	)
}
