package aclobjectmanager

/*
AI generated

Name: ACL State Processor
Scope: space

## Responsibility
- Processes ACL changes and updates participant objects accordingly
- Derives push notification keys from ACL metadata
- Updates space status (owner, participant status, account deletion)
- Triggers ACL notifications on permission changes

## Background Tasks
- process: waits for space load, subscribes to ACL updates via SetAclUpdater

## Documentation
On space load, processes initial ACL state. Then subscribes as AclUpdater to receive
ongoing ACL changes. Each ACL change triggers: participant object updates, status updates,
notification delivery, and push key derivation.
*/

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/debugstat"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/samber/lo"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/internal/components/aclnotifications"
	"github.com/anyproto/anytype-heart/space/internal/components/participantwatcher"
	"github.com/anyproto/anytype-heart/space/internal/components/spaceloader"
	"github.com/anyproto/anytype-heart/space/internal/components/spacestatus"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

const CName = "common.components.aclobjectmanager"

var log = logger.NewNamed(CName)

type AclObjectManager interface {
	app.ComponentRunnable
}

func New(ownerMetadata []byte, guestKey crypto.PrivKey) AclObjectManager {
	return &aclObjectManager{
		ownerMetadata: ownerMetadata,
		guestKey:      guestKey,
	}
}

type aclObjectManager struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	wait                chan struct{}
	waitLoad            chan struct{}
	sp                  clientspace.Space
	loadErr             error
	spaceLoader         spaceloader.SpaceLoader
	status              spacestatus.SpaceStatus
	statService         debugstat.StatService
	started             bool
	notificationService aclnotifications.AclNotification
	spaceLoaderListener SpaceLoaderListener
	participantWatcher  participantwatcher.ParticipantWatcher
	accountService      accountservice.Service
	// aclProcessed is told when the ACL was processed; nil when the app has no listener
	aclProcessed AclProcessedListener

	ownerMetadata []byte
	lastIndexed   string
	guestKey      crypto.PrivKey
	mx            sync.Mutex
}

type SpaceLoaderListener interface {
	OnSpaceLoad(spaceId string)
	OnSpaceUnload(spaceId string)
}

// AclProcessedListener is told every time the ACL of a loaded space was processed, also
// when the processing failed. It is called under the lock of the ACL and must not wait:
// it is given what it needs of the ACL, read under that lock, and reads nothing itself.
// lockableRole says that the account is a member who may write and does not own the
// space, in a space that is no one-to-one space (clientspace.GrantLockableRole). The space
// service listens, for its writer of the grant flags (space.Service.OnAclProcessed).
type AclProcessedListener interface {
	OnAclProcessed(spaceId string, lockableRole bool)
}

func (a *aclObjectManager) ProvideStat() any {
	select {
	case <-a.waitLoad:
		if a.loadErr != nil {
			return parseAcl(nil, a.status.SpaceId())
		}
		return parseAcl(a.sp.CommonSpace().Acl(), a.status.SpaceId())
	default:
		return parseAcl(nil, a.status.SpaceId())
	}
}

func (a *aclObjectManager) StatId() string {
	return a.status.SpaceId()
}

func (a *aclObjectManager) StatType() string {
	return CName
}

func (a *aclObjectManager) UpdateAcl(aclList list.AclList) {
	// drop the cached CanManageSpace verdict: a permission change here is exactly what the object
	// restrictions have to start reflecting
	a.sp.OnAclUpdated()
	err := a.processAcl()
	if err != nil {
		log.Error("UpdateAcl: error processing acl", zap.Error(err))
	}
}

func (a *aclObjectManager) Init(ap *app.App) (err error) {
	a.spaceLoader = app.MustComponent[spaceloader.SpaceLoader](ap)
	a.status = app.MustComponent[spacestatus.SpaceStatus](ap)
	a.accountService = app.MustComponent[accountservice.Service](ap)
	a.participantWatcher = app.MustComponent[participantwatcher.ParticipantWatcher](ap)
	a.notificationService = app.MustComponent[aclnotifications.AclNotification](ap)
	a.spaceLoaderListener = app.MustComponent[SpaceLoaderListener](ap)
	if listener, lerr := app.GetComponent[AclProcessedListener](ap); lerr == nil && a.aclProcessed == nil {
		a.aclProcessed = listener
	}
	a.statService, _ = ap.Component(debugstat.CName).(debugstat.StatService)
	if a.statService == nil {
		a.statService = debugstat.NewNoOp()
	}
	a.statService.AddProvider(a)
	a.waitLoad = make(chan struct{})
	a.wait = make(chan struct{})
	return nil
}

func (a *aclObjectManager) Name() (name string) {
	return CName
}

func (a *aclObjectManager) Run(ctx context.Context) (err error) {
	a.started = true
	a.ctx, a.cancel = context.WithCancel(context.Background())
	go a.process()
	return
}

func (a *aclObjectManager) Close(ctx context.Context) (err error) {
	if a.sp != nil {
		a.spaceLoaderListener.OnSpaceUnload(a.sp.Id())
	}
	if !a.started {
		return
	}
	a.cancel()
	<-a.wait
	if a.sp != nil {
		a.sp.CommonSpace().Acl().SetAclUpdater(nil)
	}
	a.statService.RemoveProvider(a)
	return
}

func (a *aclObjectManager) process() {
	defer close(a.wait)
	a.sp, a.loadErr = a.spaceLoader.WaitLoad(a.ctx)
	if a.loadErr != nil {
		log.Error("load space", zap.Error(a.loadErr))
		return
	}
	a.spaceLoaderListener.OnSpaceLoad(a.sp.Id())

	common := a.sp.CommonSpace()
	acl := common.Acl()
	acl.SetAclUpdater(a)
	acl.RLock()
	defer acl.RUnlock()
	err := a.processAcl()
	if err != nil {
		log.Error("process(): error processing acl", zap.Error(err))
		return
	}
}

func (a *aclObjectManager) processAcl() (err error) {
	var (
		common   = a.sp.CommonSpace()
		acl      = common.Acl()
		aclState = acl.AclState()
		upToDate bool
	)
	if a.aclProcessed != nil {
		// whatever this did, the role of the account may have changed
		defer func() {
			a.aclProcessed.OnAclProcessed(common.Id(), clientspace.GrantLockableRole(acl.AclState(), a.sp.GetAclIdentity()))
		}()
	}
	firstRec, err := acl.GetIndex(0)
	if err != nil {
		return
	}
	createdDate := firstRec.Timestamp
	defer func() {
		if err == nil {
			permissions := aclState.Permissions(aclState.AccountKey().GetPublic())
			accountStatus := getAccountStatus(aclState, upToDate)
			a.notificationService.AddRecords(acl, permissions, common.Id(), accountStatus, a.status.GetLocalStatus())
		}
	}()
	a.mx.Lock()
	lastIndexed := a.lastIndexed
	if lastIndexed == acl.Head().Id {
		a.mx.Unlock()
		return
	}
	a.mx.Unlock()

	// participants are store-only records: when the ACL head matches the persisted
	// marker, the records are already up to date and per-member processing can be
	// skipped; only identity tracking has to be re-registered from the store
	if lastIndexed == "" && a.participantWatcher.GetProcessedAclHeadId(a.ctx, a.sp) == acl.Head().Id {
		upToDate = a.isUpToDate(acl)
		werr := a.participantWatcher.WatchPersistedParticipants(a.ctx, a.sp)
		if werr == nil {
			// the rest of the persisted ACL info is trusted here, but a failed space view write in a
			// previous session would leave isAclShared stale for good, and checking it is cheap
			if serr := a.status.SetAclShared(!aclState.IsEmpty()); serr != nil {
				log.Warn("set acl shared", zap.Error(serr))
			}
			a.mx.Lock()
			a.lastIndexed = acl.Head().Id
			a.mx.Unlock()
			return
		}
		log.Warn("watch persisted participants, falling back to full acl processing", zap.Error(werr))
	}

	states := aclState.CurrentAccounts()
	// for tests make sure that owner comes first
	sortStates(states)

	// for onetoone, we get RequestMetadata in participant watcher instead
	if !aclState.IsOneToOne() {
		decrypt := func(key crypto.PubKey) ([]byte, error) {
			if a.ownerMetadata != nil && a.guestKey == nil {
				return a.ownerMetadata, nil
			}
			return aclState.GetMetadata(key, true)
		}

		states, err = decryptAll(states, decrypt)
		if err != nil {
			// a member removed while offline cannot decrypt the metadata of anyone who asked to
			// join after the removal: it is keyed to a read key the removed member never got. Our
			// own removal must still be processed, or the space stays loaded and keeps syncing
			// changes we can no longer read
			upToDate = a.isUpToDate(acl)
			if removed, rerr := a.processOwnRemoval(aclState, upToDate); removed {
				return rerr
			}
			return
		}
	}

	for _, st := range states {
		if st.Permissions.IsOwner() {
			err = a.status.SetOwner(st.PubKey.Account(), createdDate)
			if err != nil {
				return
			}
		}
	}

	upToDate = a.isUpToDate(acl)
	if a.guestKey != nil {
		el, res := lo.Find(states, func(item list.AccountState) bool {
			return item.PubKey.Account() == a.guestKey.GetPublic().Account()
		})
		if !res {
			err = fmt.Errorf("guest key not found")
			return
		}
		states = append(states, list.AccountState{
			PubKey:          a.accountService.Account().SignKey.GetPublic(),
			Permissions:     el.Permissions,
			Status:          el.Status,
			RequestMetadata: a.ownerMetadata,
		})
		states = lo.Filter(states, func(item list.AccountState, index int) bool {
			return item.PubKey.Account() != a.guestKey.GetPublic().Account()
		})
	}

	err = a.processStates(states, upToDate, aclState.Identity(), aclState.IsOneToOne())

	if err != nil {
		return
	}

	var (
		isEmpty    = aclState.IsEmpty()
		pushKey    crypto.PrivKey
		pushEncKey crypto.SymKey
		dErr       error
	)
	if !isEmpty {
		firstMetadataKey, fkErr := aclState.FirstMetadataKey()
		if fkErr == nil {
			if pushKey, dErr = pushDeriveSpaceKey(firstMetadataKey); dErr != nil {
				log.Warn("failed to derive push key", zap.Error(fkErr))
			}
		} else {
			log.Warn("get firstMetadataKey", zap.Error(fkErr))
		}

		curReadKey, rErr := aclState.CurrentReadKey()
		if rErr == nil {
			if pushEncKey, dErr = pushDeriveSymmetricKey(curReadKey); dErr != nil {
				log.Warn("failed to derive push sum key", zap.Error(dErr))
			}
		} else {
			log.Warn("get currentReadKey", zap.Error(fkErr))
		}
	}

	joinedDate, err := a.findJoinedDate(acl)
	if err != nil {
		return
	}

	err = a.status.SetAclInfo(isEmpty, pushKey, pushEncKey, joinedDate)
	if err != nil {
		return
	}
	err = a.participantWatcher.SetProcessedAclHeadId(a.ctx, a.sp, acl.Head().Id)
	if err != nil {
		// not fatal: the next start falls back to full processing
		log.Warn("persist processed acl head id", zap.Error(err))
		err = nil
	}
	a.mx.Lock()
	defer a.mx.Unlock()
	a.lastIndexed = acl.Head().Id
	return nil
}

// isUpToDate reports whether the local ACL has caught up with the latest remotely
// known head stored on the space view
func (a *aclObjectManager) isUpToDate(acl syncacl.SyncAcl) bool {
	statusAclHeadId := a.status.GetLatestAclHeadId()
	return statusAclHeadId == "" || acl.HasHead(statusAclHeadId)
}

func (a *aclObjectManager) findJoinedDate(acl syncacl.SyncAcl) (int64, error) {
	currentIdentity := a.accountService.Account().SignKey.GetPublic()
	joinedAclRecordId := acl.Head().Id
	for _, accState := range acl.AclState().CurrentAccounts() {
		if !accState.PubKey.Equals(currentIdentity) {
			continue
		}
		// Find the first record in which the user has got permissions since the last join
		// Example:
		// We have acl: [ 1:noPermissions, 2:reader, 3:noPermission, 4:reader, 5:writer ]
		// Record with id=4 is one that we need
		for i := len(accState.PermissionChanges) - 1; i >= 0; i-- {
			permChange := accState.PermissionChanges[i]

			if permChange.Permission.NoPermissions() {
				break
			} else {
				joinedAclRecordId = permChange.RecordId
			}
		}
		break
	}
	joinedRecord, err := acl.Get(joinedAclRecordId)
	if err != nil {
		return 0, fmt.Errorf("get joined acl record: %w", err)
	}
	return joinedRecord.Timestamp, nil
}

// processStates is always reached from processAcl, which runs with this space's ACL lock held -
// the write lock when any-sync drives it through UpdateAcl, the read lock at startup - so
// isOneToOne comes from the state the caller already holds. Reading it back through the space
// would take the ACL read lock and deadlock the space either way (GO-7525).
func (a *aclObjectManager) processStates(states []list.AccountState, upToDate bool, myIdentity crypto.PubKey, isOneToOne bool) (err error) {
	for _, state := range states {
		if isOneToOne && state.Permissions.IsOwner() {
			// we don't wont derived owner to be in participants
			continue
		}

		if state.PubKey.Equals(myIdentity) {
			err = a.status.SetMyParticipantStatus(domain.ConvertAclStatus(state.Status))
			if err != nil {
				log.Warn("failed to set my participant status", zap.Error(err))
			}
			if state.Permissions.NoPermissions() && upToDate {
				return a.status.SetPersistentStatus(spaceinfo.AccountStatusDeleted)
			}
		}
		err = a.participantWatcher.UpdateParticipantFromAclState(a.ctx, a.sp, state)
		if err != nil {
			return err
		}
		err = a.participantWatcher.WatchParticipant(a.ctx, a.sp, state, isOneToOne)
		if err != nil {
			return err
		}
	}
	return nil
}

// processOwnRemoval does for our own account what processStates does when we were removed from the
// space, for when the other members' metadata cannot be decrypted. It reports whether we were removed;
// a guest is never marked removed here, as processStates never finds a guest's own account either.
// Only a removal counts: an account that asked to join again (joining, then declined or canceled) has
// no permissions either, but its space view status belongs to the join flow, and it syncs to the
// account's other devices
func (a *aclObjectManager) processOwnRemoval(aclState *list.AclState, upToDate bool) (removed bool, err error) {
	if a.guestKey != nil || !upToDate {
		return false, nil
	}
	myIdentity := aclState.Identity()
	for _, state := range aclState.CurrentAccounts() {
		if !state.PubKey.Equals(myIdentity) {
			continue
		}
		if state.Status != list.StatusRemoved || !state.Permissions.NoPermissions() {
			return false, nil
		}
		if err = a.status.SetMyParticipantStatus(domain.ConvertAclStatus(state.Status)); err != nil {
			log.Warn("failed to set my participant status", zap.Error(err))
		}
		if err = a.status.SetPersistentStatus(spaceinfo.AccountStatusDeleted); err != nil {
			return true, fmt.Errorf("mark space of removed account deleted: %w", err)
		}
		return true, nil
	}
	return false, nil
}

func decryptAll(states []list.AccountState, decrypt func(key crypto.PubKey) ([]byte, error)) (decrypted []list.AccountState, err error) {
	for _, state := range states {
		res, err := decrypt(state.PubKey)
		if err != nil {
			return nil, err
		}
		state.RequestMetadata = res
		decrypted = append(decrypted, state)
	}
	return
}

func sortStates(states []list.AccountState) {
	slices.SortFunc(states, func(a, b list.AccountState) int {
		if a.Permissions.IsOwner() && b.Permissions.IsOwner() || (!a.Permissions.IsOwner() && !b.Permissions.IsOwner()) {
			return 0
		} else if a.Permissions.IsOwner() {
			return -1
		} else {
			return 1
		}
	})
}

func getAccountStatus(aclState *list.AclState, upToDate bool) spaceinfo.AccountStatus {
	if aclState.Permissions(aclState.Identity()).NoPermissions() && upToDate {
		return spaceinfo.AccountStatusDeleted
	}
	return spaceinfo.AccountStatusActive
}
