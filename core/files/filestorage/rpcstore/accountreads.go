package rpcstore

import (
	"context"
	"errors"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/ipfs/go-cid"
)

const accountReadKey ctxKey = "account-device-file-read"

// WithAccountReads enables authenticated sibling sources for a user download
// or an eligible automatic download. Backup operations never set it.
func WithAccountReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, accountReadKey, true)
}

func (s *store) readBlock(ctx context.Context, space string, id cid.Cid) ([]byte, error) {
	if ctx.Value(accountReadKey) != true || s.accounts == nil || s.connector == nil || !s.connector.Enabled() {
		return s.getLocalThenNode(ctx, space, id)
	}
	// The enabled preview takes whichever verified source responds. Preserve
	// the existing LAN/file-node path while allowing a sibling to make progress
	// through a stalled node Wait or a long file-node dial.
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	node, account := make(chan result, 1), make(chan result, 1)
	go func() { data, err := s.getLocalThenNode(call, space, id); node <- result{data, err} }()
	tried := make(map[string]peer.Peer)
	var nodeErr error
	for {
		_, proofChanged := s.accounts.Peers(space, false)
		var ticketsChanged <-chan struct{}
		if connector, ok := s.connector.(interface{ Changes() <-chan struct{} }); ok {
			ticketsChanged = connector.Changes()
		}
		go func() { data, err := s.readAccountBlock(call, space, id, tried); account <- result{data, err} }()
		var accountErr error
		for accountErr == nil {
			select {
			case <-call.Done():
				return nil, call.Err()
			case res := <-node:
				if res.err == nil {
					return res.data, nil
				}
				nodeErr = res.err
			case res := <-account:
				if res.err == nil {
					return res.data, nil
				}
				accountErr = res.err
			}
		}
		if nodeErr != nil {
			return nil, errors.Join(nodeErr, accountErr)
		}
		// The node can wait for an unbacked CID indefinitely. New proof or a
		// newly resolved sibling must be able to serve the original caller.
		select {
		case <-call.Done():
			return nil, call.Err()
		case res := <-node:
			if res.err == nil {
				return res.data, nil
			}
			return nil, errors.Join(res.err, accountErr)
		case <-proofChanged:
		case <-ticketsChanged:
		}
	}
}

func (s *store) readAccountBlock(ctx context.Context, space string, id cid.Cid, tried map[string]peer.Peer) ([]byte, error) {
	var last error = errNoLocalPeers
	for ctx.Err() == nil {
		// Demand takes device IDs. Exclude only the connections that already
		// failed this read, so a replacement can serve it after fresh proof.
		skip := make(map[string]bool, len(tried))
		for deviceID, connection := range tried {
			if s.accounts.Has(space, connection) {
				skip[deviceID] = true
			}
		}
		discover, stopDiscovery := context.WithTimeout(ctx, 10*time.Second)
		peers, err := s.accounts.More(discover, space, skip, false, s.connector)
		stopDiscovery()
		if err != nil {
			return nil, err
		}
		if len(peers) == 0 {
			return nil, last
		}
		for _, p := range peers {
			tried[p.Id()] = p
			connect, cancel := context.WithTimeout(ctx, localPeerConnectTimeout)
			conn, err := p.AcquireDrpcConn(connect)
			cancel()
			if err != nil {
				last = err
				continue
			}
			data, err := s.fetchBlockFromLocalPeer(ctx, p, conn, space, id)
			if err == nil {
				return data, nil
			}
			last = err
		}
	}
	return nil, ctx.Err()
}
