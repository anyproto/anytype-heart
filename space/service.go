package space

/*
AI generated

Name: Space Lifecycle Manager
Scope: global

## Responsibility
- Manages lifecycle of all space types (personal, shareable, streamable, one-to-one)
- Orchestrates space creation, loading, joining, and deletion
- Maintains registry of active space controllers
- Handles account initialization (new vs existing accounts, tech space creation)
- Triggers an on-demand head-sync round across all spaces (SyncAllSpaceHeads, used on app foreground)

## Background Tasks
- spaceWatcher: subscribes to space view changes in tech space, triggers controller updates (onSpaceStatusUpdated)
- tryToJoinSpaceStream: retries joining stream space with exponential backoff when autoJoinStreamSpace is configured
- SyncAllSpaceHeads: spawns a bounded-parallelism goroutine batch that runs a head-sync diff round for each actively loaded space

## Documentation
Space startup flow:
1. Init: derive personal/tech space IDs, setup watcher
2. Run: init marketplace space, then either createAccount (new) or initAccount (existing)
3. Tech space must be ready (channel closed) before regular spaces can be loaded
4. SpaceView changes in tech space trigger controller starts/updates via watcher subscription
*/

import (
	"context"
	"errors"
	"fmt"
	"io"
	gonet "net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	anynet "github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/hashicorp/yamux"
	"github.com/ipfs/go-cid"
	"github.com/quic-go/quic-go"
	"github.com/samber/lo"
	goiroh "github.com/tmc/go-iroh/iroh"
	"go.uber.org/zap"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/inbox/inboxservice"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/internal/components/aclobjectmanager"
	"github.com/anyproto/anytype-heart/space/internal/components/dependencies"
	"github.com/anyproto/anytype-heart/space/internal/personalspace"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/mode"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/peermanager"
	"github.com/anyproto/anytype-heart/space/spacedomain"
	"github.com/anyproto/anytype-heart/space/spacefactory"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
	"github.com/anyproto/anytype-heart/space/techspace"
	"github.com/anyproto/anytype-heart/util/encode"
	"github.com/anyproto/anytype-heart/util/uri"
)

const CName = "client.space"

var log = logger.NewNamed(CName)

var (
	waitSpaceDelay = 500 * time.Millisecond
	// Tunables for client-driven lazy multi-space loading. Vars (not consts) so
	// tests and benchmarks can override them.
	preloadRemainingSpacesTimeout = 10 * time.Second
	preloadConcurrency            = 2
)

var (
	ErrIncorrectSpaceID   = errors.New("incorrect space id")
	ErrSpaceNotExists     = errors.New("space not exists")
	ErrSpaceStorageMissig = errors.New("space storage missing")
	ErrSpaceDeleted       = errors.New("space is deleted")
	ErrSpaceIsClosing     = errors.New("space is closing")
	ErrFailedToLoad       = errors.New("failed to load space")
	// ErrSpaceOffloaded is what Get gets for a space whose local data is being removed, or is gone: it
	// was deleted, left, or the member was removed
	ErrSpaceOffloaded = errors.New("space is offloaded")
)

func New() Service {
	return &service{}
}

type Service interface {
	Create(ctx context.Context, description *spaceinfo.SpaceDescription) (space clientspace.Space, err error)
	CreateOneToOne(ctx context.Context, description *spaceinfo.SpaceDescription, bobProfile *model.IdentityProfileWithKey) (sp clientspace.Space, err error)
	Join(ctx context.Context, id, aclHeadId string) error
	InviteJoin(ctx context.Context, id, aclHeadId string) error
	CancelLeave(ctx context.Context, id string) (err error)
	Get(ctx context.Context, id string) (space clientspace.Space, err error)
	// GetLoaded returns the space if it is loaded now. It starts no space and waits for none.
	GetLoaded(id string) (space clientspace.Space, loaded bool)
	// WriteGrantRequired reports whether this device makes no changes in the space until the
	// account has a write grant. It starts no space, waits for none and opens no index: a
	// loaded space answers for itself, one that is not loaded is read-only when its last
	// load locked it (the mark of the flag writer has it). Always false while the
	// coordinator does not refuse the account's writes to the space, and for the tech and
	// the personal space.
	WriteGrantRequired(id string) bool
	Wait(ctx context.Context, spaceId string) (sp clientspace.Space, err error)
	AddStreamable(ctx context.Context, id string, guestKey crypto.PrivKey) (err error)
	Delete(ctx context.Context, id string) (err error)
	TechSpaceId() string
	PersonalSpaceId() string
	FirstCreatedSpaceId() string
	TechSpace() *clientspace.TechSpace
	GetPersonalSpace(ctx context.Context) (space clientspace.Space, err error)
	GetTechSpace(ctx context.Context) (space clientspace.Space, err error)
	SpaceViewId(spaceId string) (spaceViewId string, err error)
	AccountMetadataSymKey() crypto.SymKey
	AccountMetadataPayload() []byte
	PreloadRemainingSpaces(ctx context.Context) error
	app.ComponentRunnable
}

type coordinatorStatusUpdater interface {
	app.Component
	UpdateCoordinatorStatus()
}

type NotificationSender interface {
	app.Component
	CreateAndSend(notification *model.Notification) error
}

type AclJoiner interface {
	Join(ctx context.Context, spaceId, networkId string, inviteCid cid.Cid, inviteFileKey crypto.SymKey) error
}

type service struct {
	techSpace      *clientspace.TechSpace
	techSpaceReady chan struct{}
	// startingTechSpace is the Tech Space of a start that waits for its
	// account Object (StartingTechSpace)
	startingTechSpace   atomic.Pointer[clientspace.TechSpace]
	factory             spacefactory.SpaceFactory
	spaceCore           spacecore.SpaceCoreService
	aclJoiner           AclJoiner
	accountService      accountservice.Service
	inboxSender         inboxservice.Sender
	identityService     dependencies.IdentityService
	config              *config.Config
	notificationService NotificationSender
	updater             coordinatorStatusUpdater
	spaceNameGetter     objectstore.SpaceNameGetter
	// objectStore has the indexes of the spaces, where the record of the account's own
	// participant of a space carries the grant flag, and the mark of the flagged spaces
	objectStore objectstore.ObjectStore

	personalSpaceId     string
	techSpaceId         string
	newAccount          bool
	autoJoinStreamSpace string
	spaceControllers    map[string]spacecontroller.SpaceController
	waiting             map[string]controllerWaiter
	// Client-driven lazy multi-space loading (spec 2026-05-17). Latest
	// spaceViewStatus per space, cached while deferred so the backlog can be
	// drained later (RPC / timer / preferred-space failure).
	deferredStatuses map[string]spaceViewStatus
	preferredSpaceId string // from config; "" => eager (today's behavior)
	// lazyMode is set exactly once in initAccount before watcher.Run() and is
	// never mutated afterwards, so it is safe to read without s.mu (the
	// happens-before from watcher.Run() / goroutine spawn covers all readers).
	lazyMode               bool
	releasing              bool                                // guarded by s.mu; true once the backlog is being drained
	preloadOnce            sync.Once                           // single release trigger (RPC | timer | dynamic fallback)
	preloadCh              chan struct{}                       // closed by triggerRelease()
	applySpaceStatusHook   func(spaceViewStatus)               // test seam; nil in production
	startStatusHook        func(spaceinfo.SpacePersistentInfo) // test seam; nil in production
	waitHook               func(spaceId string)                // test seam: a caller is about to wait on a space someone else is starting; nil in production
	accountMetadataSymKey  crypto.SymKey
	accountMetadataPayload []byte
	repKey                 uint64
	spaceLoaderListener    aclobjectmanager.SpaceLoaderListener
	watcher                *spaceWatcher
	recovery               recoveryObserver     // optional; nil when the tracker is not registered
	devices                accountReadyObserver // optional; the own-device layer over iroh
	grants                 syncgrants.Service
	// grantFlags is the only writer of the flag on the account's own participant of a
	// space; cancelGrants ends the subscription that wakes it
	grantFlags   *grantFlags
	cancelGrants func()

	mu        sync.Mutex
	ctx       context.Context // use ctx for the long operations within the lifecycle of the service, excluding Run
	ctxCancel context.CancelFunc
	isClosing atomic.Bool
	// creating counts the creates in flight (beginCreate), so Close can wait
	// for them before it closes the tech space
	creating sync.WaitGroup
	// oneToOneCreates holds the one-to-one creates in flight by space id,
	// each closed when its attempt returns (guarded by mu)
	oneToOneCreates map[string]chan struct{}

	syncAllMu      sync.Mutex
	syncAllRunning bool
	syncAllPending bool
	openedObjects  openedObjectsProvider

	firstCreatedSpaceId string
}

// BlockServiceCName mirrors core/block.CName: the block service imports this
// package, so the sweep's opened-objects source is looked up by name via the
// minimal interface below. A drift test in core/block keeps them in sync.
const BlockServiceCName = "block-service"

// openedObjectsProvider is the part of the block service the head-sync sweep
// needs to know which spaces the user is currently looking at.
type openedObjectsProvider interface {
	GetOpenedObjects() []lo.Entry[string, string]
}

// recoveryCName mirrors core/recovery.CName: the account start-up status
// tracker lives above this package, so it is looked up by name. A drift test
// keeps the two equal.
const recoveryCName = "core.recovery"

// accountReadyObserver is the part of the own-device layer (net/accountp2p)
// this package needs: a device publishes itself to its siblings only once its
// account is ready.
type accountReadyObserver interface {
	AccountReady()
}

// deviceLayerCName mirrors accountp2p.CName.
const deviceLayerCName = "net.accountp2p"

// recoveryObserver is the part of the recovery status tracker this package
// feeds: which space is the account's (before the pull starts) and when the
// tech space is ready (the "UI may start" milestone).
type recoveryObserver interface {
	OnTechSpaceId(id string)
	OnAccountReady()
	// OnSpaceView is every SpaceView status the tech-space subscription
	// delivers; deleted covers accountStatus Deleted/Removing and remote
	// Deleted, computed here so the tracker needs no spaceinfo import
	OnSpaceView(spaceId, spaceViewId string, deleted bool)
	// OnSpaceViewInactive is a SpaceView whose space this service will never
	// run a spaceloader for, so no load result is ever coming for it
	OnSpaceViewInactive(spaceId, spaceViewId string)
	// OnSpaceViewsInitial is the watcher's first pass over the local
	// SpaceViews; the tracker's completeness gate cannot open before every
	// one of them has been delivered through OnSpaceView
	OnSpaceViewsInitial(spaceViewIds []string)
}

func (s *service) Delete(ctx context.Context, id string) (err error) {
	return s.TechSpace().DoSpaceView(ctx, id, func(spaceView techspace.SpaceView) error {
		info := spaceinfo.NewSpacePersistentInfo(id)
		info.SetAccountStatus(spaceinfo.AccountStatusDeleted)
		return spaceView.SetSpacePersistentInfo(info)
	})
}

func (s *service) TechSpace() *clientspace.TechSpace {
	return s.techSpace
}

func (s *service) Init(a *app.App) (err error) {
	s.factory = app.MustComponent[spacefactory.SpaceFactory](a)
	s.spaceCore = app.MustComponent[spacecore.SpaceCoreService](a)
	s.accountService = app.MustComponent[accountservice.Service](a)
	s.config = app.MustComponent[*config.Config](a)
	s.aclJoiner = app.MustComponent[AclJoiner](a)
	s.newAccount = s.config.IsNewAccount()
	s.autoJoinStreamSpace = s.config.AutoJoinStream
	s.spaceControllers = make(map[string]spacecontroller.SpaceController)
	s.updater = app.MustComponent[coordinatorStatusUpdater](a)
	subService := app.MustComponent[subscription.Service](a)
	s.notificationService = app.MustComponent[NotificationSender](a)
	s.spaceNameGetter = app.MustComponent[objectstore.SpaceNameGetter](a)
	s.objectStore = app.MustComponent[objectstore.ObjectStore](a)
	s.spaceLoaderListener = app.MustComponent[aclobjectmanager.SpaceLoaderListener](a)
	s.identityService = app.MustComponent[dependencies.IdentityService](a)
	s.inboxSender = app.MustComponent[inboxservice.Sender](a)
	// optional (absent in tests): sweep priority source
	if c := a.Component(BlockServiceCName); c != nil {
		s.openedObjects, _ = c.(openedObjectsProvider)
	}
	s.waiting = make(map[string]controllerWaiter)
	s.deferredStatuses = make(map[string]spaceViewStatus)
	s.preferredSpaceId = s.config.PreferredSpaceId
	s.preloadCh = make(chan struct{})
	s.techSpaceReady = make(chan struct{})
	s.personalSpaceId, err = s.spaceCore.DeriveID(context.Background(), spacedomain.SpaceTypeRegular)
	if err != nil {
		return
	}
	s.techSpaceId, err = s.spaceCore.DeriveID(context.Background(), spacedomain.SpaceTypeTech)
	if err != nil {
		return
	}
	// optional (absent in tests): the recovery status tracker must know the
	// tech space id before Run pulls it
	if c := a.Component(recoveryCName); c != nil {
		s.recovery, _ = c.(recoveryObserver)
	}
	s.devices, _ = a.Component(deviceLayerCName).(accountReadyObserver)
	if s.recovery != nil {
		s.recovery.OnTechSpaceId(s.techSpaceId)
	}
	accountMetadata, metadataSymKey, err := domain.DeriveAccountMetadata(s.accountService.Account().SignKey)
	if err != nil {
		return
	}
	s.accountMetadataSymKey = metadataSymKey
	s.accountMetadataPayload, err = accountMetadata.Marshal()
	if err != nil {
		return fmt.Errorf("marshal account metadata: %w", err)
	}

	s.repKey, err = getRepKey(s.personalSpaceId)
	s.ctx, s.ctxCancel = context.WithCancel(context.Background())
	s.grants = syncgrants.FromApp(a)
	s.grantFlags = newGrantFlags(grantFlagDeps{
		refusedAnywhere: func() bool { return s.syncWritesRefused("") },
		refused:         s.syncWritesRefused,
		open:            s.openOwnParticipantFlag,
		loadMark:        func() ([]string, error) { return s.objectStore.ParticipantGrantFlagSpaces() },
		saveMark:        func(spaceIds []string) error { return s.objectStore.SetParticipantGrantFlagSpaces(spaceIds) },
	})
	// a pass of the grants only signals: a slow write of a record holds no later stage
	s.cancelGrants = s.grants.Subscribe(syncgrants.StageStatus, func(syncgrants.Change) { s.grantFlags.notify() })
	s.watcher = newSpaceWatcher(s.techSpaceId, subService, s)

	return err
}

func (s *service) Name() (name string) {
	return CName
}

func (s *service) Run(ctx context.Context) (err error) {
	defer s.updater.UpdateCoordinatorStatus()
	if s.newAccount {
		return s.createAccount(ctx)
	} else {
		s.tryToJoinSpaceStream()
	}
	return s.initAccount(ctx)
}

// accountCreationReason says why a start asks to create the account Object.
type accountCreationReason int

const (
	// newAccountCreation: AccountCreate, or an AccountCreate this device did
	// not finish.
	newAccountCreation accountCreationReason = iota
	// legacyTechSpaceCreation: an account from before the Tech Space, whose
	// Tech Space this start is about to create.
	legacyTechSpaceCreation
)

// mayCreateAccountObject is the one place that decides whether a start may
// create the account Object or has to wait for the existing one.
//
// The account Object is never created for an account that exists. An empty
// derived root is harmless, but what is written on top of it is a parallel
// branch that can win over the real Object once the two meet. So an existing
// account waits for its Object, from a node, a LAN peer or an own device,
// for as long as it takes. No timeout, no answer of a device or a LAN peer
// and no unreachable node ever leads to a creation.
//
// It may be created:
//   - by AccountCreate;
//   - by the device whose AccountCreate was interrupted before the Object
//     existed: the marker in its repository says so, and no other device of
//     the account has that marker;
//   - with the Tech Space of an account from before the Tech Space, when a
//     node responsible for the Tech Space answered that it does not exist,
//     the personal space is on this device already, and this device has no
//     Tech Space. Such an account cannot start offline or while its nodes
//     are slow; that is the price of never guessing.
//
// An account that has a Tech Space and no account Object anywhere (last
// opened before the account Object existed, September 2024) is not created
// one: a node answers "the tree is missing" for a failed read of its storage
// too, so no answer says that the Object exists nowhere. Its start waits
// until it is cancelled.
func (s *service) mayCreateAccountObject(ctx context.Context, reason accountCreationReason) (bool, error) {
	if s.newAccount || s.config.AccountCreationInProgress(s.accountId()) {
		return true, nil
	}
	switch reason {
	case legacyTechSpaceCreation:
		if !s.spaceCore.NodeAnsweredSpaceMissing(s.techSpaceId) {
			return false, nil
		}
		techExists, err := s.spaceCore.StorageExistsLocally(ctx, s.techSpaceId)
		if err != nil {
			return false, fmt.Errorf("check tech space: %w", err)
		}
		if techExists {
			return false, nil
		}
		// on disk, not through a Get that would pull it from whoever has it
		personalExists, err := s.spaceCore.StorageExistsLocally(ctx, s.personalSpaceId)
		if err != nil {
			return false, fmt.Errorf("check personal space: %w", err)
		}
		return personalExists, nil
	}
	return false, nil
}

func (s *service) accountId() string {
	return s.accountService.Account().SignKey.GetPublic().Account()
}

// techSpaceRetryMin / techSpaceRetryMax bound the pause between loads of the
// Tech Space while only peers that are no nodes say they do not have it.
var (
	techSpaceRetryMin = 2 * time.Second
	techSpaceRetryMax = 30 * time.Second
)

// loadExistingTechSpace loads the Tech Space of an existing account, and
// waits for it for as long as it takes: until it is loaded or ctx is done.
//
//   - "The space is missing" ends the wait only when it leads to the legacy
//     creation, which needs a node's answer: a device or a LAN peer that
//     lacks the Tech Space says nothing about the account.
//   - A pull that broke off (a closed stream, a reset, a timeout, no
//     connection) is retried: the peer that dropped can be back a moment
//     later, and failing the start would also remove the repository of a
//     device that is being restored.
//
// Any other error fails the start.
func (s *service) loadExistingTechSpace(ctx context.Context) error {
	delay := techSpaceRetryMin
	for {
		err := s.loadTechSpace(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("wait for tech space: %w", errors.Join(context.Cause(ctx), err))
		}
		switch {
		case errors.Is(err, spacesyncproto.ErrSpaceMissing):
			create, decideErr := s.mayCreateAccountObject(ctx, legacyTechSpaceCreation)
			if decideErr != nil {
				return decideErr
			}
			if create {
				return s.createTechSpaceForOldAccounts(ctx)
			}
			log.Info("tech space not found on the peers asked, retrying", zap.Duration("in", delay))
		case isTransientPullError(err):
			log.Info("tech space pull broke off, retrying", zap.Duration("in", delay), zap.Error(err))
		default:
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("wait for tech space: %w", context.Cause(ctx))
		case <-timer.C:
		}
		delay = min(2*delay, techSpaceRetryMax)
	}
}

// isTransientPullError says whether a pull failed because the connection
// did, as opposed to an answer of the peer or a local failure.
func isTransientPullError(err error) bool {
	for _, transient := range []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		gonet.ErrClosed,
		context.DeadlineExceeded,
		anynet.ErrUnableToConnect,
		yamux.ErrConnectionReset,
		yamux.ErrStreamClosed,
		yamux.ErrSessionShutdown,
		yamux.ErrConnectionWriteTimeout,
		syscall.ECONNRESET,
		syscall.ECONNREFUSED,
		syscall.ECONNABORTED,
		syscall.EPIPE,
	} {
		if errors.Is(err, transient) {
			return true
		}
	}
	if drpc.ClosedError.Has(err) {
		return true
	}
	// a QUIC stream reset while the stream was set up, connection alive:
	// quic-go's on a node or LAN connection, go-iroh's own on a device's
	var quicReset *quic.StreamError
	if errors.As(err, &quicReset) {
		return true
	}
	if _, ok := goiroh.AsStreamError(err); ok {
		return true
	}
	var netErr gonet.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// createTechSpaceForOldAccounts creates the Tech Space of an account from
// before the Tech Space. The caller has asked mayCreateAccountObject.
func (s *service) createTechSpaceForOldAccounts(ctx context.Context) (err error) {
	// the personal space is on this device (mayCreateAccountObject): this
	// loads it, it pulls nothing
	_, err = s.spaceCore.Get(ctx, s.personalSpaceId)
	if err != nil {
		return fmt.Errorf("init tech space: %w", err)
	}
	// this is an old account
	err = s.createTechSpace(ctx)
	if err != nil {
		return fmt.Errorf("init tech space: %w", err)
	}
	// skipping check for space view because we don't have it
	ctx = context.WithValue(ctx, personalspace.SkipCheckSpaceViewKey, true)
	_, err = s.startStatus(ctx, spaceinfo.NewSpacePersistentInfo(s.personalSpaceId))
	if err != nil {
		return fmt.Errorf("start personal space: %w", err)
	}
	return nil
}

func (s *service) initAccount(ctx context.Context) (err error) {
	err = s.initMarketplaceSpace(ctx)
	if err != nil {
		return fmt.Errorf("init marketplace space: %w", err)
	}
	s.spaceLoaderListener.OnSpaceLoad(addr.AnytypeMarketplaceWorkspace)
	resume, err := s.mayCreateAccountObject(ctx, newAccountCreation)
	if err != nil {
		return fmt.Errorf("init tech space: %w", err)
	}
	if resume {
		// an AccountCreate on this device stopped before the account Object
		// existed: finish it here, where it began
		if err = s.createAccountTechSpace(ctx); err != nil {
			return fmt.Errorf("resume account creation: %w", err)
		}
	} else if err = s.loadExistingTechSpace(ctx); err != nil {
		return fmt.Errorf("init tech space: %w", err)
	}
	s.lazyMode = s.computeLazyMode(ctx, s.techSpace)
	err = s.watcher.Run()
	if err != nil {
		return fmt.Errorf("run watcher: %w", err)
	}
	s.grantFlags.start(s.ctx)
	if s.lazyMode {
		go func() {
			select {
			case <-s.preloadCh:
			case <-time.After(preloadRemainingSpacesTimeout):
			case <-s.ctx.Done():
				return
			}
			s.drainDeferred(s.ctx)
		}()
	}
	s.techSpace.StartSync()
	// only persist networkId after successful space init
	err = s.config.PersistAccountNetworkId()
	if err != nil {
		log.Error("persist network id to config", zap.Error(err))
	}
	return nil
}

// createAccountTechSpace creates the Tech Space and the account Object of a
// new account. The marker is written before anything exists and removed once
// the account Object does: a start that finds it finishes the creation.
func (s *service) createAccountTechSpace(ctx context.Context) error {
	if err := s.config.SetAccountCreationInProgress(s.accountId(), true); err != nil {
		return fmt.Errorf("mark account creation: %w", err)
	}
	if err := s.createTechSpace(ctx); err != nil {
		return err
	}
	if err := s.config.SetAccountCreationInProgress(s.accountId(), false); err != nil {
		return fmt.Errorf("clear account creation mark: %w", err)
	}
	return nil
}

func (s *service) createAccount(ctx context.Context) (err error) {
	err = s.initMarketplaceSpace(ctx)
	if err != nil {
		return fmt.Errorf("init marketplace space: %w", err)
	}
	err = s.createAccountTechSpace(ctx)
	if err != nil {
		return fmt.Errorf("init tech space: %w", err)
	}
	if s.autoJoinStreamSpace == "" {
		firstSpace, err := s.create(ctx, nil)
		if err != nil {
			if errors.Is(err, spacesyncproto.ErrSpaceMissing) || errors.Is(err, treechangeproto.ErrGetTree) {
				err = ErrSpaceNotExists
			}
			// fix for the users that have wrong network id stored in the folder
			err2 := s.config.ResetStoredNetworkId()
			if err2 != nil {
				log.Error("reset network id", zap.Error(err2))
			}
			return fmt.Errorf("init personal space: %w", err)
		}

		s.firstCreatedSpaceId = firstSpace.Id()
	} else {
		s.tryToJoinSpaceStream()
	}

	err = s.watcher.Run()
	if err != nil {
		return fmt.Errorf("run watcher: %w", err)
	}
	s.grantFlags.start(s.ctx)
	s.techSpace.StartSync()
	// only persist networkId after successful space init
	err = s.config.PersistAccountNetworkId()
	if err != nil {
		log.Error("persist network id to config", zap.Error(err))
	}
	return nil
}

func (s *service) Create(ctx context.Context, description *spaceinfo.SpaceDescription) (clientspace.Space, error) {
	if s.isClosing.Load() {
		return nil, ErrSpaceIsClosing
	}

	if description.SpaceType == model.SpaceType_SpaceTypeOneToOne {
		return s.CreateOneToOneSendInbox(ctx, description)
	} else {
		return s.create(ctx, description)
	}

}

func (s *service) Wait(ctx context.Context, spaceId string) (sp clientspace.Space, err error) {
	waiter := newSpaceWaiter(s, s.ctx, waitSpaceDelay)
	return waiter.waitSpace(ctx, spaceId)
}

func (s *service) Get(ctx context.Context, spaceId string) (sp clientspace.Space, err error) {
	if spaceId == s.techSpaceId {
		return s.getTechSpace(ctx)
	}
	ctrl, err := s.getCtrl(ctx, spaceId)
	if err != nil {
		return nil, err
	}
	return s.waitLoad(ctx, ctrl)
}

func (s *service) UpdateSharedLimits(ctx context.Context, limits int) error {
	return s.techSpace.DoAccountObject(ctx, func(accObj techspace.AccountObject) error {
		return accObj.SetSharedSpacesLimit(limits)
	})
}

func (s *service) GetPersonalSpace(ctx context.Context) (sp clientspace.Space, err error) {
	return s.Get(ctx, s.personalSpaceId)
}

func (s *service) GetTechSpace(ctx context.Context) (sp clientspace.Space, err error) {
	return s.Get(ctx, s.techSpaceId)
}

func (s *service) IsPersonal(id string) bool {
	return s.personalSpaceId == id
}

func (s *service) onSpaceStatusUpdated(spaceStatus spaceViewStatus) {
	if s.isClosing.Load() {
		return
	}
	go func() {
		// we want the updates for each space view to be synchronous
		spaceStatus.mx.Lock()
		defer spaceStatus.mx.Unlock()
		s.notifySpaceView(spaceStatus)
		if spaceStatus.remoteStatus == spaceinfo.RemoteStatusDeleted && spaceStatus.accountStatus != spaceinfo.AccountStatusDeleted {
			if spaceStatus.localStatus == spaceinfo.LocalStatusOk {
				s.sendNotification(spaceStatus.spaceId)
			}
			err := s.techSpace.DoSpaceView(context.Background(), spaceStatus.spaceId, func(spaceView techspace.SpaceView) error {
				info := spaceinfo.NewSpacePersistentInfo(spaceStatus.spaceId)
				info.SetAccountStatus(spaceinfo.AccountStatusDeleted)
				return spaceView.SetSpacePersistentInfo(info)
			})
			if err != nil {
				log.Warn("failed to update space view", zap.Error(err))
			}
			return
		}
		s.maybeReleaseOnPreferredBroken(spaceStatus)
		s.decideAndApplySpaceStatus(spaceStatus)
	}()
}

// notifySpaceView is the SpaceDiscovered producer: the SpaceView subscription
// is the only source of discovery (a space pushed by a LAN peer produces no
// pull events), so it runs before any branching in onSpaceStatusUpdated.
func (s *service) notifySpaceView(status spaceViewStatus) {
	if s.recovery == nil {
		return
	}
	deleted := status.accountStatus == spaceinfo.AccountStatusDeleted ||
		status.accountStatus == spaceinfo.AccountStatusRemoving ||
		status.remoteStatus == spaceinfo.RemoteStatusDeleted
	// A joining space dispatches to mode.ModeJoining (see shareablespace's
	// updateStatus), which builds a joiner and never a spaceloader: no load
	// result will ever arrive, so the tracker must not wait for one.
	if !deleted && status.accountStatus == spaceinfo.AccountStatusJoining {
		s.recovery.OnSpaceViewInactive(status.spaceId, status.spaceViewId)
		return
	}
	s.recovery.OnSpaceView(status.spaceId, status.spaceViewId, deleted)
}

// onInitialSpaceViews forwards the watcher's first pass. It runs inside
// watcher.Run, i.e. before StartSync and therefore before any tech-space diff
// can reach the tracker.
func (s *service) onInitialSpaceViews(spaceViewIds []string) {
	if s.recovery != nil {
		s.recovery.OnSpaceViewsInitial(spaceViewIds)
	}
}

// maybeReleaseOnPreferredBroken implements the B3-accepted dynamic fallback:
// if the preferred space itself is Missing/Removing/Deleted/RemoteDeleted,
// collapse lazy mode (release the backlog). Idempotent.
func (s *service) maybeReleaseOnPreferredBroken(spaceStatus spaceViewStatus) {
	if !s.lazyMode || spaceStatus.spaceId != s.preferredSpaceId {
		return
	}
	if spaceStatus.localStatus == spaceinfo.LocalStatusMissing ||
		spaceStatus.accountStatus == spaceinfo.AccountStatusRemoving ||
		spaceStatus.accountStatus == spaceinfo.AccountStatusDeleted ||
		spaceStatus.remoteStatus == spaceinfo.RemoteStatusDeleted {
		s.triggerRelease()
	}
}

// decideAndApplySpaceStatus is the production defer-or-build decision (called
// from onSpaceStatusUpdated). B2: the releasing read, the deferredStatuses
// write, and the branch choice are ONE critical section, atomic w.r.t.
// drainDeferred (which sets releasing+snapshots+clears under the same lock).
// Never read under lock then branch after unlock.
func (s *service) decideAndApplySpaceStatus(spaceStatus spaceViewStatus) {
	s.mu.Lock()
	_, alreadyStarted := s.spaceControllers[spaceStatus.spaceId]
	_, alreadyWaiting := s.waiting[spaceStatus.spaceId]
	shouldDefer := s.lazyMode &&
		spaceStatus.spaceId != s.preferredSpaceId &&
		!s.releasing &&
		!alreadyStarted &&
		!alreadyWaiting
	if shouldDefer {
		s.deferredStatuses[spaceStatus.spaceId] = spaceStatus
		s.mu.Unlock()
		log.Debug("lazy space build: deferring space until released", zap.String("spaceId", spaceStatus.spaceId))
		return
	}
	s.mu.Unlock()
	if s.applySpaceStatusHook != nil {
		s.applySpaceStatusHook(spaceStatus)
		return
	}
	s.applySpaceStatus(spaceStatus)
}

// computeLazyMode decides, once, whether to defer non-preferred spaces.
// B1 (accepted): if the preferred space's view is not on this device,
// techSpace.SpaceViewExists may do a remote lookup (<=15s) before returning
// not-exists; that degrades to eager and is accepted for V1.
func (s *service) computeLazyMode(ctx context.Context, techSpace *clientspace.TechSpace) bool {
	if s.preferredSpaceId == "" ||
		s.preferredSpaceId == s.techSpaceId ||
		s.preferredSpaceId == addr.AnytypeMarketplaceWorkspace {
		return false
	}
	if techSpace == nil {
		return false
	}
	exists, err := techSpace.SpaceViewExists(ctx, s.preferredSpaceId)
	return err == nil && exists
}

// applySpaceStatus creates (idempotently) the space controller for the given
// status and pushes the persistent info into it. This is the eager-build body
// extracted from onSpaceStatusUpdated so it can also be invoked on demand by
// ensureSpaceStarted for deferred (non-personal) spaces.
func (s *service) applySpaceStatus(spaceStatus spaceViewStatus) {
	if s.isClosing.Load() {
		return
	}
	info := statusToInfo(spaceStatus)
	ctrl, err := s.startStatus(s.ctx, info)
	if err != nil && !errors.Is(err, ErrSpaceDeleted) {
		log.Warn("startStatus error", zap.Error(err))
		return
	}
	// startStatus returns (nil, err) on any factory error, so guard against a
	// nil ctrl when err is ErrSpaceDeleted (mirrors ensureSpaceStarted) to
	// avoid a nil-pointer deref now that this body is also invoked from
	// drainDeferred workers and on-demand promotion.
	if err != nil {
		return
	}
	if err = ctrl.Update(); err != nil {
		log.Warn("ctrl.Update error", zap.Error(err))
		return
	}
}

// ensureSpaceStarted promotes a deferred space on demand (Wait/Get/workspaceOpen).
// E2: in lazy mode the watcher no longer eagerly creates controllers, so if no
// status is cached yet we must derive+build instead of no-op (otherwise
// waitSpace blocks until the caller ctx is canceled). Eager mode keeps the
// original no-op (the watcher creates the controller).
func (s *service) ensureSpaceStarted(spaceId string) {
	s.mu.Lock()
	_, ctrlOk := s.spaceControllers[spaceId]
	_, waitingOk := s.waiting[spaceId]
	status, hasStatus := s.deferredStatuses[spaceId]
	if hasStatus {
		// Remove it from the backlog so a later drainDeferred does not snapshot
		// and rebuild it; the delete shares this critical section with
		// drainDeferred's snapshot+clear so the entry cannot be lost.
		delete(s.deferredStatuses, spaceId)
	}
	s.mu.Unlock()
	if ctrlOk || waitingOk {
		return
	}
	if hasStatus {
		s.applySpaceStatus(status)
		return
	}
	if !s.lazyMode {
		return
	}
	log.Debug("lazy space build: promoting space on demand (derived)", zap.String("spaceId", spaceId))
	// Resolve the real persistent space-view info (EncodedKey/guestKey,
	// accountStatus, aclHeadId) instead of building from a zero value. A
	// zero-value info has EncodedKey=="", which startStatus dispatches to
	// NewShareableSpace (load.go), so a guest/streamable space would be
	// permanently built as the wrong controller type with no signing key and
	// would never self-correct. statusToInfo carries the same fields for the
	// cached-status path; here we read them from the space view directly.
	info, ok := s.resolveDerivedInfo(spaceId)
	if !ok {
		// The space view is absent (unknown id / not synced yet) or unreadable.
		// Do not build from zero-value info: the failed build would poison
		// s.waiting (startStatus caches the error, so a later Join/InviteJoin
		// of this id fails for the rest of the session) and Get would return a
		// techspace error instead of ErrSpaceNotExists. Bail out and let the
		// caller fail with ErrSpaceNotExists, same as eager mode.
		return
	}
	if s.startStatusHook != nil {
		s.startStatusHook(info)
		return
	}
	ctrl, err := s.startStatus(s.ctx, info)
	if err != nil && !errors.Is(err, ErrSpaceDeleted) {
		log.Warn("ensureSpaceStarted startStatus error", zap.Error(err))
		return
	}
	if err == nil {
		if err = ctrl.Update(); err != nil {
			log.Warn("ensureSpaceStarted ctrl.Update error", zap.Error(err))
		}
	}
}

// resolveDerivedInfo reads the persistent space-view info (account status,
// aclHeadId, encoded guest key) for a space promoted on demand before any
// status was cached. Preserving EncodedKey is what lets startStatus pick the
// correct controller type (NewStreamableSpace for guest/stream spaces vs
// NewShareableSpace), mirroring statusToInfo for the cached-status path.
// Returns ok=false when the view cannot be read (no view for this id, or a
// transient techspace error); the caller must not build in that case.
func (s *service) resolveDerivedInfo(spaceId string) (info spaceinfo.SpacePersistentInfo, ok bool) {
	info = spaceinfo.NewSpacePersistentInfo(spaceId)
	if s.techSpace == nil {
		return info, false
	}
	err := s.techSpace.DoSpaceView(s.ctx, spaceId, func(spaceView techspace.SpaceView) error {
		info = spaceView.GetPersistentInfo()
		return nil
	})
	if err != nil {
		log.Warn("ensureSpaceStarted resolve persistent info", zap.String("spaceId", spaceId), zap.Error(err))
		return spaceinfo.NewSpacePersistentInfo(spaceId), false
	}
	return info, true
}

// triggerRelease is the single idempotent "release the deferred backlog"
// signal, shared by the AccountPreloadRemainingSpaces RPC, the safety timer,
// and the preferred-space dynamic fallback.
func (s *service) triggerRelease() {
	s.preloadOnce.Do(func() {
		close(s.preloadCh)
	})
}

// PreloadRemainingSpaces releases spaces deferred by lazy mode. Idempotent and
// safe to call before any status is cached.
func (s *service) PreloadRemainingSpaces(ctx context.Context) error {
	s.triggerRelease()
	return nil
}

// drainDeferred releases the deferred backlog. B2: set releasing + snapshot +
// clear is ONE critical section, atomic w.r.t. decideAndApplySpaceStatus's
// decision. Builds with bounded concurrency. Bails out if the service is
// closing so a late timer-triggered drain cannot build controllers that
// Close() has already stopped tracking (applySpaceStatus re-checks per build).
func (s *service) drainDeferred(ctx context.Context) {
	if s.isClosing.Load() {
		return
	}
	s.mu.Lock()
	s.releasing = true
	snapshot := make([]spaceViewStatus, 0, len(s.deferredStatuses))
	for _, st := range s.deferredStatuses {
		snapshot = append(snapshot, st)
	}
	s.deferredStatuses = make(map[string]spaceViewStatus)
	s.mu.Unlock()

	if len(snapshot) == 0 {
		return
	}
	sem := make(chan struct{}, preloadConcurrency)
	var wg sync.WaitGroup
	for _, st := range snapshot {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		default:
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(st spaceViewStatus) {
			defer wg.Done()
			defer func() { <-sem }()
			if s.applySpaceStatusHook != nil {
				s.applySpaceStatusHook(st)
				return
			}
			s.applySpaceStatus(st)
		}(st)
	}
	wg.Wait()
}

func (s *service) SpaceViewSetOneToOneIdentity(spaceId string, identity string) {
	go func() {
		if err := s.techSpace.SpaceViewSetOneToOneIdentity(s.ctx, spaceId, identity); err != nil {
			log.Warn("SpaceViewSetOneToOneIdentity error", zap.Error(err))
		}
	}()
}

func (s *service) OnWorkspaceChanged(spaceId string, details *domain.Details) {
	if err := s.techSpace.SpaceViewSetData(s.ctx, spaceId, details); err != nil {
		log.Warn("OnWorkspaceChanged error", zap.Error(err))
	}
}

func (s *service) AccountMetadataSymKey() crypto.SymKey {
	return s.accountMetadataSymKey
}

func (s *service) AccountMetadataPayload() []byte {
	return s.accountMetadataPayload
}

func (s *service) UpdateRemoteStatus(ctx context.Context, status spaceinfo.SpaceRemoteStatusInfo) error {
	return s.techSpace.DoSpaceView(ctx, status.LocalInfo.SpaceId, func(spaceView techspace.SpaceView) error {
		return spaceView.SetSpaceLocalInfo(status.LocalInfo)
	})
}

func (s *service) sendNotification(spaceId string) {
	identity := s.accountService.Account().SignKey.GetPublic().Account()
	notificationId := strings.Join([]string{spaceId, identity}, "_")
	spaceName := s.spaceNameGetter.GetSpaceName(spaceId)
	err := s.notificationService.CreateAndSend(&model.Notification{
		Id: notificationId,
		Payload: &model.NotificationPayloadOfParticipantRemove{
			ParticipantRemove: &model.NotificationParticipantRemove{
				SpaceId:   spaceId,
				SpaceName: spaceName,
			},
		},
		Space: spaceId,
	})
	if err != nil {
		log.Error("failed to send notification", zap.Error(err), zap.String("spaceId", spaceId))
	}
}

func (s *service) SpaceViewId(spaceId string) (spaceViewId string, err error) {
	return s.techSpace.SpaceViewId(spaceId)
}

func (s *service) Close(ctx context.Context) error {
	if s.ctxCancel != nil {
		s.ctxCancel()
	}
	s.mu.Lock()
	// set under s.mu: a create admitted or publishing its controller after
	// this sees it (beginCreate, publishCreated)
	s.isClosing.Store(true)
	ctrls := make([]spacecontroller.SpaceController, 0, len(s.spaceControllers))
	for _, ctrl := range s.spaceControllers {
		ctrls = append(ctrls, ctrl)
	}
	s.mu.Unlock()

	wg := sync.WaitGroup{}
	for _, ctrl := range ctrls {
		wg.Add(1)
		go func(ctrl spacecontroller.SpaceController) {
			defer wg.Done()
			err := ctrl.Close(ctx)
			if err != nil {
				log.Error("close space", zap.String("spaceId", ctrl.SpaceId()), zap.Error(err))
			}
		}(ctrl)
	}
	wg.Wait()
	// a create still in flight has seen s.ctx end; once it returns, its
	// controller was either in the list above or closed by the create itself
	s.creating.Wait()
	// the writer of the grant flags has seen s.ctx end too: it writes to the indexes of
	// loaded spaces, which are closed after this
	if s.cancelGrants != nil {
		s.cancelGrants()
	}
	if s.grantFlags != nil {
		s.grantFlags.wait()
	}
	err := s.techSpace.Close(ctx)
	if err != nil {
		log.Error("close tech space", zap.Error(err))
	}
	return s.watcher.Close()
}

func (s *service) AllSpaceIds() (ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.spaceControllers {
		if id == addr.AnytypeMarketplaceWorkspace {
			continue
		}
		ids = append(ids, id)
	}
	return
}

// AllLoadedSpaceIds returns IDs of spaces that are fully loaded (in ModeLoading state).
// Excludes marketplace space and spaces that are being offloaded, deleted, or joining.
func (s *service) AllLoadedSpaceIds() (ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, c := range s.spaceControllers {
		if c.Mode() != mode.ModeLoading {
			continue
		}
		if id == addr.AnytypeMarketplaceWorkspace {
			continue
		}
		ids = append(ids, id)
	}
	return
}

// syncAllHeadsParallelism bounds how many spaces are head-synced at once so a
// foreground resume doesn't hit every space simultaneously.
const syncAllHeadsParallelism = 10

// SyncAllSpaceHeads triggers an immediate head-sync (diff) round for every
// actively loaded space. Used on app foreground (GO-7302) to refresh all spaces
// promptly after a wakeup instead of waiting for each space's next periodic
// diffsync tick. Runs in the background and does not block the caller; only
// loaded spaces (AllLoadedSpaceIds) can serve a head-sync round — skipping
// offloaded/deleted/initializing ones avoids a warning per inactive space.
func (s *service) SyncAllSpaceHeads() {
	if s.isClosing.Load() {
		return
	}
	// Coalesce overlapping sweeps: recovery signals can burst (wake fires the
	// clock-jump detector, the interface diff and the foreground RPC within
	// seconds) and a sweep can park up to 1min on peer-find deadlines while
	// offline. One running sweep plus at most one queued rerun keeps the
	// behavior (a request arriving mid-sweep still gets a full fresh sweep)
	// without stacking N_spaces goroutines per signal.
	s.syncAllMu.Lock()
	if s.syncAllRunning {
		s.syncAllPending = true
		s.syncAllMu.Unlock()
		return
	}
	s.syncAllRunning = true
	s.syncAllMu.Unlock()
	go s.runSyncAllSpaceHeads()
}

// syncAllHeadsPeerFindDeadline bounds each sweep worker's wait for responsible
// peers. It must be short: workers hold semaphore slots while waiting, and
// after a network switch the spaces whose node dial is stuck must not block
// the slots from spaces whose node is already reachable (observed in the
// field: all 10 workers parked behind one slow cellular dial). Stragglers are
// covered by the per-space reconnect diff-kick and the fast retry cadence.
const syncAllHeadsPeerFindDeadline = time.Second * 15

func (s *service) runSyncAllSpaceHeads() {
	for {
		// The user-visible spaces must not wait behind dozens of background
		// spaces: sweep spaces with currently-open objects first.
		ids := orderSpacesOpenedFirst(s.AllLoadedSpaceIds(), s.openedSpaceIds())
		sem := make(chan struct{}, syncAllHeadsParallelism)
		var wg sync.WaitGroup
		for _, id := range ids {
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				sp, err := s.Get(s.ctx, id)
				if err != nil {
					if s.ctx.Err() == nil {
						log.Warn("sync all space heads: get space", zap.String("spaceId", id), zap.Error(err))
					}
					return
				}
				ctx := context.WithValue(s.ctx, peermanager.ContextPeerFindDeadlineKey, time.Now().Add(syncAllHeadsPeerFindDeadline))
				if err := sp.CommonSpace().SyncHeads(ctx); err != nil && s.ctx.Err() == nil {
					if errors.Is(err, peermanager.ErrPeerFindDeadlineExceeded) {
						// expected while offline; one warn per loaded space per
						// sweep is pure noise on large accounts
						log.Debug("sync all space heads: no peers", zap.String("spaceId", id))
					} else {
						log.Warn("sync all space heads: sync heads", zap.String("spaceId", id), zap.Error(err))
					}
				}
			}()
		}
		wg.Wait()

		s.syncAllMu.Lock()
		if s.syncAllPending && !s.isClosing.Load() && s.ctx.Err() == nil {
			s.syncAllPending = false
			s.syncAllMu.Unlock()
			continue
		}
		s.syncAllRunning = false
		s.syncAllMu.Unlock()
		return
	}
}

// openedSpaceIds returns the set of spaces with currently-open objects; empty
// when the block service is unavailable (tests).
func (s *service) openedSpaceIds() map[string]struct{} {
	if s.openedObjects == nil {
		return nil
	}
	opened := map[string]struct{}{}
	for _, entry := range s.openedObjects.GetOpenedObjects() {
		opened[entry.Value] = struct{}{}
	}
	return opened
}

// orderSpacesOpenedFirst moves the spaces from the opened set to the front,
// keeping the relative order stable within both groups.
func orderSpacesOpenedFirst(ids []string, opened map[string]struct{}) []string {
	if len(opened) == 0 {
		return ids
	}
	ordered := make([]string, 0, len(ids))
	var rest []string
	for _, id := range ids {
		if _, ok := opened[id]; ok {
			ordered = append(ordered, id)
		} else {
			rest = append(rest, id)
		}
	}
	return append(ordered, rest...)
}

func (s *service) TechSpaceId() string {
	return s.techSpaceId
}

func (s *service) PersonalSpaceId() string {
	return s.personalSpaceId
}

func (s *service) FirstCreatedSpaceId() string {
	return s.firstCreatedSpaceId
}

func (s *service) getTechSpace(ctx context.Context) (*clientspace.TechSpace, error) {
	select {
	case <-s.techSpaceReady:
		return s.techSpace, nil
	default:
	}
	var closed <-chan struct{}
	if s.ctx != nil {
		closed = s.ctx.Done()
	}
	select {
	case <-s.techSpaceReady:
		return s.techSpace, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-closed:
		// a start that was cancelled never opens techSpaceReady: a sync
		// worker that asks without a deadline must not wait for it forever
		return nil, ErrSpaceIsClosing
	}
}

// tryToJoinSpaceStream tries to join space stream if autoJoinStreamSpace is set
// it runs in a goroutine and retries with increasing delay
// stops when service is closed
func (s *service) tryToJoinSpaceStream() {
	if s.autoJoinStreamSpace == "" {
		return
	}
	// retry with increasing delay
	go func() {
		delay := time.Second
		for {
			err := joinSpaceStream(s.ctx, s, s.aclJoiner, s.autoJoinStreamSpace)
			if err == nil {
				return
			}
			if s.ctx.Err() != nil {
				return
			}
			log.Warn("failed to join stream", zap.Error(err))
			select {
			case <-time.After(delay):
				delay *= 2
			case <-s.ctx.Done():
				return
			}
		}
	}()
}

func joinSpaceStream(ctx context.Context, spaceService *service, aclJoiner AclJoiner, inviteUrl string) error {
	if inviteUrl == "" {
		return nil
	}

	if aclJoiner == nil {
		return fmt.Errorf("aclJoiner is nil")
	}

	inviteId, inviteKey, spaceId, networkId, err := uri.ParseInviteUrl(inviteUrl)
	if err != nil {
		return err
	}
	if spaceId == "" {
		return fmt.Errorf("spaceId is empty")
	}
	inviteCid, err := cid.Parse(inviteId)
	if err != nil {
		return err
	}
	inviteSymKey, err := encode.DecodeKeyFromBase58(inviteKey)
	if err != nil {
		return err
	}

	techSpace, err := spaceService.getTechSpace(ctx)
	if err != nil {
		return fmt.Errorf("get tech space: %w", err)
	}

	if exists, err := techSpace.SpaceViewExists(ctx, spaceId); err != nil {
		return err
	} else if exists {
		// do not try to join stream if space already joined or removed
		return nil
	}

	return aclJoiner.Join(ctx, spaceId, networkId, inviteCid, inviteSymKey)
}
