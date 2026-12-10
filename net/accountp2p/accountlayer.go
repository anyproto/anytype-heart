package accountp2p

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/tmc/go-iroh/endpointticket"
	"github.com/tmc/go-iroh/pkarr"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/net/accountp2p/internal/account"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/util/privatefile"
)

const (
	accountInterval     = 10 * time.Minute
	accountRefreshAfter = 30 * time.Minute
	accountRetry        = time.Minute
)

// withdrawnRelay marks the entry of a device that took itself out of the
// record (account.WithdrawnRelay). The tombstone is the device's newest
// entry, so it wins every merge until it expires like any other entry.
const withdrawnRelay = account.WithdrawnRelay

// errWithdrawalNotWritten: a withdrawal ran to its end and no tombstone was
// written or found on the relays.
var errWithdrawalNotWritten = errors.New("account record: the withdrawal was not written")

// errSequenceExhausted: a relay holds a packet with the largest timestamp
// there is, so no newer one can be published.
var errSequenceExhausted = errors.New("account record: packet timestamp cannot advance")

type relayClient interface {
	ResolveAll(context.Context, account.PublicKey, func(*account.SignedPacket)) []account.RelayResult
	PublishAll(context.Context, *account.SignedPacket, []bool) []error
	Close()
}

// deviceTicket is one sibling the account record names, with the relay-only
// ticket built from its entry.
type deviceTicket struct {
	peerId string
	ticket string
}

type accountLayer struct {
	keys      *account.Keys
	client    relayClient
	cfg       config.GlobalP2P
	cachePath string
	self      string
	ticket    func() string
	// onChange receives the siblings the record names, most recently seen
	// first. observed says that a read of the record backs the list: a
	// validated answer of a relay in this cycle, or the cache. Without one
	// an empty list says nothing about the account.
	onChange func(devices []deviceTicket, observed bool)
	now      func() time.Time
	// withdraw makes the cycle publish the record without this device's entry
	withdraw bool
	// ready says whether this device may publish its own entry: only once
	// its account is ready. A device still restoring the account reads the
	// record and dials out; a restore that never finishes leaves no entry
	// for its siblings to dial.
	ready func() bool
	// scope names the relay set and network this layer reads and writes:
	// where an entry of this device is published or withdrawn
	scope string
	// tombstoned: the last pass of the withdrawal that is running left the
	// tombstone on every relay of the set, written or found there. It is
	// decided by each pass anew: a pass that wrote to one relay and was
	// refused by another says nothing for the pass that follows it.
	tombstoned bool
	// beforeOwnEntry runs before this device's entry is published: the
	// service records that the device may be in the record from now on
	beforeOwnEntry func() error
	// rec counts the lookups and what each relay answered
	rec p2pobs.Recorder
	// isNode reports whether a peer id is one of the network's nodes. A
	// record entry that names one is never dialed, and is no sibling to
	// count.
	isNode func(peerId string) bool
	// readLive: a relay answered a lookup of this run. From then on the
	// cache backs no list on its own: it is older than what was read live,
	// and the last count stays (onChange's observed).
	readLive atomic.Bool

	// cycle and cache are owned by the account worker.
	last                *account.SignedPacket
	readAt              time.Time
	mu                  sync.RWMutex
	resolved, published time.Time
	known               int
}

func newAccountLayer(signKey crypto.PrivKey, self string, cfg config.GlobalP2P, networkID, repo string, ticket func() string, onChange func(devices []deviceTicket, observed bool)) (*accountLayer, error) {
	sign, enc, err := crypto.DeriveDiscoveryKeys(signKey)
	if err != nil {
		return nil, fmt.Errorf("derive discovery keys: %w", err)
	}
	keys, err := account.NewKeys(sign, enc)
	if err != nil {
		return nil, fmt.Errorf("account record keys: %w", err)
	}
	client, err := account.NewClient(cfg.PkarrRelayURLs)
	if err != nil {
		return nil, fmt.Errorf("account record client: %w", err)
	}
	a := &accountLayer{keys: keys, client: client, cfg: cfg, self: self, ticket: ticket, onChange: onChange, now: time.Now, ready: func() bool { return true }, rec: p2pobs.Nop{}}
	lists := [][]string{slices.Clone(cfg.RelayURLs), slices.Clone(cfg.PkarrRelayURLs)}
	for _, l := range lists {
		slices.Sort(l)
	}
	b, err := json.Marshal([]any{networkID, lists, keys.Z32()})
	if err != nil {
		return nil, fmt.Errorf("account record cache scope: %w", err)
	}
	scope := sha256.Sum256(b)
	a.scope = hex.EncodeToString(scope[:])
	if repo != "" {
		a.cachePath = filepath.Join(repo, "account-devices-"+a.scope+".json")
	}
	return a, nil
}

// relayIndexer reports what the relays answer under the index the collector
// counts them by: a relay's place in the packaged list when the network is
// the packaged one, and one shared index for the relays of any other
// network, whose list nobody else knows.
type relayIndexer struct {
	rec      p2pobs.Recorder
	packaged bool
}

func (r relayIndexer) index(relay int) int {
	if !r.packaged {
		return p2pobs.RelayCustom
	}
	return relay
}

func (r relayIndexer) RelayGet(relay int, result p2pobs.RelayGetResult, latency time.Duration) {
	r.rec.RelayGet(r.index(relay), result, latency)
}

func (r relayIndexer) RelayPut(relay int, result p2pobs.RelayPutResult) {
	r.rec.RelayPut(r.index(relay), result)
}

// observe makes the layer report to rec. packaged says whether the network,
// and so the relay list, is the one packaged with the app.
func (a *accountLayer) observe(rec p2pobs.Recorder, packaged bool) {
	a.rec = rec
	if client, ok := a.client.(interface{ SetObserver(account.RequestObserver) }); ok {
		client.SetObserver(relayIndexer{rec: rec, packaged: packaged})
	}
}

// homeRelay extracts only the transport's home relay from its current ticket.
func homeRelay(ticket string) string {
	addr, err := endpointticket.Decode(ticket)
	if err != nil {
		return ""
	}
	if urls := addr.RelayURLs(); len(urls) > 0 {
		return urls[0].String()
	}
	return ""
}

// run is the resolve → merge → publish cycle. One run at a time: the service
// starts it when the endpoint opens and joins it before the next one.
func (a *accountLayer) run(ctx context.Context, wake <-chan struct{}) {
	if a.last == nil {
		a.loadCache()
	}
	if a.last != nil {
		if rec, err := account.Open(a.keys, a.last); err == nil {
			a.expose(rec, a.now(), !a.readLive.Load())
		}
	}
	delay := accountRetry
	for ctx.Err() == nil {
		err := a.cycle(ctx)
		if ctx.Err() != nil {
			return
		}
		next := accountInterval
		if err != nil {
			next = delay
			delay = min(delay*2, accountInterval)
		} else {
			delay = accountRetry
		}
		timer := time.NewTimer(next)
		select {
		case <-timer.C:
		case <-wake:
		case <-ctx.Done():
		}
		timer.Stop()
	}
}

func (a *accountLayer) cycle(ctx context.Context) error {
	// Retry a split PUT after refetching from all relays. Further churn waits
	// for backoff, so concurrent devices cannot keep a cycle busy indefinitely.
	for range 2 {
		err := a.resolveAndPublish(ctx)
		if err == nil {
			return nil
		}
		if !errors.Is(err, account.ErrStale) || ctx.Err() != nil {
			return fmt.Errorf("account record cycle: %w", err)
		}
	}
	return account.ErrStale
}

func (a *accountLayer) resolveAndPublish(ctx context.Context) error {
	a.tombstoned = false
	now := a.now().UTC().Truncate(time.Second)
	// The first valid record any relay returns is used at once: a dead relay
	// answers only after its timeout, and the siblings must be dialable
	// before that. Later answers are merged in as they arrive.
	var (
		earlyMu      sync.Mutex
		earlyDevices []account.Device
		// exposeMu applies the snapshots in the order they were merged: two
		// relays answering together must not leave the smaller one installed
		exposeMu sync.Mutex
		// earlyFuture is the newest packet of a later record version a relay
		// answered with
		earlyFuture *account.SignedPacket
		// what the lookup is counted with: what the cache held, and how long
		// the first fresh record with a usable sibling took
		cache       = p2pobs.CacheNone
		firstAnswer time.Duration
		answered    bool
		// counting: the statistics count. The siblings of a record are
		// counted for them only, so only then.
		counting = p2pobs.Recording(a.rec)
	)
	if a.last != nil && now.Sub(a.readAt) <= account.MaxAge {
		if rec, err := account.Open(a.keys, a.last); err == nil {
			earlyDevices = append(earlyDevices, rec.Devices...)
			cache = p2pobs.CacheEmpty
			if counting && a.siblings(rec.Devices, now) > 0 {
				cache = p2pobs.CacheUsable
			}
		}
	}
	// read on the monotonic clock, whatever a.now is
	lookupStarted := time.Now()
	results := a.client.ResolveAll(ctx, a.keys.Public(), func(packet *account.SignedPacket) {
		rec, err := account.Open(a.keys, packet)
		if err != nil {
			return
		}
		qualifies := counting && a.siblings(rec.Devices, now) > 0
		exposeMu.Lock()
		defer exposeMu.Unlock()
		earlyMu.Lock()
		if qualifies && !answered {
			answered, firstAnswer = true, time.Since(lookupStarted)
		}
		earlyDevices = append(earlyDevices, rec.Devices...)
		if rec.Version > account.RecordVersion && (earlyFuture == nil || packet.MoreRecentThan(earlyFuture)) {
			earlyFuture = packet
		}
		merged := a.merge(earlyDevices, now)
		earlyMu.Unlock()
		a.readLive.Store(true)
		a.expose(merged, now, true)
	})
	if err := ctx.Err(); err != nil {
		// canceled, and what it measured before that is kept: a fresh answer
		// with a sibling came when it came
		earlyMu.Lock()
		canceledFirst, canceledAnswered := firstAnswer, answered
		earlyMu.Unlock()
		a.reportLookup(p2pobs.LookupCanceled, cache, canceledFirst, canceledAnswered)
		// The lookup was cut short (the app went to the background, the
		// endpoint closed). What it learned about a later record version is
		// kept all the same: without it the next cycle could publish this
		// version to a relay that answers with nothing, over a record this
		// device has already read.
		earlyMu.Lock()
		future := earlyFuture
		earlyMu.Unlock()
		if future != nil && (a.last == nil || future.MoreRecentThan(a.last)) {
			if rememberErr := a.remember(future, now); rememberErr != nil {
				log.Debug("remember a newer account record version: " + rememberErr.Error())
			}
		}
		return fmt.Errorf("resolve account record: %w", err)
	}
	records := make([]account.Record, len(results))
	writable := make([]bool, len(results))
	var devices []account.Device
	var future *account.SignedPacket
	var latest account.Timestamp
	var failures []error
	var reachable, withRecords int
	// found: a validated answer of a relay named a usable sibling
	found := false

	collect := func(packet *account.SignedPacket, rec account.Record) {
		latest = max(latest, packet.Timestamp())
		devices = append(devices, rec.Devices...)
		if rec.Version > account.RecordVersion && (future == nil || packet.MoreRecentThan(future)) {
			future = packet
		}
	}
	// cached: the cache took part in the list
	cached := false
	if a.last != nil && now.Sub(a.readAt) <= account.MaxAge {
		if rec, err := account.Open(a.keys, a.last); err == nil {
			collect(a.last, rec)
			cached = true
		}
	}
	for i, result := range results {
		if result.Err != nil {
			failures = append(failures, result.Err)
			continue
		}
		if result.Packet != nil {
			rec, err := account.Open(a.keys, result.Packet)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			collect(result.Packet, rec)
			records[i] = rec
			withRecords++
			found = found || (counting && a.siblings(rec.Devices, now) > 0)
		}
		reachable++
		writable[i] = true
	}
	earlyMu.Lock()
	lookupFirst, lookupAnswered := firstAnswer, answered
	earlyMu.Unlock()
	switch {
	case found:
		a.reportLookup(p2pobs.LookupFreshFound, cache, lookupFirst, lookupAnswered)
	case reachable > 0:
		// answers that passed validation, a 404 among them, and no sibling
		a.reportLookup(p2pobs.LookupFreshEmpty, cache, 0, false)
	default:
		a.reportLookup(p2pobs.LookupFailed, cache, 0, false)
	}
	a.mu.Lock()
	if reachable > 0 {
		a.resolved = now
	}
	a.mu.Unlock()
	var tombstoneAt time.Time
	if a.withdraw {
		// The tombstone replaces every entry of this device, and it must not
		// be older than any of them: a sibling that cached an entry this
		// device stamped with a clock that ran ahead would otherwise merge
		// that entry over the tombstone and publish it again. So it carries
		// the greatest stamp seen for this device, or now.
		tombstoneAt = now
		for _, d := range devices {
			if d.PeerId == a.self && d.LastSeen.After(tombstoneAt) {
				tombstoneAt = d.LastSeen
			}
		}
		devices = slices.DeleteFunc(devices, func(d account.Device) bool { return d.PeerId == a.self })
		devices = append(devices, account.Device{PeerId: a.self, Relay: withdrawnRelay, LastSeen: now})
	}
	merged := a.merge(devices, now)
	if a.withdraw {
		// merge clamps a stamp ahead of now, as every reader does; what is
		// published keeps it
		for i := range merged.Devices {
			if merged.Devices[i].PeerId == a.self {
				merged.Devices[i].LastSeen = tombstoneAt
			}
		}
	}
	// A cycle in which no relay answered has read nothing: its list, empty
	// or a lone tombstone, is no count of devices. The cache counts only
	// until a relay has answered in this run.
	observed := reachable > 0 || (cached && !a.readLive.Load())
	if reachable > 0 {
		a.readLive.Store(true)
	}
	a.expose(merged, now, observed)
	if reachable == 0 {
		return errors.Join(failures...)
	}
	if future != nil {
		// Never downgrade even when a stale-write retry or cached packet
		// reveals a version none of the other responding relays knows.
		if a.last != future || withRecords > 0 {
			return a.remember(future, now)
		}
		return errors.Join(failures...)
	}
	relay := homeRelay(a.ticket())
	if !a.withdraw {
		if !a.cfg.AllowsRelay(relay) || !a.ready() {
			// no usable own entry yet: read only
			if withRecords > 0 {
				if err := a.rememberMerged(merged, latest, now); err != nil {
					return fmt.Errorf("remember merged record: %w", err)
				}
			}
			return errors.Join(failures...)
		}
		ownIndex := slices.IndexFunc(merged.Devices, func(d account.Device) bool { return d.PeerId == a.self })
		refresh := ownIndex < 0 || merged.Devices[ownIndex].Relay != relay || now.Sub(merged.Devices[ownIndex].LastSeen) >= accountRefreshAfter
		if refresh {
			merged = account.Merge(merged, account.Device{PeerId: a.self, Relay: relay, LastSeen: now}, now, account.MaxAge)
		}
		if a.beforeOwnEntry != nil {
			// also when the relays hold the entry already: an earlier run of
			// this device put it there
			if err := a.beforeOwnEntry(); err != nil {
				// an entry that could not be withdrawn after an opt-out is
				// worse than one that is published a cycle later
				return fmt.Errorf("record own entry before publishing: %w", err)
			}
		}
	}
	// The codec may further trim to the packet-size limit. Compare each
	// relay against the record that can actually be published.
	if latest == math.MaxUint64 {
		return errSequenceExhausted
	}
	packet, err := account.SealAt(a.keys, merged, latest+1)
	if err != nil {
		return fmt.Errorf("seal account record: %w", err)
	}
	target, err := account.Open(a.keys, packet)
	if err != nil {
		return fmt.Errorf("open sealed account record: %w", err)
	}
	// A withdrawal is settled only by a record that carries the tombstone:
	// one that the cap or the packet-size trim left without it would leave
	// a sibling's cached entry of this device free to come back.
	withdrawn := a.withdraw && slices.ContainsFunc(target.Devices, a.isOwnTombstone)
	repair := false
	for i, rec := range records {
		if !writable[i] {
			continue
		}
		if rec.Version == 0 || !slices.Equal(a.merge(rec.Devices, now).Devices, target.Devices) {
			repair = true
			break
		}
	}
	if !repair {
		// every relay answered and holds the record with the tombstone
		a.tombstoned = withdrawn && len(failures) == 0 && reachable == len(results)
		// All writable relays already contain the merged record.
		if err := a.rememberLatest(results, writable, latest, now); err != nil {
			return fmt.Errorf("remember latest record: %w", err)
		}
		return errors.Join(failures...)
	}
	success := false
	for i, e := range a.client.PublishAll(ctx, packet, writable) {
		if e != nil {
			failures = append(failures, e)
		} else if writable[i] {
			success = true
		}
	}
	// per relay: every relay of the set was reachable and took the record,
	// with none refusing it and none left out
	a.tombstoned = withdrawn && success && len(failures) == 0 && reachable == len(results)
	if success {
		a.mu.Lock()
		a.published = now
		a.mu.Unlock()
		if err = a.remember(packet, now); err != nil {
			failures = append(failures, err)
		}
	} else if withRecords > 0 {
		if err = a.rememberMerged(merged, latest, now); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// merge resolves disjoint stores and equal-second publications deterministically.
func (a *accountLayer) merge(devices []account.Device, now time.Time) account.Record {
	fresh := make(map[string]account.Device)
	for _, d := range devices {
		if now.Sub(d.LastSeen) > account.MaxAge {
			continue
		}
		if d.LastSeen.After(now) {
			d.LastSeen = now
		}
		prev, ok := fresh[d.PeerId]
		if !ok || d.LastSeen.After(prev.LastSeen) || (d.LastSeen.Equal(prev.LastSeen) && preferOnTie(d.Relay, prev.Relay)) {
			fresh[d.PeerId] = d
		}
	}
	var out []account.Device
	for _, d := range fresh {
		out = append(out, d)
	}
	// This device's own tombstone goes first among the entries of its
	// second. A withdrawal stamps it now and every other entry is clamped to
	// now at the latest, so it is never the entry that the cap below, or the
	// packet-size trim of the seal, drops: twelve siblings stamped in the
	// same second with smaller ids used to push it out.
	slices.SortFunc(out, func(x, y account.Device) int {
		if c := y.LastSeen.Compare(x.LastSeen); c != 0 {
			return c
		}
		if ox, oy := a.isOwnTombstone(x), a.isOwnTombstone(y); ox != oy {
			if ox {
				return -1
			}
			return 1
		}
		return strings.Compare(x.PeerId, y.PeerId)
	})
	if len(out) > account.MaxDevices {
		out = out[:account.MaxDevices]
	}
	return account.Record{Version: account.RecordVersion, Devices: out}
}

// isOwnTombstone says whether d is the tombstone of this device.
func (a *accountLayer) isOwnTombstone(d account.Device) bool {
	return d.PeerId == a.self && d.Relay == withdrawnRelay
}

// preferOnTie orders two entries of one device stamped in the same second: a
// withdrawal wins, so a sibling's cached entry of that second cannot undo it;
// otherwise the smaller relay, so every device merges the same way.
func preferOnTie(relay, over string) bool {
	if (relay == withdrawnRelay) != (over == withdrawnRelay) {
		return relay == withdrawnRelay
	}
	return relay < over
}

// expose hands the dialable siblings to the service. merge sorts newest
// first, and that order is the connector's dial order. No lock is held
// across the callback.
func (a *accountLayer) expose(rec account.Record, now time.Time, observed bool) {
	devices := a.usable(rec.Devices, now)
	a.mu.Lock()
	a.known = len(devices)
	a.mu.Unlock()
	a.onChange(devices, observed)
}

// usable lists the siblings among devices that can be dialed: each has an
// entry that is still fresh and names a relay the network lists.
func (a *accountLayer) usable(recorded []account.Device, now time.Time) []deviceTicket {
	var devices []deviceTicket
	for _, d := range a.merge(recorded, now).Devices {
		if d.PeerId == a.self || !a.cfg.AllowsRelay(d.Relay) {
			continue
		}
		// HTTP has already been restricted to the test configuration.
		ticket, err := iroh.TicketForPeer(d.PeerId, d.Relay, strings.HasPrefix(d.Relay, "http://"))
		if err == nil {
			devices = append(devices, deviceTicket{peerId: d.PeerId, ticket: ticket})
		}
	}
	return devices
}

// siblings counts the devices among recorded that are siblings to connect
// to: usable, and not one of the network's nodes.
func (a *accountLayer) siblings(recorded []account.Device, now time.Time) (n int) {
	for _, d := range a.usable(recorded, now) {
		if a.isNode == nil || !a.isNode(d.peerId) {
			n++
		}
	}
	return n
}

// reportLookup counts one fan-out. One that is made to withdraw the own
// entry is no lookup for siblings and is counted apart.
func (a *accountLayer) reportLookup(outcome p2pobs.LookupOutcome, cache p2pobs.CacheEvidence, firstAnswer time.Duration, answered bool) {
	if a.withdraw {
		a.rec.WithdrawalLookup()
		return
	}
	a.rec.Lookup(outcome, cache, firstAnswer, answered)
}

// withdrawOnce publishes the record once without this device's entry, so the
// siblings stop dialing a device that opted out. Best effort.
func (a *accountLayer) withdrawOnce(ctx context.Context) error {
	if a.last == nil {
		// what this device cached may hold its newest entry
		a.loadCache()
	}
	a.withdraw = true
	defer func() { a.withdraw = false }()
	if err := a.cycle(ctx); err != nil {
		return fmt.Errorf("withdraw own account record entry: %w", err)
	}
	if !a.tombstoned {
		// The cycle ended without an error and without writing: the relays
		// hold a record of a later layout, which this version reads and
		// never overwrites. The entry is still there.
		return errWithdrawalNotWritten
	}
	return nil
}

type recordCache struct {
	ReadAt time.Time
	Packet []byte
}

func (a *accountLayer) rememberLatest(results []account.RelayResult, writable []bool, latest account.Timestamp, now time.Time) error {
	for i, result := range results {
		if writable[i] && result.Packet != nil && result.Packet.Timestamp() == latest {
			return a.remember(result.Packet, now)
		}
	}
	return nil
}

func (a *accountLayer) rememberMerged(rec account.Record, ts account.Timestamp, now time.Time) error {
	p, err := account.SealAt(a.keys, rec, ts)
	if err != nil {
		return fmt.Errorf("seal merged account record: %w", err)
	}
	return a.remember(p, now)
}

func (a *accountLayer) remember(p *account.SignedPacket, at time.Time) error {
	a.last, a.readAt = p, at
	if a.cachePath == "" {
		return nil
	}
	b, err := json.Marshal(recordCache{at, p.RelayPayload()})
	if err != nil {
		return fmt.Errorf("encode account record cache: %w", err)
	}
	f, err := privatefile.Create(filepath.Dir(a.cachePath), ".account-devices-")
	if err != nil {
		return fmt.Errorf("create account record cache: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), a.cachePath)
	}
	if err != nil {
		return fmt.Errorf("write account record cache: %w", err)
	}
	return nil
}

func (a *accountLayer) loadCache() {
	if a.cachePath == "" {
		return
	}
	// without waiting and without following a link: the type is checked on
	// the handle, and a FIFO at the path must not hold the worker
	f, err := privatefile.Open(a.cachePath)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 || !privatefile.IsPrivate(f, info) {
		return
	}
	b, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil {
		return
	}
	var c recordCache
	if err = json.Unmarshal(b, &c); err != nil || c.ReadAt.After(a.now().Add(5*time.Minute)) || a.now().Sub(c.ReadAt) > account.MaxAge {
		return
	}
	p, err := pkarr.FromRelayPayload(a.keys.Public(), c.Packet)
	if err != nil {
		return
	}
	if _, err = account.Open(a.keys, p); err != nil {
		return
	}
	a.last, a.readAt = p, c.ReadAt
}
