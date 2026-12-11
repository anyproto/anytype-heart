package rpcstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	gonet "net"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/hashicorp/yamux"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
	"github.com/quic-go/quic-go"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// deviceSource is the part of the own-device layer the store needs: the live
// iroh connections. The store never dials a device; the connector does.
type deviceSource interface {
	ConnectedDevices() []peer.Peer
}

// deviceLayerCName mirrors accountp2p.CName; the component is looked up by
// name and by the interface above.
const deviceLayerCName = "net.accountp2p"

// deviceConnectTimeout bounds opening a sub-connection on a device's live
// connection.
var deviceConnectTimeout = 5 * time.Second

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
	// a QUIC stream reset in the protocol handshake of a new stream, with
	// the connection alive: as the yamux reset below
	var quicReset *quic.StreamError
	if errors.As(err, &quicReset) {
		return true
	}
	// io.EOF: the node's connection closed while the sub-connection was set
	// up, before the request went out. A yamux reset or a closed stream: the
	// new stream died in its protocol handshake while the session lived on,
	// which any-sync hands up as the stream's own error.
	return errors.As(err, &unreachable) ||
		errors.Is(err, net.ErrUnableToConnect) ||
		errors.Is(err, gonet.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, yamux.ErrConnectionReset) ||
		errors.Is(err, yamux.ErrStreamClosed) ||
		errors.Is(err, yamux.ErrSessionShutdown) ||
		errors.Is(err, syscall.ECONNRESET)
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
		// A block that does not hash to its cid was verified, whatever the
		// caller did meanwhile: it is counted before the read is given up.
		mismatch := errors.Is(err, errBlockMismatch)
		if mismatch {
			s.recorder().DeviceReadFailed(p2pobs.DeviceReadCIDMismatch)
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("get from devices: %w", ctx.Err())
		}
		// why this device did not serve the block; a read its caller ended
		// says nothing else about the device. The error is looked at only
		// while somebody counts.
		if !mismatch && p2pobs.Recording(s.rec) {
			s.recorder().DeviceReadFailed(deviceReadError(err))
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

// deviceReadError names the reason a device did not serve a block.
func deviceReadError(err error) p2pobs.DeviceReadError {
	switch {
	case format.IsNotFound(err):
		return p2pobs.DeviceReadNotFound
	case errors.Is(err, errBlockMismatch):
		return p2pobs.DeviceReadCIDMismatch
	case errors.Is(err, errLocalPeerStalled):
		// the watchdog that ends a transfer that stopped moving
		return p2pobs.DeviceReadTimeout
	case isTimeoutError(err):
		// a timeout of the connection, and the bound on opening the
		// sub-connection: a deadline that passed is a timeout as well
		return p2pobs.DeviceReadTimeout
	}
	return p2pobs.DeviceReadOther
}

// isTimeoutError reports whether an error in the tree says it is a timeout.
// It walks the tree itself, the errors that combine several as well (DRPC
// joins the call's error with the one of closing its stream): errors.As
// would allocate for its target on every read that a device fails.
func isTimeoutError(err error) bool {
	for err != nil {
		if timeout, ok := err.(interface{ Timeout() bool }); ok && timeout.Timeout() {
			return true
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, e := range wrapped.Unwrap() {
				if isTimeoutError(e) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return false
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
