package block

/*
AI generated

Name: Object Operations Facade
Scope: global

## Responsibility
- Provides unified API for object lifecycle operations (open, close, show, duplicate, delete)
- Handles block-level editing operations (create, update, move, split, merge, copy/paste)
- Manages file upload/download with progress tracking
- Coordinates workspace/space creation including one-to-one spaces
- Exposes ObjectGetter interface for cache.Do pattern used throughout codebase
- Tracks currently opened objects to prevent premature cache eviction
- Supplies priority tree ids for per-space diffsync (chats first, then opened objects) via GetPriorityIds, backed by lazily-started per-space chat-id subscriptions

## Background Tasks
- ObjectBookmarkFetch: async bookmark content update after initial fetch
- DownloadFile: progress reporting goroutine during file download

## Documentation
The service uses cache.Do pattern extensively - it implements ObjectGetter interface which allows
type-safe access to smartblocks via generics. Most operations follow: resolve space -> get object from space cache -> lock -> apply operation -> unlock pattern.
*/

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/globalsign/mgo/bson"
	"github.com/hashicorp/go-multierror"
	"github.com/samber/lo"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/anytype/account"
	bookmarksvc "github.com/anyproto/anytype-heart/core/block/bookmark"
	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/block/detailservice"
	"github.com/anyproto/anytype-heart/core/block/editor/basic"
	"github.com/anyproto/anytype-heart/core/block/editor/blockcollection"
	"github.com/anyproto/anytype-heart/core/block/editor/chatobject"
	"github.com/anyproto/anytype-heart/core/block/editor/layout"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/history"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator"
	"github.com/anyproto/anytype-heart/core/block/object/payloadcreator"
	"github.com/anyproto/anytype-heart/core/block/objectgc"
	"github.com/anyproto/anytype-heart/core/block/process"
	"github.com/anyproto/anytype-heart/core/block/simple/bookmark"
	"github.com/anyproto/anytype-heart/core/block/template"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/domain/objectorigin"
	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/files/fileobject"
	"github.com/anyproto/anytype-heart/core/files/fileoffloader"
	"github.com/anyproto/anytype-heart/core/files/fileuploader"
	"github.com/anyproto/anytype-heart/core/inbox/inboxservice"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/objectsubscription"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/core"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/util/internalflag"
	"github.com/anyproto/anytype-heart/util/mutex"
	"github.com/anyproto/anytype-heart/util/slice"
	"github.com/anyproto/anytype-heart/util/uri"

	_ "github.com/anyproto/anytype-heart/core/block/editor/table"
	_ "github.com/anyproto/anytype-heart/core/block/simple/file"
	_ "github.com/anyproto/anytype-heart/core/block/simple/link"
	_ "github.com/anyproto/anytype-heart/core/block/simple/widget"
)

const CName = "block-service"

type withVirtualBlocks interface {
	InjectVirtualBlocks(objectId string, view *model.ObjectView)
}

var ErrUnknownObjectType = fmt.Errorf("unknown object type")

var log = logging.Logger("anytype-mw-service")

var (
	// quick fix for limiting file upload goroutines
	uploadFilesLimiter = make(chan struct{}, 8)
)

func init() {
	for i := 0; i < cap(uploadFilesLimiter); i++ {
		uploadFilesLimiter <- struct{}{}
	}
}

func New() *Service {
	s := &Service{
		openedObjs: &openedObjects{
			objects: make(map[string]string),
			lock:    &sync.Mutex{},
		},
		chatSubs: map[string]*objectsubscription.ObjectSubscription[int64]{},
	}
	return s
}

type IdentityService interface {
	WaitProfileWithKey(ctx context.Context, identity string) (*model.IdentityProfileWithKey, error)
	AddIdentityProfile(identityProfile *model.IdentityProfile, key crypto.SymKey) error
}

type Service struct {
	accountService       account.Service
	eventSender          event.Sender
	process              process.Service
	objectStore          objectstore.ObjectStore
	bookmark             bookmarksvc.Service
	objectCreator        objectcreator.Service
	templateService      template.Service
	identityService      IdentityService
	inboxSender          inboxservice.Sender
	resolver             idresolver.Resolver
	spaceService         space.Service
	tempDirProvider      core.TempDirProvider
	downloadScopeDir     string
	builtinObjectService builtinObjects
	fileObjectService    fileobject.Service
	detailsService       detailservice.Service

	fileUploaderService fileuploader.Service
	fileOffloader       fileoffloader.Service
	objectGC            objectgc.ObjectGC

	predefinedObjectWasMissing bool
	openedObjs                 *openedObjects

	// chatSubs holds a lazily-started, per-space internal subscription tracking
	// chat object ids and their resolved layout. It feeds GetPriorityIds so
	// diffsync can head-sync chats first (chatDerived before discussion) without
	// re-querying the store each cycle (GO-7302).
	subscriptionService subscription.Service
	chatSubsMu          sync.Mutex
	chatSubs            map[string]*objectsubscription.ObjectSubscription[int64]
	chatSubsClosed      bool

	componentCtx       context.Context
	componentCtxCancel context.CancelFunc
}

type builtinObjects interface {
	CreateObjectsForUseCase(ctx session.Context, spaceID string, req pb.RpcObjectImportUseCaseRequestUseCase) (startingPageId string, code pb.RpcObjectImportUseCaseResponseErrorCode, err error)
}

type openedObjects struct {
	objects map[string]string
	lock    *sync.Mutex
}

func (s *Service) Name() string {
	return CName
}

func (s *Service) Init(a *app.App) (err error) {
	s.componentCtx, s.componentCtxCancel = context.WithCancel(context.Background())

	s.process = a.MustComponent(process.CName).(process.Service)
	s.eventSender = a.MustComponent(event.CName).(event.Sender)
	s.objectStore = a.MustComponent(objectstore.CName).(objectstore.ObjectStore)
	s.bookmark = a.MustComponent("bookmark-importer").(bookmarksvc.Service)
	s.identityService = app.MustComponent[IdentityService](a)
	s.inboxSender = app.MustComponent[inboxservice.Sender](a)
	s.objectCreator = app.MustComponent[objectcreator.Service](a)
	s.templateService = app.MustComponent[template.Service](a)
	s.spaceService = a.MustComponent(space.CName).(space.Service)
	s.resolver = a.MustComponent(idresolver.CName).(idresolver.Resolver)
	s.fileObjectService = app.MustComponent[fileobject.Service](a)
	s.fileUploaderService = app.MustComponent[fileuploader.Service](a)
	s.fileOffloader = app.MustComponent[fileoffloader.Service](a)
	s.tempDirProvider = app.MustComponent[core.TempDirProvider](a)
	s.downloadScopeDir = downloadScopeForGOOS(runtime.GOOS, s.tempDirProvider.TempDir())
	s.builtinObjectService = app.MustComponent[builtinObjects](a)
	s.detailsService = app.MustComponent[detailservice.Service](a)
	s.accountService = app.MustComponent[account.Service](a)
	s.objectGC = app.MustComponent[objectgc.ObjectGC](a)
	s.subscriptionService = app.MustComponent[subscription.Service](a)
	return
}

func (s *Service) Run(ctx context.Context) (err error) {
	return
}

func (s *Service) GetObject(ctx context.Context, objectID string) (sb smartblock.SmartBlock, err error) {
	spaceID, err := s.resolver.ResolveSpaceID(objectID)
	if err != nil {
		return nil, err
	}
	return s.GetObjectByFullID(ctx, domain.FullID{SpaceID: spaceID, ObjectID: objectID})
}

func (s *Service) WaitAndGetObject(ctx context.Context, objectID string) (sb smartblock.SmartBlock, err error) {
	spaceID, err := s.resolver.ResolveSpaceIdWithRetry(ctx, objectID)
	if err != nil {
		return nil, err
	}
	return s.WaitAndGetObjectByFullID(ctx, domain.FullID{SpaceID: spaceID, ObjectID: objectID})
}

func (s *Service) TryRemoveFromCache(ctx context.Context, objectId string) (res bool, err error) {
	spaceId, err := s.resolver.ResolveSpaceID(objectId)
	if err != nil {
		return false, fmt.Errorf("resolve space: %w", err)
	}
	spc, err := s.spaceService.Get(ctx, spaceId)
	if err != nil {
		return false, fmt.Errorf("get space: %w", err)
	}
	mutex.WithLock(s.openedObjs.lock, func() any {
		_, contains := s.openedObjs.objects[objectId]
		if !contains {
			res, err = spc.TryRemove(objectId)
		}
		return nil
	})
	return
}

func (s *Service) GetObjectByFullID(ctx context.Context, id domain.FullID) (sb smartblock.SmartBlock, err error) {
	spc, err := s.spaceService.Get(ctx, id.SpaceID)
	if err != nil {
		return nil, fmt.Errorf("get space: %w", err)
	}
	return spc.GetObject(ctx, id.ObjectID)
}

func (s *Service) WaitAndGetObjectByFullID(ctx context.Context, id domain.FullID) (sb smartblock.SmartBlock, err error) {
	spc, err := s.spaceService.Wait(ctx, id.SpaceID)
	if err != nil {
		return nil, fmt.Errorf("wait space: %w", err)
	}
	return spc.GetObject(ctx, id.ObjectID)
}

func (s *Service) ObjectRefresh(ctx context.Context, id domain.FullID) (err error) {
	id = s.resolveFullId(id)
	sp, err := s.spaceService.Get(ctx, id.SpaceID)
	if err != nil {
		return fmt.Errorf("get space: %w", err)
	}
	return sp.RefreshObjects([]string{id.ObjectID})
}

func (s *Service) OpenBlock(ctx context.Context, sctx session.Context, id domain.FullID, includeRelationsAsDependentObjects bool) (obj *model.ObjectView, err error) {
	id = s.resolveFullId(id)

	ctx, cancel := context.WithCancel(peer.CtxWithPeerId(ctx, peer.CtxResponsiblePeers))
	stop := context.AfterFunc(s.componentCtx, cancel)
	defer func() { stop(); cancel() }()
	spc, err := s.spaceService.Wait(ctx, id.SpaceID)
	if err != nil {
		return nil, fmt.Errorf("wait space: %w", err)
	}

	err = spc.DoCtx(ctx, id.ObjectID, func(ob smartblock.SmartBlock) error {
		if includeRelationsAsDependentObjects {
			ob.EnabledRelationAsDependentObjects()
		}

		// Opening is the only implicit point where blocks follow a changed layout (e.g. the type's
		// recommended layout), written once by the device of the user who opened the object rather
		// than by every device that loads it. It runs before this session registers, so the events
		// reach the other sessions showing the object while this one gets the result from Show.
		// Readers can't push the change, and Apply mutates the in-memory doc before pushing, so
		// they are skipped up front.
		if cst := ob.NewState(); ob.ConvertLayoutBlocks(cst) && !spc.IsReadOnly() {
			// not a user edit: must not make the opener the object's last modifier
			cst.SetChangeType(domain.ChangeTypeLayoutSync)
			if convErr := ob.Apply(cst, smartblock.NoHistory, smartblock.NoRestrictions, smartblock.KeepInternalFlags); convErr != nil {
				log.Error("convert layout blocks on open", zap.String("objectId", id.ObjectID), zap.Error(convErr))
			}
		}

		ob.RegisterSession(sctx)

		st := ob.NewState()

		st.SetLocalDetail(bundle.RelationKeyLastOpenedDate, domain.Int64(time.Now().Unix()))
		if err = ob.Apply(st, smartblock.NoHistory, smartblock.NoEvent, smartblock.KeepInternalFlags, smartblock.IgnoreNoPermissions); err != nil {
			log.Errorf("failed to update lastOpenedDate: %s", err)
		}
		if err = ob.Space().RefreshObjects([]string{ob.Id()}); err != nil {
			log.Debug("failed to sync object", zap.String("objectId", id.ObjectID), zap.Error(err))
		}
		if obj, err = ob.Show(); err != nil {
			return fmt.Errorf("show: %w", err)
		}

		if err != nil && !errors.Is(err, treestorage.ErrUnknownTreeId) {
			log.Errorf("failed to watch status for object %s: %s", id, err)
		}

		if v, ok := ob.(withVirtualBlocks); ok {
			v.InjectVirtualBlocks(id.ObjectID, obj)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	mutex.WithLock(s.openedObjs.lock, func() any { s.openedObjs.objects[id.ObjectID] = id.SpaceID; return nil })
	return obj, nil
}

func (s *Service) RefreshOpenedObjects(ctx context.Context) {
	openedObjects := s.GetOpenedObjects()
	if len(openedObjects) == 0 {
		return
	}
	objsPerSpace := make(map[string][]string)
	for _, entry := range openedObjects {
		curVal := objsPerSpace[entry.Value]
		curVal = append(curVal, entry.Key)
		objsPerSpace[entry.Value] = curVal
	}
	for spaceId, objectIds := range objsPerSpace {
		sp, err := s.spaceService.Get(ctx, spaceId)
		if err != nil {
			log.Debug("failed to refresh: get space", zap.Error(err), zap.String("spaceId", spaceId))
			continue
		}
		err = sp.RefreshObjects(objectIds)
		if err != nil {
			log.Debug("failed to refresh: refresh objects", zap.Error(err), zap.String("spaceId", spaceId), zap.Strings("objectIds", objectIds))
		}
	}
}

func (s *Service) DoFullId(id domain.FullID, apply func(sb smartblock.SmartBlock) error) error {
	space, err := s.spaceService.Get(context.Background(), id.SpaceID)
	if err != nil {
		return fmt.Errorf("get space: %w", err)
	}
	return space.Do(id.ObjectID, apply)
}

// resolveFullId resolves missing spaceId
func (s *Service) resolveFullId(id domain.FullID) domain.FullID {
	if id.SpaceID != "" {
		return id
	}
	// First try to resolve space. It's necessary if client accidentally passes wrong spaceId
	spaceId, err := s.resolver.ResolveSpaceID(id.ObjectID)
	if err == nil {
		return domain.FullID{SpaceID: spaceId, ObjectID: id.ObjectID}
	}
	// Or use spaceId from request
	return id
}

func (s *Service) ShowBlock(id domain.FullID, includeRelationsAsDependentObjects bool) (obj *model.ObjectView, err error) {
	id = s.resolveFullId(id)

	spc, err := s.spaceService.Wait(s.componentCtx, id.SpaceID)
	if err != nil {
		return nil, fmt.Errorf("wait space: %w", err)
	}

	err = spc.Do(id.ObjectID, func(b smartblock.SmartBlock) error {
		if includeRelationsAsDependentObjects {
			b.EnabledRelationAsDependentObjects()
		}
		obj, err = b.Show()
		if err != nil {
			return err
		}

		if v, ok := b.(withVirtualBlocks); ok {
			v.InjectVirtualBlocks(id.ObjectID, obj)
		}

		return nil
	})
	return obj, err
}

func (s *Service) CloseBlock(ctx session.Context, id domain.FullID) error {
	id = s.resolveFullId(id)
	var isDraft bool
	err := s.DoFullId(id, func(b smartblock.SmartBlock) error {
		b.ObjectClose(ctx)
		s := b.NewState()
		hasDiscussion := s.Details().GetString(bundle.RelationKeyDiscussionId) != ""
		isDraft = internalflag.NewFromState(s).Has(model.InternalFlag_editorDeleteEmpty) && !hasDiscussion
		return nil
	})
	if err != nil {
		return err
	}

	if isDraft {
		if err = s.DeleteObjectByFullID(id); err != nil {
			log.Errorf("error while block delete: %v", err)
		} else {
			s.sendOnRemoveEvent(id.SpaceID, id.ObjectID)
		}
	}
	mutex.WithLock(s.openedObjs.lock, func() any { delete(s.openedObjs.objects, id.ObjectID); return nil })
	return nil
}

func (s *Service) GetOpenedObjects() []lo.Entry[string, string] {
	return mutex.WithLock(s.openedObjs.lock, func() []lo.Entry[string, string] { return lo.Entries[string, string](s.openedObjs.objects) })
}

// chatPrioritySubParams tracks each chat object's resolved layout so
// GetPriorityIds can order chatDerived chats (space-level chats) ahead of
// discussion objects.
var chatPrioritySubParams = objectsubscription.SubscriptionParams[int64]{
	SetDetails: func(details *domain.Details) (string, int64) {
		return details.GetString(bundle.RelationKeyId), details.GetInt64(bundle.RelationKeyResolvedLayout)
	},
	UpdateKeys: func(keyValues []objectsubscription.RelationKeyValue, layout int64) int64 {
		for _, kv := range keyValues {
			if kv.Key == bundle.RelationKeyResolvedLayout.String() {
				layout = kv.Value.Int64()
			}
		}
		return layout
	},
	RemoveKeys: func(keys []string, layout int64) int64 {
		return layout
	},
}

// GetPriorityIds returns tree ids that diffsync should head-sync first for the
// space: chatDerived chats, then discussion objects, then objects the user
// currently has open. The tree syncer (GO-7302) intersects this with its diff
// set and moves the matches to the front of the single-worker head queue, so the
// order here is the sync priority order. An object appearing in more than one
// group is listed once, in the highest-priority group.
//
// Chat ids and layouts are read from a lazily-started, per-space internal
// subscription so we don't re-query the store on every diffsync cycle.
func (s *Service) GetPriorityIds(spaceId string) []string {
	var chats, discussions []string
	seen := map[string]struct{}{}
	if sub := s.chatIdsSub(spaceId); sub != nil {
		sub.Iterate(func(id string, layout int64) bool {
			seen[id] = struct{}{}
			if layout == int64(model.ObjectType_chatDerived) {
				chats = append(chats, id)
			} else {
				discussions = append(discussions, id)
			}
			return true
		})
	}
	chats = append(chats, discussions...)
	ids := chats
	for _, opened := range s.GetOpenedObjects() {
		if opened.Value != spaceId {
			continue
		}
		if _, ok := seen[opened.Key]; ok {
			continue
		}
		ids = append(ids, opened.Key)
	}
	return ids
}

// chatIdsSub returns the per-space chat subscription, starting it on first use.
// The subscription requests only the id and resolved layout and stays live, so
// repeated reads are in-memory. Returns nil if the subscription can't be started
// or the service is closing (so a diffsync racing Close can't re-create a
// subscription that would never be released).
func (s *Service) chatIdsSub(spaceId string) *objectsubscription.ObjectSubscription[int64] {
	s.chatSubsMu.Lock()
	defer s.chatSubsMu.Unlock()
	if s.chatSubsClosed {
		return nil
	}
	if sub, ok := s.chatSubs[spaceId]; ok {
		return sub
	}
	sub := objectsubscription.New(s.subscriptionService, subscription.SubscribeRequest{
		SpaceId:           spaceId,
		SubId:             "block-chat-priority-" + spaceId,
		Internal:          true,
		NoDepSubscription: true,
		Keys:              []string{bundle.RelationKeyId.String(), bundle.RelationKeyResolvedLayout.String()},
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyResolvedLayout,
				Condition:   model.BlockContentDataviewFilter_In,
				Value:       domain.Int64List([]model.ObjectTypeLayout{model.ObjectType_chatDerived, model.ObjectType_discussion}),
			},
		},
	}, chatPrioritySubParams)
	if err := sub.Run(); err != nil {
		log.With("spaceId", spaceId).Errorf("run chat priority subscription: %v", err)
		return nil
	}
	s.chatSubs[spaceId] = sub
	return sub
}

// ReleasePriorityIds drops the per-space chat-id subscription backing
// GetPriorityIds. The space's tree syncer calls it on close so subscriptions
// don't outlive their space (unload, deletion); a later GetPriorityIds for the
// same space lazily restarts the subscription.
func (s *Service) ReleasePriorityIds(spaceId string) {
	s.chatSubsMu.Lock()
	defer s.chatSubsMu.Unlock()
	sub, ok := s.chatSubs[spaceId]
	if !ok {
		return
	}
	delete(s.chatSubs, spaceId)
	if err := s.subscriptionService.Unsubscribe("block-chat-priority-" + spaceId); err != nil {
		log.With("spaceId", spaceId).Errorf("unsubscribe chat priority subscription: %v", err)
	}
	sub.Close()
}

func (s *Service) SpaceInstallBundledObject(
	ctx context.Context,
	spaceId string,
	sourceObjectId string,
) (id string, object *domain.Details, err error) {
	spc, err := s.spaceService.Get(ctx, spaceId)
	if err != nil {
		return "", nil, fmt.Errorf("get space: %w", err)
	}
	ids, details, err := s.objectCreator.InstallBundledObjects(ctx, spc, []string{sourceObjectId})
	if err != nil {
		return "", nil, err
	}
	if len(ids) == 0 {
		return "", nil, fmt.Errorf("failed to add object")
	}

	return ids[0], details[0], nil
}

func (s *Service) SpaceInstallBundledObjects(
	ctx context.Context,
	spaceId string,
	sourceObjectIds []string,
) (ids []string, objects []*domain.Details, err error) {
	spc, err := s.spaceService.Get(ctx, spaceId)
	if err != nil {
		return nil, nil, fmt.Errorf("get space: %w", err)
	}
	return s.objectCreator.InstallBundledObjects(ctx, spc, sourceObjectIds)
}

func (s *Service) SpaceInitChat(ctx context.Context, spaceId string, addAnalyticsId bool) error {
	spc, err := s.spaceService.Get(ctx, spaceId)
	if err != nil {
		return fmt.Errorf("get space: %w", err)
	}
	if spc.IsReadOnly() {
		return nil
	}
	if spc.IsPersonal() {
		return nil
	}

	workspaceId := spc.DerivedIDs().Workspace
	chatUk, err := domain.NewUniqueKey(coresb.SmartBlockTypeChatDerivedObject, workspaceId)
	if err != nil {
		return err
	}

	chatId, err := spc.DeriveObjectID(context.Background(), chatUk)
	if err != nil {
		return err
	}

	// cheap check if chat already exists
	if spaceChatExists, err := spc.Storage().HasTree(ctx, chatId); err != nil {
		return err
	} else if spaceChatExists {
		return nil
	}

	_, err = s.objectCreator.AddChatDerivedObject(ctx, spc, workspaceId, addAnalyticsId)
	if err != nil {
		if !errors.Is(err, treestorage.ErrTreeExists) {
			return fmt.Errorf("add chat derived object: %w", err)
		}
	}

	err = spc.DoCtx(ctx, workspaceId, func(b smartblock.SmartBlock) error {
		st := b.NewState()
		st.SetLocalDetail(bundle.RelationKeyChatId, domain.String(chatId))
		st.SetDetail(bundle.RelationKeyHasChat, domain.Bool(true))

		// space bootstrap, not a user edit: every member runs it, including plain writers
		return b.Apply(st, smartblock.NoHistory, smartblock.NoEvent, smartblock.KeepInternalFlags,
			smartblock.IgnoreNoPermissions, smartblock.NoSpaceConfigCheck)
	})
	if err != nil {
		return fmt.Errorf("apply chatId to workspace: %w", err)
	}
	return nil
}

func (s *Service) ObjectAddDiscussion(ctx context.Context, objectId string) (discussionId string, err error) {
	spaceId, err := s.resolver.ResolveSpaceID(objectId)
	if err != nil {
		return "", fmt.Errorf("resolve space: %w", err)
	}
	spc, err := s.spaceService.Get(ctx, spaceId)
	if err != nil {
		return "", fmt.Errorf("get space: %w", err)
	}
	discussionId, err = s.objectCreator.AddDiscussionDerivedObject(ctx, spc, objectId)
	if errors.Is(err, treestorage.ErrTreeExists) {
		// the tree is derived from the parent id, so it already existing
		// means an earlier attempt — this device before a crash, or another
		// device concurrently — created it; recover the id and finish the
		// link below instead of refusing every retry forever
		//
		// The derivation must match the create's exactly: createDiscussion
		// derives WITH the parent id (WithParentId → DeriveTreeObject), and
		// in a shared space the parent id is hashed into the root, so
		// DeriveObjectID — key only — would name a different tree and link
		// the parent to a discussion that does not exist.
		uk, ukErr := domain.NewUniqueKey(coresb.SmartBlockTypeDiscussionObject, objectId)
		if ukErr != nil {
			return "", fmt.Errorf("derive existing discussion key: %w", ukErr)
		}
		payload, deriveErr := spc.DeriveTreePayload(ctx, payloadcreator.PayloadDerivationParams{Key: uk, ParentId: objectId})
		if deriveErr != nil {
			return "", fmt.Errorf("derive existing discussion id: %w", deriveErr)
		}
		discussionId = payload.RootRawChange.Id
	} else if err != nil {
		return "", fmt.Errorf("add discussion derived object: %w", err)
	}

	if subErr := spc.DoCtx(ctx, discussionId, func(b smartblock.SmartBlock) error {
		storeObj, ok := b.(chatobject.StoreObject)
		if !ok {
			return fmt.Errorf("discussion is not a chat store object")
		}
		return storeObj.AddNotificationSubscriber(ctx, s.accountService.AccountID())
	}); subErr != nil {
		log.With(zap.String("discussionId", discussionId), zap.Error(subErr)).
			Warn("auto-subscribe creator to discussion")
	}

	err = spc.DoCtx(ctx, objectId, func(b smartblock.SmartBlock) error {
		st := b.NewState().StampFromCtx(ctx)
		st.SetDetail(bundle.RelationKeyDiscussionId, domain.String(discussionId))
		return b.Apply(st, smartblock.NoHistory, smartblock.NoEvent, smartblock.KeepInternalFlags)
	})
	if err != nil {
		return "", fmt.Errorf("set discussionId on parent object: %w", err)
	}
	return discussionId, nil
}

func (s *Service) SelectWorkspace(req *pb.RpcWorkspaceSelectRequest) error {
	panic("should be removed")
}

func (s *Service) GetCurrentWorkspace(req *pb.RpcWorkspaceGetCurrentRequest) (string, error) {
	panic("should be removed")
}

func (s *Service) GetAllWorkspaces(req *pb.RpcWorkspaceGetAllRequest) ([]string, error) {
	panic("should be removed")
}

func (s *Service) ObjectShareByLink(req *pb.RpcObjectShareByLinkRequest) (link string, err error) {
	panic("should be removed")
}

// DeleteArchivedObjects deletes the objects for good. ctx is the request it
// serves, read for attribution only (see deleteObjectByFullID).
func (s *Service) DeleteArchivedObjects(ctx context.Context, objectIDs []string) error {
	var (
		resultError error
		anySucceed  bool
	)
	for _, objectID := range objectIDs {
		// todo: make batched DeleteArchivedObject
		err := s.deleteArchivedObject(ctx, objectID)
		if err != nil {
			resultError = errors.Join(resultError, err)
		} else {
			anySucceed = true
		}
	}
	if resultError != nil {
		log.Warnf("failed to delete archived objects: %s", resultError)
	}
	if anySucceed {
		return nil
	}
	return resultError
}

func (s *Service) ObjectsDuplicate(ctx context.Context, ids []string) (newIds []string, err error) {
	var newId string
	var merr multierror.Error
	var anySucceed bool
	for _, id := range ids {
		if newId, err = s.ObjectDuplicate(ctx, id); err != nil {
			merr.Errors = append(merr.Errors, err)
			continue
		}
		newIds = append(newIds, newId)
		anySucceed = true
	}
	if err := merr.ErrorOrNil(); err != nil {
		log.Warnf("failed to duplicate objects: %s", err)
	}
	if anySucceed {
		return newIds, nil
	}
	return nil, merr.ErrorOrNil()
}

func (s *Service) deleteArchivedObject(ctx context.Context, id string) (err error) {
	spaceID, err := s.resolver.ResolveSpaceID(id)
	if err != nil {
		return fmt.Errorf("resolve spaceID: %w", err)
	}
	spc, err := s.spaceService.Get(context.Background(), spaceID)
	if err != nil {
		return fmt.Errorf("get space: %w", err)
	}
	if id == spc.DerivedIDs().Archive {
		return fmt.Errorf("cannot delete archive object")
	}
	// we need to do it outside of cache.Do to avoid deadlock via objectgc
	err = s.deleteObject(ctx, id)
	if err != nil {
		return fmt.Errorf("delete object: %w", err)
	}

	return cache.Do(s, spc.DerivedIDs().Archive, func(b smartblock.SmartBlock) error {
		archive, ok := b.(blockcollection.Collection)
		if !ok {
			return fmt.Errorf("unexpected archive block type: %T", b)
		}

		if exists, _ := archive.HasObject(id); exists {
			err = archive.RemoveObject(ctx, id)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) RemoveListOption(optionIds []string, checkInObjects bool) error {
	for _, id := range optionIds {
		if checkInObjects {
			err := cache.Do(s, id, func(b smartblock.SmartBlock) error {
				st := b.NewState()
				relKey := domain.RelationKey(st.Details().GetString(bundle.RelationKeyRelationKey))

				records, err := s.objectStore.SpaceIndex(b.SpaceID()).Query(database.Query{
					Filters: []database.FilterRequest{
						{
							Condition:   model.BlockContentDataviewFilter_Equal,
							RelationKey: relKey,
							Value:       domain.String(id),
						},
					},
				})
				if err != nil {
					return fmt.Errorf("query dependent objects: %w", err)
				}

				if len(records) > 0 {
					return ErrOptionUsedByOtherObjects
				}

				return nil
			})
			if err != nil {
				return fmt.Errorf("check option usage: %w", err)
			}
		}

		if err := s.DeleteObject(id); err != nil {
			return err
		}
	}

	return nil
}

// TODO: remove proxy
func (s *Service) Process() process.Service {
	return s.process
}

// TODO: remove proxy
func (s *Service) ProcessAdd(p process.Process) (err error) {
	return s.process.Add(p)
}

// TODO: remove proxy
func (s *Service) ProcessCancel(id string) (err error) {
	return s.process.Cancel(id)
}

func (s *Service) Close(_ context.Context) (err error) {
	if s.componentCtxCancel != nil {
		s.componentCtxCancel()
	}
	s.chatSubsMu.Lock()
	s.chatSubsClosed = true
	for _, sub := range s.chatSubs {
		sub.Close()
	}
	s.chatSubs = map[string]*objectsubscription.ObjectSubscription[int64]{}
	s.chatSubsMu.Unlock()
	return nil
}

func (s *Service) ResetToState(pageID string, st *state.State) (err error) {
	return cache.Do(s, pageID, func(sb smartblock.SmartBlock) error {
		return history.ResetToVersion(sb, st)
	})
}

func (s *Service) ObjectBookmarkFetch(req pb.RpcObjectBookmarkFetchRequest) (err error) {
	spaceID, err := s.resolver.ResolveSpaceID(req.ContextId)
	if err != nil {
		return fmt.Errorf("resolve spaceID: %w", err)
	}
	url, err := uri.NormalizeURI(req.Url)
	if err != nil {
		return fmt.Errorf("process uri: %w", err)
	}
	res := s.bookmark.FetchBookmarkContent(spaceID, url, false)
	go func() {
		if err := s.bookmark.UpdateObject(req.ContextId, res()); err != nil {
			log.Errorf("update bookmark object %s: %s", req.ContextId, err)
		}
	}()
	return nil
}

func (s *Service) CreateObjectFromUrl(
	ctx context.Context, req *pb.RpcObjectCreateFromUrlRequest,
) (id string, objectDetails *domain.Details, err error) {
	url, err := uri.NormalizeURI(req.Url)
	if err != nil {
		return "", nil, err
	}
	objectTypeKey, err := domain.GetTypeKeyFromRawUniqueKey(req.ObjectTypeUniqueKey)
	if err != nil {
		return "", nil, err
	}
	details := domain.NewDetailsFromProto(req.Details)
	details = s.enrichDetailsWithOrigin(details, model.ObjectOrigin_webclipper)
	createReq := objectcreator.CreateObjectRequest{
		ObjectTypeKey: objectTypeKey,
		Details:       details,
		TemplateId:    req.TemplateId,
	}
	id, objectDetails, err = s.objectCreator.CreateObject(ctx, req.SpaceId, createReq)
	if err != nil {
		return "", nil, err
	}

	res := s.bookmark.FetchBookmarkContent(req.SpaceId, url, req.AddPageContent)
	content := res()
	shouldUpdateDetails := s.updateBookmarkContentWithUserDetails(details, objectDetails, content)
	if shouldUpdateDetails {
		err = s.bookmark.UpdateObject(id, content)
		if err != nil {
			return "", nil, err
		}
	}

	if content != nil && len(content.Blocks) > 0 {
		err := s.pasteBlocks(id, content)
		if err != nil {
			return "", nil, err
		}
	}
	return id, objectDetails, nil
}

func (s *Service) pasteBlocks(id string, content *bookmark.ObjectContent) error {
	groupID := bson.NewObjectId().Hex()
	_, uploadArr, _, _, err := s.Paste(nil, pb.RpcBlockPasteRequest{
		ContextId: id,
		AnySlot:   content.Blocks,
	}, groupID)
	if err != nil {
		return err
	}
	for _, r := range uploadArr {
		r.ContextId = id
		uploadReq := UploadRequest{
			RpcBlockUploadRequest: r,
			ObjectOrigin:          objectorigin.Webclipper(),
			ImageKind:             model.ImageKind_AutomaticallyAdded,
		}
		if _, err = s.UploadBlockFile(nil, uploadReq, groupID, false); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) updateBookmarkContentWithUserDetails(userDetails, objectDetails *domain.Details, content *bookmark.ObjectContent) bool {
	shouldUpdate := false
	bookmarkRelationToValue := map[domain.RelationKey]*string{
		bundle.RelationKeyName:        &content.BookmarkContent.Title,
		bundle.RelationKeyDescription: &content.BookmarkContent.Description,
		bundle.RelationKeySource:      &content.BookmarkContent.Url,
		bundle.RelationKeyPicture:     &content.BookmarkContent.ImageHash,
		bundle.RelationKeyIconImage:   &content.BookmarkContent.FaviconHash,
	}

	for relation, valueFromBookmark := range bookmarkRelationToValue {
		// Don't change details of the object, if they are provided by client in request
		if userValue := userDetails.GetString(relation); userValue != "" {
			*valueFromBookmark = userValue
		} else {
			// if detail wasn't provided in request, we get it from bookmark and set it later in bookmark.UpdateObject
			// and add to response details
			shouldUpdate = true
			objectDetails.SetString(relation, *valueFromBookmark)
		}
	}
	return shouldUpdate
}

func (s *Service) GetLogFields() []zap.Field {
	var fields []zap.Field
	if s.predefinedObjectWasMissing {
		fields = append(fields, zap.Bool("predefined_object_was_missing", true))
	}
	return fields
}

func (s *Service) enrichDetailsWithOrigin(details *domain.Details, origin model.ObjectOrigin) *domain.Details {
	if details == nil {
		details = domain.NewDetails()
	}
	details.SetInt64(bundle.RelationKeyOrigin, int64(origin))
	return details
}

func (s *Service) SyncObjectsWithType(typeId string) error {
	spaceId, err := s.resolver.ResolveSpaceID(typeId)
	if err != nil {
		return fmt.Errorf("failed to resolve spaceId for type object: %w", err)
	}

	spc, err := s.spaceService.Get(s.componentCtx, spaceId)
	if err != nil {
		return fmt.Errorf("failed to get space: %w", err)
	}

	index := s.objectStore.SpaceIndex(spaceId)
	details, err := index.GetDetails(typeId)
	if err != nil {
		return fmt.Errorf("failed to get details of type object: %w", err)
	}

	removeDescriptionFromRecommended(typeId, details, spc)

	syncer := layout.NewSyncer(typeId, spc, index)
	newLayout := layout.NewLayoutStateFromDetails(details)
	oldLayout := newLayout.Copy()
	return syncer.SyncLayoutWithType(oldLayout, newLayout, true, true, false)
}

// removeDescriptionFromRecommended removes description relation id from recommended relations lists of type if it was added accidentally (see GO-5826)
func removeDescriptionFromRecommended(typeId string, details *domain.Details, spc clientspace.Space) {
	descriptionId, err := spc.DeriveObjectID(nil, domain.MustUniqueKey(coresb.SmartBlockTypeRelation, bundle.RelationKeyDescription.String()))
	if err != nil {
		return
	}

	detailsToSet := make([]domain.Detail, 0)
	for _, key := range []domain.RelationKey{
		bundle.RelationKeyRecommendedRelations,
		bundle.RelationKeyRecommendedFeaturedRelations,
		bundle.RelationKeyRecommendedFileRelations,
		bundle.RelationKeyRecommendedHiddenRelations,
	} {
		list := details.GetStringList(key)
		i := slice.FindPos(list, descriptionId)
		if i == -1 {
			continue
		}

		detailsToSet = append(detailsToSet, domain.Detail{
			Key:   key,
			Value: domain.StringList(slice.RemoveIndex(list, i)),
		})
	}

	if len(detailsToSet) == 0 {
		return
	}

	// nolint:errcheck
	spc.Do(typeId, func(sb smartblock.SmartBlock) error {
		if ds, ok := sb.(basic.DetailsSettable); ok {
			return ds.SetDetails(nil, detailsToSet, false)
		}
		return nil
	})
}
