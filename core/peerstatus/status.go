package peerstatus

/*
AI generated

Name: P2P Connection Status Monitor
Scope: global

## Responsibility
- Tracks and broadcasts P2P connection status per registered space
- Reacts to local peer discovery possibility changes (no interfaces, restricted, possible)
- Counts active local peer connections per space via peerstore

## Background Tasks
- worker: processes space status refresh requests from channel, updates and broadcasts status changes

## Documentation
Status transitions per space:
- Unknown -> Connected/NotConnected/NotPossible/Restricted (on first registration)
- Any -> Connected (when local peers found for space)
- Any -> NotConnected (when no peers and discovery possible)
- Any -> NotPossible (when no network interfaces available)
- Any -> Restricted (when local network access restricted, iOS-specific)

Events broadcast on status change; new sessions receive current status immediately via session hook.
*/

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/samber/lo"

	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

const CName = "core.syncstatus.p2p"

var log = logging.Logger(CName)

type Status int32

var ErrClosed = errors.New("component is closing")

const (
	Unknown      Status = 0
	Connected    Status = 1
	NotPossible  Status = 2
	NotConnected Status = 3
	Restricted   Status = 4
)

func (s Status) ToPb() pb.EventP2PStatusStatus {
	switch s {
	case Connected:
		return pb.EventP2PStatus_Connected
	case NotConnected:
		return pb.EventP2PStatus_NotConnected
	case NotPossible:
		return pb.EventP2PStatus_NotPossible
	case Restricted:
		return pb.EventP2PStatus_Restricted

	}
	// default status is NotConnected
	return pb.EventP2PStatus_NotConnected
}

type LocalDiscoveryHook interface {
	app.Component
	RegisterDiscoveryPossibilityHook(hook func(state localdiscovery.DiscoveryPossibility))
}

type PeerToPeerStatus interface {
	app.ComponentRunnable
	RegisterSpace(spaceId string)
	UnregisterSpace(spaceId string)
}

type spaceStatus struct {
	status           Status
	connectionsCount int64
	// the two disjoint peer lists behind connectionsCount
	localPeerIds []string
	irohPeerIds  []string
}

// deviceSource is the part of the own-device layer the status needs: whether
// a device has a live iroh connection.
type deviceSource interface {
	ConnectedDevice(peerId string) (peer.Peer, bool)
}

type p2pStatus struct {
	spaceIds      map[string]*spaceStatus
	eventSender   event.Sender
	contextCancel context.CancelFunc
	ctx           context.Context
	peerStore     peerstore.PeerStore

	sync.Mutex
	p2pLastState   localdiscovery.DiscoveryPossibility
	workerFinished chan struct{}
	// running: Run started the worker
	running        bool
	refreshSpaceId chan string

	peersConnectionPool pool.Pool
	// devices is the own-device layer over iroh; nil when not registered
	devices deviceSource
}

func New() PeerToPeerStatus {
	p2pStatusService := &p2pStatus{
		workerFinished: make(chan struct{}),
		refreshSpaceId: make(chan string),
		spaceIds:       make(map[string]*spaceStatus),
	}

	return p2pStatusService
}

func (p *p2pStatus) Init(a *app.App) (err error) {
	p.eventSender = app.MustComponent[event.Sender](a)
	p.peerStore = app.MustComponent[peerstore.PeerStore](a)
	p.peersConnectionPool = app.MustComponent[pool.Service](a)
	localDiscoveryHook := app.MustComponent[LocalDiscoveryHook](a)
	sessionHookRunner := app.MustComponent[session.HookRunner](a)
	localDiscoveryHook.RegisterDiscoveryPossibilityHook(p.setNotPossibleStatus)
	sessionHookRunner.RegisterHook(p.sendStatusForNewSession)
	p.ctx, p.contextCancel = context.WithCancel(context.Background())

	// we need to update status for all spaces that were either added or removed to some local peer
	// because we start this observer on init we can be sure that the spaceIdsBefore is empty on the first run for peer
	//
	// The worker starts in Run. A start that fails or is cancelled in a
	// component before this one closes only the components before it, so a
	// worker started here would outlive every cancelled start, with the app
	// it refers to. Until Run nothing is refreshed: the registered spaces
	// are kept and get their first status when the worker starts.
	p.peerStore.AddObserver(p.onPeerUpdated)
	// own devices connected over iroh count too: a space is Connected with
	// one of them alone, also where LAN discovery is not possible
	if devices, ok := a.Component(accountp2p.CName).(deviceSource); ok {
		p.devices = devices
		p.peerStore.AddDeviceObserver(p.onPeerUpdated)
	}
	return nil
}

// onPeerUpdated refreshes the spaces a LAN peer or an own device joined or
// left.
func (p *p2pStatus) onPeerUpdated(_ string, spaceIdsBefore, spaceIdsAfter []string, _ bool) {
	removed, added := lo.Difference(spaceIdsBefore, spaceIdsAfter)
	err := p.refreshSpaces(lo.Union(removed, added))
	if errors.Is(err, ErrClosed) {
		return
	} else if err != nil {
		log.Errorf("refreshSpaces failed: %v", err)
	}
}

func (p *p2pStatus) sendStatusForNewSession(ctx session.Context) error {
	p.Lock()
	defer p.Unlock()
	for spaceId, space := range p.spaceIds {
		p.sendEvent(ctx.ID(), spaceId, space)
	}
	return nil
}

func (p *p2pStatus) Run(ctx context.Context) error {
	p.Lock()
	p.running = true
	p.Unlock()
	go p.worker()
	// the spaces registered before the worker existed
	go p.refreshAllSpaces()
	return nil
}

func (p *p2pStatus) Close(ctx context.Context) error {
	if p.contextCancel != nil {
		p.contextCancel()
	}
	p.Lock()
	running := p.running
	p.Unlock()
	if running {
		<-p.workerFinished
	}
	return nil
}

func (p *p2pStatus) isRunning() bool {
	p.Lock()
	defer p.Unlock()
	return p.running
}

func (p *p2pStatus) Name() (name string) {
	return CName
}

func (p *p2pStatus) setNotPossibleStatus(state localdiscovery.DiscoveryPossibility) {
	p.Lock()
	if p.p2pLastState == state {
		p.Unlock()
		return
	}
	p.p2pLastState = state
	p.Unlock()
	p.refreshAllSpaces()
}

// RegisterSpace registers spaceId to be monitored for p2p status changes
// must be called only when p2pStatus is Running
func (p *p2pStatus) RegisterSpace(spaceId string) {
	// Mark the space as registered before triggering a refresh. Only registered
	// spaces are tracked and broadcast; processSpaceStatusUpdate ignores everything
	// else. This is the single place where a monitored space is created.
	p.Lock()
	if _, ok := p.spaceIds[spaceId]; !ok {
		p.spaceIds[spaceId] = &spaceStatus{status: Unknown}
	}
	running := p.running
	p.Unlock()
	if !running {
		// Run refreshes it
		return
	}
	select {
	case <-p.ctx.Done():
		return
	case p.refreshSpaceId <- spaceId:
	}
}

// UnregisterSpace unregisters spaceId from monitoring
// must be called only when p2pStatus is Running
func (p *p2pStatus) UnregisterSpace(spaceId string) {
	p.Lock()
	defer p.Unlock()
	delete(p.spaceIds, spaceId)
}

func (p *p2pStatus) worker() {
	defer close(p.workerFinished)
	for {
		select {
		case <-p.ctx.Done():
			return
		case spaceId := <-p.refreshSpaceId:
			p.processSpaceStatusUpdate(spaceId)
		}
	}
}

func (p *p2pStatus) refreshAllSpaces() {
	p.Lock()
	var spaceIds = make([]string, 0, len(p.spaceIds))
	for spaceId := range p.spaceIds {
		spaceIds = append(spaceIds, spaceId)
	}
	p.Unlock()
	err := p.refreshSpaces(spaceIds)
	if errors.Is(err, ErrClosed) {
		return
	} else if err != nil {
		log.Errorf("refreshSpaces failed: %v", err)
	}
}

func (p *p2pStatus) refreshSpaces(spaceIds []string) error {
	if !p.isRunning() {
		// no worker yet: Run refreshes every registered space
		return nil
	}
	for _, spaceId := range spaceIds {
		select {
		case <-p.ctx.Done():
			return ErrClosed
		case p.refreshSpaceId <- spaceId:

		}
	}
	return nil
}

// processSpaceStatusUpdate updates status for specific spaceId and sends event if status changed.
// spaceIds that were never registered via RegisterSpace are ignored: peers discovered on the local
// network (e.g. via mDNS) advertise all of their own spaces, and those flow in through the peerStore
// observer. Broadcasting p2pStatusUpdate for them would leak status for spaces this account is not a
// member of, so we only ever refresh spaces this account explicitly registered.
func (p *p2pStatus) processSpaceStatusUpdate(spaceId string) {
	p.Lock()
	defer p.Unlock()
	currentStatus, ok := p.spaceIds[spaceId]
	if !ok {
		return
	}
	localPeerIds, irohPeerIds := p.spacePeers(spaceId)
	connectionCount := int64(len(localPeerIds) + len(irohPeerIds))
	newStatus := p.getResultStatus(p.p2pLastState, connectionCount)

	if currentStatus.status != newStatus || currentStatus.connectionsCount != connectionCount ||
		!slices.Equal(currentStatus.localPeerIds, localPeerIds) || !slices.Equal(currentStatus.irohPeerIds, irohPeerIds) {
		currentStatus.status = newStatus
		currentStatus.connectionsCount = connectionCount
		currentStatus.localPeerIds = localPeerIds
		currentStatus.irohPeerIds = irohPeerIds
		p.sendEvent("", spaceId, currentStatus)
	}
}

func (p *p2pStatus) getResultStatus(state localdiscovery.DiscoveryPossibility, connectionCount int64) Status {
	if connectionCount == 0 {
		if state == localdiscovery.DiscoveryNoInterfaces {
			return NotPossible
		}
		if state == localdiscovery.DiscoveryLocalNetworkRestricted {
			return Restricted
		}
		return NotConnected
	}

	return Connected
}

// spacePeers lists the peers of a space: the LAN peers, and the own devices
// with a live iroh connection. A device has one connection, so it is in one
// list only; the LAN one wins while both sources name it.
func (p *p2pStatus) spacePeers(spaceId string) (localPeerIds, irohPeerIds []string) {
	localPeerIds = p.peerStore.LocalPeerIds(spaceId)
	slices.Sort(localPeerIds)
	if len(localPeerIds) == 0 {
		localPeerIds = nil
	}
	if p.devices == nil {
		return localPeerIds, nil
	}
	for _, peerId := range p.peerStore.DevicePeerIds(spaceId) {
		if slices.Contains(localPeerIds, peerId) {
			continue
		}
		if _, ok := p.devices.ConnectedDevice(peerId); ok {
			irohPeerIds = append(irohPeerIds, peerId)
		}
	}
	return localPeerIds, irohPeerIds
}

// sendEvent sends event to session with sessionToken or broadcast to all sessions if sessionToken is empty
func (p *p2pStatus) sendEvent(sessionToken string, spaceId string, space *spaceStatus) {
	ev := event.NewEventSingleMessage("", &pb.EventMessageValueOfP2PStatusUpdate{
		P2PStatusUpdate: &pb.EventP2PStatusUpdate{
			SpaceId:               spaceId,
			Status:                space.status.ToPb(),
			DevicesCounter:        space.connectionsCount,
			LocalDiscoveryPeerIds: slices.Clone(space.localPeerIds),
			IrohPeerIds:           slices.Clone(space.irohPeerIds),
		},
	})
	if sessionToken != "" {
		p.eventSender.SendToSession(sessionToken, ev)
		return
	}
	p.eventSender.Broadcast(ev)
}
