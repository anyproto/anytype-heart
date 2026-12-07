package spacecore

import (
	"context"
	"errors"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/net/peer"
	"maps"
	"slices"
	"time"

	"github.com/anyproto/any-sync/commonspace"

	"github.com/anyproto/anytype-heart/space/spacecore/keyvalueobserver"
)

func newAnySpace(cc commonspace.Space, kvObserver keyvalueobserver.Observer) (*AnySpace, error) {
	return &AnySpace{Space: cc, keyValueObserver: kvObserver}, nil
}

type AnySpace struct {
	commonspace.Space

	keyValueObserver keyvalueobserver.Observer
	accountCore      *service
}

func (s *AnySpace) KeyValueObserver() keyvalueobserver.Observer {
	return s.keyValueObserver
}

func (s *AnySpace) Init(ctx context.Context) (err error) {
	err = s.Space.Init(ctx)
	if err != nil {
		return
	}
	return
}

func (s *AnySpace) TryClose(objectTTL time.Duration) (close bool, err error) {
	return false, nil
}

func (s *AnySpace) Close() (err error) {
	return s.Space.Close()
}

type accountObjectRoute struct{}

// RecoverAccountObject handles an ambiguous stock ErrGetTree while opening
// the account profile. Existing replicas can disagree about its presence.
// A transport or validation failure cannot establish a legacy account.
func (s *AnySpace) RecoverAccountObject(ctx context.Context, firstErr error, open func(context.Context) error) error {
	if s.accountCore == nil || !errors.Is(firstErr, treechangeproto.ErrGetTree) {
		return firstErr
	}
	err := firstErr
	try := func(call context.Context, id string) bool {
		call, cancel := context.WithTimeout(call, 5*time.Second)
		defer cancel()
		err = open(peer.CtxWithPeerId(call, id))
		return err == nil || !errors.Is(err, treechangeproto.ErrGetTree)
	}
	// The initial stock read already made its normal selection. Look up the
	// remaining profile copies by device ID without assigning a source class priority.
	candidates := make(map[string]peer.Peer)
	for _, id := range s.accountCore.nodeConf.NodeIds(s.Id()) {
		candidates[id] = nil
	}
	if routes := s.accountCore.accountRoutes; routes != nil {
		devices, _ := routes.Peers(s.Id(), false)
		for _, device := range devices {
			candidates[device.Id()] = device
		}
	}
	for _, id := range slices.Sorted(maps.Keys(candidates)) {
		call := ctx
		if device := candidates[id]; device != nil {
			call = context.WithValue(call, accountObjectRoute{}, device)
		}
		if try(call, id) {
			return err
		}
	}
	return err
}
