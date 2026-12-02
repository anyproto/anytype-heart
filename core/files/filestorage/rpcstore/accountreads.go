package rpcstore

import (
	"context"
	"errors"
	"time"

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
	ch := make(chan result, 2)
	go func() { data, err := s.getLocalThenNode(call, space, id); ch <- result{data, err} }()
	go func() { data, err := s.readAccountBlock(call, space, id); ch <- result{data, err} }()
	var errs []error
	for range 2 {
		select {
		case <-call.Done():
			return nil, call.Err()
		case res := <-ch:
			if res.err == nil {
				return res.data, nil
			}
			errs = append(errs, res.err)
		}
	}
	return nil, errors.Join(errs...)
}
func (s *store) readAccountBlock(ctx context.Context, space string, id cid.Cid) ([]byte, error) {
	tried := map[string]bool{}
	var last error = errNoLocalPeers
	for ctx.Err() == nil {
		discover, stopDiscovery := context.WithTimeout(ctx, 10*time.Second)
		peers, err := s.accounts.More(discover, space, tried, false, s.connector)
		stopDiscovery()
		if err != nil {
			return nil, err
		}
		if len(peers) == 0 {
			return nil, last
		}
		for _, p := range peers {
			tried[p.Id()] = true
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
