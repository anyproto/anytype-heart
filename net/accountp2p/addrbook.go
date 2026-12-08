package accountp2p

import (
	"slices"
	"sync"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/transport"
)

const AddrBookCName = "net.accountp2p.addrbook"

// IrohPrefix starts the address of every connection made over iroh
// (transport.MultiConn.Addr, peer.CtxPeerAddr).
const IrohPrefix = transport.Iroh + "://"

// AddrBook is the only writer of LAN-peer and own-device addresses into
// any-sync's peer service. A peer is registered with either its LAN addresses
// or its iroh ticket, never both: a LAN dial that fails must answer at once,
// not fall through into a relay dial, and one device must not end up with a
// connection on each transport.
//
// The LAN list is installed while the LAN entry is active, and also whenever
// the peer has no ticket. So a peer without a ticket (every peer when global
// P2P is off, every LAN peer of another account) is handled exactly as before
// the book existed, including the list that stays installed after the peer
// store dropped the peer. The ticket takes over only when the LAN entry is not
// active.
//
// The push node's address is not the book's: its client registers it itself.
type AddrBook struct {
	ps peerAddrSetter

	mu       sync.Mutex
	lan      map[string][]string
	active   map[string]struct{}
	tickets  map[string]string
	order    []string
	onChange func(peerId string)
}

// peerAddrSetter is the slice of any-sync the book writes to.
type peerAddrSetter interface {
	SetPeerAddrs(peerId string, addrs []string)
}

func NewAddrBook() *AddrBook {
	return &AddrBook{
		lan:     map[string][]string{},
		active:  map[string]struct{}{},
		tickets: map[string]string{},
	}
}

// NewAddrBookWith returns a book that writes to ps, for use outside an app.
func NewAddrBookWith(ps interface {
	SetPeerAddrs(peerId string, addrs []string)
}) *AddrBook {
	b := NewAddrBook()
	b.ps = ps
	return b
}

func (b *AddrBook) Init(a *app.App) error {
	if b.ps == nil {
		b.ps = a.MustComponent(peerservice.CName).(peerservice.PeerService)
	}
	return nil
}

func (b *AddrBook) Name() string { return AddrBookCName }

// setOnChange registers the connector's callback: it runs, outside the book's
// lock, for every peer whose installed address source may have changed.
func (b *AddrBook) setOnChange(fn func(peerId string)) {
	b.mu.Lock()
	b.onChange = fn
	b.mu.Unlock()
}

// SetLAN stores a peer's LAN addresses (already scheme-prefixed). It does not
// make the LAN entry active.
func (b *AddrBook) SetLAN(peerId string, addrs []string) {
	b.mu.Lock()
	if _, known := b.lan[peerId]; !known && len(b.lan) >= maxLANLists {
		b.dropIdleLANLocked()
	}
	b.lan[peerId] = slices.Clone(addrs)
	b.applyLocked(peerId)
	b.mu.Unlock()
}

// maxLANLists is how many LAN lists the book keeps before it drops the ones
// it does not need. Every id LAN discovery ever reported gets a list here,
// also one whose exchange failed, and a long session on a busy network sees
// many.
const maxLANLists = 256

// dropIdleLANLocked forgets the lists of the peers that are neither on the
// LAN right now nor own devices. The book keeps a list to put it back when
// a ticket goes away, and such a peer has no ticket. The list it installed
// in the peer service stays there, as it did before the book existed.
func (b *AddrBook) dropIdleLANLocked() {
	for peerId := range b.lan {
		if _, active := b.active[peerId]; active {
			continue
		}
		if b.tickets[peerId] != "" {
			continue
		}
		delete(b.lan, peerId)
	}
}

// SetLANActive marks the peer as present on the LAN, or no longer present.
// When it leaves, its ticket, if any, takes over.
func (b *AddrBook) SetLANActive(peerId string, active bool) {
	b.mu.Lock()
	_, was := b.active[peerId]
	if was == active {
		b.mu.Unlock()
		return
	}
	if active {
		b.active[peerId] = struct{}{}
	} else {
		delete(b.active, peerId)
	}
	// a peer with neither a list nor a ticket has nothing to switch between:
	// what the peer service holds for it stays (its list may have been
	// dropped here, see dropIdleLANLocked)
	if _, hasLAN := b.lan[peerId]; hasLAN || b.tickets[peerId] != "" {
		b.applyLocked(peerId)
	}
	onChange := b.onChange
	b.mu.Unlock()
	if onChange != nil {
		onChange(peerId)
	}
}

// HasLAN reports whether the peer's LAN entry is active.
func (b *AddrBook) HasLAN(peerId string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.active[peerId]
	return ok
}

// setTickets replaces the tickets of every own device: devices is the whole
// set the account record names, in dial order.
func (b *AddrBook) setTickets(devices []deviceTicket) {
	var changed []string
	b.mu.Lock()
	next := make(map[string]string, len(devices))
	order := make([]string, 0, len(devices))
	for _, d := range devices {
		next[d.peerId] = d.ticket
		order = append(order, d.peerId)
	}
	for peerId, old := range b.tickets {
		if next[peerId] != old {
			changed = append(changed, peerId)
		}
	}
	for peerId := range next {
		if _, ok := b.tickets[peerId]; !ok {
			changed = append(changed, peerId)
		}
	}
	b.tickets = next
	b.order = order
	for _, peerId := range changed {
		b.applyLocked(peerId)
	}
	onChange := b.onChange
	b.mu.Unlock()
	if onChange != nil {
		for _, peerId := range changed {
			onChange(peerId)
		}
	}
}

// Ticket returns a peer's ticket, empty when the account record does not
// name it.
func (b *AddrBook) Ticket(peerId string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tickets[peerId]
}

// dialable lists the own devices reachable only through their ticket, in
// dial order.
func (b *AddrBook) dialable() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.order))
	for _, peerId := range b.order {
		if _, lan := b.active[peerId]; !lan {
			out = append(out, peerId)
		}
	}
	return out
}

// knownDevices is how many own devices the account record names.
func (b *AddrBook) knownDevices() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.tickets)
}

// applyLocked installs the peer's effective address list. Callers hold b.mu;
// the peer service takes its own lock and never calls back.
func (b *AddrBook) applyLocked(peerId string) {
	if b.ps == nil {
		return
	}
	ticket := b.tickets[peerId]
	lan, hasLAN := b.lan[peerId]
	if _, active := b.active[peerId]; active || ticket == "" {
		if hasLAN {
			b.ps.SetPeerAddrs(peerId, lan)
		} else {
			// never had a LAN list: only a withdrawn ticket leads here
			b.ps.SetPeerAddrs(peerId, nil)
		}
		return
	}
	b.ps.SetPeerAddrs(peerId, []string{IrohPrefix + ticket})
}
