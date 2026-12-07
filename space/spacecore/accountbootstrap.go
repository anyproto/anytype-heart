package spacecore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/peermanager"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/util/crypto"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

type accountBootstrapKey struct{}

// WithAccountBootstrap selects the derived Space used to identify a pre-Tech account.
func WithAccountBootstrap(ctx context.Context) context.Context {
	return context.WithValue(ctx, accountBootstrapKey{}, true)
}

// Stock object sync resolves an already selected peer ID through its Space's pool.
// Global connections are owned by the account connector and require a holdings
// proof for this Space. All other lookups retain the normal pool behavior.
type spacePeerPool struct {
	pool.Service
	space  string
	routes *peerstore.AccountRoutes
}

func (p *spacePeerPool) GetOneOf(ctx context.Context, ids []string) (peer.Peer, error) {
	if len(ids) == 1 && p.routes != nil {
		if selected, ok := ctx.Value(accountObjectRoute{}).(peer.Peer); ok && selected.Id() == ids[0] {
			if p.routes.Has(p.space, selected) {
				return selected, nil
			}
			return nil, net.ErrUnableToConnect
		}
		devices, _ := p.routes.Peers(p.space, false)
		for _, device := range devices {
			if device.Id() == ids[0] {
				return device, nil
			}
		}
	}
	return p.Service.GetOneOf(ctx, ids)
}

type accountSpaceStorage struct {
	spacestorage.SpaceStorageProvider
	service       *service
	deps          commonspace.Deps
	checkReplicas bool
}

func (b *accountSpaceStorage) WaitSpaceStorage(ctx context.Context, id string) (spacestorage.SpaceStorage, error) {
	st, err := b.SpaceStorageProvider.WaitSpaceStorage(ctx, id)
	if err != nil && !errors.Is(err, spacestorage.ErrSpaceStorageMissing) {
		return nil, err
	}
	if _, pushed := ctx.Value(commonspace.AddSpaceCtxKey).(commonspace.SpaceDescription); st == nil && pushed {
		return nil, err
	}
	if st != nil && !b.service.globalEnabled {
		return st, nil
	}
	identity := b.service.accountKeys
	if b.deps.AccountService != nil {
		identity = b.deps.AccountService.Account()
	}
	verifier := recordverifier.NewValidateFull()
	if network := b.service.nodeConf.Configuration().NetworkId; network != "" {
		key, keyErr := crypto.DecodeNetworkId(network)
		if keyErr != nil {
			if st != nil {
				_ = st.Close(ctx)
			}
			return nil, keyErr
		}
		verifier = recordverifier.New(key)
	}
	expected := spacedomain.ExpectedACLHead(ctx)
	if st != nil {
		repair, err := needsGrant(ctx, st, identity, verifier, expected)
		if err != nil {
			_ = st.Close(ctx)
			return nil, err
		}
		if !repair {
			return st, nil
		}
	}
	var installed spacestorage.SpaceStorage
	err = b.service.readBootstrapSpace(ctx, id, b.checkReplicas, func(call context.Context, candidate peer.Peer) error {
		var res *spacesyncproto.SpacePullResponse
		err := candidate.DoDrpc(call, func(conn drpc.Conn) error {
			var err error
			res, err = spacesyncproto.NewDRPCSpaceSyncClient(conn).SpacePull(call, &spacesyncproto.SpacePullRequest{Id: id})
			return err
		})
		if err != nil {
			return rpcerr.Unwrap(err)
		}
		payload, records, err := validateSpaceGrant(ctx, id, res, identity, verifier, expected)
		if (errors.Is(err, list.ErrNoReadKey) || errors.Is(err, errMissingGrant)) && len(res.GetAclRecords()) == 0 {
			if err = fetchGrantHistory(call, candidate, id, res); err != nil {
				return err
			}
			payload, records, err = validateSpaceGrant(ctx, id, res, identity, verifier, expected)
		}
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if st != nil {
			err = extendGrantHistory(ctx, st, payload.AclWithId.Id, records)
			installed = st
		} else if len(records) > 0 {
			creator, ok := b.SpaceStorageProvider.(storage.ACLStorageCreator)
			if !ok {
				return errors.New("Space storage cannot install membership history atomically")
			}
			installed, err = creator.CreateSpaceStorageWithACL(ctx, payload, records)
		} else {
			installed, err = b.CreateSpaceStorage(ctx, payload)
		}
		return err
	})
	if err != nil && st != nil {
		_ = st.Close(context.Background())
	}
	return installed, err
}

type spacePullPeers interface {
	GetSpacePullPeers(context.Context) ([]peer.Peer, error)
	MoreSpacePullPeers(context.Context, map[string]bool, bool) ([]peer.Peer, error)
	OnSpacePullSuccess(peer.Peer)
}

func (s *service) readBootstrapSpace(ctx context.Context, id string, checkReplicas bool, read func(context.Context, peer.Peer) error) error {
	if s.nodeConf.IsResponsible(id) {
		return spacesyncproto.ErrSpaceMissing
	}
	pm, err := app.MustComponent[peermanager.PeerManagerProvider](s.accountApp).NewPeerManager(ctx, id)
	if err != nil {
		return err
	}
	child := s.accountApp.ChildApp().Register(pm)
	if err := child.Start(ctx); err != nil {
		return err
	}
	defer child.Close(context.Background())
	sources := pm.(spacePullPeers)
	observe := func(kind commonspace.PullEventKind, idPeer string, sibling bool, err error) {
		ev := commonspace.PullEvent{Kind: kind, SpaceId: id, PeerId: idPeer, Err: err}
		if obs, ok := s.pullObserver.(interface {
			ObserveAccountSpacePull(commonspace.PullEvent, bool)
		}); ok {
			obs.ObserveAccountSpacePull(ev, sibling)
		} else if s.pullObserver != nil {
			s.pullObserver.ObservePullEvent(ev)
		}
	}
	observe(commonspace.PullEventWaiting, "", false, nil)
	ready, err := sources.GetSpacePullPeers(ctx)
	if err != nil {
		return err
	}
	tried, missing := map[string]bool{}, map[string]bool{}
	nodes := s.nodeConf.NodeIds(id)
	var last error
	for len(ready) > 0 {
		for _, candidate := range ready {
			pid := candidate.Id()
			sibling := isIrohContext(candidate.Context())
			key := pid
			if sibling {
				key = transport.Iroh + "://" + pid
			}
			if tried[key] {
				continue
			}
			tried[key] = true
			observe(commonspace.PullEventAttempt, pid, sibling, nil)
			// SpacePull is unary. Leave the remaining caller budget for the next replica.
			budget := 10 * time.Second
			if deadline, ok := ctx.Deadline(); ok {
				budget = min(budget, time.Until(deadline)/2)
			}
			call, cancel := context.WithTimeout(ctx, budget)
			err = read(call, candidate)
			cancel()
			observe(commonspace.PullEventResult, pid, sibling, err)
			if err == nil {
				sources.OnSpacePullSuccess(candidate)
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, spacesyncproto.ErrSpaceMissing) {
				if !sibling && slices.Contains(nodes, pid) {
					missing[pid] = true
				}
			} else {
				last = err
			}
		}
		ready, err = sources.MoreSpacePullPeers(ctx, tried, checkReplicas)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			last = err
		}
	}
	if last != nil {
		return fmt.Errorf("pull Space %s: %w", id, last)
	}
	if len(nodes) > 0 && len(missing) == len(nodes) {
		observe(commonspace.PullEventResult, "", false, spacesyncproto.ErrSpaceMissing)
		return spacesyncproto.ErrSpaceMissing
	}
	return net.ErrUnableToConnect
}

func needsGrant(ctx context.Context, st spacestorage.SpaceStorage, keys *accountdata.AccountKeys, verifier recordverifier.RecordVerifier, expected string) (bool, error) {
	acl, err := st.AclStorage()
	if err != nil {
		return false, err
	}
	if expected != "" {
		has, err := acl.Has(ctx, expected)
		if err != nil || !has {
			return !has, err
		}
	}
	head, err := acl.Head(ctx)
	if err != nil || head != acl.Id() {
		return false, err
	}
	chain, err := list.BuildAclListWithIdentity(keys, acl, verifier)
	if err != nil {
		return false, err
	}
	pub := keys.SignKey.GetPublic()
	state := chain.AclState()
	return state.Permissions(pub).NoPermissions() && !state.HadReadPermissions(pub), nil
}
