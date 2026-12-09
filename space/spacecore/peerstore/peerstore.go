package peerstore

/*
AI generated

Name: Local Peer Registry
Scope: global

## Responsibility
- Tracks local network peers (discovered via P2P/local discovery) and their space memberships
- Maintains bidirectional mappings: peer-to-spaces and space-to-peers
- Proxies responsible node IDs and file peers from nodeconf service
- Notifies observers on peer additions, removals, and space membership changes
*/

import (
	"sync"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/nodeconf"
	libslice "github.com/anyproto/any-sync/util/slice"
	"golang.org/x/exp/slices"

	"github.com/anyproto/anytype-heart/util/slice"
)

const CName = "client.space.peerstore"

type PeerStore interface {
	app.Component
	ResponsibleNodeIds(spaceId string) []string
	ResponsibleFilePeers() []string
	LocalPeerIds(spaceId string) []string
	AllLocalPeers() []string
	UpdateLocalPeer(peerId string, spaceIds []string)
	RemoveLocalPeer(peerId string)
	AddObserver(observer Observer)

	// Device peers are this account's own devices connected over iroh. They
	// are a list of their own: a LAN peer always takes part in sync, a
	// device peer only while no node connection is up. The spaces are routing
	// hints (whom to ask), never a permission.
	DevicePeerIds(spaceId string) []string
	AllDevicePeers() []string
	UpdateDevicePeer(peerId string, spaceIds []string)
	RemoveDevicePeer(peerId string)
	// AddDeviceObserver registers an observer of the device list; it is
	// called as Observer is, without the store's lock held.
	AddDeviceObserver(observer Observer)
}

func New() PeerStore {
	return &peerStore{
		localPeerIdsBySpace:  map[string][]string{},
		spacesByLocalPeerIds: map[string][]string{},
		spacesByDevicePeer:   map[string][]string{},
		Mutex:                sync.Mutex{},
	}
}

// Observer is a function that will be called when a peer is updated
type Observer func(peerId string, spaceIdsBefore []string, spaceIdsAfter []string, peerRemoved bool)

type peerStore struct {
	nodeConf             nodeconf.Service
	localPeerIds         []string
	localPeerIdsBySpace  map[string][]string
	spacesByLocalPeerIds map[string][]string
	observers            []Observer
	// spacesByDevicePeer holds the sorted space list of each device peer
	spacesByDevicePeer map[string][]string
	deviceObservers    []Observer
	sync.Mutex
}

func (p *peerStore) Init(a *app.App) (err error) {
	p.nodeConf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	return
}

func (p *peerStore) Name() (name string) {
	return CName
}

func (p *peerStore) AddObserver(observer Observer) {
	p.Lock()
	defer p.Unlock()
	p.observers = append(p.observers, observer)
}

func (p *peerStore) UpdateLocalPeer(peerId string, spaceIds []string) {
	// A sorted copy, stored as is and handed to the observers. They read it
	// after the lock is released, so a stored list is never reordered: the
	// next update compares against it as it is.
	spaceIds = slices.Clone(spaceIds)
	slices.Sort(spaceIds)
	notify := true
	p.Lock()
	var (
		oldIds []string
		ok     bool
	)
	defer func() {
		observers := p.observers
		p.Unlock()
		if !notify {
			return
		}

		for _, ob := range observers {
			ob(peerId, oldIds, spaceIds, false)
		}
	}()
	if oldIds, ok = p.spacesByLocalPeerIds[peerId]; ok {
		if slices.Equal(oldIds, spaceIds) {
			notify = false
			return
		}
		p.updatePeer(peerId, oldIds, spaceIds)
		return
	}
	p.addNewPeer(peerId, spaceIds)
}

func (p *peerStore) addNewPeer(peerId string, newIds []string) {
	p.localPeerIds = append(p.localPeerIds, peerId)
	p.spacesByLocalPeerIds[peerId] = newIds
	for _, spaceId := range newIds {
		spacePeerIds := p.localPeerIdsBySpace[spaceId]
		spacePeerIds = append(spacePeerIds, peerId)
		p.localPeerIdsBySpace[spaceId] = spacePeerIds
	}
}

func (p *peerStore) updatePeer(peerId string, oldIds, newIds []string) {
	removed, added := slice.DifferenceRemovedAdded(oldIds, newIds)
	p.spacesByLocalPeerIds[peerId] = newIds
	for _, spaceId := range added {
		peerIds := p.localPeerIdsBySpace[spaceId]
		peerIds = append(peerIds, peerId)
		p.localPeerIdsBySpace[spaceId] = peerIds
	}
	for _, spaceId := range removed {
		peerIds := p.localPeerIdsBySpace[spaceId]
		peerIds = libslice.DiscardFromSlice(peerIds, func(s string) bool {
			return s == peerId
		})
		p.localPeerIdsBySpace[spaceId] = peerIds
	}
}

func (p *peerStore) AllLocalPeers() []string {
	p.Lock()
	defer p.Unlock()
	// Clone under the lock: the caller reads the result after we return, and
	// a concurrent UpdateLocalPeer/RemoveLocalPeer appends to the same slice.
	return slices.Clone(p.localPeerIds)
}

func (p *peerStore) LocalPeerIds(spaceId string) []string {
	p.Lock()
	defer p.Unlock()
	// a copy, as in AllLocalPeers: removing a peer from the space discards it
	// from this very slice in place while callers still iterate the result
	ids := p.localPeerIdsBySpace[spaceId]
	return append(ids[:0:0], ids...)
}

func (p *peerStore) RemoveLocalPeer(peerId string) {
	p.Lock()
	spaceIds, exists := p.spacesByLocalPeerIds[peerId]
	if !exists {
		p.Unlock()
		return
	}
	defer func() {
		observers := p.observers
		p.Unlock()
		for _, ob := range observers {
			ob(peerId, spaceIds, nil, true)
		}
	}()
	// TODO: do we need to notify observer here
	for _, spaceId := range spaceIds {
		peerIds := p.localPeerIdsBySpace[spaceId]
		if len(peerIds) <= 1 {
			delete(p.localPeerIdsBySpace, spaceId)
			continue
		}
		peerIds = libslice.DiscardFromSlice(peerIds, func(s string) bool {
			return s == peerId
		})
		p.localPeerIdsBySpace[spaceId] = peerIds
	}
	delete(p.spacesByLocalPeerIds, peerId)
	p.localPeerIds = libslice.DiscardFromSlice(p.localPeerIds, func(s string) bool {
		return s == peerId
	})
}

func (p *peerStore) ResponsibleNodeIds(spaceId string) (ids []string) {
	return p.nodeConf.NodeIds(spaceId)
}

func (p *peerStore) ResponsibleFilePeers() (ids []string) {
	return p.nodeConf.FilePeers()
}

func (p *peerStore) AddDeviceObserver(observer Observer) {
	p.Lock()
	defer p.Unlock()
	p.deviceObservers = append(p.deviceObservers, observer)
}

func (p *peerStore) UpdateDevicePeer(peerId string, spaceIds []string) {
	spaceIds = slices.Clone(spaceIds)
	slices.Sort(spaceIds)
	p.Lock()
	before, known := p.spacesByDevicePeer[peerId]
	if known && slices.Equal(before, spaceIds) {
		p.Unlock()
		return
	}
	p.spacesByDevicePeer[peerId] = spaceIds
	observers := p.deviceObservers
	p.Unlock()
	for _, ob := range observers {
		ob(peerId, before, spaceIds, false)
	}
}

func (p *peerStore) RemoveDevicePeer(peerId string) {
	p.Lock()
	before, known := p.spacesByDevicePeer[peerId]
	if !known {
		p.Unlock()
		return
	}
	delete(p.spacesByDevicePeer, peerId)
	observers := p.deviceObservers
	p.Unlock()
	for _, ob := range observers {
		ob(peerId, before, nil, true)
	}
}

// DevicePeerIds lists the device peers hinted for the space, sorted. An
// account has a handful of devices, so the scan is cheaper than an index.
func (p *peerStore) DevicePeerIds(spaceId string) []string {
	p.Lock()
	defer p.Unlock()
	var ids []string
	for peerId, spaceIds := range p.spacesByDevicePeer {
		if _, found := slices.BinarySearch(spaceIds, spaceId); found {
			ids = append(ids, peerId)
		}
	}
	slices.Sort(ids)
	return ids
}

func (p *peerStore) AllDevicePeers() []string {
	p.Lock()
	defer p.Unlock()
	ids := make([]string, 0, len(p.spacesByDevicePeer))
	for peerId := range p.spacesByDevicePeer {
		ids = append(ids, peerId)
	}
	slices.Sort(ids)
	return ids
}
