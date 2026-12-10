package spacecore

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"weak"

	"go.uber.org/zap"
	"storj.io/drpc"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/clientspaceproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerobserver"
	"github.com/anyproto/any-sync/net/transport"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
)

// PeerDiscoveryObserver receives every LAN discovery, before the peer is
// dialed. The recovery status tracker (core.recovery) implements it; this
// package owns the single localdiscovery.SetNotifier slot, so the forward
// lives here rather than competing for it — Android's SetNotifierProvider
// path lands here too. Looked up by name because the tracker lives above this
// package; a drift test keeps the constant equal to recovery.CName.
type PeerDiscoveryObserver interface {
	OnLocalPeerDiscovered(peerId string, addrs []string)
}

const recoveryCName = "core.recovery"

func lookupPeerDiscoveryObserver(a *app.App) PeerDiscoveryObserver {
	c := a.Component(recoveryCName)
	if c == nil {
		return nil
	}
	observer, _ := c.(PeerDiscoveryObserver)
	return observer
}

// lookupPullObserver resolves the same tracker as a commonspace.PullObserver;
// loadSpace injects it into every space's Deps (tech, personal, shareable,
// streamable, one-to-one all route through it).
func lookupPullObserver(a *app.App) commonspace.PullObserver {
	c := a.Component(recoveryCName)
	if c == nil {
		return nil
	}
	observer, _ := c.(commonspace.PullObserver)
	return observer
}

func (s *service) PeerDiscovered(ctx context.Context, discovered localdiscovery.DiscoveredPeer, own localdiscovery.OwnAddresses) {
	if s.peerDiscoveryObserver != nil {
		s.peerDiscoveryObserver.OnLocalPeerDiscovered(discovered.PeerId, discovered.Addrs)
	}
	s.localAddrsMu.Lock()
	if s.localAddrsClosed {
		s.localAddrsMu.Unlock()
		return
	}
	if discovered.Link == "" {
		s.setBaseAddrs(discovered.PeerId, discovered.Addrs)
	} else {
		s.setRoute(discovered.PeerId, routeMDNS+discovered.Link, discovered.Addrs)
	}
	s.installLocalAddrs(discovered.PeerId)
	s.localAddrsMu.Unlock()
	// the LAN list is dialed from here on, also for an own device that has
	// an iroh ticket
	s.setLANActive(discovered.PeerId, true)
	s.rememberOwn(own)
	// every discovery exchanges, as on develop. A cable answers again every
	// two to three minutes, so a cable peer is exchanged with at that pace,
	// which also teaches a restarted peer, or one whose route to us
	// expired, our address on the cable again
	ctx, held := s.withExchangeConn(ctx)
	shared, proof, err := s.exchangeFn(ctx, discovered.PeerId, &own)
	if err != nil {
		if !slices.Contains(s.peerStore.AllLocalPeers(), discovered.PeerId) {
			// never reached over the LAN: the list must not pin an own
			// device to it and keep its ticket from being dialed
			s.setLANActive(discovered.PeerId, false)
		}
		return
	}
	s.publishLocalPeerVia(discovered.PeerId, shared, proof, directionOutbound, exchangeConnOf(held))
}

// setLANActive tells the address book whether the peer is present on the LAN.
func (s *service) setLANActive(peerId string, active bool) {
	if s.addrBook != nil {
		s.addrBook.SetLANActive(peerId, active)
	}
}

// lanPeer returns a connection to a LAN peer for an exchange. An own device
// may still be connected over iroh when it shows up on the LAN, and the pool
// would hand that connection out: the exchange would then succeed without
// proving anything about the LAN. So the LAN is dialed directly, and only a
// connection that came up replaces the iroh one (the pool keeps one per
// peer and closes the old one). A LAN that discovers but cannot connect never
// costs a working iroh connection.
func (s *service) lanPeer(ctx context.Context, peerId string) (peer.Peer, error) {
	pooled, err := s.poolManager.UnaryPeerPool().Get(ctx, peerId)
	if err != nil {
		return nil, fmt.Errorf("get peer: %w", err)
	}
	if !accountp2p.IsIroh(pooled) {
		// the exchange runs on this connection
		noteExchangeConn(ctx, pooled)
		return pooled, nil
	}
	// no global-dial flag: only the LAN list is tried
	lan, err := s.peerService.Dial(ctx, peerId)
	if err != nil {
		return nil, fmt.Errorf("dial lan peer: %w", err)
	}
	// only for the count, and only while somebody counts: was the iroh
	// connection still there to be displaced
	counted := p2pobs.Recording(s.rec)
	displaced := counted && !pooled.IsClosed()
	if err = s.poolManager.UnaryPeerPool().AddPeer(ctx, lan); err != nil {
		_ = lan.Close()
		// The dial reported the connection. The pool never had it, so
		// nothing else reports its close, and it would be counted as open
		// for good.
		s.peerEvents.Notify(peerobserver.Event{Kind: peerobserver.KindClosed, PeerId: peerId})
		return nil, fmt.Errorf("pool lan peer: %w", err)
	}
	// The pool held an iroh connection to this device, and the LAN one took
	// its place. One iroh connection is displaced once: of two exchanges
	// that both dialed the LAN over it, one took it over.
	if displaced && s.firstToDisplace(peerId, pooled) {
		s.recorder().LANTakeover()
	}
	noteExchangeConn(ctx, lan)
	return lan, nil
}

// displacedRef is an iroh connection that a LAN connection was counted as
// taking over from, held weakly. It keeps nothing of the connection alive,
// neither the peer nor its transport, and it tells that connection from any
// other, also from one allocated where it was after it was collected.
type displacedRef = weak.Pointer[byte]

// displacedRefOf is the weak reference to the connection; false for a
// connection that is no pointer, which cannot be told apart.
func displacedRefOf(p peer.Peer) (displacedRef, bool) {
	v := reflect.ValueOf(p)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return displacedRef{}, false
	}
	return weak.Make((*byte)(v.UnsafePointer())), true
}

// firstToDisplace reports whether nobody reported this iroh connection as
// displaced before. The connections that were collected are forgotten: no
// exchange holds one any more, so none can report it again, and the map
// holds no more than the connections that are still around.
func (s *service) firstToDisplace(peerId string, displaced peer.Peer) bool {
	ref, ok := displacedRefOf(displaced)
	if !ok {
		return true
	}
	s.displacedMu.Lock()
	defer s.displacedMu.Unlock()
	if s.lastDisplaced[peerId] == ref {
		return false
	}
	for id, old := range s.lastDisplaced {
		if old.Value() == nil {
			delete(s.lastDisplaced, id)
		}
	}
	if s.lastDisplaced == nil {
		s.lastDisplaced = map[string]displacedRef{}
	}
	s.lastDisplaced[peerId] = ref
	return true
}

// exchangeOutbound is the outbound handshake with one LAN peer: the v2 token
// exchange over the request list (disk plus the derived tech space), with the
// v1 fallback for peers that predate v2. own may be nil (re-exchange before
// local discovery reported our addresses): the peer then answers without
// recording us. The same function serves discovery and re-exchange, so the
// two cannot drift. proof is true for a v2 result: its tokens are keyed
// proofs, while v1 is a plaintext list that proves nothing.
func (s *service) exchangeOutbound(ctx context.Context, peerId string, own *localdiscovery.OwnAddresses) (shared []string, proof bool, err error) {
	unaryPeer, err := s.lanPeer(ctx, peerId)
	if err != nil {
		return nil, false, err
	}
	allIds, err := s.exchangeRequestIds()
	if err != nil {
		return nil, false, err
	}
	var localServer *clientspaceproto.LocalServer
	if own != nil {
		localServer = localServerOf(*own, s.peerIPsOf(peerId, peer.CtxPeerAddr(unaryPeer.Context())))
	}
	shared, err = s.spaceExchangeV2(ctx, unaryPeer, peerId, allIds, localServer)
	if err != nil {
		// a peer that predates v2 fails the call; fall back so LAN discovery
		// keeps working across a mixed-version rollout
		log.Debug("space exchange v2, falling back to v1", zap.String("peerId", peerId), zap.Error(err))
		if shared, err = s.spaceExchangeV1(ctx, unaryPeer, allIds, localServer); err != nil {
			return nil, false, err
		}
		return shared, false, nil
	}
	return shared, true, nil
}

// spaceExchangeV2 runs the token handshake: send one membership token per
// space we can derive a discovery key for, padded and sorted so the true space
// count stays hidden, then match the peer's proof tokens back to our own
// spaces. Neither side ever transmits a space id.
func (s *service) spaceExchangeV2(ctx context.Context, unaryPeer peer.Peer, peerId string, allIds []string, localServer *clientspaceproto.LocalServer) ([]string, error) {
	nonce, err := clientspaceproto.NewNonceV2()
	if err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}
	selfPeerId := s.wallet.GetDevicePrivkey().GetPublic().PeerId()
	keys := s.discoveryKeys.DiscoveryKeys(ctx, allIds)
	// we are the caller, so the pair is ordered (us, them)
	tokens, err := requestTokens(allIds, keys, nonce, selfPeerId, peerId)
	if err != nil {
		return nil, fmt.Errorf("build request tokens: %w", err)
	}
	var resp *clientspaceproto.SpaceExchangeV2Response
	err = unaryPeer.DoDrpc(ctx, func(conn drpc.Conn) error {
		var dErr error
		resp, dErr = clientspaceproto.NewDRPCClientSpaceClient(conn).SpaceExchangeV2(ctx, &clientspaceproto.SpaceExchangeV2Request{
			Nonce:       nonce,
			SpaceTokens: tokens,
			LocalServer: localServer,
		})
		return dErr
	})
	if err != nil {
		return nil, fmt.Errorf("space exchange v2: %w", err)
	}
	// a reply cannot prove more spaces than were asked about
	if len(resp.SpaceTokens) > len(tokens) {
		return nil, fmt.Errorf("space exchange v2: %d proofs for %d tokens", len(resp.SpaceTokens), len(tokens))
	}
	return matchProofs(allIds, keys, resp.SpaceTokens, nonce, selfPeerId, peerId), nil
}

// spaceExchangeV1 is the legacy plaintext handshake, kept only to reach peers
// that predate SpaceExchangeV2. It hands our full space id list to whoever
// asks, so it is never attempted before v2.
func (s *service) spaceExchangeV1(ctx context.Context, unaryPeer peer.Peer, allIds []string, localServer *clientspaceproto.LocalServer) ([]string, error) {
	var resp *clientspaceproto.SpaceExchangeResponse
	err := unaryPeer.DoDrpc(ctx, func(conn drpc.Conn) error {
		var dErr error
		resp, dErr = clientspaceproto.NewDRPCClientSpaceClient(conn).SpaceExchange(ctx, &clientspaceproto.SpaceExchangeRequest{
			SpaceIds:    allIds,
			LocalServer: localServer,
		})
		return dErr
	})
	if err != nil {
		return nil, fmt.Errorf("space exchange: %w", err)
	}
	// validate space ids: the list is the peer's
	return validSpaceIds(resp.SpaceIds), nil
}

// localServerOf describes this device's listening endpoint to a LAN peer
// known at peerIPs.
func localServerOf(own localdiscovery.OwnAddresses, peerIPs []netip.Addr) *clientspaceproto.LocalServer {
	return &clientspaceproto.LocalServer{
		Ips: own.For(peerIPs),
		// our own drpc listener port, so always within uint16
		Port: int32(own.Port), // #nosec G115
	}
}

// addSchema expands each discovered ip:port into explicit transport URLs.
// Local peers are dialed over yamux (TCP) only: a live host whose app has
// quit answers the dial with an RST in one RTT, while a QUIC dial to a dead
// port has to wait out the whole handshake timeout (quic-go has no
// ICMP/ECONNREFUSED handling on the unconnected sockets any-sync uses). A
// host that left the network answers neither transport — that case still
// costs the full dial timeout. The QUIC listener stays bound so
// not-yet-updated clients can still dial us; that inbound connection is
// bidirectional, so mixed versions keep syncing.
func (s *service) addSchema(addrs []string) (res []string) {
	res = make([]string, 0, len(addrs))
	for _, addr := range addrs {
		res = append(res, transport.Yamux+"://"+addr)
	}
	return res
}

// setLocalPeerAddrs makes hostPorts ("ip:port") the addresses a LAN peer is
// dialed at, and remembers its IPs for the subnet match in localServerOf.
func (s *service) setLocalPeerAddrs(peerId string, hostPorts []string) {
	ips := make([]netip.Addr, 0, len(hostPorts))
	for _, hostPort := range hostPorts {
		if ip, ok := hostIP(hostPort); ok {
			ips = append(ips, ip)
		}
	}
	s.ownMu.Lock()
	if s.peerIPs == nil {
		s.peerIPs = map[string][]netip.Addr{}
	}
	s.peerIPs[peerId] = ips
	s.ownMu.Unlock()
	// addSchema pins the transport for local peers (yamux); see its comment
	if s.addrBook != nil {
		// the book decides between this list and an own device's ticket
		s.addrBook.SetLAN(peerId, s.addSchema(hostPorts))
		return
	}
	s.peerService.SetPeerAddrs(peerId, s.addSchema(hostPorts))
}

// peerIPsOf is the peer's known addresses plus the one the live connection
// to it uses (connAddr, from peer.CtxPeerAddr; empty when unknown).
func (s *service) peerIPsOf(peerId, connAddr string) []netip.Addr {
	s.ownMu.Lock()
	ips := slices.Clone(s.peerIPs[peerId])
	s.ownMu.Unlock()
	if ip, ok := hostIP(connAddr); ok && !slices.Contains(ips, ip) {
		ips = append(ips, ip)
	}
	return ips
}

func (s *service) forgetPeerIPs(peerId string) {
	s.localAddrsMu.Lock()
	s.forgetLocalPeerAddrs(peerId)
	s.localAddrsMu.Unlock()
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	delete(s.peerIPs, peerId)
}

// isLinkLocalAddr reports whether hostPort is a dialable IPv6 link-local
// address; an IPv4 link-local one (169.254/16) is just another IPv4 address.
func isLinkLocalAddr(hostPort string) bool {
	ip, ok := hostIP(hostPort)
	return ok && ip.Is6() && ip.IsLinkLocalUnicast() && ip.Zone() != ""
}

// hostIP extracts the IP from "ip:port" or a transport URL such as
// "yamux://ip:port".
func hostIP(addr string) (netip.Addr, bool) {
	if _, rest, found := strings.Cut(addr, "://"); found {
		addr = rest
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return netip.Addr{}, false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}
