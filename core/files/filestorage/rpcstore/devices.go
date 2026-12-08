package rpcstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	gonet "net"
	"slices"
	"strings"
	"time"

	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
	"storj.io/drpc"
)

// deviceSource is the part of the own-device layer the store needs: the live
// iroh connections. The store never dials a device; the connector does.
type deviceSource interface {
	ConnectedDevices() []peer.Peer
}

// deviceLayerCName mirrors accountp2p.CName; the component is looked up by
// name and by the interface above.
const deviceLayerCName = "net.accountp2p"

var (
	// deviceConnectTimeout bounds opening a sub-connection on a device's
	// live connection.
	deviceConnectTimeout = 5 * time.Second
	// devicesCheckTimeout bounds one availability request to one device.
	devicesCheckTimeout = 10 * time.Second
)

var (
	errNoDevices         = errors.New("no own devices connected")
	errBlockMismatch     = errors.New("block does not match its cid")
	errLocalPeerOverIroh = errors.New("local peer is connected over iroh")
)

// irohPrefix mirrors accountp2p.IrohPrefix: the address of a connection made
// over iroh starts with it.
const irohPrefix = "iroh://"

// isOverIroh reports whether the connection runs over iroh.
func isOverIroh(p peer.Peer) bool {
	if p == nil {
		return false
	}
	ctx := p.Context()
	return ctx != nil && strings.HasPrefix(peer.CtxPeerAddr(ctx), irohPrefix)
}

// provenPeers is the part of the space core that knows which LAN peers
// proved this account in the token exchange.
type provenPeers interface {
	IsProvenAccountPeer(peerId string) bool
}

// spaceCoreCName mirrors spacecore.CName.
const spaceCoreCName = "client.space.spacecore"

// nodeUnreachableError marks a read that failed because no file node could be
// connected, as opposed to a node that answered. The text of the error is the
// cause's, unchanged.
type nodeUnreachableError struct{ cause error }

func (e nodeUnreachableError) Error() string { return e.cause.Error() }
func (e nodeUnreachableError) Unwrap() error { return e.cause }

// isNodeUnreachable says whether a node read failed without an answer from a
// node: none could be connected, or the connection went away under the call.
// Only then are own devices asked for a file that is backed up.
func isNodeUnreachable(err error) bool {
	var unreachable nodeUnreachableError
	// io.EOF: the node's connection closed while the sub-connection was set
	// up, before the request went out
	return errors.As(err, &unreachable) ||
		errors.Is(err, net.ErrUnableToConnect) ||
		errors.Is(err, gonet.ErrClosed) ||
		errors.Is(err, io.EOF)
}

// deviceCandidates lists the connected own devices to ask for a block of the
// space: those hinted to hold the space first, banned ones left out. The
// hints only order the list.
func (s *store) deviceCandidates(spaceId string) []peer.Peer {
	if s.devices == nil {
		return nil
	}
	connected := s.devices.ConnectedDevices()
	if len(connected) == 0 {
		return nil
	}
	ids := make([]string, 0, len(connected))
	for _, p := range connected {
		ids = append(ids, p.Id())
	}
	allowed := s.filterBannedPeers(ids)
	hinted := s.peerStore.DevicePeerIds(spaceId)
	candidates := make([]peer.Peer, 0, len(connected))
	for _, p := range connected {
		if slices.Contains(allowed, p.Id()) {
			candidates = append(candidates, p)
		}
	}
	slices.SortStableFunc(candidates, func(a, b peer.Peer) int {
		ha, hb := slices.Contains(hinted, a.Id()), slices.Contains(hinted, b.Id())
		switch {
		case ha && !hb:
			return -1
		case hb && !ha:
			return 1
		}
		return 0
	})
	return candidates
}

// getFromDevices asks the connected own devices for a block, one after the
// other. A device that does not have it is simply skipped. A block is taken
// only if it hashes to its cid: a device is another machine, and its answer
// is not trusted. Failures that say something about the device strike it, as
// for a LAN peer.
func (s *store) getFromDevices(ctx context.Context, spaceId string, k cid.Cid) ([]byte, error) {
	candidates := s.deviceCandidates(spaceId)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("get from devices: %w", errNoDevices)
	}
	var lastErr error = format.ErrNotFound{Cid: k}
	for _, p := range candidates {
		data, err := s.getFromDevice(ctx, p, spaceId, k)
		if err == nil {
			s.resetLocalPeer(p.Id())
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("get from devices: %w", ctx.Err())
		}
		if format.IsNotFound(err) {
			continue
		}
		lastErr = err
	}
	return nil, fmt.Errorf("get from devices: %w", lastErr)
}

func (s *store) getFromDevice(ctx context.Context, p peer.Peer, spaceId string, k cid.Cid) ([]byte, error) {
	connectCtx, cancel := context.WithTimeout(ctx, deviceConnectTimeout)
	conn, err := p.AcquireDrpcConn(connectCtx)
	cancel()
	if err != nil {
		if ctx.Err() == nil && !p.IsClosed() {
			s.strikeLocalPeer(p.Id(), "device acquire", err)
		}
		return nil, fmt.Errorf("acquire device conn: %w", err)
	}
	// the idle-bytes watchdog of the LAN path: a relayed transfer may be
	// slow, but it must keep moving
	data, err := s.fetchBlockFromLocalPeer(ctx, p, conn, spaceId, k)
	if err != nil {
		if ctx.Err() == nil && !p.IsClosed() && !format.IsNotFound(err) && isLocalPeerFetchFailure(err) {
			s.strikeLocalPeer(p.Id(), "device fetch", err)
		}
		return nil, err
	}
	if err = verifyBlock(k, data); err != nil {
		s.strikeLocalPeer(p.Id(), "device verify", err)
		return nil, err
	}
	return data, nil
}

// verifyBlock checks that data hashes to k.
func verifyBlock(k cid.Cid, data []byte) error {
	sum, err := k.Prefix().Sum(data)
	if err != nil {
		return fmt.Errorf("hash block: %w", err)
	}
	if !sum.Equals(k) {
		return fmt.Errorf("verify block %s: %w", k.String(), errBlockMismatch)
	}
	return nil
}

// DevicesHaveBlocks asks the connected own devices which of the blocks they
// hold: devices over iroh, which proved the account in the handshake, and
// connected LAN peers that proved it in the token exchange. No other LAN
// peer is asked: the request names the file roots of the space, and a
// positive answer makes a file eligible for download, and both are for own
// devices only. It never dials. asked is the number of devices that answered.
func (s *service) DevicesHaveBlocks(ctx context.Context, spaceId string, cids []cid.Cid) (have []cid.Cid, asked int, err error) {
	if len(cids) == 0 {
		return nil, 0, nil
	}
	var sources []peer.Peer
	seen := map[string]struct{}{}
	add := func(p peer.Peer) {
		if p == nil || p.IsClosed() {
			return
		}
		if _, dup := seen[p.Id()]; dup {
			return
		}
		seen[p.Id()] = struct{}{}
		sources = append(sources, p)
	}
	if s.devices != nil {
		for _, p := range s.devices.ConnectedDevices() {
			add(p)
		}
	}
	// connected LAN peers only: Pick under a done ctx never waits for a dial
	probeCtx, cancelProbe := context.WithCancel(ctx)
	cancelProbe()
	for _, id := range s.peerStore.LocalPeerIds(spaceId) {
		if s.proven == nil || !s.proven.IsProvenAccountPeer(id) {
			continue
		}
		if p, pickErr := s.pool.Pick(probeCtx, id); pickErr == nil {
			add(p)
		}
	}
	if len(sources) == 0 {
		return nil, 0, nil
	}
	req := &fileproto.BlocksCheckRequest{SpaceId: spaceId, Cids: make([][]byte, 0, len(cids))}
	for _, c := range cids {
		req.Cids = append(req.Cids, c.Bytes())
	}
	requested := make(map[cid.Cid]struct{}, len(cids))
	for _, c := range cids {
		requested[c] = struct{}{}
	}
	found := map[cid.Cid]struct{}{}
	var lastErr error
	for _, p := range sources {
		if err = ctx.Err(); err != nil {
			return nil, asked, fmt.Errorf("check devices: %w", err)
		}
		callCtx, cancel := context.WithTimeout(ctx, devicesCheckTimeout)
		var resp *fileproto.BlocksCheckResponse
		callErr := p.DoDrpc(callCtx, func(conn drpc.Conn) error {
			var rpcErr error
			resp, rpcErr = fileproto.NewDRPCFileClient(conn).BlocksCheck(callCtx, req)
			return rpcErr
		})
		cancel()
		if callErr != nil {
			lastErr = callErr
			continue
		}
		// an answer names the blocks that were asked about, no more
		if len(resp.BlocksAvailability) > len(cids) {
			lastErr = fmt.Errorf("blocks check answered %d blocks for %d asked", len(resp.BlocksAvailability), len(cids))
			continue
		}
		asked++
		for _, availability := range resp.BlocksAvailability {
			if availability.Status != fileproto.AvailabilityStatus_Exists && availability.Status != fileproto.AvailabilityStatus_ExistsInSpace {
				continue
			}
			c, castErr := cid.Cast(availability.Cid)
			if castErr != nil {
				continue
			}
			if _, ok := requested[c]; ok {
				found[c] = struct{}{}
			}
		}
	}
	if asked == 0 && lastErr != nil {
		return nil, 0, fmt.Errorf("check devices: %w", lastErr)
	}
	for _, c := range cids {
		if _, ok := found[c]; ok {
			have = append(have, c)
		}
	}
	return have, asked, nil
}
