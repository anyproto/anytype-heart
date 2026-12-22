package p2pstats

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// schemaVersion is the version of the stored document and of the event.
const schemaVersion = 1

// histBoundsMs are the upper bounds of the histogram buckets, in
// milliseconds; the last bucket holds everything above. 6000 is the
// connector's dial timeout.
var histBoundsMs = [...]int64{500, 1000, 2000, 6000, 20000, 60000, 300000}

// Hist is a histogram of durations in disjoint buckets. Its total is the
// sum of the buckets.
type Hist [len(histBoundsMs) + 1]uint32

// Observe counts d in its bucket. A bound belongs to the bucket it closes.
func (h *Hist) Observe(d time.Duration) {
	for i, bound := range histBoundsMs {
		if d <= time.Duration(bound)*time.Millisecond {
			h[i]++
			return
		}
	}
	h[len(histBoundsMs)]++
}

// Total is the number of observations.
func (h Hist) Total() (n uint64) {
	for _, b := range h {
		n += uint64(b)
	}
	return n
}

// Session outcomes. The first three are the outcomes of an eligible session
// that connected, the none outcomes those of one that did not, and the last
// two those of a session that was not eligible.
const (
	sessAlready = iota
	sessLAN
	sessIroh
	sessNonePending
	sessNoneNeverAttempted
	sessNoneNoEndpoint
	sessNoneNoHomeRelay
	sessNoneNoUsableTicket
	sessNoneDialFailedAccount
	sessNoneDialFailedZeroRTT
	sessNoneDialFailedTimeout
	sessNoneDialFailedRefused
	sessNoneDialFailedOther
	sessNoneEndedEarly
	sessDiscoveryUnavailable
	sessObservedEmpty
	numSessionOutcomes
)

var sessionOutcomeNames = [numSessionOutcomes]string{
	"already", "lan", "iroh",
	"none_pending", "none_never_attempted", "none_no_endpoint", "none_no_home_relay", "none_no_usable_ticket",
	"none_dial_failed_account", "none_dial_failed_zero_rtt", "none_dial_failed_timeout", "none_dial_failed_refused", "none_dial_failed_other",
	"none_ended_early",
	"discovery_unavailable", "observed_empty",
}

// File read slots: the node-unreachable results are split by what the read
// knew about the file's backup.
const (
	fileLAN = iota
	fileNode
	fileDeviceNotBackedUp
	fileDeviceAfterUnreachableBackedUp
	fileDeviceAfterUnreachableUnknown
	fileFailedAfterUnreachableBackedUp
	fileFailedAfterUnreachableUnknown
	fileFailedOther
	fileCanceled
	numFileSlots
)

var fileSlotNames = [numFileSlots]string{
	"lan", "node", "device_not_backed_up",
	"device_after_node_unreachable_backed_up", "device_after_node_unreachable_unknown",
	"failed_after_node_unreachable_backed_up", "failed_after_node_unreachable_unknown",
	"failed_other", "canceled",
}

const (
	bytesLAN = iota
	bytesNode
	bytesDevice
	numByteSources
)

var byteSourceNames = [numByteSources]string{"lan", "node", "device"}

const (
	planCalls = iota
	planNoHomeRelay
	planRateLimited
	numPlanCalls
)

var planCallNames = [numPlanCalls]string{"calls", "no_home_relay", "rate_limited"}

const (
	candConsidered = iota
	candBackoff
	candPending
	candCapacity
	candLANPooled
	numCandidates
)

var candidateNames = [numCandidates]string{"considered", "backoff", "pending", "capacity", "lan_pooled"}

const (
	homeNeverSampled = iota
	homeFirstAttach
	homeOutage
	homeRecovery
	numHomeRelay
)

var homeRelayNames = [numHomeRelay]string{"never_sampled", "first_attach", "outage", "recovery"}

const (
	cacheUsable = iota
	cacheEmpty
	numCache
)

var cacheNames = [numCache]string{"usable", "empty"}

// maxPackagedRelays is how many relays the stored document has room for by
// their index in the packaged list; the slot after them takes every other
// relay. It is room, not the number of slots: a window has one slot per relay
// of the packaged list (Collector.relays), which grows with that list, and
// only those are ever counted or sent.
const maxPackagedRelays = 32

const (
	relayCustomSlot = maxPackagedRelays
	numRelaySlots   = maxPackagedRelays + 1
)

// RelayCounters is what one relay of the account record answered.
type RelayCounters struct {
	Get   [p2pobs.NumRelayGetResults]uint32 `json:"get"`
	GetMs Hist                              `json:"getMs"`
	Put   [p2pobs.NumRelayPutResults]uint32 `json:"put"`
}

// devicesUnobserved: the record was never read in the window.
const devicesUnobserved = -1

// Counters is everything a window counts. It holds numbers only: no peer,
// Space or relay is named, and no text of any error is kept.
type Counters struct {
	// S
	Sessions     [p2pobs.NumNetworks][numSessionOutcomes]uint32 `json:"sessions"`
	NoLANIroh    uint32                                         `json:"noLanIroh"`
	NoLANNone    uint32                                         `json:"noLanNone"`
	FirstConnMs  Hist                                           `json:"firstConnMs"`
	Dials        [p2pobs.NumDialOutcomes]uint32                 `json:"dials"`
	HandshakeMs  Hist                                           `json:"handshakeMs"`
	PlanCalls    [numPlanCalls]uint32                           `json:"planCalls"`
	Candidates   [numCandidates]uint32                          `json:"candidates"`
	Incoming     [p2pobs.NumIncomingResults]uint32              `json:"incoming"`
	Handshake    [p2pobs.NumHandshakeResults]uint32             `json:"handshake"`
	InboundLive  uint32                                         `json:"inboundLive"`
	LANTakeovers uint32                                         `json:"lanTakeovers"`
	LANToIrohMs  Hist                                           `json:"lanToIrohMs"`
	// LANToIrohCensored counts the handovers that were not measured: the LAN
	// came back, the account stopped running, or ten minutes passed
	LANToIrohCensored uint32 `json:"lanToIrohCensored"`
	// CoverageNs is Space time per route, summed exactly
	CoverageNs     [p2pobs.NumCoverage]int64          `json:"coverageNs"`
	FileReads      [numFileSlots]uint32               `json:"fileReads"`
	FileBytes      [numByteSources]uint64             `json:"fileBytes"`
	DeviceReadErrs [p2pobs.NumDeviceReadErrors]uint32 `json:"deviceReadErrs"`
	HeadSync       [p2pobs.NumHeadSyncResults]uint32  `json:"headSync"`
	HeadSyncBytes  uint64                             `json:"headSyncBytes"`
	Lookups        [p2pobs.NumLookupOutcomes]uint32   `json:"lookups"`
	Cache          [numCache]uint32                   `json:"cache"`
	FirstAnswerMs  Hist                               `json:"firstAnswerMs"`
	// WithdrawalLookups counts the fan-outs made to withdraw the own entry
	WithdrawalLookups uint32                           `json:"withdrawalLookups"`
	Relays            [numRelaySlots]RelayCounters     `json:"relays"`
	HomeRelay         [numHomeRelay]uint32             `json:"homeRelay"`
	RelayUpNs         int64                            `json:"relayUpNs"`
	RelayDownNs       int64                            `json:"relayDownNs"`
	UnopenedNs        int64                            `json:"unopenedNs"`
	EndpointOpens     uint32                           `json:"endpointOpens"`
	EndpointFails     [p2pobs.NumEndpointStages]uint32 `json:"endpointFails"`
	AdoptionNs        [p2pobs.NumAdoption]int64        `json:"adoptionNs"`
	AdoptionChanges   uint32                           `json:"adoptionChanges"`
	// Adoption is the state at the last change, -1 before the first
	Adoption int8 `json:"adoption"`
	// DevicesKnown is the latest count of siblings with a usable ticket,
	// capped at 2; devicesUnobserved before the record was read
	DevicesKnown int8 `json:"devicesKnown"`
	// WithdrawalPending: a withdrawal of the own entry was owed at the last
	// report; WithdrawalPendingSets is on how many named relay sets
	WithdrawalPending     bool   `json:"withdrawalPending"`
	WithdrawalPendingSets uint32 `json:"withdrawalPendingSets"`
}

// SessionOutcomes is the number of sessions per outcome, over every network.
func (c *Counters) SessionOutcomes() map[string]uint32 {
	out := map[string]uint32{}
	for network := range c.Sessions {
		for outcome, n := range c.Sessions[network] {
			if n > 0 {
				out[sessionOutcomeNames[outcome]] += n
			}
		}
	}
	return out
}

// FileResults is the number of block reads per result.
func (c *Counters) FileResults() map[string]uint32 {
	out := map[string]uint32{}
	for slot, n := range c.FileReads {
		if n > 0 {
			out[fileSlotNames[slot]] = n
		}
	}
	return out
}

// Window is the stored document: the counters of one UTC day.
type Window struct {
	Schema int `json:"schema"`
	// Day is the UTC date of the window, as 2006-01-02
	Day string `json:"collection_day"`
	// Version is the app version the window was collected with
	Version string `json:"collected_version"`
	// Relays is how many relays the packaged list had when the window was
	// collected: that many relay slots are its own, and are sent, whatever
	// the list of the binary that sends it has become
	Relays   int      `json:"relays"`
	Counters Counters `json:"counters"`
}

const dayLayout = "2006-01-02"

func dayOf(t time.Time) string { return t.UTC().Format(dayLayout) }

// endOfDay is the first moment after the UTC day.
func endOfDay(day string) (time.Time, error) {
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse collection day: %w", err)
	}
	return start.Add(24 * time.Hour), nil
}

func newWindow(day, version string, relays int) Window {
	return Window{
		Schema:   schemaVersion,
		Day:      day,
		Version:  version,
		Relays:   relays,
		Counters: Counters{Adoption: -1, DevicesKnown: devicesUnobserved},
	}
}

// versionPattern is what a collected version looks like: the client with
// its version, then Heart's own, as "desktop:0.50.0/middle:v0.45.0". It is
// the one string of the document that is neither a date nor an enum, so it
// is held to that form: an address, a path or a sentence does not pass. The
// client's name is a word: it starts with a letter and has no dot, so an
// address with its port, as "192.0.2.1:4006", is no client with a version.
var versionPattern = regexp.MustCompile(`^[A-Za-z][0-9A-Za-z_+\-]{0,47}(:[0-9A-Za-z][0-9A-Za-z._+\-]{0,47})?/middle:[0-9A-Za-z][0-9A-Za-z._+\-]{0,63}$`)

// versionUnknown stands for an app version that does not have that form.
const versionUnknown = "unknown/middle:unknown"

var errInvalidWindow = errors.New("p2p stats window is not valid")

// validate checks the bounds of everything in the window that is not a
// plain counter.
func (w *Window) validate() error {
	if w.Schema != schemaVersion {
		return fmt.Errorf("%w: schema %d", errInvalidWindow, w.Schema)
	}
	if _, err := time.Parse(dayLayout, w.Day); err != nil {
		return fmt.Errorf("%w: collection day", errInvalidWindow)
	}
	if !versionPattern.MatchString(w.Version) {
		return fmt.Errorf("%w: collected version", errInvalidWindow)
	}
	if w.Relays < 0 || w.Relays > maxPackagedRelays {
		return fmt.Errorf("%w: relays", errInvalidWindow)
	}
	c := &w.Counters
	if c.Adoption < -1 || c.Adoption >= int8(p2pobs.NumAdoption) {
		return fmt.Errorf("%w: adoption", errInvalidWindow)
	}
	if c.DevicesKnown < devicesUnobserved || c.DevicesKnown > 2 {
		return fmt.Errorf("%w: devices known", errInvalidWindow)
	}
	if (c.WithdrawalPendingSets > 0 && !c.WithdrawalPending) || c.WithdrawalPendingSets > maxWithdrawalPendingSets {
		// the collector never counts more sets than that
		return fmt.Errorf("%w: withdrawal sets", errInvalidWindow)
	}
	durations := make([]int64, 0, 3+len(c.CoverageNs)+len(c.AdoptionNs))
	durations = append(durations, c.RelayUpNs, c.RelayDownNs, c.UnopenedNs)
	durations = append(durations, c.CoverageNs[:]...)
	durations = append(durations, c.AdoptionNs[:]...)
	for _, d := range durations {
		if d < 0 {
			return fmt.Errorf("%w: negative duration", errInvalidWindow)
		}
	}
	return nil
}

// collectedVersion is the version a window is collected with: the app
// version without the any-sync part. That part is filled in for the first
// app of a process only, so with it the same build would look like two
// versions after an account restart, and close its window early.
func collectedVersion(appVersion string) string {
	if i := strings.Index(appVersion, "/any-sync:"); i >= 0 {
		appVersion = appVersion[:i]
	}
	if !versionPattern.MatchString(appVersion) {
		return versionUnknown
	}
	return appVersion
}

// encodeWindow is the stored form of a window.
func encodeWindow(w *Window) ([]byte, error) {
	data, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("encode p2p stats window: %w", err)
	}
	return data, nil
}

// padCoverage makes the document of a window that was written before the
// read-only node had a route of its own the whole document again: its
// coverage has one entry less, at the end, and that route had no time yet.
func padCoverage(doc any) {
	root, _ := doc.(map[string]any)
	counters, _ := root["counters"].(map[string]any)
	coverage, ok := counters["coverageNs"].([]any)
	if ok && len(coverage) == int(p2pobs.CoverageNodeReadOnly) {
		counters["coverageNs"] = append(coverage, float64(0))
	}
}

// decodeWindow reads a stored window. It takes the typed document and
// nothing else: an unknown field, a value of another type or a bound that
// does not hold makes the document invalid.
func decodeWindow(data []byte) (*Window, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	w := &Window{}
	if err := dec.Decode(w); err != nil {
		return nil, fmt.Errorf("decode p2p stats window: %w", errors.Join(errInvalidWindow, err))
	}
	if dec.More() {
		return nil, fmt.Errorf("decode p2p stats window: %w", errInvalidWindow)
	}
	if err := w.validate(); err != nil {
		return nil, fmt.Errorf("decode p2p stats window: %w", err)
	}
	// Nothing may be missing, short or left over: the decoder fills what a
	// document lacks with zeros, and a zero is a value here ("invalid", "no
	// device"). The document is the one this code writes, so it has to read
	// back as the very bytes it would write.
	canonical, err := encodeWindow(w)
	if err != nil {
		return nil, err
	}
	var given, written any
	if json.Unmarshal(data, &given) == nil {
		padCoverage(given)
	}
	if given == nil || json.Unmarshal(canonical, &written) != nil || !reflect.DeepEqual(given, written) {
		return nil, fmt.Errorf("decode p2p stats window: %w: not the whole document", errInvalidWindow)
	}
	return w, nil
}
