// Package p2pobs is the seam between the code that makes P2P work and the
// collector that counts how well it does (net/p2pstats): the Recorder
// interface, its no-op implementation and the closed enums the two sides
// speak. It imports nothing from Heart, so every producer can depend on it.
//
// What a producer may do in a Recorder call is narrow, and the same for all
// of them: report a fact it owns. A Recorder call never blocks, never calls
// back and never touches the pool, the peers, the database or the sender; it
// may be made with the producer's own lock held.
package p2pobs

import (
	"time"

	"github.com/anyproto/any-sync/app"
)

// CName is the component name of the collector.
const CName = "net.p2pstats"

// FromApp returns the collector registered in the app, or the no-op.
func FromApp(a *app.App) Recorder {
	if r, ok := a.Component(CName).(Recorder); ok {
		return r
	}
	return Nop{}
}

// Recording reports whether r counts at all. A producer that would have to
// do work only to report, start a watcher or classify an error, asks first:
// with no collector, or one that analytics consent keeps inactive, that work
// is not done.
func Recording(r Recorder) bool {
	switch v := r.(type) {
	case nil, Nop:
		return false
	case interface{ Recording() bool }:
		return v.Recording()
	}
	return true
}

// Network is the network type an opportunity was counted under.
type Network uint8

const (
	// NetworkUnknown: the client has not reported a type. Desktop always.
	NetworkUnknown Network = iota
	NetworkWifi
	NetworkCellular
	// NetworkOffline: the client reported that it is not connected.
	NetworkOffline
	NumNetworks
)

var networkNames = [NumNetworks]string{"unknown", "wifi", "cellular", "offline"}

func (n Network) String() string { return nameOf(networkNames[:], int(n)) }

// SessionEnd is why a session ended.
type SessionEnd uint8

const (
	// SessionEndBackground: the app left the foreground for longer than the
	// grace.
	SessionEndBackground SessionEnd = iota
	// SessionEndDisabled: the device opted out. The session is not counted.
	SessionEndDisabled
	// SessionEndStopped: the account stopped.
	SessionEndStopped
)

// DialOutcome is how one dial attempt of the connector ended. The order is
// the precedence: of two that apply, the smaller one is the outcome.
type DialOutcome uint8

const (
	DialCanceled DialOutcome = iota
	// DialSuperseded: the ticket changed, the network changed, or the
	// service is closing.
	DialSuperseded
	// DialOKStable: in the pool, and it outlived the refusal window.
	DialOKStable
	// DialLANWon: gave way to a LAN connection seen in the pool.
	DialLANWon
	// DialLANDiscovery: gave way because discovery marked the device, with
	// no LAN connection seen.
	DialLANDiscovery
	// DialInboundWon: the other side's connection is the one that stays.
	DialInboundWon
	// DialFailedAccount: the handshake showed another account's key.
	DialFailedAccount
	DialFailedZeroRTT
	DialFailedTimeout
	// DialFailedRefused: the device answered, then closed or refused.
	DialFailedRefused
	DialFailedOther
	NumDialOutcomes
)

var dialOutcomeNames = [NumDialOutcomes]string{
	"canceled", "superseded", "ok_stable", "lan_won", "lan_discovery", "inbound_won",
	"failed_account", "failed_zero_rtt", "failed_timeout", "failed_refused", "failed_other",
}

func (o DialOutcome) String() string { return nameOf(dialOutcomeNames[:], int(o)) }

// Failed reports whether the outcome is one of the failures.
func (o DialOutcome) Failed() bool { return o >= DialFailedAccount && o < NumDialOutcomes }

// Plan is what one call of the connector's planner saw.
type Plan struct {
	// NoHomeRelay: nothing was planned, the home relay is away.
	NoHomeRelay bool
	// RateLimited: nothing was planned, the dial budget is used up.
	RateLimited bool
	// Dialable is how many devices could be dialed through a ticket at all:
	// the ones the record names that are not marked as on the LAN.
	Dialable int
	// Considered and the reasons a candidate was passed over.
	Considered, Backoff, Pending, Capacity, LANPooled int
}

// IncomingResult is the verdict of the incoming filter on one call.
type IncomingResult uint8

const (
	IncomingPass IncomingResult = iota
	IncomingNotReady
	IncomingNodeID
	IncomingDenied
	IncomingClosed
	IncomingCapacity
	IncomingBudget
	IncomingLANPooled
	IncomingOther
	NumIncomingResults
)

var incomingNames = [NumIncomingResults]string{
	"pass", "not_ready", "node_id", "denied", "closed", "capacity", "budget", "lan_pooled", "other",
}

func (r IncomingResult) String() string { return nameOf(incomingNames[:], int(r)) }

// HandshakeResult is the verdict of the handshake filter on one call.
type HandshakeResult uint8

const (
	HandshakePass HandshakeResult = iota
	HandshakeNotReady
	HandshakeNodeID
	HandshakeOtherAccount
	HandshakeTieBreak
	HandshakeCapacity
	HandshakeLANRecheck
	HandshakeOther
	NumHandshakeResults
)

var handshakeNames = [NumHandshakeResults]string{
	"pass", "not_ready", "node_id", "other_account", "tie_break", "capacity", "lan_recheck", "other",
}

func (r HandshakeResult) String() string { return nameOf(handshakeNames[:], int(r)) }

// Coverage is the route a Space has at a moment. The first five are in the
// order of their precedence; the sixth was added later and stands at the end,
// so that the numbers of the others, which stored windows carry, stay.
type Coverage uint8

const (
	CoverageNode Coverage = iota
	CoverageLAN
	// CoverageDevice: an own device over iroh that is eligible for the Space.
	CoverageDevice
	CoverageNone
	// CoverageUnknown: no node verdict yet, and neither a LAN peer nor a
	// device is live.
	CoverageUnknown
	// CoverageNodeReadOnly: a node is served that takes no sync writes of the
	// account, and neither a LAN peer nor a device is live. Reads go to the
	// node; this device's changes reach nobody.
	CoverageNodeReadOnly
	NumCoverage
)

var coverageNames = [NumCoverage]string{"node", "lan", "device", "none", "unknown", "node_read_only"}

func (c Coverage) String() string { return nameOf(coverageNames[:], int(c)) }

// FileResult is the terminal result of one block read.
type FileResult uint8

const (
	FileLAN FileResult = iota
	FileNode
	FileDeviceNotBackedUp
	FileDeviceAfterNodeUnreachable
	FileFailedAfterNodeUnreachable
	FileFailedOther
	FileCanceled
	NumFileResults
)

// BackupClass is what the read knew about the file, as far as the
// node-unreachable results are split by it.
type BackupClass uint8

const (
	BackupUnknown BackupClass = iota
	BackupBackedUp
	NumBackupClasses
)

// DeviceReadError is why one device did not serve a block.
type DeviceReadError uint8

const (
	DeviceReadNotFound DeviceReadError = iota
	// DeviceReadTimeout includes the stall watchdog.
	DeviceReadTimeout
	DeviceReadCIDMismatch
	DeviceReadOther
	NumDeviceReadErrors
)

// HeadSyncResult is the result of one head-sync round this device ran
// against an own device.
type HeadSyncResult uint8

const (
	HeadSyncEqual HeadSyncResult = iota
	HeadSyncDiffer
	HeadSyncFailed
	NumHeadSyncResults
)

var headSyncNames = [NumHeadSyncResults]string{"equal", "differ", "failed"}

func (r HeadSyncResult) String() string { return nameOf(headSyncNames[:], int(r)) }

// LookupOutcome is the outcome of one fan-out for the account record.
type LookupOutcome uint8

const (
	// LookupFreshFound: a validated record with a usable sibling.
	LookupFreshFound LookupOutcome = iota
	// LookupFreshEmpty: validated answers, none with a usable sibling.
	LookupFreshEmpty
	// LookupFailed: no validated answer.
	LookupFailed
	LookupCanceled
	NumLookupOutcomes
)

var lookupNames = [NumLookupOutcomes]string{"fresh_found", "fresh_empty", "failed", "canceled"}

func (o LookupOutcome) String() string { return nameOf(lookupNames[:], int(o)) }

// CacheEvidence is what the record cache held when a lookup started.
type CacheEvidence uint8

const (
	CacheNone CacheEvidence = iota
	CacheUsable
	CacheEmpty
)

// RelayGetResult is the result of one GET to one relay.
type RelayGetResult uint8

const (
	RelayGetOK RelayGetResult = iota
	RelayGetNotFound
	RelayGetTimeout
	RelayGetError
	NumRelayGetResults
)

var relayGetNames = [NumRelayGetResults]string{"ok", "not_found", "timeout", "error"}

func (r RelayGetResult) String() string { return nameOf(relayGetNames[:], int(r)) }

// RelayPutResult is the result of one PUT to one relay.
type RelayPutResult uint8

const (
	RelayPutOK RelayPutResult = iota
	RelayPutStale
	RelayPutError
	NumRelayPutResults
)

var relayPutNames = [NumRelayPutResults]string{"ok", "stale", "error"}

func (r RelayPutResult) String() string { return nameOf(relayPutNames[:], int(r)) }

// RelayCustom is the relay index of every relay of a network that does not
// come from the packaged file.
const RelayCustom = -1

// EndpointStage is where an endpoint open failed.
type EndpointStage uint8

const (
	// EndpointSetup: before the bind.
	EndpointSetup EndpointStage = iota
	EndpointBind
	NumEndpointStages
)

// Adoption is where the device stands with global P2P. The order is the
// precedence.
type Adoption uint8

const (
	// AdoptionInvalid: the network's block is unusable.
	AdoptionInvalid Adoption = iota
	// AdoptionNetworkUnavailable: local only, no block, or a block that is
	// switched off.
	AdoptionNetworkUnavailable
	AdoptionUserOptOut
	AdoptionOn
	NumAdoption
)

var adoptionNames = [NumAdoption]string{"invalid", "network_unavailable", "user_opt_out", "on"}

func (a Adoption) String() string { return nameOf(adoptionNames[:], int(a)) }

func nameOf(names []string, i int) string {
	if i < 0 || i >= len(names) {
		return "invalid"
	}
	return names[i]
}

// Recorder receives the facts. Each group is reported by its owner, named in
// the comment; nobody else calls it.
type Recorder interface {
	// --- the account's clocks and sessions: net/accountp2p's lifecycle

	// AccountActive says whether the account runs: on mobile, the app is in
	// the foreground or within the grace after it.
	AccountActive(active bool)
	// SessionStarted: global P2P is on and the endpoint is meant to be open.
	// It is reported once nothing from before the session can look live any
	// more: no device connection with a generation up to deadThrough is.
	// Reported again while a session is open, it changes nothing.
	SessionStarted(deadThrough uint64)
	SessionEnded(reason SessionEnd)
	Adoption(state Adoption)
	// WithdrawalPending says whether this device owes the withdrawal of its
	// entry from the account record, and on how many named relay sets.
	WithdrawalPending(owed bool, relaySets int)
	EndpointOpenAttempt()
	EndpointOpenFailed(stage EndpointStage)
	EndpointOpened()
	// EndpointClosed ends an endpoint generation. No connection with a
	// generation up to throughGen is live any more.
	EndpointClosed(throughGen uint64)
	// HomeRelay is one sample of the home relay's state.
	HomeRelay(up bool)

	// --- core/device

	// WakeGap: the device slept. counted is how much of the sleep the
	// monotonic clock ran through, which the clocks have to give back.
	WakeGap(counted time.Duration)
	NetworkType(n Network)

	// --- membership: the owner of each set

	// DeviceLive: an iroh connection to an own device entered the
	// connector's live set. gen grows with every connection.
	DeviceLive(peerId string, gen uint64, inbound bool)
	DeviceGone(peerId string, gen uint64)
	// RecordTickets is how many siblings with a usable ticket the account
	// record names, as of now.
	RecordTickets(usable int)
	// RecordReset: the tickets went with the endpoint.
	RecordReset()
	// LANProof: a LAN peer proved the account, or the proof was dropped.
	LANProof(peerId string, proved bool)
	// LANConn: the LAN connection to a peer that proved the account is
	// there, or that very connection closed.
	LANConn(peerId string, gen uint64, live bool)
	// LANTakeover: a LAN connection replaced a live iroh one.
	LANTakeover()

	// --- the connector

	DialStarted()
	// DialSettled is the one outcome of a dial; handshake is how long the
	// dial took to connect, for DialOKStable.
	DialSettled(outcome DialOutcome, handshake time.Duration)
	Planned(p Plan)
	IncomingFilter(r IncomingResult)
	HandshakeFilter(r HandshakeResult)

	// --- space/spacecore/peermanager

	// SpaceRoute is the route of an opened Space; manager grows with every
	// peer manager made.
	SpaceRoute(spaceId string, manager uint64, route Coverage)
	SpaceClosed(spaceId string, manager uint64)

	// --- core/files/filestorage/rpcstore

	FileRead(result FileResult, backup BackupClass, bytes int)
	DeviceReadFailed(e DeviceReadError)

	// --- head sync with own devices

	// HeadSyncRound is one round this device ran against an own device. A
	// device is picked only while no node is served, so every round is one
	// without a node.
	HeadSyncRound(result HeadSyncResult, bytes int64)

	// --- the account record and its relays

	// Lookup is one fan-out; firstAnswer is the time to the first fresh
	// answer with a usable sibling, when there was one.
	Lookup(outcome LookupOutcome, cache CacheEvidence, firstAnswer time.Duration, answered bool)
	// WithdrawalLookup is a fan-out made to withdraw the own entry.
	WithdrawalLookup()
	// RelayGet and RelayPut name the relay by its index in the packaged
	// list, or RelayCustom.
	RelayGet(relay int, result RelayGetResult, latency time.Duration)
	RelayPut(relay int, result RelayPutResult)
}

// Nop records nothing. Embed it to implement a part of Recorder.
type Nop struct{}

func (Nop) AccountActive(bool)                                       {}
func (Nop) SessionStarted(uint64)                                    {}
func (Nop) SessionEnded(SessionEnd)                                  {}
func (Nop) Adoption(Adoption)                                        {}
func (Nop) WithdrawalPending(bool, int)                              {}
func (Nop) EndpointOpenAttempt()                                     {}
func (Nop) EndpointOpenFailed(EndpointStage)                         {}
func (Nop) EndpointOpened()                                          {}
func (Nop) EndpointClosed(uint64)                                    {}
func (Nop) HomeRelay(bool)                                           {}
func (Nop) WakeGap(time.Duration)                                    {}
func (Nop) NetworkType(Network)                                      {}
func (Nop) DeviceLive(string, uint64, bool)                          {}
func (Nop) DeviceGone(string, uint64)                                {}
func (Nop) RecordTickets(int)                                        {}
func (Nop) RecordReset()                                             {}
func (Nop) LANProof(string, bool)                                    {}
func (Nop) LANConn(string, uint64, bool)                             {}
func (Nop) LANTakeover()                                             {}
func (Nop) DialStarted()                                             {}
func (Nop) DialSettled(DialOutcome, time.Duration)                   {}
func (Nop) Planned(Plan)                                             {}
func (Nop) IncomingFilter(IncomingResult)                            {}
func (Nop) HandshakeFilter(HandshakeResult)                          {}
func (Nop) SpaceRoute(string, uint64, Coverage)                      {}
func (Nop) SpaceClosed(string, uint64)                               {}
func (Nop) FileRead(FileResult, BackupClass, int)                    {}
func (Nop) DeviceReadFailed(DeviceReadError)                         {}
func (Nop) HeadSyncRound(HeadSyncResult, int64)                      {}
func (Nop) Lookup(LookupOutcome, CacheEvidence, time.Duration, bool) {}
func (Nop) WithdrawalLookup()                                        {}
func (Nop) RelayGet(int, RelayGetResult, time.Duration)              {}
func (Nop) RelayPut(int, RelayPutResult)                             {}

var _ Recorder = Nop{}
