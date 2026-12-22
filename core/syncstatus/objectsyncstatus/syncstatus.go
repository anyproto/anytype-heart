package objectsyncstatus

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/spacestate"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/syncstatus"

	"github.com/anyproto/any-sync/nodeconf"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/util/slice"
)

type SyncStatus int

const (
	StatusUnknown SyncStatus = iota
	StatusSynced
	StatusNotSynced
)

type treeHeadsEntry struct {
	heads      []string
	syncStatus SyncStatus
}

type StatusUpdater interface {
	HeadsChange(treeId string, heads []string)
	HeadsReceive(senderId, treeId string, heads []string)
	HeadsApply(senderId, treeId string, heads []string, allAdded bool)
	ObjectReceive(senderId, treeId string, heads []string)
	RemoveAllExcept(senderId string, differentRemoteIds []string)
}

type StatusService interface {
	app.ComponentRunnable
	StatusUpdater
}

type treeStatus struct {
	treeId string
	status SyncStatus
}

type Updater interface {
	app.Component
	UpdateDetails(objectId string, status domain.ObjectSyncStatus, spaceId string)
	// ReceivedFromNode tells that a node has delivered the tree of the object
	ReceivedFromNode(objectId, spaceId string)
	// ChangedByPeer tells that a peer which is no node has brought a change of the
	// object while the space is refused
	ChangedByPeer(objectId, spaceId string)
	// SweepSpace asks for the sweep of a refused space, and hands over the objects to
	// which a change arrived from a peer that is no node
	SweepSpace(spaceId string, arrived []string)
	// SpaceStarted tells that the sync of the space has started
	SpaceStarted(spaceId string)
	// SpaceStopped tells that the space is closed
	SpaceStopped(spaceId string)
}

// LocalChangeObserver hears of every change this device makes to a tree. It
// is optional and resolved like the tree syncer's observers. TreeChanged runs
// on the path of every local change, with the tree's lock held: it must only
// touch memory.
type LocalChangeObserver interface {
	TreeChanged(spaceId, treeId string)
}

type syncStatusService struct {
	sync.Mutex

	spaceId         string
	spaceSettingsId string
	tempSynced      map[string]struct{}
	treeHeads       map[string]treeHeadsEntry
	// headsWritten holds the trees whose heads the head storage has written and no
	// callback has taken yet: a callback that finds its tree here reports a change, one
	// that does not is an echo
	headsWritten map[string]struct{}
	// arrived holds the objects to which a change came from a peer that is no node, until
	// a round of a writable space finds them equal to the node's. A refusal hands them
	// over, and they stay: a mark that a grant overtook is made again at the next refusal.
	arrived map[string]struct{}
	// started tells that the sync of the space has started
	started bool

	updateIntervalSecs int
	updateTimeout      time.Duration

	syncDetailsUpdater Updater
	config             *config.Config
	nodeConfService    nodeconf.Service
	localChanges       LocalChangeObserver
	grants             syncgrants.Service
	cancelGrants       func()
}

func NewSyncStatusService() StatusService {
	return &syncStatusService{
		tempSynced:   map[string]struct{}{},
		treeHeads:    map[string]treeHeadsEntry{},
		headsWritten: map[string]struct{}{},
		arrived:      map[string]struct{}{},
		grants:       syncgrants.Nop{},
	}
}

func (s *syncStatusService) Init(a *app.App) (err error) {
	sharedState := app.MustComponent[*spacestate.SpaceState](a)
	spaceStorage := app.MustComponent[spacestorage.SpaceStorage](a)
	s.spaceId = sharedState.SpaceId
	s.spaceSettingsId = spaceStorage.StateStorage().SettingsId()
	s.syncDetailsUpdater = app.MustComponent[Updater](a)
	s.config = app.MustComponent[*config.Config](a)
	s.nodeConfService = app.MustComponent[nodeconf.Service](a)
	// optional: the device list tracks which own devices lack a local change
	if observer, err := app.GetComponent[LocalChangeObserver](a); err == nil {
		s.localChanges = observer
	}
	s.grants = syncgrants.FromApp(a)
	// tells a peer's change from an echo: the write of the heads comes before the callback
	spaceStorage.HeadStorage().AddObserver(s)
	// the flip to refused: what arrived and what is still syncing gets its status
	s.cancelGrants = s.grants.Subscribe(syncgrants.StageStatus, func(syncgrants.Change) { s.sweepIfRefused(false) })
	return
}

func (s *syncStatusService) Name() (name string) {
	return syncstatus.CName
}

func (s *syncStatusService) Run(ctx context.Context) error {
	return nil
}

// OnUpdate is called inside every write of the head storage, before the callback that
// reports the write. A deleted entry is no change of a tree.
func (s *syncStatusService) OnUpdate(entry headstorage.HeadsEntry) {
	if entry.DeletedStatus != headstorage.DeletedStatusNotDeleted {
		return
	}
	s.Lock()
	s.headsWritten[entry.Id] = struct{}{}
	s.Unlock()
}

// takeHeadsWritten reports whether the heads of the tree were written since the last
// callback on it, and forgets the write. The lock is held.
func (s *syncStatusService) takeHeadsWritten(treeId string) bool {
	_, written := s.headsWritten[treeId]
	delete(s.headsWritten, treeId)
	return written
}

// refused reports whether the nodes refuse the sync writes of the account to the space.
func (s *syncStatusService) refused() bool {
	return !s.grants.CanWrite(authproto.Permission_SyncWrite, s.spaceId)
}

// SyncStarted is called by the tree syncer when the sync of the space starts.
func (s *syncStatusService) SyncStarted() {
	s.syncDetailsUpdater.SpaceStarted(s.spaceId)
	s.sweepIfRefused(true)
}

// sweepIfRefused asks for the sweep of the space and hands over the arrived objects, if
// the space is refused and its sync has started; start says that it starts now. The
// arrived objects are kept: only a round with the node takes one out.
func (s *syncStatusService) sweepIfRefused(start bool) {
	s.Lock()
	if start {
		s.started = true
	}
	if !s.started || !s.refused() {
		s.Unlock()
		return
	}
	arrived := make([]string, 0, len(s.arrived))
	for treeId := range s.arrived {
		arrived = append(arrived, treeId)
	}
	s.Unlock()
	slices.Sort(arrived)
	s.syncDetailsUpdater.SweepSpace(s.spaceId, arrived)
}

// changedByPeer takes a change that a peer which is no node of the space has brought:
// the node lacks it until this device pushes it and a round confirms that. While the
// space is refused the object is marked now; it is kept for the next refusal in every
// case. The lock is held.
func (s *syncStatusService) changedByPeer(treeId string) {
	if treeId == s.spaceSettingsId {
		return
	}
	s.arrived[treeId] = struct{}{}
	if s.started && s.refused() {
		s.syncDetailsUpdater.ChangedByPeer(treeId, s.spaceId)
	}
}

func (s *syncStatusService) HeadsChange(treeId string, heads []string) {
	s.Lock()
	s.addTreeHead(treeId, heads, StatusNotSynced)
	s.takeHeadsWritten(treeId)
	s.Unlock()

	if s.localChanges != nil {
		s.localChanges.TreeChanged(s.spaceId, treeId)
	}

	s.updateDetails(treeId, domain.ObjectSyncStatusSyncing)
}

func (s *syncStatusService) ObjectReceive(senderId, treeId string, heads []string) {
	s.Lock()
	defer s.Unlock()
	changed := s.takeHeadsWritten(treeId)
	fromNode := s.isSenderResponsible(senderId)
	if changed && !fromNode {
		s.changedByPeer(treeId)
	}
	if len(heads) == 0 || !fromNode {
		s.tempSynced[treeId] = struct{}{}
		return
	}
	// the node has the tree it delivered. In a refused space this is the only Synced
	// that is written, and only for an object without a status.
	if treeId != s.spaceSettingsId {
		s.syncDetailsUpdater.ReceivedFromNode(treeId, s.spaceId)
	}
}

func (s *syncStatusService) HeadsApply(senderId, treeId string, heads []string, allAdded bool) {
	s.Lock()
	defer s.Unlock()
	changed := s.takeHeadsWritten(treeId)
	fromNode := s.isSenderResponsible(senderId)
	if changed && !fromNode {
		s.changedByPeer(treeId)
	}
	if len(heads) == 0 || !fromNode {
		if allAdded {
			s.tempSynced[treeId] = struct{}{}
		}
		return
	}
	if s.refused() {
		// a node that refuses writes confirms nothing: its Synced would replace the
		// queued status of a change it lacks, and then be dropped
		return
	}
	if !allAdded {
		return
	}
	s.updateDetails(treeId, domain.ObjectSyncStatusSynced)

	if curTreeHeads, ok := s.treeHeads[treeId]; ok {
		// checking if we received the head that we are interested in
		for _, head := range heads {
			if idx, found := slices.BinarySearch(curTreeHeads.heads, head); found {
				curTreeHeads.heads = slice.RemoveIndex(curTreeHeads.heads, idx)
			}
		}
		if len(curTreeHeads.heads) == 0 {
			curTreeHeads.syncStatus = StatusSynced
		}
		s.treeHeads[treeId] = curTreeHeads
	}
}

func (s *syncStatusService) HeadsReceive(senderId, treeId string, heads []string) {
}

func (s *syncStatusService) addTreeHead(treeId string, heads []string, status SyncStatus) {
	headsCopy := slice.Copy(heads)
	slices.Sort(headsCopy)
	s.treeHeads[treeId] = treeHeadsEntry{
		heads:      headsCopy,
		syncStatus: status,
	}
}

func (s *syncStatusService) RemoveAllExcept(senderId string, differentRemoteIds []string) {
	// if sender is not a responsible node, then this should have no effect
	if !s.isSenderResponsible(senderId) {
		return
	}

	s.Lock()
	defer s.Unlock()

	slices.Sort(differentRemoteIds)
	for treeId, entry := range s.treeHeads {
		if _, found := slices.BinarySearch(differentRemoteIds, treeId); !found {
			if entry.syncStatus != StatusSynced {
				entry.syncStatus = StatusSynced
				s.treeHeads[treeId] = entry
			}
		}
	}
	for treeId := range s.tempSynced {
		delete(s.tempSynced, treeId)
		if _, found := slices.BinarySearch(differentRemoteIds, treeId); !found {
			s.updateDetails(treeId, domain.ObjectSyncStatusSynced)
		}
	}
	// the node has what the round found equal: an arrival among it is no longer unconfirmed
	for treeId := range s.arrived {
		if _, found := slices.BinarySearch(differentRemoteIds, treeId); !found {
			delete(s.arrived, treeId)
		}
	}
}

func (s *syncStatusService) Close(ctx context.Context) error {
	if s.cancelGrants != nil {
		s.cancelGrants()
	}
	s.syncDetailsUpdater.SpaceStopped(s.spaceId)
	return nil
}

func (s *syncStatusService) isSenderResponsible(senderId string) bool {
	return slices.Contains(s.nodeConfService.NodeIds(s.spaceId), senderId)
}

func (s *syncStatusService) updateDetails(treeId string, status domain.ObjectSyncStatus) {
	if treeId != s.spaceSettingsId {
		s.syncDetailsUpdater.UpdateDetails(treeId, status, s.spaceId)
	}
}
