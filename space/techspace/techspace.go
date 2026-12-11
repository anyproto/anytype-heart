package techspace

/*
AI generated

Name: Space Metadata Storage
Scope: global

## Responsibility
- Creates and manages SpaceView objects (one per user space) containing space metadata
- Creates and manages a single AccountObject for account-level settings
- Provides locked access to SpaceView/AccountObject via Do* methods for safe concurrent modification
- Derives deterministic object IDs from space IDs using unique keys
*/

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue/keyvaluestorage"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/crypto"
	"go.uber.org/zap"

	editorsb "github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache"
	"github.com/anyproto/anytype-heart/core/block/object/payloadcreator"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

const CName = "client.space.techspace"

var log = logger.NewNamed(CName)

const spaceViewCheckTimeout = time.Second * 15

// personalFavoritesUniqueKey is the internal key for the per-account
// personal favorites store. Changing it orphans existing stores.
const personalFavoritesUniqueKey = "personalFavorites"

var (
	ErrSpaceViewExists                 = errors.New("spaceView exists")
	ErrSpaceViewNotExists              = errors.New("spaceView not exists")
	ErrAccountObjectNotExists          = errors.New("accountObject not exists")
	ErrPersonalFavoritesStoreNotExists = errors.New("personalFavoritesStore not exists")
	ErrNotASpaceView                   = errors.New("smartblock not a spaceView")
	ErrNotAnAccountObject              = errors.New("smartblock not an accountObject")
	ErrNotAPersonalFavoritesStore      = errors.New("smartblock not a personalFavoritesStore")
	ErrNotStarted                      = errors.New("techspace not started")
)

type PersonalFavoritesStore interface {
	editorsb.SmartBlock
}

type AccountObject interface {
	editorsb.SmartBlock
	SetSharedSpacesLimit(limit int) (err error)
	SetProfileDetails(details *domain.Details) (err error)
	MigrateIconImage(image string) (err error)
	IsIconMigrated() (bool, error)
	SetAnalyticsId(analyticsId string) (err error)
	GetAnalyticsId() (string, error)
	SetInboxOffset(offset string) (err error)
	GetInboxOffset() (string, error)
	SetDeviceName(ctx context.Context, peerId, name string) error
	SetDeviceHidden(ctx context.Context, peerId string, hidden bool) error
	DeviceSettings(ctx context.Context) (map[string]domain.DeviceSettings, error)
	SetDevicesObserver(observer func())
}

type TechSpace interface {
	app.Component
	// Run starts the tech space. start says how this start treats the
	// account Object: an existing account waits for the real one, however
	// long that takes, until ctx ends.
	Run(ctx context.Context, techCoreSpace commonspace.Space, objectCache objectcache.Cache, start AccountObjectStart) (err error)
	Close(ctx context.Context) (err error)

	TechSpaceId() string
	StartSync()
	DoSpaceView(ctx context.Context, spaceID string, apply func(spaceView SpaceView) error) (err error)
	DoAccountObject(ctx context.Context, apply func(accountObject AccountObject) error) (err error)
	SpaceViewCreate(ctx context.Context, spaceId string, force bool, info spaceinfo.SpacePersistentInfo, desc *spaceinfo.SpaceDescription) (err error)
	GetSpaceView(ctx context.Context, spaceId string) (SpaceView, error)
	SpaceViewExists(ctx context.Context, spaceId string) (exists bool, err error)
	SetLocalInfo(ctx context.Context, info spaceinfo.SpaceLocalInfo) (err error)
	SetPersistentInfo(ctx context.Context, info spaceinfo.SpacePersistentInfo) (err error)
	SpaceViewSetData(ctx context.Context, spaceId string, details *domain.Details) (err error)
	SpaceViewSetOneToOneIdentity(ctx context.Context, spaceId string, identity string) (err error)
	SpaceViewId(id string) (string, error)
	AccountObjectId() (string, error)
	PersonalFavoritesObjectId() (string, error)
	DoPersonalFavoritesStore(ctx context.Context, apply func(store PersonalFavoritesStore) error) (err error)
}

type SpaceView interface {
	sync.Locker
	// InviteInfoObject holds the space's invite when the owner keeps it in their own account
	domain.InviteInfoObject
	GetPersistentInfo() spaceinfo.SpacePersistentInfo
	GetLocalInfo() spaceinfo.SpaceLocalInfo
	SetSpaceData(details *domain.Details) error
	SetSpaceLocalInfo(info spaceinfo.SpaceLocalInfo) error
	RefreshAccessType(isPersonal bool) error
	SetAclInfo(empty bool, pushKey crypto.PrivKey, pushEncKey crypto.SymKey, joinedDate int64) (err error)
	SetAclShared(isAclShared bool) (err error)
	SetOwner(ownerId string, createdDate int64) (err error)
	SetSpacePersistentInfo(info spaceinfo.SpacePersistentInfo) error
	SetMyParticipantStatus(status model.ParticipantStatus) error
	GetSpaceDescription() (data spaceinfo.SpaceDescription)
	SetSharedSpacesLimit(limits int) (err error)
	GetSharedSpacesLimit() (limits int)
	SetInviteCleanupDone(coveredRevocation string) (err error)
	GetInviteCleanupDone() (coveredRevocation string)
	SetPushNotificationMode(ctx session.Context, mode pb.RpcPushNotificationMode) (err error)
	SetOneToOneIdentity(identity string) error
	SetOneToOneInboxInviteStatus(status spaceinfo.OneToOneInboxSentStatus) (err error)
	SetPushNotificationForceModeIds(ctx session.Context, chatIds []string, mode pb.RpcPushNotificationMode) (err error)
	ResetPushNotificationIds(ctx session.Context, allIds []string) error
}

func New() TechSpace {
	s := &techSpace{
		viewIds: make(map[string]string),
	}
	s.ctx, s.ctxCancel = context.WithCancel(context.Background())
	return s
}

type techSpace struct {
	techCore                  commonspace.Space
	objectCache               objectcache.Cache
	accountObjectId           string
	personalFavoritesObjectId string

	mu sync.Mutex

	ctx        context.Context
	ctxCancel  context.CancelFunc
	idsWokenUp chan struct{}
	isClosed   bool
	viewIds    map[string]string
	startSync  sync.Once
}

func (s *techSpace) Init(a *app.App) (err error) {
	return nil
}

func (s *techSpace) Name() (name string) {
	return CName
}

func (s *techSpace) Run(ctx context.Context, techCoreSpace commonspace.Space, objectCache objectcache.Cache, start AccountObjectStart) (err error) {
	// under the lock AccountObjectId takes: tree sync may ask for the id
	// while this start waits
	s.mu.Lock()
	s.techCore = techCoreSpace
	s.objectCache = objectCache
	s.mu.Unlock()
	// the start's ctx, and the tech space's own: Close ends the wait too
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	if start.Create {
		if err = s.accountObjectCreate(ctx); err != nil {
			return fmt.Errorf("create account object: %w", err)
		}
	} else {
		if start.OnWaiting != nil {
			// only now: the tech space has what a caller from outside needs
			start.OnWaiting()
		}
		if err = s.waitAccountObject(ctx, start); err != nil {
			return err
		}
	}

	go func() {
		favErr := s.personalFavoritesObjectCreate(s.ctx)
		if favErr != nil {
			log.Error("load personal favorites object", zap.Error(favErr))
		}
	}()
	return nil
}

// StartSync starts the tech space's tree sync, once: the wait for the
// account Object may have started it already.
func (s *techSpace) StartSync() {
	s.startSync.Do(func() {
		s.techCore.TreeSyncer().StartSync()
	})
}

func (s *techSpace) TechSpaceId() string {
	return s.techCore.Id()
}

func (s *techSpace) SetLocalInfo(ctx context.Context, info spaceinfo.SpaceLocalInfo) (err error) {
	return s.DoSpaceView(ctx, info.SpaceId, func(spaceView SpaceView) error {
		return spaceView.SetSpaceLocalInfo(info)
	})
}

func (s *techSpace) SetPersistentInfo(ctx context.Context, info spaceinfo.SpacePersistentInfo) (err error) {
	return s.DoSpaceView(ctx, info.SpaceID, func(spaceView SpaceView) error {
		return spaceView.SetSpacePersistentInfo(info)
	})
}

func (s *techSpace) SpaceViewCreate(ctx context.Context, spaceId string, force bool, info spaceinfo.SpacePersistentInfo, desc *spaceinfo.SpaceDescription) (err error) {
	if force {
		return s.spaceViewCreate(ctx, spaceId, info, desc)
	}
	viewId, err := s.getViewIdLocked(ctx, spaceId)
	if err != nil {
		return err
	}
	_, err = s.objectCache.GetObject(ctx, viewId)
	if err != nil { // TODO: check specific error
		return s.spaceViewCreate(ctx, spaceId, info, desc)
	}
	return ErrSpaceViewExists
}

func (s *techSpace) SpaceViewExists(ctx context.Context, spaceId string) (exists bool, err error) {
	viewId, err := s.getViewIdLocked(ctx, spaceId)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, spaceViewCheckTimeout)
	defer cancel()
	ctx = peer.CtxWithPeerId(ctx, peer.CtxResponsiblePeers)
	_, getErr := s.objectCache.GetObject(ctx, viewId)
	return getErr == nil, nil
}

// AccountObjectStart is how a start treats the account Object.
type AccountObjectStart struct {
	// Create: this start may create the account Object (AccountCreate, or
	// the device whose AccountCreate was interrupted). Every other start
	// waits for the Object that exists.
	Create bool
	// Peers lists the peers that may hold the account Object, to be asked
	// one by one. Optional.
	Peers func() []string
	// OnWaiting is called when the wait for the account Object begins,
	// after the tech space got its space and its object cache: from then on
	// it may be handed to tree sync. Optional.
	OnWaiting func()
	// Peer returns the connection to one of them. It is used to ask a peer
	// for the changes of a root that is on this device already. Optional.
	Peer func(ctx context.Context, peerId string) (peer.Peer, error)
}

// peerSyncer is the part of a sync tree the wait uses: ask one peer for
// whatever it has beyond this device's heads.
type peerSyncer interface {
	SyncWithPeer(ctx context.Context, p peer.Peer) error
}

// Timings of the wait for the account Object; variables so tests can shorten
// them.
var (
	// accountObjectAttemptTimeout bounds one attempt to open the account
	// Object: a stream that hangs must not hold the wait.
	accountObjectAttemptTimeout = spaceViewCheckTimeout
	// accountObjectRetryMin / accountObjectRetryMax bound the pause between
	// passes over the peers.
	accountObjectRetryMin = time.Second
	accountObjectRetryMax = 10 * time.Second
)

// errEmptyAccountObject: the account Object opened, and it is only the
// derived root: nothing was ever written to it on this device. That is what
// an earlier start that got no further leaves behind, and it is not the
// account's Object.
var errEmptyAccountObject = errors.New("account object is an empty root")

// waitAccountObject opens the account Object of an existing account, asking
// peers for it when it is not on this device.
//
// It never creates the Object on its own account. An empty derived root is
// harmless, but whatever is written on top of one is a parallel branch that
// can win over the account's real Object once the two meet (the profile
// migration alone writes an analytics id and the profile details). So:
//   - "open" means the real Object: one with a change beyond its derived
//     root, or with its analytics id, which every account Object gets when it
//     is created or migrated. A bare root has neither;
//   - a failed attempt, a dropped stream or a timeout is retried, and the
//     wait ends only when the Object is open or ctx is done;
//   - every peer that may hold the Object is asked by name. Asking "the
//     responsible peers" reaches only the first of them, which can be a node
//     or a LAN peer that lacks the Object while a sibling has it;
//   - a root that is on this device already, with nothing written to it, is
//     not fetched by asking for the tree: every named peer is asked for the
//     changes beyond it (syncEmptyAccountObject). The answer is applied
//     through the tree manager, which reaches the Tech Space of a start that
//     is still waiting (space.service.StartingTechSpace): it must not wait
//     for the account to be ready, which is what this wait decides;
//   - after the first pass tree sync is started as well, so head sync can
//     bring the Object or its changes from any peer.
//
// Nothing a peer answers leads to a creation. "The tree is missing" is what
// a node also answers when it failed to read its storage, so no answer is
// authoritative. An account that has a Tech Space and no account Object
// anywhere (last opened before September 2024) waits here until the start
// is cancelled.
func (s *techSpace) waitAccountObject(ctx context.Context, start AccountObjectStart) error {
	objId, err := s.AccountObjectId()
	if err != nil {
		return fmt.Errorf("account object id: %w", err)
	}
	delay := accountObjectRetryMin
	for {
		err := s.accountObjectPass(ctx, objId, start)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("wait for account object: %w", context.Cause(ctx))
		}
		log.Info("account object not available yet, retrying", zap.Duration("in", delay), zap.Error(err))
		// from here on head sync may fetch it from whoever has it
		s.StartSync()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("wait for account object: %w", context.Cause(ctx))
		case <-timer.C:
		}
		delay = min(2*delay, accountObjectRetryMax)
	}
}

// accountObjectPass asks for the account Object once: first the way an open
// always did (locally, then the first responsible peer), then every peer by
// name.
func (s *techSpace) accountObjectPass(ctx context.Context, objId string, start AccountObjectStart) (err error) {
	err = s.openAccountObject(peer.CtxWithPeerId(ctx, peer.CtxResponsiblePeers), objId)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil || start.Peers == nil {
		return err
	}
	if errors.Is(err, errEmptyAccountObject) {
		// the root is here: asking for the tree again returns the same
		// root. Its changes are asked for instead, and the next pass sees
		// them
		s.syncEmptyAccountObject(ctx, objId, start)
		return err
	}
	for _, peerId := range start.Peers() {
		peerErr := s.openAccountObject(peer.CtxWithPeerId(ctx, peerId), objId)
		if peerErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return peerErr
		}
		err = peerErr
	}
	return err
}

// syncEmptyAccountObject asks every named peer for the changes of the
// account Object beyond the root this device holds. The requests are queued;
// the answers arrive through tree sync.
func (s *techSpace) syncEmptyAccountObject(ctx context.Context, objId string, start AccountObjectStart) {
	if start.Peer == nil {
		return
	}
	obj, err := s.objectCache.GetObject(ctx, objId)
	if err != nil {
		return
	}
	// SyncWithPeer takes the tree's lock itself
	syncer, ok := obj.Tree().(peerSyncer)
	if !ok {
		return
	}
	for _, peerId := range start.Peers() {
		if ctx.Err() != nil {
			return
		}
		attemptCtx, cancel := context.WithTimeout(ctx, accountObjectAttemptTimeout)
		p, peerErr := start.Peer(attemptCtx, peerId)
		if peerErr == nil {
			peerErr = syncer.SyncWithPeer(attemptCtx, p)
		}
		cancel()
		if peerErr != nil {
			log.Debug("ask a peer for the account object's changes", zap.String("peerId", peerId), zap.Error(peerErr))
		}
	}
}

// openAccountObject is one bounded attempt to open the real account Object.
func (s *techSpace) openAccountObject(ctx context.Context, objId string) error {
	ctx, cancel := context.WithTimeout(ctx, accountObjectAttemptTimeout)
	defer cancel()
	obj, err := s.objectCache.GetObject(ctx, objId)
	if err != nil {
		return err
	}
	accountObject, ok := obj.(AccountObject)
	if !ok {
		return ErrNotAnAccountObject
	}
	accountObject.Lock()
	defer accountObject.Unlock()
	return AccountObjectReady(accountObject)
}

// AccountObjectReady tells the account's real Object from a bare derived
// root: nil when something was written to it, errEmptyAccountObject when
// not. Whatever is written on top of a bare root is a parallel branch (see
// waitAccountObject), so a writer outside the account start checks this
// first. The Object's lock must be held.
func AccountObjectReady(accountObject AccountObject) error {
	// changes beyond the derived root: something was written to it
	if tree := accountObject.Tree(); tree != nil {
		if root, heads := tree.Root(), tree.Heads(); root != nil && !(len(heads) == 1 && heads[0] == root.Id) {
			return nil
		}
	}
	analyticsId, err := accountObject.GetAnalyticsId()
	if err != nil {
		return fmt.Errorf("read account object: %w", err)
	}
	if analyticsId == "" {
		return errEmptyAccountObject
	}
	return nil
}

func (s *techSpace) GetSpaceView(ctx context.Context, spaceId string) (SpaceView, error) {
	viewId, err := s.getViewIdLocked(ctx, spaceId)
	if err != nil {
		return nil, err
	}
	obj, err := s.objectCache.GetObject(ctx, viewId)
	if err != nil {
		return nil, errors.Join(ErrSpaceViewNotExists, err)
	}
	spaceView, ok := obj.(SpaceView)
	if !ok {
		return nil, ErrNotASpaceView
	}
	return spaceView, nil
}

func (s *techSpace) SpaceViewSetData(ctx context.Context, spaceId string, details *domain.Details) (err error) {
	return s.DoSpaceView(ctx, spaceId, func(spaceView SpaceView) error {
		return spaceView.SetSpaceData(details)
	})
}

func (s *techSpace) SpaceViewSetOneToOneIdentity(ctx context.Context, spaceId string, identity string) (err error) {
	return s.DoSpaceView(ctx, spaceId, func(spaceView SpaceView) error {
		return spaceView.SetOneToOneIdentity(identity)
	})
}

func (s *techSpace) SpaceViewId(spaceId string) (string, error) {
	return s.getViewIdLocked(context.TODO(), spaceId)
}

func (s *techSpace) spaceViewCreate(ctx context.Context, spaceID string, info spaceinfo.SpacePersistentInfo, description *spaceinfo.SpaceDescription) (err error) {
	uniqueKey, err := domain.NewUniqueKey(smartblock.SmartBlockTypeSpaceView, spaceID)
	if err != nil {
		return
	}
	initFunc := func(id string) *editorsb.InitContext {
		st := state.NewDoc(id, nil).(*state.State)
		info.UpdateDetails(st)
		if description != nil {
			description.UpdateDetails(st)
		}
		return &editorsb.InitContext{Ctx: ctx, SpaceID: s.techCore.Id(), State: st}
	}
	_, err = s.objectCache.DeriveTreeObject(ctx, objectcache.TreeDerivationParams{
		Key:      uniqueKey,
		InitFunc: initFunc,
	})
	if err != nil {
		return
	}
	return
}

func (s *techSpace) accountObjectCreate(ctx context.Context) (err error) {
	uniqueKey, err := domain.NewUniqueKey(smartblock.SmartBlockTypeAccountObject, s.techCore.Id())
	if err != nil {
		return
	}
	initFunc := func(id string) *editorsb.InitContext {
		st := state.NewDoc(id, nil).(*state.State)
		return &editorsb.InitContext{Ctx: ctx, SpaceID: s.techCore.Id(), State: st}
	}
	_, err = s.objectCache.DeriveTreeObject(ctx, objectcache.TreeDerivationParams{
		Key:      uniqueKey,
		InitFunc: initFunc,
	})
	if errors.Is(err, treestorage.ErrTreeExists) {
		accId, err := s.AccountObjectId()
		if err != nil {
			return err
		}
		_, err = s.objectCache.GetObject(ctx, accId)
		return err
	}
	return
}

func (s *techSpace) personalFavoritesObjectCreate(ctx context.Context) (err error) {
	uniqueKey, err := domain.NewUniqueKey(smartblock.SmartBlockTypeTechSpaceObject, personalFavoritesUniqueKey)
	if err != nil {
		return
	}
	initFunc := func(id string) *editorsb.InitContext {
		st := state.NewDoc(id, nil).(*state.State)
		return &editorsb.InitContext{Ctx: ctx, SpaceID: s.techCore.Id(), State: st}
	}
	_, err = s.objectCache.DeriveTreeObject(ctx, objectcache.TreeDerivationParams{
		Key:      uniqueKey,
		InitFunc: initFunc,
	})
	if errors.Is(err, treestorage.ErrTreeExists) {
		pfId, err := s.PersonalFavoritesObjectId()
		if err != nil {
			return err
		}
		loadCtx, cancel := context.WithTimeout(ctx, spaceViewCheckTimeout)
		defer cancel()
		loadCtx = peer.CtxWithPeerId(loadCtx, peer.CtxResponsiblePeers)
		_, err = s.objectCache.GetObject(loadCtx, pfId)
		return err
	}
	return
}

func (s *techSpace) AccountObjectId() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accountObjectId != "" {
		return s.accountObjectId, nil
	}
	if s.techCore == nil || s.objectCache == nil {
		return "", ErrNotStarted
	}
	uniqueKey, err := domain.NewUniqueKey(smartblock.SmartBlockTypeAccountObject, s.techCore.Id())
	if err != nil {
		return "", err
	}
	payload, err := s.objectCache.DeriveTreePayload(context.Background(), payloadcreator.PayloadDerivationParams{
		Key: uniqueKey,
	})
	if err != nil {
		return "", err
	}
	s.accountObjectId = payload.RootRawChange.Id
	return payload.RootRawChange.Id, nil
}

func (s *techSpace) deriveSpaceViewID(ctx context.Context, spaceID string) (string, error) {
	uniqueKey, err := domain.NewUniqueKey(smartblock.SmartBlockTypeSpaceView, spaceID)
	if err != nil {
		return "", err
	}
	payload, err := s.objectCache.DeriveTreePayload(ctx, payloadcreator.PayloadDerivationParams{
		Key: uniqueKey,
	})
	if err != nil {
		return "", err
	}
	return payload.RootRawChange.Id, nil
}

func (s *techSpace) DoSpaceView(ctx context.Context, spaceID string, apply func(spaceView SpaceView) error) (err error) {
	viewId, err := s.getViewIdLocked(ctx, spaceID)
	if err != nil {
		return
	}
	obj, err := s.objectCache.GetObject(ctx, viewId)
	if err != nil {
		return ErrSpaceViewNotExists
	}
	spaceView, ok := obj.(SpaceView)
	if !ok {
		return ErrNotASpaceView
	}

	spaceView.Lock()
	defer spaceView.Unlock()
	return apply(spaceView)
}

func (s *techSpace) DoAccountObject(ctx context.Context, apply func(accountObject AccountObject) error) (err error) {
	id, err := s.AccountObjectId()
	if err != nil {
		return err
	}
	obj, err := s.objectCache.GetObject(ctx, id)
	if err != nil {
		return fmt.Errorf("account object not exists %w: %w", ErrAccountObjectNotExists, err)
	}
	accountObject, ok := obj.(AccountObject)
	if !ok {
		return ErrNotAnAccountObject
	}

	accountObject.Lock()
	defer accountObject.Unlock()
	return apply(accountObject)
}

func (s *techSpace) PersonalFavoritesObjectId() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.personalFavoritesObjectId != "" {
		return s.personalFavoritesObjectId, nil
	}
	uniqueKey, err := domain.NewUniqueKey(smartblock.SmartBlockTypeTechSpaceObject, personalFavoritesUniqueKey)
	if err != nil {
		return "", err
	}
	payload, err := s.objectCache.DeriveTreePayload(context.Background(), payloadcreator.PayloadDerivationParams{
		Key: uniqueKey,
	})
	if err != nil {
		return "", err
	}
	s.personalFavoritesObjectId = payload.RootRawChange.Id
	return payload.RootRawChange.Id, nil
}

func (s *techSpace) DoPersonalFavoritesStore(ctx context.Context, apply func(store PersonalFavoritesStore) error) (err error) {
	id, err := s.PersonalFavoritesObjectId()
	if err != nil {
		return err
	}
	obj, err := s.objectCache.GetObject(ctx, id)
	if err != nil {
		return ErrPersonalFavoritesStoreNotExists
	}
	store, ok := obj.(PersonalFavoritesStore)
	if !ok {
		return ErrNotAPersonalFavoritesStore
	}
	store.Lock()
	defer store.Unlock()
	return apply(store)
}

func (s *techSpace) getViewIdLocked(ctx context.Context, spaceId string) (viewId string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if viewId = s.viewIds[spaceId]; viewId != "" {
		return
	}
	if viewId, err = s.deriveSpaceViewID(ctx, spaceId); err != nil {
		return
	}
	s.viewIds[spaceId] = viewId
	return
}

func (s *techSpace) KeyValueStore() keyvaluestorage.Storage {
	return s.techCore.KeyValue().DefaultStore()
}

func (s *techSpace) Close(ctx context.Context) (err error) {
	s.ctxCancel()
	s.mu.Lock()
	s.isClosed = true
	wokenUp := s.idsWokenUp
	s.mu.Unlock()
	if wokenUp != nil {
		<-s.idsWokenUp
	}
	return nil
}
