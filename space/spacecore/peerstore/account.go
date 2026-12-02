package peerstore

import (
	"slices"
	"sort"
	"sync"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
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
	peer   peer.Peer
	probed bool
	tech   bool
	proven []string
	pulled map[string]bool
}

func NewAccountRoutes() *AccountRoutes {
	return &AccountRoutes{byID: map[string]*accountRoute{}, pending: map[string]int{}, changed: make(chan struct{})}
}
func (r *AccountRoutes) Name() string        { return "client.space.accountRoutes" }
func (r *AccountRoutes) Init(*app.App) error { return nil }

func (r *AccountRoutes) Track(p peer.Peer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old := r.byID[p.Id()]; old != nil && old.peer == p {
		return
	}
	r.byID[p.Id()] = &accountRoute{peer: p, pulled: make(map[string]bool)}
	r.notifyLocked()
}

func (r *AccountRoutes) Remove(p peer.Peer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old := r.byID[p.Id()]; old != nil && old.peer == p {
		delete(r.byID, p.Id())
		r.notifyLocked()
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
	old := known.proven
	known.proven = slices.Clone(spaces)
	known.tech = tech != "" && slices.Contains(spaces, tech)
	obs := slices.Clone(r.observers)
	r.notifyLocked()
	r.mu.Unlock()
	for _, id := range spaces {
		if !slices.Contains(old, id) {
			for _, fn := range obs {
				fn(id)
			}
		}
	}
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
	return out, r.changed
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
		r.notifyLocked()
	}
}

func (r *AccountRoutes) ProbeStatus(p peer.Peer) (bool, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	known := r.byID[p.Id()]
	return known != nil && known.peer == p && known.probed, r.changed
}
