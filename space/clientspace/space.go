package clientspace

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	anystore "github.com/anyproto/any-store"
	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/headsync"
	"github.com/anyproto/any-sync/commonspace/headsync/headstorage"
	"github.com/anyproto/any-sync/commonspace/objecttreebuilder"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/crypto"
	"go.uber.org/zap"
	"golang.org/x/exp/slices"

	"github.com/anyproto/anytype-heart/core/block/editor/profilemigration"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache"
	"github.com/anyproto/anytype-heart/core/block/object/payloadcreator"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/threads"
	"github.com/anyproto/anytype-heart/space/clientspace/keyvalueservice"
	"github.com/anyproto/anytype-heart/space/internal/objectprovider"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/keyvalueobserver"
	"github.com/anyproto/anytype-heart/space/spacecore/peermanager"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/anystorage"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

type Space interface {
	objectcache.Cache
	objectprovider.ObjectProvider

	Id() string
	TreeBuilder() objecttreebuilder.TreeBuilder
	DebugAllHeads() []headsync.TreeHeads
	DeleteTree(ctx context.Context, id string) (err error)
	StoredIds() []string
	Storage() anystorage.ClientSpaceStorage

	DerivedIDs() threads.DerivedSmartblockIds

	WaitMandatoryObjects(ctx context.Context) (err error)
	CommonSpace() commonspace.Space

	Do(objectId string, apply func(sb smartblock.SmartBlock) error) error
	DoCtx(ctx context.Context, objectId string, apply func(sb smartblock.SmartBlock) error) error
	GetRelationIdByKey(ctx context.Context, key domain.RelationKey) (id string, err error)
	GetTypeIdByKey(ctx context.Context, key domain.TypeKey) (id string, err error)

	// IsReadOnly is true for a role that cannot write and while the space is grant-locked.
	IsReadOnly() bool
	// IsReadOnlyByAcl is the role alone, read under the ACL lock.
	IsReadOnlyByAcl() bool
	// GrantLocked reports whether this device makes no changes in the space until the account
	// has a write grant: the account is a member who may write, not the owner, the space is
	// no one-to-one space, and the coordinator has refused the account's sync writes.
	GrantLocked() bool
	// WriteGate returns syncgrants.ErrWriteGrantRequired while the space is grant-locked.
	// It is asked where a user operation begins, before its first effect; nothing asks it
	// after that.
	WriteGate() error
	IsPersonal() bool
	IsOneToOne() bool
	CanManageSpace() bool
	OnAclUpdated()
	SpaceType() spacedomain.SpaceType
	GetAclIdentity() crypto.PubKey

	KeyValueService() keyvalueservice.Service
	RefreshObjects(objectIds []string) (err error)

	Close(ctx context.Context) error
}

type clientSyncer interface {
	RefreshTrees(ids []string) error
}

type spaceIndexer interface {
	ReindexMarketplaceSpace(space Space) error
	ReindexSpace(space Space) error
	RemoveIndexes(spaceID string) (err error)
}

type bundledObjectsInstaller interface {
	InstallBundledObjects(ctx context.Context, spc Space, ids []string) ([]string, []*domain.Details, error)

	BundledObjectsIdsToInstall(ctx context.Context, spc Space, sourceObjectIds []string) (ids domain.BundledObjectIds, err error)
}

var log = logger.NewNamed("client.space")
var BundledObjectsPeerFindTimeout = time.Second * 30

type migrationService interface {
	RunMigrationsWhenIdle(spaceId string, derivedIDs threads.DerivedSmartblockIds)
}

type space struct {
	objectcache.Cache
	objectprovider.ObjectProvider

	indexer          spaceIndexer
	derivedIDs       threads.DerivedSmartblockIds
	installer        bundledObjectsInstaller
	spaceCore        spacecore.SpaceCoreService
	keyValueService  keyvalueservice.Service
	personalSpaceId  string
	migrationService migrationService
	spaceType        spacedomain.SpaceType

	aclIdentity crypto.PubKey
	common      commonspace.Space

	loadMandatoryObjectsCh  chan struct{}
	loadMandatoryObjectsErr error

	loadMissingBundledObjectsCtx       context.Context
	loadMissingBundledObjectsCtxCancel context.CancelFunc

	// aclGeneration is bumped on every ACL change, and manageVerdict caches CanManageSpace against
	// it. The verdict is asked for on every Apply of every object, and reading it from the ACL
	// means taking the ACL read lock - a lock sync and every change validation also want, where an
	// uncontended 12ns read becomes 300ns+ under a handful of concurrent readers. Two atomic loads
	// instead.
	aclGeneration atomic.Uint64
	manageVerdict atomic.Pointer[manageVerdict]

	// grants is nil in a space that is never grant-locked: the tech space, a virtual space
	grants syncgrants.Service
}

// manageVerdict is a CanManageSpace answer together with the ACL generation it was computed from.
type manageVerdict struct {
	generation uint64
	canManage  bool
}

type SpaceDeps struct {
	Indexer           spaceIndexer
	Installer         bundledObjectsInstaller
	CommonSpace       commonspace.Space
	ObjectFactory     objectcache.ObjectFactory
	AccountService    accountservice.Service
	StorageService    storage.ClientStorage
	SpaceCore         spacecore.SpaceCoreService
	KeyValueObserver  keyvalueobserver.Observer
	PersonalSpaceId   string
	LoadCtx           context.Context
	DisableRemoteLoad bool
	MigrationService  migrationService
	// Grants is optional: without it the space is never grant-locked
	Grants syncgrants.Service
}

// newSpace returns the space of deps, before anything of it is loaded.
func newSpace(deps SpaceDeps) *space {
	return &space{
		indexer:                deps.Indexer,
		installer:              deps.Installer,
		common:                 deps.CommonSpace,
		personalSpaceId:        deps.PersonalSpaceId,
		spaceCore:              deps.SpaceCore,
		aclIdentity:            deps.AccountService.Account().SignKey.GetPublic(),
		loadMandatoryObjectsCh: make(chan struct{}),
		migrationService:       deps.MigrationService,
		grants:                 deps.Grants,
	}
}

func BuildSpace(ctx context.Context, deps SpaceDeps) (Space, error) {
	sp := newSpace(deps)

	if res, ok := ctx.Value(spacecore.OptsKey).(spacecore.Opts); ok && res.SignKey != nil {
		// override acl identity with the provided key
		sp.aclIdentity = res.SignKey.GetPublic()
		// todo: fixme we pass the real account service in case of streamable space to the objectcache
	}

	spaceState, err := deps.CommonSpace.Storage().StateStorage().GetState(ctx)
	if err != nil {
		return nil, fmt.Errorf("get space state: %w", err)
	}
	sp.spaceType, err = spacedomain.ReadSpaceTypeFromHeader(spaceState.SpaceHeader)
	if err != nil {
		return nil, fmt.Errorf("read space type from header: %w", err)
	}

	sp.loadMissingBundledObjectsCtx, sp.loadMissingBundledObjectsCtxCancel = context.WithCancel(context.Background())
	sp.Cache = objectcache.New(deps.AccountService, deps.ObjectFactory, deps.PersonalSpaceId, sp)
	sp.ObjectProvider = objectprovider.NewObjectProvider(deps.CommonSpace.Id(), deps.PersonalSpaceId, sp.Cache)
	sp.derivedIDs, err = sp.ObjectProvider.DeriveObjectIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("derive object ids: %w", err)
	}
	isSpaceCreated, err := sp.Storage().IsSpaceCreated(ctx)
	if err != nil {
		return nil, fmt.Errorf("is space created: %w", err)
	}
	if isSpaceCreated {
		err = sp.ObjectProvider.CreateMandatoryObjects(ctx, sp)
		if err != nil {
			return nil, fmt.Errorf("create mandatory objects: %w", err)
		}
		err = sp.Storage().UnmarkSpaceCreated(ctx)
		if err != nil {
			return nil, fmt.Errorf("unmark space created: %w", err)
		}
		ids := getBundledObjectsToInstall()
		// provisioning installs the system's own set as it is
		installCtx := domain.WithBundledInstallPolicy(ctx, domain.KeepBundledIdentity)
		if _, _, err = sp.installer.InstallBundledObjects(installCtx, sp, ids); err != nil {
			return nil, fmt.Errorf("install bundled objects: %w", err)
		}
	}

	sp.keyValueService, err = keyvalueservice.New(sp.common, deps.KeyValueObserver)
	if err != nil {
		return nil, fmt.Errorf("create key value service: %w", err)
	}

	go sp.mandatoryObjectsLoad(deps.LoadCtx, deps.DisableRemoteLoad)

	return sp, nil
}

func (s *space) tryLoadBundledAndInstallIfMissing(disableRemoteLoad bool) {
	ctxWithPeerTimeout := context.WithValue(s.loadMissingBundledObjectsCtx, peermanager.ContextPeerFindDeadlineKey, time.Now().Add(BundledObjectsPeerFindTimeout))
	if !disableRemoteLoad {
		ctxWithPeerTimeout = peer.CtxWithPeerId(ctxWithPeerTimeout, peer.CtxResponsiblePeers)
	}
	missingSourceIds, err := s.TryLoadBundledObjects(ctxWithPeerTimeout)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return // we are closing, skip installation,
		}
		log.Warn("failed to load bundled objects", zap.Error(err))
	}
	if len(missingSourceIds) > 0 {
		log.Warn("missing bundled objects", zap.Strings("ids", missingSourceIds))
	}

	if s.GrantLocked() {
		// a system writer asks where it starts: nothing is installed in a space this
		// device makes no changes in
		return
	}
	// provisioning installs the system's own set as it is
	installCtx := domain.WithBundledInstallPolicy(s.loadMissingBundledObjectsCtx, domain.KeepBundledIdentity)
	_, _, err = s.installer.InstallBundledObjects(installCtx, s, missingSourceIds)
	if err != nil {
		log.Error("failed to install bundled objects", zap.Error(err))
	}
}

func (s *space) mandatoryObjectsLoad(ctx context.Context, disableRemoteLoad bool) {
	defer close(s.loadMandatoryObjectsCh)
	s.loadMandatoryObjectsErr = s.indexer.ReindexSpace(s)
	if s.loadMandatoryObjectsErr != nil {
		return
	}
	loadCtx := ctx
	if !disableRemoteLoad {
		loadCtx = peer.CtxWithPeerId(ctx, peer.CtxResponsiblePeers)
	}
	if missing := s.missingMandatoryObjects(ctx); len(missing) > 0 {
		s.loadMandatoryObjectsErr = s.LoadObjects(loadCtx, missing)
		if s.loadMandatoryObjectsErr != nil {
			return
		}
	}
	go s.tryLoadBundledAndInstallIfMissing(disableRemoteLoad)

	if !s.IsReadOnly() {
		if s.migrationService != nil {
			// Start migrations after reindexing - they will wait for indexer to become idle
			go s.migrationService.RunMigrationsWhenIdle(s.Id(), s.derivedIDs)
		}
		err := s.migrationProfileObject(ctx)
		if err != nil {
			log.Error("failed to migrate profile object", zap.Error(err))
		}
	}

	if !disableRemoteLoad {
		s.common.TreeSyncer().StartSync()
	}
}

// missingMandatoryObjects probes headstorage for the mandatory derived objects and returns
// the ids whose trees are locally absent or marked deleted. Present trees are intentionally
// NOT opened: building 4-5 smartblocks per space on every load dominated startup I/O, while
// steady-state consumers read these objects from the objectstore index and open them lazily.
// Stale-index recovery is reindexOutdatedObjects' job, not this one. Consequences of the
// deferred open (editor state migrations, archive/home reconciliation, workspace->spaceview
// push) are documented in docs/SpaceLoadOptimization.md §5.2.
//
// Deleted entries and probe errors are reported as missing so LoadObjects surfaces the same
// outcome as the previous load-everything path (incl. the deleted-profile workaround in
// loadObjectsAsync). The one accepted difference: a tree that is present but unreadable now
// fails on first open instead of failing the space load.
func (s *space) missingMandatoryObjects(ctx context.Context) (missing []string) {
	headStorage := s.Storage().HeadStorage()
	for _, id := range s.derivedIDs.IDs() {
		entry, err := headStorage.GetEntry(ctx, id)
		if err != nil || entry.DeletedStatus != headstorage.DeletedStatusNotDeleted {
			if err != nil && !errors.Is(err, anystore.ErrDocNotFound) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				log.Warn("mandatory object probe failed",
					zap.String("spaceId", s.Id()), zap.String("objectId", id), zap.Error(err))
			}
			missing = append(missing, id)
		}
	}
	return missing
}

func (s *space) Id() string {
	return s.common.Id()
}

func (s *space) TreeBuilder() objecttreebuilder.TreeBuilder {
	return s.common.TreeBuilder()
}

func (s *space) DebugAllHeads() []headsync.TreeHeads {
	return s.common.DebugAllHeads()
}

func (s *space) DeleteTree(ctx context.Context, id string) (err error) {
	return s.common.DeleteTree(ctx, id)
}

func (s *space) StoredIds() []string {
	return s.common.StoredIds()
}

func (s *space) Storage() anystorage.ClientSpaceStorage {
	return s.common.Storage().(anystorage.ClientSpaceStorage)
}

func (s *space) DerivedIDs() threads.DerivedSmartblockIds {
	return s.derivedIDs
}

func (s *space) CommonSpace() commonspace.Space {
	return s.common
}

func (s *space) KeyValueService() keyvalueservice.Service {
	return s.keyValueService
}

func (s *space) WaitMandatoryObjects(ctx context.Context) (err error) {
	select {
	case <-s.loadMandatoryObjectsCh:
		return s.loadMandatoryObjectsErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *space) Do(objectId string, apply func(sb smartblock.SmartBlock) error) error {
	return s.DoCtx(context.Background(), objectId, apply)
}

func (s *space) DoCtx(ctx context.Context, objectId string, apply func(sb smartblock.SmartBlock) error) error {
	sb, err := s.GetObject(ctx, objectId)
	if err != nil {
		return err
	}
	sb.Lock()
	defer sb.Unlock()
	return apply(sb)
}

func (s *space) GetRelationIdByKey(ctx context.Context, key domain.RelationKey) (id string, err error) {
	uk, err := domain.NewUniqueKey(coresb.SmartBlockTypeRelation, key.String())
	if err != nil {
		return "", err
	}
	return s.DeriveObjectID(ctx, uk)
}

func (s *space) GetTypeIdByKey(ctx context.Context, key domain.TypeKey) (id string, err error) {
	uk, err := domain.NewUniqueKey(coresb.SmartBlockTypeObjectType, key.String())
	if err != nil {
		return "", err
	}
	return s.DeriveObjectID(ctx, uk)
}

func (s *space) IsPersonal() bool {
	return s.Id() == s.personalSpaceId
}

func (s *space) IsOneToOne() bool {
	acl := s.CommonSpace().Acl()
	if acl == nil {
		// virtual spaces (marketplace) carry no ACL
		return false
	}
	acl.RLock()
	defer acl.RUnlock()
	return acl.AclState().IsOneToOne()
}

// CanManageSpace reports whether this account may change space-wide configuration and act on
// other members' objects. True for the owner and admins, for a personal space, and for BOTH
// members of a one-to-one space: their real ACL role there is Writer for both, because the
// one-to-one owner is a key derived from the two identities and belongs to neither of them.
//
// Answered from a cached verdict; only an ACL change makes it read the ACL again.
func (s *space) CanManageSpace() bool {
	generation := s.aclGeneration.Load()
	if cached := s.manageVerdict.Load(); cached != nil && cached.generation == generation {
		return cached.canManage
	}
	// An ACL change racing this read leaves the verdict stamped with the older generation, so the
	// next call recomputes: at worst one wasted read, never a stale answer.
	verdict := s.readCanManageSpace()
	s.manageVerdict.Store(&manageVerdict{generation: generation, canManage: verdict})
	return verdict
}

// OnAclUpdated invalidates the cached CanManageSpace verdict. Called from the one component that
// any-sync notifies of ACL changes; it only bumps a counter, so it is safe to call while the ACL
// holds its own lock.
func (s *space) OnAclUpdated() {
	s.aclGeneration.Add(1)
}

func (s *space) readCanManageSpace() bool {
	// The tech space and the personal space have one member, this account. Nothing in them is
	// shared, so nothing in them needs guarding - and the tech space is where account creation
	// writes the account object before any ACL is worth consulting. Checked before IsPersonal,
	// which reads through to the common space.
	if s.spaceType == spacedomain.SpaceTypeTech || s.IsPersonal() {
		return true
	}
	acl := s.CommonSpace().Acl()
	if acl == nil {
		// virtual spaces (marketplace) carry no ACL; they are guarded by object restrictions
		return true
	}
	acl.RLock()
	defer acl.RUnlock()
	state := acl.AclState()
	if state.IsOneToOne() {
		return true
	}
	perms := state.Permissions(s.aclIdentity)
	return perms.IsOwner() || perms.IsAdmin()
}

func (s *space) GetAclIdentity() crypto.PubKey {
	return s.aclIdentity
}

func (s *space) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if s.loadMissingBundledObjectsCtxCancel != nil {
		s.loadMissingBundledObjectsCtxCancel()
	}

	err := s.Cache.Close(ctx)
	if err != nil {
		return err
	}
	if s.spaceCore != nil {
		// we need to remove it from space cache also
		return s.spaceCore.CloseSpace(ctx, s.Id())
	}
	return s.common.Close()
}

func getBundledObjectsToInstall() []string {
	ids := make([]string, 0, len(bundle.SystemTypes)+len(bundle.SystemRelations))
	for _, ot := range bundle.SystemTypes {
		ids = append(ids, ot.BundledURL())
	}
	for _, rk := range bundle.SystemRelations {
		ids = append(ids, rk.BundledURL())
	}
	return ids
}

func (s *space) TryLoadBundledObjects(ctx context.Context) (missingSourceIds []string, err error) {
	st := time.Now()
	defer func() {
		if dur := time.Since(st); dur > time.Millisecond*200 {
			log.Warn("load bundled objects", zap.Duration("duration", dur))
		}
	}()

	ids := getBundledObjectsToInstall()
	bundledObjectIds, err := s.installer.BundledObjectsIdsToInstall(ctx, s, ids)
	if err != nil {
		return nil, err
	}
	storedIds := s.StoredIds()

	missingIds := bundledObjectIds.Filter(func(bo domain.BundledObjectId) bool {
		return !slices.Contains(storedIds, bo.DerivedObjectId)
	})

	// only load objects that are not already stored
	s.LoadObjectsIgnoreErrs(ctx, missingIds.DerivedObjectIds())
	// todo: make LoadObjectsIgnoreErrs return list of loaded ids

	storedIds = s.StoredIds()
	missingIds = bundledObjectIds.Filter(func(bo domain.BundledObjectId) bool {
		return !slices.Contains(storedIds, bo.DerivedObjectId)
	})

	return missingIds.SourceIds(), nil
}

func (s *space) migrationProfileObject(ctx context.Context) error {
	if !s.IsPersonal() {
		return nil
	}
	if s.derivedIDs.Profile == "" {
		return nil
	}

	uniqueKey, err := domain.NewUniqueKey(coresb.SmartBlockTypePage, profilemigration.InternalKeyOldProfileData)
	if err != nil {
		return err
	}
	// lets do the cheap check if we already has this extracted object
	extractedProfileId, err := s.DeriveObjectID(ctx, uniqueKey)
	if err != nil {
		return err
	}

	extractedProfileExists, err := s.Storage().HasTree(ctx, extractedProfileId)
	if err != nil {
		return err
	}
	if extractedProfileExists {
		return nil
	}

	return s.Do(s.derivedIDs.Profile, func(sb smartblock.SmartBlock) error {
		st := sb.NewState()
		extractedState, err := profilemigration.ExtractCustomState(st)
		if err != nil {
			if err == profilemigration.ErrNoCustomStateFound {
				log.Error("no extra state found")
				return nil
			}
			return err
		}

		payload, err := s.DeriveTreePayload(ctx, payloadcreator.PayloadDerivationParams{UseAccountSignature: true, Key: uniqueKey})
		if err != nil {
			return err
		}
		newSb, err := s.CreateTreeObjectWithPayload(ctx, payload, func(id string) *smartblock.InitContext {
			extractedState.SetRootId(id)
			return &smartblock.InitContext{
				IsNewObject:    true,
				ObjectTypeKeys: []domain.TypeKey{bundle.TypeKeyPage},
				State:          extractedState,
				SpaceID:        s.Id(),
			}
		})
		if err != nil {
			return err
		}
		log.Warn("old profile custom state migrated")
		newSb.Close()

		return sb.Apply(st)
	})
}

func (s *space) RefreshObjects(objectIds []string) (err error) {
	syncer, ok := s.common.TreeSyncer().(clientSyncer)
	if !ok {
		return fmt.Errorf("space %s does not support client syncer", s.Id())
	}
	return syncer.RefreshTrees(objectIds)
}

func (s *space) SpaceType() spacedomain.SpaceType {
	return s.spaceType
}
