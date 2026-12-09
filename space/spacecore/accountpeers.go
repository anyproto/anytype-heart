package spacecore

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
)

// GO-7492 part 3: a LAN peer whose v2 exchange proves it holds our tech space
// is one of this account's own devices — the tech token is HKDF over the tech
// space's first ACL read key, which only the account keys yield. Such a peer
// may be asked for ANY space: SpacePull serves by id and authorization is
// inherent in the encrypted payload, so the discovery-key exchange is about
// which peers are worth asking, not about permission. A cold device therefore
// registers every proven account peer as a pull candidate for each space it
// knows of but does not hold yet; once a space is on disk the exchange
// decides again, so head-sync never runs against a peer for a space it was
// never confirmed to have.

// SpaceServiceCName mirrors space.CName: space imports this package, so the
// view-based space list is looked up by name. A drift test in space keeps the
// two equal.
const SpaceServiceCName = "client.space"

// knownSpaceIdsProvider is the part of the space service this needs: the
// space ids known from SpaceViews — NOT the storage list, which on a cold
// device is exactly the empty one.
type knownSpaceIdsProvider interface {
	AllSpaceIds() []string
}

// exchangeDirection says which side asked. The two answers mean different
// things and neither may replace the other: an OUTBOUND answer is what the
// peer holds of the list we asked about (disk plus the derived tech space); an
// INBOUND answer is what WE hold of the list the peer asked about — bounded by
// our own disk, so on a cold device it is empty even when the peer holds the
// whole account. The published list is the union of the latest answer per
// direction: a fresh outbound answer can still drop a space the peer no
// longer holds, which a grow-only merge could not.
type exchangeDirection int

const (
	directionOutbound exchangeDirection = iota
	directionInbound
)

// accountPeers is what the exchange established per LAN peer, kept apart from
// the peer store's published list so candidacy can be recomputed without
// clobbering genuine exchange results.
type accountPeers struct {
	mu       sync.Mutex
	proven   map[string]struct{}
	outbound map[string][]string
	inbound  map[string][]string
	// devices holds what each own device connected over iroh confirmed to
	// hold (see devicepeers.go)
	devices map[string][]string
	// deviceConn is the connection each device's hints belong to, and
	// devicesMu makes "is this still the device's connection" and the write
	// to the peer store one step: an old connection's disconnect must not
	// drop the hints of the one that replaced it, and a probe that finishes
	// late must not put a closed connection's hints back.
	deviceConn map[string]peer.Peer
	devicesMu  sync.Mutex
	// deviceAsked is what each device last asked about and we hold. A
	// change says the device's own space list changed, and it is probed.
	deviceAsked map[string][]string
	// deviceProbes holds the probe running for each device (devicesMu);
	// probeWg its goroutines
	deviceProbes map[string]*deviceProbeState
	probeWg      sync.WaitGroup
	// probeRetryMin / probeRetryMax replace the bounds of a failed probe's
	// backoff in tests; zero means the default
	probeRetryMin, probeRetryMax time.Duration
	// pendingGen counts the refreshes of the spaces this device lacks. What
	// is published for a device includes that list, read outside devicesMu:
	// it is published only if no refresh ran since it was read.
	pendingGen atomic.Uint64
	// lanConns are the open LAN connections of each peer that proved the
	// account, as they were reported to the recorder: an outbound and an
	// inbound one can both be pooled. lanGen is the generation the recorder
	// last heard as live for the peer, and lanConnGen numbers them (all
	// under mu). The LAN of a peer is gone when the last of its connections
	// closes, not when any one does.
	lanConns   map[string]map[peer.Peer]struct{}
	lanGen     map[string]uint64
	lanConnGen uint64
}

func newAccountPeers() *accountPeers {
	return &accountPeers{
		proven:       map[string]struct{}{},
		outbound:     map[string][]string{},
		inbound:      map[string][]string{},
		devices:      map[string][]string{},
		deviceConn:   map[string]peer.Peer{},
		deviceAsked:  map[string][]string{},
		deviceProbes: map[string]*deviceProbeState{},
		lanConns:     map[string]map[peer.Peer]struct{}{},
		lanGen:       map[string]uint64{},
	}
}

// publishLocalPeer records an exchange result for peerId and publishes its
// space list: the union of what either direction confirmed, plus — for a
// peer that proved the account through a v2 token exchange (v1 is plaintext
// and proves nothing) — the tech space itself, always, and every pending
// space. UpdateLocalPeer replaces the list, so the full set is computed here
// every time.
func (s *service) publishLocalPeer(peerId string, shared []string, proof bool, direction exchangeDirection) {
	s.publishLocalPeerVia(peerId, shared, proof, direction, nil)
}

// publishLocalPeerVia is publishLocalPeer for an outbound exchange that ran
// on conn (exchangeConnOf), nil when nobody counts.
func (s *service) publishLocalPeerVia(peerId string, shared []string, proof bool, direction exchangeDirection, conn peer.Peer) {
	tech := s.techSpaceExchangeInfo()
	s.accountPeers.mu.Lock()
	switch direction {
	case directionInbound:
		// An inbound answer is what WE hold of the list the peer asked
		// about, so the tech space in it is our own holding, not the
		// peer's: a cold device asks about the tech space id it derived
		// but does not have, and we answer it precisely because we do.
		// Recording that would make a device with no data a pull
		// candidate for the one space every cold start needs first.
		s.accountPeers.inbound[peerId] = withoutSpace(shared, tech.id)
	default:
		s.accountPeers.outbound[peerId] = slices.Clone(shared)
	}
	// Only an outbound answer can prove the peer holds the tech space: there
	// the peer reports its own holdings against the list we asked about. The
	// inbound intersection is bounded by our disk, so on a warm device it
	// contains the tech space no matter how empty the peer is.
	gainedProof := false
	if proof && direction == directionOutbound && tech.id != "" && slices.Contains(shared, tech.id) {
		if _, known := s.accountPeers.proven[peerId]; !known {
			log.Info("local peer proved the account", zap.String("peerId", peerId))
			gainedProof = true
		}
		s.accountPeers.proven[peerId] = struct{}{}
	}
	_, proven := s.accountPeers.proven[peerId]
	confirmed := union(s.accountPeers.outbound[peerId], s.accountPeers.inbound[peerId])
	s.accountPeers.mu.Unlock()
	if gainedProof {
		s.recorder().LANProof(peerId, true)
	}
	if proven && direction == directionOutbound && conn != nil {
		// an outbound exchange with an own device ran on its connection
		s.trackProvedLANConn(peerId, conn)
	}
	if !proven {
		s.peerStore.UpdateLocalPeer(peerId, confirmed)
		return
	}
	s.peerStore.UpdateLocalPeer(peerId, s.provenListLocked(confirmed, tech.id, s.pendingSpaceIds()))
}

// provenListLocked is a proven peer's published list: what was confirmed, the
// tech space it proved — independent of the latest answer, since on a cold
// device nothing else can supply it — and every space we know of but lack.
func (s *service) provenListLocked(confirmed []string, techId string, pending []string) []string {
	list := union(confirmed, pending)
	if techId != "" && !slices.Contains(list, techId) {
		list = append(list, techId)
	}
	return list
}

// refreshProvenPeers republishes every proven peer's list. loading names a
// space about to be pulled that the space service may not list yet.
func (s *service) refreshProvenPeers(loading ...string) {
	// before anything is read: a device publication that read the spaces
	// this device lacks earlier reads them again, also when no device is
	// published yet
	gen := s.accountPeers.pendingGen.Add(1)
	tech := s.techSpaceExchangeInfo()
	s.accountPeers.mu.Lock()
	type entry struct {
		peerId    string
		confirmed []string
	}
	entries := make([]entry, 0, len(s.accountPeers.proven))
	for peerId := range s.accountPeers.proven {
		entries = append(entries, entry{peerId, union(s.accountPeers.outbound[peerId], s.accountPeers.inbound[peerId])})
	}
	devices := make([]entry, 0, len(s.accountPeers.devices))
	for peerId, confirmed := range s.accountPeers.devices {
		devices = append(devices, entry{peerId, confirmed})
	}
	s.accountPeers.mu.Unlock()
	if len(entries) == 0 && len(devices) == 0 {
		return
	}
	pending := s.pendingSpaceIds(loading...)
	for _, e := range entries {
		// the store notifies only on a real change
		s.peerStore.UpdateLocalPeer(e.peerId, s.provenListLocked(e.confirmed, tech.id, pending))
	}
	for _, e := range devices {
		s.republishDevicePeer(e.peerId, pending, gen)
	}
}

// forgetLocalPeer drops a peer the peer manager removed (its dial failed), so
// a later refresh cannot resurrect it: removal is authoritative over both
// directions and the proof. Re-discovery goes through publishLocalPeer again.
func (s *service) forgetLocalPeer(peerId string) {
	s.accountPeers.mu.Lock()
	_, wasProven := s.accountPeers.proven[peerId]
	delete(s.accountPeers.proven, peerId)
	delete(s.accountPeers.outbound, peerId)
	delete(s.accountPeers.inbound, peerId)
	s.accountPeers.mu.Unlock()
	if wasProven {
		s.recorder().LANProof(peerId, false)
	}
}

// recorder is the P2P statistics recorder, the no-op without one.
func (s *service) recorder() p2pobs.Recorder {
	if s.rec == nil {
		return p2pobs.Nop{}
	}
	return s.rec
}

// exchangeConnKey is the context key of an outbound exchange's connection.
type exchangeConnKey struct{}

// exchangeConn is the connection one outbound exchange with a LAN peer ran
// on. Each exchange holds its own, in its context: the exchange that proves
// the account names its own connection, whatever another exchange with the
// same peer runs on meanwhile, and one that fails leaves nothing behind.
type exchangeConn struct{ conn peer.Peer }

// withExchangeConn returns the context an outbound exchange runs in, and
// what holds its connection once lanPeer noted it. Nothing is held while
// nobody counts.
func (s *service) withExchangeConn(ctx context.Context) (context.Context, *exchangeConn) {
	if !p2pobs.Recording(s.rec) {
		return ctx, nil
	}
	held := &exchangeConn{}
	return context.WithValue(ctx, exchangeConnKey{}, held), held
}

// noteExchangeConn notes the connection the exchange of ctx runs on.
func noteExchangeConn(ctx context.Context, p peer.Peer) {
	if held, ok := ctx.Value(exchangeConnKey{}).(*exchangeConn); ok {
		held.conn = p
	}
}

// exchangeConnOf is the connection held, nil without one.
func exchangeConnOf(held *exchangeConn) peer.Peer {
	if held == nil {
		return nil
	}
	return held.conn
}

// trackProvedLANConn tells the recorder which LAN connection an own device
// is on, and later that its LAN is gone: the last of its proved LAN
// connections closed. The handover to iroh is timed from there. p is the connection the outbound exchange that just
// ended ran on. An inbound exchange brings none, and changes nothing.
func (s *service) trackProvedLANConn(peerId string, p peer.Peer) {
	if !p2pobs.Recording(s.rec) {
		return
	}
	s.accountPeers.mu.Lock()
	conns := s.accountPeers.lanConns[peerId]
	if _, tracked := conns[p]; p == nil || tracked || p.IsClosed() || accountp2p.IsIroh(p) {
		s.accountPeers.mu.Unlock()
		return
	}
	if conns == nil {
		conns = map[peer.Peer]struct{}{}
		s.accountPeers.lanConns[peerId] = conns
	}
	conns[p] = struct{}{}
	s.accountPeers.lanConnGen++
	gen := s.accountPeers.lanConnGen
	s.accountPeers.lanGen[peerId] = gen
	s.accountPeers.mu.Unlock()
	s.recorder().LANConn(peerId, gen, true)
	done := s.componentDone()
	go func() {
		select {
		case <-p.CloseChan():
		case <-done:
			return
		}
		s.accountPeers.mu.Lock()
		conns := s.accountPeers.lanConns[peerId]
		delete(conns, p)
		gone := len(conns) == 0
		last := s.accountPeers.lanGen[peerId]
		if gone {
			delete(s.accountPeers.lanConns, peerId)
			delete(s.accountPeers.lanGen, peerId)
		}
		s.accountPeers.mu.Unlock()
		if gone {
			// the generation the recorder heard last: the LAN of the peer
			// is gone with this close
			s.recorder().LANConn(peerId, last, false)
		}
	}()
}

// componentDone is closed when the service closes; nil in tests that build
// the service by hand, where a watcher then lives as long as its connection.
func (s *service) componentDone() <-chan struct{} {
	if s.componentCtx == nil {
		return nil
	}
	return s.componentCtx.Done()
}

// pendingSpaceIds is every space we know of but do not hold on disk: the
// view-based list from the space service (plus the ids being loaded right
// now), minus the storage list.
func (s *service) pendingSpaceIds(loading ...string) []string {
	known := map[string]struct{}{}
	for _, id := range loading {
		known[id] = struct{}{}
	}
	if s.knownSpaces != nil {
		for _, id := range s.knownSpaces.AllSpaceIds() {
			known[id] = struct{}{}
		}
	}
	delete(known, "")
	delete(known, addr.AnytypeMarketplaceWorkspace)
	onDisk, err := s.spaceStorageProvider.AllSpaceIds()
	if err != nil {
		log.Warn("pending space ids: all space ids", zap.Error(err))
		return nil
	}
	for _, id := range onDisk {
		delete(known, id)
	}
	pending := make([]string, 0, len(known))
	for id := range known {
		pending = append(pending, id)
	}
	slices.Sort(pending)
	return pending
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, id := range b {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func lookupKnownSpaces(a *app.App) knownSpaceIdsProvider {
	c := a.Component(SpaceServiceCName)
	if c == nil {
		return nil
	}
	provider, _ := c.(knownSpaceIdsProvider)
	return provider
}

// withoutSpace is shared minus spaceId, leaving the input untouched.
func withoutSpace(shared []string, spaceId string) []string {
	out := slices.Clone(shared)
	if spaceId == "" {
		return out
	}
	return slices.DeleteFunc(out, func(id string) bool { return id == spaceId })
}
