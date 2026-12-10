package p2pstats

import (
	"math"
	"strconv"
	"time"

	"github.com/valyala/fastjson"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// eventType is the name of the analytics event one window is sent as.
const eventType = "p2p_quality"

// inhouseBackend mirrors metrics' unexported backend of the same name.
const inhouseBackend anymetry.MetricsBackend = 0

// propKind is the type of a property's value.
type propKind uint8

const (
	// propCount is a number that is never negative
	propCount propKind = iota
	// propEnum is one of a closed list of strings
	propEnum
	// propFlag is true or false
	propFlag
	// propDay is a UTC date
	propDay
	// propVersion is an app version (versionPattern)
	propVersion
)

// prop is one property of the event.
type prop struct {
	key  string
	kind propKind
	num  uint64
	str  string
	flag bool
}

var histSuffixes = [len(histBoundsMs) + 2]string{"_n", "_le500", "_le1000", "_le2000", "_le6000", "_le20000", "_le60000", "_le300000", "_over"}

var (
	devicesKnownNames = []string{"unobserved", "0", "1", "2+"}
	stageNames        = [p2pobs.NumEndpointStages]string{"setup", "bind"}
	deviceErrNames    = [p2pobs.NumDeviceReadErrors]string{"file_dev_not_found", "file_dev_timeout", "cid_mismatch_own_device", "file_dev_other"}
)

func relaySlotName(slot int) string {
	if slot == relayCustomSlot {
		return "custom"
	}
	return strconv.Itoa(slot)
}

// minutes rounds an exact duration to the minutes that are sent.
func minutes(ns int64) uint64 {
	if ns <= 0 {
		return 0
	}
	return uint64(math.Round(time.Duration(ns).Minutes()))
}

// properties lists what a closed window sends. A counter that is zero is
// left out; so is a state that was never observed.
func properties(w *Window) []prop {
	c := &w.Counters
	out := make([]prop, 0, 96)
	count := func(key string, n uint64) {
		if n > 0 {
			out = append(out, prop{key: key, kind: propCount, num: n})
		}
	}
	hist := func(key string, h *Hist) {
		count(key+histSuffixes[0], h.Total())
		for i, n := range h {
			count(key+histSuffixes[i+1], uint64(n))
		}
	}
	out = append(out,
		prop{key: "schema", kind: propCount, num: uint64(schemaVersion)},
		prop{key: "collection_day", kind: propDay, str: w.Day},
		prop{key: "collected_version", kind: propVersion, str: w.Version},
		prop{key: "devices_known", kind: propEnum, str: devicesKnownNames[int(c.DevicesKnown)+1]},
	)

	// S
	for network := range c.Sessions {
		for outcome, n := range c.Sessions[network] {
			count("s_"+sessionOutcomeNames[outcome]+"_"+p2pobs.Network(network).String(), uint64(n))
		}
	}
	count("s_nolan_iroh", uint64(c.NoLANIroh))
	count("s_nolan_none", uint64(c.NoLANNone))
	hist("s_first_ms", &c.FirstConnMs)

	// A
	for outcome, n := range c.Dials {
		count("dial_"+p2pobs.DialOutcome(outcome).String(), uint64(n))
	}
	hist("dial_handshake_ms", &c.HandshakeMs)
	for i, n := range c.PlanCalls {
		count("plan_"+planCallNames[i], uint64(n))
	}
	for i, n := range c.Candidates {
		count("cand_"+candidateNames[i], uint64(n))
	}
	for r, n := range c.Incoming {
		count("in_"+p2pobs.IncomingResult(r).String(), uint64(n))
	}
	for r, n := range c.Handshake {
		count("hs_"+p2pobs.HandshakeResult(r).String(), uint64(n))
	}
	count("inbound_live", uint64(c.InboundLive))

	// C
	count("lan_takeover", uint64(c.LANTakeovers))
	hist("lan_to_iroh_ms", &c.LANToIrohMs)
	count("lan_to_iroh_censored", uint64(c.LANToIrohCensored))

	// D
	for route, ns := range c.CoverageNs {
		count("cov_"+p2pobs.Coverage(route).String()+"_min", minutes(ns))
	}

	// E
	for slot, n := range c.FileReads {
		count("file_"+fileSlotNames[slot], uint64(n))
	}
	for source, n := range c.FileBytes {
		count("file_bytes_"+byteSourceNames[source], n)
	}
	for e, n := range c.DeviceReadErrs {
		count(deviceErrNames[e], uint64(n))
	}
	if c.FileReads[fileDeviceAfterUnreachableBackedUp]+c.FileReads[fileDeviceAfterUnreachableUnknown] > 0 {
		// a device served a block that the node could not be reached for;
		// a background download counts as much as a file the user opened
		out = append(out, prop{key: "file_rescued", kind: propFlag, flag: true})
	}

	// F
	for r, n := range c.HeadSync {
		count("hsync_"+p2pobs.HeadSyncResult(r).String(), uint64(n))
	}
	count("hsync_bytes", c.HeadSyncBytes)

	// R
	for o, n := range c.Lookups {
		count("lookup_"+p2pobs.LookupOutcome(o).String(), uint64(n))
	}
	for i, n := range c.Cache {
		count("lookup_cache_"+cacheNames[i], uint64(n))
	}
	hist("lookup_first_ms", &c.FirstAnswerMs)
	count("withdrawal_lookups", uint64(c.WithdrawalLookups))
	for _, slot := range relaySlots(w.Relays) {
		r := &c.Relays[slot]
		name := "relay_" + relaySlotName(slot)
		for res, n := range r.Get {
			count(name+"_get_"+p2pobs.RelayGetResult(res).String(), uint64(n))
		}
		hist(name+"_get_ms", &r.GetMs)
		for res, n := range r.Put {
			count(name+"_put_"+p2pobs.RelayPutResult(res).String(), uint64(n))
		}
	}
	for i, n := range c.HomeRelay {
		count("home_"+homeRelayNames[i], uint64(n))
	}
	count("home_up_min", minutes(c.RelayUpNs))
	count("home_down_min", minutes(c.RelayDownNs))
	count("endpoint_unopened_min", minutes(c.UnopenedNs))
	count("endpoint_opens", uint64(c.EndpointOpens))
	for stage, n := range c.EndpointFails {
		count("endpoint_fail_"+stageNames[stage], uint64(n))
	}

	// adoption and the health flags
	if c.Adoption >= 0 {
		out = append(out, prop{key: "adoption", kind: propEnum, str: p2pobs.Adoption(c.Adoption).String()})
	}
	count("adoption_changes", uint64(c.AdoptionChanges))
	for state, ns := range c.AdoptionNs {
		count("adoption_"+p2pobs.Adoption(state).String()+"_min", minutes(ns))
	}
	if c.WithdrawalPending {
		out = append(out, prop{key: "withdrawal_pending", kind: propFlag, flag: true})
	}
	count("withdrawal_pending_sets", uint64(c.WithdrawalPendingSets))
	return out
}

// event is one closed window on its way to the analytics backend. The
// sender adds the envelope every Heart event has: the account, the device,
// the platform and the app version.
type event struct {
	props []prop
	time  int64
}

func newEvent(w *Window) *event {
	return &event{props: properties(w)}
}

// relaySlots lists the slots that are sent: one per relay of the packaged
// list, then the one for every other relay.
func relaySlots(relays int) []int {
	slots := make([]int, 0, relays+1)
	for slot := 0; slot < min(relays, maxPackagedRelays); slot++ {
		slots = append(slots, slot)
	}
	return append(slots, relayCustomSlot)
}

func (e *event) GetBackend() anymetry.MetricsBackend { return inhouseBackend }
func (e *event) SetTimestamp()                       { e.time = time.Now().UnixMilli() }
func (e *event) GetTimestamp() int64                 { return e.time }

func (e *event) MarshalFastJson(arena *fastjson.Arena) anymetry.JsonEvent {
	ev := arena.NewObject()
	properties := arena.NewObject()
	ev.Set("event_type", arena.NewString(eventType))
	ev.Set("event_properties", properties)
	for _, p := range e.props {
		switch p.kind {
		case propCount:
			properties.Set(p.key, arena.NewNumberString(strconv.FormatUint(p.num, 10)))
		case propFlag:
			if p.flag {
				properties.Set(p.key, arena.NewTrue())
			} else {
				properties.Set(p.key, arena.NewFalse())
			}
		default:
			properties.Set(p.key, arena.NewString(p.str))
		}
	}
	return ev
}
