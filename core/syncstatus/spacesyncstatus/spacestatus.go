package spacesyncstatus

/*
AI generated

Name: Space Sync Status Event Broadcaster
Scope: global

## Responsibility
- Aggregates sync state from multiple sources (node status, storage usage, sync subscriptions)
- Computes overall space sync status and broadcasts EventSpaceSyncStatusUpdate to clients
- Deduplicates identical events before broadcasting
- Reports GrantRequired for a space while the nodes take no sync writes or no file uploads of
  the account to it (syncgrants.CanWrite), except in a space the account's role cannot write

## Background Tasks
- start goroutine (Run): after startDelay, broadcasts the status of every loaded space, then starts
  periodicCall; Close waits for it, as it reads the object store
- periodicCall: processes queued Refresh requests every 1s (update)
- no goroutine for the grants: their change is told on the goroutine of syncgrants, which only
  queues Refresh requests

## Documentation
Status computation priority (highest wins):
1. IncompatibleVersion - network protocol incompatible
2. NetworkNeedsUpdate - network needs update
3. ConnectionError -> Offline
4. GrantRequired (a write grant is required; the error stays Null)
5. StorageLimitExceed (< 10% storage left)
6. Syncing (objects pending sync)
7. Synced (default)

GrantRequired follows syncgrants.CanWrite, not the lock of a space: a space can show it
without being read-only on this device (a receipt that ended, the denial of a node, the
owner's own spaces). The role is asked without waiting for a load; while it cannot be
answered the last known answer is used, and with none the status is hidden.
*/

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/periodicsync"
	"github.com/samber/lo"

	"github.com/anyproto/anytype-heart/core/anytype/account"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/files/filespaceusage"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncstatus/nodestatus"
	"github.com/anyproto/anytype-heart/core/syncstatus/syncsubscriptions"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/util/slice"
)

const CName = "core.syncstatus.spacesyncstatus"

var log = logging.Logger(CName)

type Updater interface {
	app.ComponentRunnable
	Refresh(spaceId string)
	UpdateMissingIds(spaceId string, ids []string)
	// SpaceStatus computes the space's sync status now: the value the app is
	// sent for it, except the storage warning. That warning reads the
	// account's usage, which can wait on the backup node, and judges the
	// caller's own account whatever the space. The counts are read from the
	// store by the filters of the app's subscriptions, without creating any:
	// a read must not leave live subscriptions behind for every space it
	// touches. connectionChecked is false while no connection to the space's
	// node has been tried yet: the app then shows the connection as fine. It
	// broadcasts nothing.
	SpaceStatus(spaceId string) (status *pb.EventSpaceSyncStatusUpdate, connectionChecked bool, err error)
}

type NodeUsage interface {
	app.Component
	GetNodeUsage(ctx context.Context) (*filespaceusage.NodeUsageResponse, error)
}

type SpaceIdGetter interface {
	app.Component
	TechSpaceId() string
	AllLoadedSpaceIds() []string
	// IsSpaceReadOnly reports whether the account's role in the space cannot write. It
	// starts no space and waits for none: a space that is not loaded now answers with an
	// error, and removed tells that this device has no such space (any more).
	IsSpaceReadOnly(spaceId string) (readOnly, removed bool, err error)
}

type accountIdGetter interface {
	AccountID() string
}

type NetworkConfig interface {
	app.Component
	GetNetworkMode() pb.RpcAccountNetworkMode
}

type spaceSyncStatus struct {
	eventSender   event.Sender
	networkConfig NetworkConfig
	nodeStatus    nodestatus.NodeStatus
	nodeConf      nodeconf.Service
	nodeUsage     NodeUsage
	subs          syncsubscriptions.SyncSubscriptions
	// objectStore and accountService serve SpaceStatus, which counts from the
	// store instead of the subscriptions
	objectStore    objectstore.ObjectStore
	accountService accountIdGetter

	spaceIdGetter SpaceIdGetter
	grants        syncgrants.Service
	cancelGrants  func()
	// readOnly keeps the last answer about the account's role per space, for the time the
	// space cannot answer; under mx
	readOnly map[string]bool
	// grantsGeneration counts the passes of the grants; under mx
	grantsGeneration uint64
	// writable is what each space's writes were at the last pass of the grants; only that
	// pass uses it
	writable map[string]bool
	// sendMx is held across the dedup of a broadcast and its send, and across the last
	// check and the sends of the hook of a new session: a session never gets an older
	// status after a newer one. No status is computed under it. Taken before mx
	sendMx         sync.Mutex
	curStatuses    map[string]struct{}
	missingIds     map[string][]string
	lastSentEvents map[string]pb.EventSpaceSyncStatusUpdate
	mx             sync.Mutex
	periodicCall   periodicsync.PeriodicSync
	loopInterval   time.Duration
	startDelay     time.Duration // delay before starting sync, can be overridden in tests
	isLocal        bool
	closeCh        chan struct{}
	// ctx is canceled by Close: a node usage lookup, which may wait for the file node, does not hold
	// up the app's stop
	ctx       context.Context
	ctxCancel context.CancelFunc
	// startDone is made by Run and closed when its goroutine is over: it sent the start events and
	// ran periodicCall, or Close came first
	startDone chan struct{}
}

func NewSpaceSyncStatus() Updater {
	ctx, cancel := context.WithCancel(context.Background())
	return &spaceSyncStatus{
		loopInterval: time.Second * 1,
		startDelay:   time.Second * 3,
		closeCh:      make(chan struct{}),
		grants:       syncgrants.Nop{},
		readOnly:     make(map[string]bool),
		ctx:          ctx,
		ctxCancel:    cancel,
	}
}

func (s *spaceSyncStatus) Init(a *app.App) (err error) {
	s.eventSender = app.MustComponent[event.Sender](a)
	s.networkConfig = app.MustComponent[NetworkConfig](a)
	s.nodeStatus = app.MustComponent[nodestatus.NodeStatus](a)
	s.nodeConf = app.MustComponent[nodeconf.Service](a)
	s.nodeUsage = app.MustComponent[NodeUsage](a)
	s.curStatuses = make(map[string]struct{})
	s.subs = app.MustComponent[syncsubscriptions.SyncSubscriptions](a)
	s.objectStore = app.MustComponent[objectstore.ObjectStore](a)
	s.accountService = app.MustComponent[account.Service](a)
	s.missingIds = make(map[string][]string)
	s.lastSentEvents = make(map[string]pb.EventSpaceSyncStatusUpdate)
	s.spaceIdGetter = app.MustComponent[SpaceIdGetter](a)
	s.isLocal = s.networkConfig.GetNetworkMode() == pb.RpcAccount_LocalOnly
	sessionHookRunner := app.MustComponent[session.HookRunner](a)
	sessionHookRunner.RegisterHook(s.sendSyncEventForNewSession)
	s.grants = syncgrants.FromApp(a)
	s.cancelGrants = s.grants.Subscribe(syncgrants.StageStatus, s.onGrantsChange)
	s.periodicCall = periodicsync.NewPeriodicSyncDuration(s.loopInterval, time.Second*5, s.update, logger.CtxLogger{Logger: log.Desugar()})
	return
}

func (s *spaceSyncStatus) Name() (name string) {
	return CName
}

func (s *spaceSyncStatus) sendSyncEventForNewSession(ctx session.Context) error {
	ids := s.spaceIdGetter.AllLoadedSpaceIds()
	for _, id := range ids {
		s.sendEventToSession(id, ctx.ID())
	}
	return nil
}

func (s *spaceSyncStatus) UpdateMissingIds(spaceId string, ids []string) {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.missingIds[spaceId] = ids
}

func (s *spaceSyncStatus) Run(ctx context.Context) (err error) {
	s.startDone = make(chan struct{})
	go func() {
		defer close(s.startDone)
		select {
		case <-time.After(s.startDelay):
		case <-s.closeCh:
			return
		}
		s.sendStartEvent(s.spaceIdGetter.AllLoadedSpaceIds())
		if s.isClosing() {
			return
		}
		s.periodicCall.Run()
	}()
	return
}

func (s *spaceSyncStatus) isClosing() bool {
	select {
	case <-s.closeCh:
		return true
	default:
		return false
	}
}

func (s *spaceSyncStatus) getMissingIds(spaceId string) []string {
	s.mx.Lock()
	defer s.mx.Unlock()
	return slice.Copy(s.missingIds[spaceId])
}

func (s *spaceSyncStatus) update(ctx context.Context) error {
	s.mx.Lock()
	statuses := lo.MapToSlice(s.curStatuses, func(key string, value struct{}) string {
		delete(s.curStatuses, key)
		return key
	})
	s.mx.Unlock()
	for _, spaceId := range statuses {
		// if the there are too many updates and this hurts performance,
		// we may skip some iterations and not do the updates for example
		s.updateSpaceSyncStatus(spaceId)
	}
	return nil
}

// sendEventToSession sends a new session the status of the space as it is now, outside the
// dedup of the broadcasts: a join causes no broadcast to the other sessions.
func (s *spaceSyncStatus) sendEventToSession(spaceId, token string) {
	send := func(status *pb.EventSpaceSyncStatusUpdate) {
		s.eventSender.SendToSession(token, event.NewEventSingleMessage(spaceId, &pb.EventMessageValueOfSpaceSyncStatusUpdate{
			SpaceSyncStatusUpdate: status,
		}))
	}
	before, hadBefore := s.lastSent(spaceId)
	status := s.appStatus(spaceId)

	// from here to the last send no broadcast goes out: one that came in between would
	// reach the session before the older value this hook is about to send it
	s.sendMx.Lock()
	defer s.sendMx.Unlock()
	send(status)
	s.mx.Lock()
	current, hasCurrent := s.lastSentEvents[spaceId]
	// a broadcast went out while this status was computed: it may be the newer one
	overtaken := hasCurrent && (!hadBefore || !eventsEqual(before, current)) && !eventsEqual(current, *status)
	// the session was told of a grant state the others were not: the receipt ended and no
	// pass of the grants has run (the client fetches before it notifies). The next
	// broadcast must not be taken for a repeat of the one everybody has
	apart := hasCurrent && !overtaken && !eventsEqual(current, *status) &&
		(current.Status == pb.EventSpace_GrantRequired || status.Status == pb.EventSpace_GrantRequired)
	if apart {
		delete(s.lastSentEvents, spaceId)
		s.curStatuses[spaceId] = struct{}{}
	}
	s.mx.Unlock()
	if overtaken {
		send(&current)
	}
}

func (s *spaceSyncStatus) lastSent(spaceId string) (pb.EventSpaceSyncStatusUpdate, bool) {
	s.mx.Lock()
	defer s.mx.Unlock()
	last, ok := s.lastSentEvents[spaceId]
	return last, ok
}

// onGrantsChange queues a refresh of every space whose status the grants may have changed:
// one that is refused now, one that everybody was told is, and one whose writes changed
// since the last pass, which changes its count also where another status hides the
// refusal. It runs on the goroutine of the grants and does not compute a status. While
// nothing is refused it queues nothing. A status that is being computed now may have read
// the grants before the change: the new generation makes its broadcast queue the space
// again instead (broadcast).
func (s *spaceSyncStatus) onGrantsChange(syncgrants.Change) {
	if s.isLocal {
		return
	}
	s.mx.Lock()
	s.grantsGeneration++
	s.mx.Unlock()
	spaceIds := append(s.spaceIdGetter.AllLoadedSpaceIds(), s.spaceIdGetter.TechSpaceId())
	writable := make(map[string]bool, len(spaceIds))
	for _, spaceId := range spaceIds {
		last, _ := s.lastSent(spaceId)
		writable[spaceId] = s.canWrite(spaceId)
		was, known := s.writable[spaceId]
		if last.Status == pb.EventSpace_GrantRequired || !writable[spaceId] || (known && was != writable[spaceId]) {
			s.Refresh(spaceId)
		}
	}
	s.writable = writable
}

func (s *spaceSyncStatus) canWrite(spaceId string) bool {
	return s.grants.CanWrite(authproto.Permission_SyncWrite, spaceId) &&
		s.grants.CanWrite(authproto.Permission_FileWrite, spaceId)
}

// grantRequired reports whether the status of the space is GrantRequired: the nodes take
// no sync writes or no uploads of the account to it (writable is false), and the
// account's role could write. The role lookup runs with no lock held.
func (s *spaceSyncStatus) grantRequired(spaceId string, writable bool) bool {
	if writable {
		return false
	}
	readOnly, removed, err := s.spaceIdGetter.IsSpaceReadOnly(spaceId)
	s.mx.Lock()
	defer s.mx.Unlock()
	switch {
	case removed:
		delete(s.readOnly, spaceId)
		return false
	case err != nil:
		// the space is not loaded now: the last known answer, hidden when there is none.
		// The space is not put back for a refresh; its next node round asks again
		known, ok := s.readOnly[spaceId]
		return ok && !known
	}
	s.readOnly[spaceId] = readOnly
	return !readOnly
}

func (s *spaceSyncStatus) SpaceStatus(spaceId string) (*pb.EventSpaceSyncStatusUpdate, bool, error) {
	if s.isLocal {
		return localOnlyEvent(spaceId), true, nil
	}
	_, checked := s.nodeStatus.TryGetNodeStatus(spaceId)
	params, err := s.storeParams(spaceId)
	if err != nil {
		return nil, false, fmt.Errorf("sync counts of space %s: %w", spaceId, err)
	}
	return s.makeSyncEvent(spaceId, params), checked, nil
}

// storeParams reads the inputs of the space's status with the counts taken
// from the store at one moment, and no storage warning: its input reads as
// all of the storage left.
func (s *spaceSyncStatus) storeParams(spaceId string) (syncParams, error) {
	// one look at the grants for the count and the status
	writable := s.canWrite(spaceId)
	pendingIds, err := s.storePendingIds(spaceId, writable)
	if err != nil {
		return syncParams{}, err
	}
	index := s.objectStore.SpaceIndex(spaceId)
	_, refused, err := index.QueryObjectIds(database.Query{Filters: syncsubscriptions.LimitedFilesFilters()})
	if err != nil {
		return syncParams{}, fmt.Errorf("query files refused for the limit: %w", err)
	}
	me := domain.NewParticipantId(spaceId, s.accountService.AccountID())
	_, uploading, err := index.QueryObjectIds(database.Query{Filters: syncsubscriptions.UploadingFilesFilters(me)})
	if err != nil {
		return syncParams{}, fmt.Errorf("query files uploading: %w", err)
	}
	return syncParams{
		bytesLeftPercentage: 1,
		connectionStatus:    s.nodeStatus.GetNodeStatus(spaceId),
		compatibility:       s.nodeConf.NetworkCompatibilityStatus(),
		grantRequired:       s.grantRequired(spaceId, writable),
		objectsSyncingCount: syncsubscriptions.SyncingObjectsCount(pendingIds, s.getMissingIds(spaceId)),
		notSyncedFilesCount: refused,
		uploadingFilesCount: uploading,
	}, nil
}

// appStatus computes the status the app is sent, from its subscriptions.
func (s *spaceSyncStatus) appStatus(spaceId string) *pb.EventSpaceSyncStatusUpdate {
	if s.isLocal {
		return localOnlyEvent(spaceId)
	}
	return s.makeSyncEvent(spaceId, s.currentParams(spaceId, s.getBytesLeftPercentage(spaceId)))
}

// currentParams reads the inputs of the space's status from their sources, but the
// storage left, which can wait for the file node and is read before.
func (s *spaceSyncStatus) currentParams(spaceId string, bytesLeftPercentage float64) syncParams {
	// one look at the grants for the count and the status
	writable := s.canWrite(spaceId)
	return syncParams{
		bytesLeftPercentage: bytesLeftPercentage,
		connectionStatus:    s.nodeStatus.GetNodeStatus(spaceId),
		compatibility:       s.nodeConf.NetworkCompatibilityStatus(),
		grantRequired:       s.grantRequired(spaceId, writable),
		objectsSyncingCount: s.getObjectSyncingObjectsCount(spaceId, s.getMissingIds(spaceId), writable),
		notSyncedFilesCount: s.getNotSyncedFilesCount(spaceId),
		uploadingFilesCount: s.getUploadingFilesCount(spaceId),
	}
}

func localOnlyEvent(spaceId string) *pb.EventSpaceSyncStatusUpdate {
	return &pb.EventSpaceSyncStatusUpdate{
		Id:      spaceId,
		Status:  pb.EventSpace_Offline,
		Network: pb.EventSpace_LocalOnly,
	}
}

func (s *spaceSyncStatus) sendStartEvent(spaceIds []string) {
	for _, id := range spaceIds {
		if s.isClosing() {
			return
		}
		s.updateSpaceSyncStatus(id)
	}
}

func eventsEqual(a, b pb.EventSpaceSyncStatusUpdate) bool {
	return a.Id == b.Id &&
		a.Status == b.Status &&
		a.Network == b.Network &&
		a.Error == b.Error &&
		a.SyncingObjectsCounter == b.SyncingObjectsCounter &&
		a.NotSyncedFilesCounter == b.NotSyncedFilesCounter &&
		a.UploadingFilesCounter == b.UploadingFilesCounter
}

// broadcast sends the status to everyone unless it repeats the last one. generation is the
// generation of the grants the status was computed in: when a pass of the grants came
// since, the status may be older than what that pass saw, and the space is queued again
// instead. The check and the dedup are one step under mx, so a pass either makes this
// broadcast queue the space, or sees what it has sent.
func (s *spaceSyncStatus) broadcast(event *pb.Event, generation uint64) {
	// the dedup and the send are one step for the hook of a new session
	s.sendMx.Lock()
	defer s.sendMx.Unlock()
	s.mx.Lock()
	val := *event.Messages[0].Value.(*pb.EventMessageValueOfSpaceSyncStatusUpdate).SpaceSyncStatusUpdate
	if s.grantsGeneration != generation {
		s.curStatuses[val.Id] = struct{}{}
		s.mx.Unlock()
		return
	}
	ev, ok := s.lastSentEvents[val.Id]
	s.lastSentEvents[val.Id] = val
	s.mx.Unlock()
	if ok && eventsEqual(ev, val) {
		return
	}
	s.eventSender.Broadcast(event)
}

func (s *spaceSyncStatus) Refresh(spaceId string) {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.curStatuses[spaceId] = struct{}{}
}

// getObjectSyncingObjectsCount counts the objects not in sync. Once the nodes take the
// account's writes (writable), a withheld object is one not pushed yet: it counts until
// the first round after the grant has turned it Syncing or confirmed it.
func (s *spaceSyncStatus) getObjectSyncingObjectsCount(spaceId string, missingObjects []string, writable bool) int {
	curSub, err := s.subs.GetSubscription(spaceId)
	if err != nil {
		log.Errorf("failed to get subscription: %v", err)
		return 0
	}
	if !writable {
		return curSub.SyncingObjectsCount(missingObjects)
	}
	if count, ok := curSub.PendingObjectsCount(missingObjects); ok {
		return count
	}
	// its subscription cannot start: the store is read, so that the withheld objects still count
	pendingIds, err := s.storePendingIds(spaceId, true)
	if err != nil {
		log.Errorf("count the objects not in sync: %v", err)
		return curSub.SyncingObjectsCount(missingObjects)
	}
	return syncsubscriptions.SyncingObjectsCount(pendingIds, missingObjects)
}

// storePendingIds reads the objects not in sync from the store, the withheld ones too
// when writable.
func (s *spaceSyncStatus) storePendingIds(spaceId string, writable bool) ([]string, error) {
	filters := syncsubscriptions.SyncingObjectsFilters()
	if writable {
		filters = syncsubscriptions.PendingObjectsFilters()
	}
	ids, _, err := s.objectStore.SpaceIndex(spaceId).QueryObjectIds(database.Query{Filters: filters})
	if err != nil {
		return nil, fmt.Errorf("query objects not in sync: %w", err)
	}
	return ids, nil
}

func (s *spaceSyncStatus) getNotSyncedFilesCount(spaceId string) int {
	curSub, err := s.subs.GetSubscription(spaceId)
	if err != nil {
		log.Errorf("get not synced files count: failed to get subscription: %v", err)
		return 0
	}
	return curSub.LimitedFilesCount()
}

func (s *spaceSyncStatus) getUploadingFilesCount(spaceId string) int {
	curSub, err := s.subs.GetSubscription(spaceId)
	if err != nil {
		log.Errorf("get uploading files count: failed to get subscription: %v", err)
		return 0
	}
	return curSub.UploadingFilesCount()
}

func (s *spaceSyncStatus) getBytesLeftPercentage(spaceId string) float64 {
	nodeUsage, err := s.nodeUsage.GetNodeUsage(s.ctx)
	if err != nil {
		if s.ctx.Err() == nil {
			log.Errorf("failed to get node usage: %s", err)
		}
		return 0
	}
	return float64(nodeUsage.Usage.BytesLeft) / float64(nodeUsage.Usage.AccountBytesLimit)
}

func (s *spaceSyncStatus) updateSpaceSyncStatus(spaceId string) {
	status, generation := s.statusForBroadcast(spaceId)
	// Close canceled the node usage lookup: the status may be wrong, and it is not needed any more
	if s.isClosing() {
		return
	}
	s.broadcast(event.NewEventSingleMessage(spaceId, &pb.EventMessageValueOfSpaceSyncStatusUpdate{
		SpaceSyncStatusUpdate: status,
	}), generation)
}

// statusForBroadcast computes the status the app is sent and tells in which generation of
// the grants it read them. The storage left is read first: its lookup can wait for the
// file node, and a status is discarded when a pass of the grants came between the
// generation and its broadcast. With the slow read before the generation, a pass during
// it discards nothing, so a pass at every answer of the coordinator cannot discard status
// after status. A status that is discarded is computed again as a whole, this lookup
// included.
func (s *spaceSyncStatus) statusForBroadcast(spaceId string) (status *pb.EventSpaceSyncStatusUpdate, generation uint64) {
	var bytesLeftPercentage float64
	if !s.isLocal {
		bytesLeftPercentage = s.getBytesLeftPercentage(spaceId)
	}
	s.mx.Lock()
	generation = s.grantsGeneration
	s.mx.Unlock()
	if s.isLocal {
		return localOnlyEvent(spaceId), generation
	}
	return s.makeSyncEvent(spaceId, s.currentParams(spaceId, bytesLeftPercentage)), generation
}

func (s *spaceSyncStatus) Close(ctx context.Context) (err error) {
	close(s.closeCh)
	s.ctxCancel()
	if s.cancelGrants != nil {
		s.cancelGrants()
	}
	// the start goroutine reads the object store, which closes after this component, and it runs
	// periodicCall, which must not start after the Close below; nil when Run did not run
	if s.startDone != nil {
		<-s.startDone
	}
	s.periodicCall.Close()
	return
}

type syncParams struct {
	bytesLeftPercentage float64
	connectionStatus    nodestatus.ConnectionStatus
	compatibility       nodeconf.NetworkCompatibilityStatus
	// grantRequired: a write grant is required for some writes of the account to the space
	grantRequired       bool
	objectsSyncingCount int
	notSyncedFilesCount int
	uploadingFilesCount int
}

func (s *spaceSyncStatus) makeSyncEvent(spaceId string, params syncParams) *pb.EventSpaceSyncStatusUpdate {
	status := pb.EventSpace_Synced
	err := pb.EventSpace_Null
	syncingObjectsCount := int64(params.objectsSyncingCount)
	if syncingObjectsCount > 0 {
		status = pb.EventSpace_Syncing
	}
	if params.bytesLeftPercentage < 0.1 {
		status = pb.EventSpace_Error
		err = pb.EventSpace_StorageLimitExceed
	}
	if params.grantRequired {
		// the error stays Null: Event.Space.SyncError has no value for it
		status = pb.EventSpace_GrantRequired
		err = pb.EventSpace_Null
	}
	if params.connectionStatus == nodestatus.ConnectionError {
		status = pb.EventSpace_Offline
		err = pb.EventSpace_NetworkError
	}
	if params.compatibility == nodeconf.NetworkCompatibilityStatusIncompatible {
		status = pb.EventSpace_Error
		err = pb.EventSpace_IncompatibleVersion
	}
	if params.compatibility == nodeconf.NetworkCompatibilityStatusNeedsUpdate {
		status = pb.EventSpace_NetworkNeedsUpdate
	}
	return &pb.EventSpaceSyncStatusUpdate{
		Id:                    spaceId,
		Status:                status,
		Network:               MapNetworkMode(s.networkConfig.GetNetworkMode()),
		Error:                 err,
		SyncingObjectsCounter: syncingObjectsCount,
		NotSyncedFilesCounter: int64(params.notSyncedFilesCount),
		UploadingFilesCounter: int64(params.uploadingFilesCount),
	}
}

// MapNetworkMode maps the account's network mode to the network a space
// syncs to, as the app is told.
func MapNetworkMode(mode pb.RpcAccountNetworkMode) pb.EventSpaceNetwork {
	switch mode {
	case pb.RpcAccount_LocalOnly:
		return pb.EventSpace_LocalOnly
	case pb.RpcAccount_CustomConfig:
		return pb.EventSpace_SelfHost
	default:
		return pb.EventSpace_Anytype
	}
}
