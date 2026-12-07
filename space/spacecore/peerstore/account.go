package peerstore

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"sync"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

// AccountRoutes tracks only authenticated global connections. A Tech Space
// proof allows a pull for a missing Space. Head sync and files require proof
// for the specific Space (or a successful, validated pull).
type AccountRoutes struct {
	mu        sync.Mutex
	byID      map[string]*accountRoute
	pending   map[string]int
	changed   chan struct{}
	observers []func(string)
}
type accountRoute struct {
	peer        peer.Peer
	probed      bool
	proofFailed bool
	tech        bool
	proven      []string
	pulled      map[string]bool
	lastHint    []string
}

func NewAccountRoutes() *AccountRoutes {
	return &AccountRoutes{byID: map[string]*accountRoute{}, pending: map[string]int{}, changed: make(chan struct{})}
}
func (r *AccountRoutes) Name() string        { return "client.space.accountRoutes" }
func (r *AccountRoutes) Init(*app.App) error { return nil }

func (r *AccountRoutes) Track(p peer.Peer) {
	r.mu.Lock()
	old := r.byID[p.Id()]
	if old != nil && old.peer == p {
		r.mu.Unlock()
		return
	}
	r.byID[p.Id()] = &accountRoute{peer: p, pulled: make(map[string]bool)}
	r.notifyLocked()
	notify := slices.Clone(r.observers)
	r.mu.Unlock()
	notifyRouteChanges(old, nil, notify)
}
func (r *AccountRoutes) Remove(p peer.Peer) {
	r.mu.Lock()
	old := r.byID[p.Id()]
	if old == nil || old.peer != p {
		r.mu.Unlock()
		return
	}
	delete(r.byID, p.Id())
	r.notifyLocked()
	notify := slices.Clone(r.observers)
	r.mu.Unlock()
	notifyRouteChanges(old, nil, notify)
}
func routeSpaces(route *accountRoute) map[string]bool {
	spaces := map[string]bool{}
	if route != nil {
		for _, id := range route.proven {
			spaces[id] = true
		}
		maps.Copy(spaces, route.pulled)
	}
	return spaces
}
func notifyRouteChanges(old *accountRoute, next map[string]bool, observers []func(string)) {
	before := routeSpaces(old)
	for id := range before {
		if !next[id] {
			for _, fn := range observers {
				fn(id)
			}
		}
	}
	for id := range next {
		if !before[id] {
			for _, fn := range observers {
				fn(id)
			}
		}
	}
}

func (r *AccountRoutes) Pending(space string) func() {
	r.mu.Lock()
	r.pending[space]++
	r.notifyLocked()
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.pending[space] <= 1 {
			delete(r.pending, space)
		} else {
			r.pending[space]--
		}
		r.notifyLocked()
	}
}

func (r *AccountRoutes) Proof(p peer.Peer, spaces []string, tech string) {
	r.mu.Lock()
	known := r.byID[p.Id()]
	if known == nil || known.peer != p {
		r.mu.Unlock()
		return
	}
	known.probed = true
	known.proofFailed = false
	old := &accountRoute{proven: known.proven, pulled: maps.Clone(known.pulled)}
	known.proven = slices.Clone(spaces)
	known.tech = tech != "" && slices.Contains(spaces, tech)
	next := routeSpaces(known)
	obs := slices.Clone(r.observers)
	r.notifyLocked()
	r.mu.Unlock()
	notifyRouteChanges(old, next, obs)
}

func (r *AccountRoutes) Pulled(p peer.Peer, space string) {
	r.mu.Lock()
	known := r.byID[p.Id()]
	if known == nil || known.peer != p || known.pulled[space] {
		r.mu.Unlock()
		return
	}
	known.pulled[space] = true
	obs := slices.Clone(r.observers)
	r.notifyLocked()
	r.mu.Unlock()
	for _, fn := range obs {
		fn(space)
	}
}

func (r *AccountRoutes) Subscribe(fn func(string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observers = append(r.observers, fn)
}
func (r *AccountRoutes) notifyLocked() { close(r.changed); r.changed = make(chan struct{}) }
func (r *AccountRoutes) Peers(space string, pull bool) ([]peer.Peer, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peersLocked(space, pull), r.changed
}

func (r *AccountRoutes) peersLocked(space string, pull bool) []peer.Peer {
	var out []peer.Peer
	for _, route := range r.byID {
		if route.peer.IsClosed() {
			continue
		}
		if route.pulled[space] || slices.Contains(route.proven, space) || (pull && route.tech && r.pending[space] > 0) {
			out = append(out, route.peer)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Id() < out[j].Id() })
	return out
}

func (r *AccountRoutes) All() []peer.Peer {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []peer.Peer
	for _, route := range r.byID {
		if !route.peer.IsClosed() {
			out = append(out, route.peer)
		}
	}
	return out
}

// ProbeFinished releases demand waiters on errors without erasing a previous
// successful exchange on the same connection.
func (r *AccountRoutes) ProbeFinished(p peer.Peer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if route := r.byID[p.Id()]; route != nil && route.peer == p && !route.probed {
		route.probed = true
		route.proofFailed = true
		r.notifyLocked()
	}
}

func (r *AccountRoutes) probeStatus(p peer.Peer) (done bool, changed <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	known := r.byID[p.Id()]
	if known == nil || known.peer != p {
		return true, r.changed
	}
	return known.probed, r.changed
}

type AccountConnector interface {
	Demand(context.Context, map[string]bool) (peer.Peer, error)
	Enabled() bool
}

// More waits for an untried device to complete its outbound holdings proof.
func (r *AccountRoutes) More(ctx context.Context, space string, tried map[string]bool, pull bool, connector AccountConnector) ([]peer.Peer, error) {
	skip := maps.Clone(tried)
	if skip == nil {
		skip = make(map[string]bool)
	}
	assessed := make(map[string]bool)
	var err error
	for {
		if ctx.Err() == nil {
			ready, _ := r.Peers(space, pull)
			ready = slices.DeleteFunc(ready, func(p peer.Peer) bool { return tried[p.Id()] })
			if len(ready) > 0 {
				return ready, nil
			}
			var p peer.Peer
			p, err = connector.Demand(ctx, skip)
			if err == nil {
				assessed[p.Id()] = true
				r.waitForProof(ctx, p)
				skip[p.Id()] = true
				if ctx.Err() == nil {
					continue
				}
			}
		}

		expired := ctx.Err() != nil
		if expired {
			if !errors.Is(context.Cause(ctx), accountp2p.ErrDiscoveryIncomplete) {
				return nil, ctx.Err()
			}
			if err == nil {
				err = ctx.Err()
			}
		}
		exhausted := errors.Is(err, accountp2p.ErrNoSibling)
		if !expired && !exhausted && !errors.Is(err, accountp2p.ErrDiscoveryIncomplete) {
			return nil, err
		}
		// Discovery and proof acquisition run independently. Reconcile all
		// assessed IDs against their current connections even if a separate
		// ticket was dialing when the supplemental timeout expired.
		ready, pending, changed, statusErr := r.remainingAfterDemand(space, pull, tried, assessed)
		if len(ready) > 0 || statusErr != nil {
			return ready, statusErr
		}
		if !pending {
			if exhausted {
				return nil, nil
			}
			return nil, err
		}
		if expired || !exhausted {
			return nil, accountp2p.ErrSiblingUnavailable
		}
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
}

func (r *AccountRoutes) waitForProof(ctx context.Context, p peer.Peer) {
	for ctx.Err() == nil {
		done, changed := r.probeStatus(p)
		if done || p.IsClosed() {
			return
		}
		select {
		case <-changed:
		case <-p.CloseChan():
		case <-ctx.Done():
		}
	}
}

func (r *AccountRoutes) remainingAfterDemand(space string, pull bool, tried, assessed map[string]bool) (ready []peer.Peer, pending bool, changed <-chan struct{}, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ready = slices.DeleteFunc(r.peersLocked(space, pull), func(p peer.Peer) bool { return tried[p.Id()] })
	if len(ready) > 0 {
		return ready, false, r.changed, nil
	}
	for id := range assessed {
		if current := r.byID[id]; current == nil || current.peer.IsClosed() {
			return nil, false, r.changed, accountp2p.ErrSiblingUnavailable
		}
	}
	for id, current := range r.byID {
		if !tried[id] && !current.peer.IsClosed() && (!current.probed || current.proofFailed) {
			return nil, true, r.changed, nil
		}
	}
	return nil, false, r.changed, nil
}

func (r *AccountRoutes) Has(space string, p peer.Peer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	known := r.byID[p.Id()]
	return known != nil && known.peer == p && !p.IsClosed() && (known.pulled[space] || slices.Contains(known.proven, space))
}

// NeedsProof asks for a reciprocal exchange when a known device announces a
// previously unproven Space. Only the outbound response establishes holdings.
func (r *AccountRoutes) NeedsProof(id string, advertised []string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt := r.byID[id]
	if rt == nil || rt.peer.IsClosed() {
		return false
	}
	var missing []string
	for _, space := range advertised {
		if !rt.pulled[space] && !slices.Contains(rt.proven, space) {
			missing = append(missing, space)
		}
	}
	slices.Sort(missing)
	if slices.Equal(rt.lastHint, missing) {
		return false
	}
	rt.lastHint = missing
	return len(missing) > 0
}
