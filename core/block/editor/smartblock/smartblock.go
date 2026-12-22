package smartblock

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"go.uber.org/zap"

	// nolint:misspell
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/objecttreebuilder"

	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/editor/template"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver"
	"github.com/anyproto/anytype-heart/core/block/object/objectlink"
	"github.com/anyproto/anytype-heart/core/block/objectgc"
	"github.com/anyproto/anytype-heart/core/block/restriction"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/block/source"
	"github.com/anyproto/anytype-heart/core/block/undo"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/pkg/lib/threads"
	"github.com/anyproto/anytype-heart/space/spacecore/typeprovider"
	"github.com/anyproto/anytype-heart/space/spacedomain"
	"github.com/anyproto/anytype-heart/util/anonymize"
	"github.com/anyproto/anytype-heart/util/dateutil"
	"github.com/anyproto/anytype-heart/util/internalflag"
	"github.com/anyproto/anytype-heart/util/slice"
)

type ApplyFlag int

var (
	ErrSimpleBlockNotFound                         = errors.New("simple block not found")
	ErrCantInitExistingSmartblockWithNonEmptyState = errors.New("can't init existing smartblock with non-empty state")
	ErrApplyOnEmptyTreeDisallowed                  = errors.New("apply on empty tree disallowed")
)

const (
	NoHistory ApplyFlag = iota
	NoEvent
	NoRestrictions
	NoHooks
	DoSnapshot
	KeepInternalFlags
	IgnoreNoPermissions
	NotPushChanges // Used only for read-only actions like InitObject or OpenObject
	AllowApplyWithEmptyTree
	// NoSpaceConfigCheck waives checkSpaceConfigLock for a write that is not a user edit but still
	// carries the default change type. Deliberately separate from NoRestrictions, which only means
	// "skip the block-level Edit restrictions" and is set by every details write, so gating on that
	// one would exempt the whole details path.
	NoSpaceConfigCheck
	// ShapeNewObjectLayout shapes the blocks of the state to the layout it resolves to, as on
	// creation (see convertNewObjectLayoutBlocks). Only for writes that put a whole new state in
	// place on one device: object creation, import, version restore - never for loads.
	ShapeNewObjectLayout
)

type Hook int

type ApplyInfo struct {
	State             *state.State
	ParentDetails     *domain.Details
	Events            []simple.EventMessage
	Changes           []*pb.ChangeContent
	ApplyOtherObjects bool
	// IntegrationName is the attribution of the apply the hook reports on
	// (HookAfterApply of a local Apply only): the raw name of the local-API
	// app whose request made it, "" otherwise. A hook that writes OTHER
	// objects as a consequence of this apply, inside the same request,
	// stamps those changes with it; a hook must not keep it past the call.
	IntegrationName string
}

type HookCallback func(info ApplyInfo) (err error)

const (
	HookOnNewState  Hook = iota
	HookBeforeApply      // runs before user changes will be applied, provides the state that can be changed
	HookAfterApply       // runs after changes applied from the user or externally via changeListener
	HookOnClose
	HookOnBlockClose
	HookOnStateRebuild
)

var log = logging.Logger("anytype-mw-smartblock")

func New(
	space Space,
	currentParticipantId string,
	spaceIndex spaceindex.Store,
	objectStore objectstore.ObjectStore,
	indexer Indexer,
	eventSender event.Sender,
	spaceIdResolver idresolver.Resolver,
	formatFetcher relationutils.RelationFormatFetcher,
	objectGC objectgc.ObjectGC,
) SmartBlock {
	s := &smartBlock{
		currentParticipantId: currentParticipantId,
		space:                space,
		hooks:                map[Hook][]HookCallback{},
		hooksOnce:            map[string]struct{}{},
		Locker:               &sync.Mutex{},
		sessions:             map[string]session.Context{},

		spaceIndex:      spaceIndex,
		indexer:         indexer,
		objectGC:        objectGC,
		eventSender:     eventSender,
		objectStore:     objectStore,
		spaceIdResolver: spaceIdResolver,
		formatFetcher:   formatFetcher,
		lastDepDetails:  map[string]*domain.Details{},
	}
	return s
}

type Space interface {
	Id() string
	TreeBuilder() objecttreebuilder.TreeBuilder
	DerivedIDs() threads.DerivedSmartblockIds

	GetRelationIdByKey(ctx context.Context, key domain.RelationKey) (id string, err error)
	GetTypeIdByKey(ctx context.Context, key domain.TypeKey) (id string, err error)
	DeriveObjectID(ctx context.Context, uniqueKey domain.UniqueKey) (id string, err error)

	IsPersonal() bool
	IsOneToOne() bool
	CanManageSpace() bool
	// WriteGate returns an error while this device makes no changes in the space
	WriteGate() error
	SpaceType() spacedomain.SpaceType

	Do(objectId string, apply func(sb SmartBlock) error) error
	DoLockedIfNotExists(objectID string, proc func() error) error // TODO Temporarily before rewriting favorites/archive mechanism
	TryRemove(objectId string) (bool, error)

	StoredIds() []string
	RefreshObjects(objectIds []string) (err error)
}

type SmartBlock interface {
	Tree() objecttree.ObjectTree
	Init(ctx *InitContext) (err error)
	Id() string
	SpaceID() string
	Type() smartblock.SmartBlockType
	UniqueKey() domain.UniqueKey
	Show() (obj *model.ObjectView, err error)
	RegisterSession(session.Context)
	Apply(s *state.State, flags ...ApplyFlag) error
	History() undo.History
	// TODO: GO-4284 remove
	AddRelationLinksToState(s *state.State, relationKeys ...domain.RelationKey) (err error)
	RemoveRelations(ctx session.Context, relationKeys []domain.RelationKey) (err error)
	SetVerticalAlign(ctx session.Context, align model.BlockVerticalAlign, ids ...string) error
	SetIsDeleted()
	IsDeleted() bool
	IsLocked() bool

	SendEvent(msgs []*pb.EventMessage)
	ResetToVersion(s *state.State) (err error)
	EnableLayouts()
	EnabledRelationAsDependentObjects()
	// ConvertLayoutBlocks brings blocks in line with the layout; explicit user actions only
	ConvertLayoutBlocks(s *state.State) bool
	AddHook(f HookCallback, events ...Hook)
	AddHookOnce(id string, f HookCallback, events ...Hook)
	CheckSubscriptions() (changed bool)
	GetDocInfo() DocInfo
	Restrictions() restriction.Restrictions
	MemberPolicy() restriction.MemberPolicy
	ObjectClose(ctx session.Context)
	ObjectCloseAllSessions()

	Space() Space

	StateAppend(func(d state.Doc) (s *state.State, changes []*pb.ChangeContent, err error)) error
	StateRebuild(d state.Doc) (err error)

	ocache.Object
	state.Doc
	sync.Locker
	SetLocker(locker Locker)
}

type DocInfo struct {
	Id      string
	Space   Space
	Links   []string
	Heads   []string
	Creator string
	Type    domain.TypeKey
	Details *domain.Details

	SmartblockType smartblock.SmartBlockType

	// OutgoingLinks contains detailed information about links from this object
	OutgoingLinks []OutgoingLink
}

// OutgoingLink represents a link from this object to another object
type OutgoingLink struct {
	TargetID      string // ID of the target object
	SourceBlockID string // Block ID where the link originates (empty for relation links)
	RelationKey   string // Relation key (empty for block links)
}

// TODO Maybe create constructor? Don't want to forget required fields
type InitContext struct {
	IsNewObject                  bool
	Source                       source.Source
	ObjectTypeKeys               []domain.TypeKey
	RelationKeys                 []domain.RelationKey
	RequiredInternalRelationKeys []domain.RelationKey // bundled relations that MUST be present in the state
	State                        *state.State
	Relations                    []*model.Relation
	ObjectStore                  objectstore.ObjectStore
	SpaceID                      string
	BuildOpts                    source.BuildOptions
	Ctx                          context.Context
	Doc                          state.Doc
}

type linkSource interface {
	FillSmartIds(ids []string) []string
	HasSmartIds() bool
}

type Locker interface {
	TryLock() bool
	sync.Locker
}

type Indexer interface {
	Index(info DocInfo, options ...IndexOption) error
	app.ComponentRunnable
}

type smartBlock struct {
	state.Doc
	objecttree.ObjectTree
	Locker
	currentParticipantId string
	depIds               []string // slice must be sorted
	sessions             map[string]session.Context
	undo                 undo.History
	source               source.Source
	lastDepDetails       map[string]*domain.Details
	restrictions         restriction.Restrictions
	treeCreatorOnce      sync.Once
	treeCreatorId        string
	isDeleted            bool
	enableLayouts        bool

	includeRelationObjectsAsDependents bool // used by some clients

	hooks     map[Hook][]HookCallback
	hooksOnce map[string]struct{}

	recordsSub      database.Subscription
	closeRecordsSub func()

	space Space

	// Deps
	spaceIndex      spaceindex.Store
	objectStore     objectstore.ObjectStore
	indexer         Indexer
	eventSender     event.Sender
	spaceIdResolver idresolver.Resolver
	formatFetcher   relationutils.RelationFormatFetcher
	objectGC        objectgc.ObjectGC
}

func (sb *smartBlock) SetLocker(locker Locker) {
	sb.Locker = locker
}

func (sb *smartBlock) Tree() objecttree.ObjectTree {
	return sb.ObjectTree
}

func (sb *smartBlock) Id() string {
	return sb.source.Id()
}

func (sb *smartBlock) SpaceID() string {
	return sb.source.SpaceID()
}

func (sb *smartBlock) Space() Space {
	return sb.space
}

// UniqueKey returns the unique key for types that support it. For example, object types, relations and relation options
func (sb *smartBlock) UniqueKey() domain.UniqueKey {
	uk, _ := domain.NewUniqueKey(sb.Type(), sb.Doc.UniqueKeyInternal())
	return uk
}

func (sb *smartBlock) GetAndUnsetFileKeys() (keys []pb.ChangeFileKeys) {
	keys2 := sb.source.GetFileKeysSnapshot()
	for _, key := range keys2 {
		if key == nil {
			continue
		}
		keys = append(keys, pb.ChangeFileKeys{
			Hash: key.Hash,
			Keys: key.Keys,
		})
	}
	return
}

func (sb *smartBlock) Type() smartblock.SmartBlockType {
	return sb.source.Type()
}

func (sb *smartBlock) ObjectTypeID() string {
	return sb.Doc.LocalDetails().GetString(bundle.RelationKeyType)
}

func (sb *smartBlock) Init(ctx *InitContext) (err error) {
	ctx.RequiredInternalRelationKeys = append(ctx.RequiredInternalRelationKeys, bundle.RequiredInternalRelations...)
	sb.Doc = ctx.Doc

	sb.source = ctx.Source
	if provider, ok := sb.source.(source.ObjectTreeProvider); ok {
		sb.ObjectTree = provider.Tree()
	}
	sb.undo = undo.NewHistory(0)
	sb.restrictions = restriction.GetRestrictions(sb)
	if hasIdentityDetails(sb.Type()) {
		// registered here rather than in the Page/ObjectType editors so that it holds for every
		// writer reaching Apply, including the ones that never go through an editor method
		sb.AddHook(sb.preserveIdentityDetails, HookBeforeApply)
	}
	if ctx.State != nil {
		// need to store file keys in case we have some new files in the state
		sb.storeFileKeys(ctx.State)
	}
	sb.Doc.BlocksInit(sb.Doc.(simple.DetailsService))

	if ctx.State == nil {
		ctx.State = sb.NewState()
		sb.storeFileKeys(sb.Doc)
	} else {
		if !sb.Doc.(*state.State).IsEmpty(true) {
			return ErrCantInitExistingSmartblockWithNonEmptyState
		}
		ctx.State.SetParent(sb.Doc.(*state.State))
	}

	// TODO: GO-4284 remove
	injectRequiredRelationLinks := func(s *state.State) {
		s.AddBundledRelationLinks(bundle.RequiredInternalRelations...)
		s.AddBundledRelationLinks(ctx.RequiredInternalRelationKeys...)
	}
	injectRequiredRelationLinks(ctx.State)
	injectRequiredRelationLinks(ctx.State.ParentState())

	// TODO: GO-4284 remove
	if err = sb.AddRelationLinksToState(ctx.State, ctx.RelationKeys...); err != nil {
		return
	}
	// Add bundled relations
	var relKeys []domain.RelationKey
	for k, _ := range ctx.State.Details().Iterate() {
		if bundle.HasRelation(k) {
			relKeys = append(relKeys, k)
		}
	}
	ctx.State.AddBundledRelationLinks(relKeys...)
	if ctx.IsNewObject && ctx.State != nil {
		source.NewSubObjectsAndProfileLinksMigration(sb.Type(), sb.space, sb.currentParticipantId, sb.spaceIndex, sb.formatFetcher).Migrate(ctx.State)
		// Creation provenance (APIV2_OBJECT_DELETE.md §11.4): when the request
		// ctx carries an API session's raw app name, stamp it on the
		// CREATION state — the creating Apply copies it onto the first
		// content change (source.PushChangeParams.IntegrationName), which is
		// what the DELETE ownership check later reads. Only a NEW object's
		// init is stamped from InitContext.Ctx: the init apply of an existing
		// object (load-time migrations) is heart's own work even when an API
		// request happened to load the object, and stays unstamped. The value
		// is per-apply by construction (state.State does not propagate it);
		// later edits are stamped on their own, from the request that makes
		// them (docs/ApiChangeAttribution.md).
		if name := domain.IntegrationNameFromCtx(ctx.Ctx); name != "" {
			ctx.State.SetIntegrationName(name)
		}
		// lastModifiedVia is derived from changes only; a creation state
		// (an API document, an import, a template, copied details) cannot
		// bring one: the generic detail setters skip the key, and the
		// creating Apply drops whatever else wrote it. It follows
		// lastModifiedBy: a created object has none until someone edits it —
		// the creation's own attribution is on the creating change and in
		// version history.
	}

	if err = sb.injectLocalDetails(ctx.State); err != nil {
		return
	}
	sb.injectDerivedDetails(ctx.State, sb.SpaceID(), sb.Type())
	oldLayout, newLayout, layoutIsKnown := sb.resolveLayout(ctx.State)
	if ctx.IsNewObject && layoutIsKnown {
		convertNewObjectLayoutBlocks(ctx.State, oldLayout, newLayout)
	}

	sb.AddHook(sb.sendObjectCloseEvent, HookOnClose, HookOnBlockClose)
	return
}

func (sb *smartBlock) sendObjectCloseEvent(_ ApplyInfo) error {
	sb.sendEvent(&pb.Event{
		ContextId: sb.Id(),
		Messages: []*pb.EventMessage{
			event.NewMessage(sb.SpaceID(), &pb.EventMessageValueOfObjectClose{
				ObjectClose: &pb.EventObjectClose{
					Id: sb.Id(),
				}}),
		}})
	return nil
}

// updateRestrictions refetch restrictions from restriction service and update them in the smartblock
func (sb *smartBlock) updateRestrictions() {
	r := restriction.GetRestrictions(sb)
	if sb.restrictions.Equal(r) {
		return
	}
	sb.restrictions = r
	sb.SendEvent([]*pb.EventMessage{
		event.NewMessage(sb.SpaceID(), &pb.EventMessageValueOfObjectRestrictionsSet{
			ObjectRestrictionsSet: &pb.EventObjectRestrictionsSet{Id: sb.Id(), Restrictions: r.Proto()},
		}),
	})
}

func (sb *smartBlock) SetIsDeleted() {
	sb.isDeleted = true
}

func (sb *smartBlock) IsDeleted() bool {
	return sb.isDeleted
}

func (sb *smartBlock) sendEvent(e *pb.Event) {
	for _, s := range sb.sessions {
		sb.eventSender.SendToSession(s.ID(), e)
	}
}

func (sb *smartBlock) SendEvent(msgs []*pb.EventMessage) {
	sb.sendEvent(&pb.Event{
		Messages:  msgs,
		ContextId: sb.Id(),
	})
}

func (sb *smartBlock) Restrictions() restriction.Restrictions {
	return sb.restrictions
}

// treeCreator is the participant id of the account that SIGNED this object's tree root, or "" when
// the root carries no identity: derived trees in shared spaces are built by DeriveTree, which emits
// an unsigned root, and non-tree sources have no header at all.
//
// Deliberately not read from the creator detail. That detail is derived, so it lives in LOCAL
// details, and nothing on the details write path rejects a write to it - ObjectSetDetails can point
// it at another participant and injectCreationInfo will keep the forged value on every later load.
// The root header is signed and the object id is its hash, so it cannot be restated.
func (sb *smartBlock) treeCreator() string {
	sb.treeCreatorOnce.Do(func() {
		if sb.ObjectTree == nil {
			return
		}
		header := sb.ObjectTree.UnmarshalledHeader()
		if header == nil || header.Identity == nil {
			return
		}
		sb.treeCreatorId = domain.NewParticipantId(sb.SpaceID(), header.Identity.Account())
	})
	return sb.treeCreatorId
}

// checkSpaceConfigLock refuses a user change to space configuration - the workspace, the widgets,
// the space chat, and the system types and properties - from an account that is neither the space
// owner nor an admin.
//
// It sits in Apply rather than in the RPC handlers because the write paths are far too many to
// guard one by one: Restrictions_Blocks is checked at five call sites and silently ignored by block
// deletion, every widget RPC and all of stext, and Restrictions_Details is checked at none. Apply
// is the one place every write to a tree passes through, so it also covers the RPCs added next.
//
// Inside pushChange specifically, so it only ever sees a write that would reach the tree. Apply is
// called constantly with nothing to say - object init, migrations that find nothing to migrate,
// local-details-only writes, reconcilers that decide no reconciling is needed - and all of those
// return before pushChange. Refusing them would turn a harmless no-op into an error on paths like
// Workspaces.Init. It also puts this refusal in the same place as the reader's
// ErrInsufficientPermissions, which PushChange already raises from here.
//
// The change type is what keeps this safe for the automated writers. Every one of them stamps its
// own type - SystemObjectReviserMigration, ApiObjectKeyBackfill, LayoutSync, ObjectInit,
// ObjectReinstall, OrderOperation - so a reviser pass or a migration on a plain member's device is
// untouched, while anything reaching an object through an editor is refused. The few internal
// writers that carry the default change type opt out with NoSpaceConfigCheck.
func (sb *smartBlock) checkSpaceConfigLock(changeType domain.ChangeType) error {
	if changeType != domain.ChangeTypeUserChange {
		return nil
	}
	policy := sb.MemberPolicy()
	if !policy.LockSpaceConfig || !restriction.IsSpaceConfigObject(sb, policy) {
		return nil
	}
	return fmt.Errorf("%w: space configuration can only be changed by the space owner or an admin", restriction.ErrRestricted)
}

// MemberPolicy reports what the space ACL says about the caller for this object. The owner, admins
// and both members of a one-to-one space get the zero value, which adds no restrictions at all.
func (sb *smartBlock) MemberPolicy() restriction.MemberPolicy {
	if sb.space == nil || sb.space.CanManageSpace() {
		return restriction.MemberPolicy{}
	}
	creator := sb.treeCreator()
	return restriction.MemberPolicy{
		LockSpaceConfig:   true,
		LockForeignDelete: creator != "" && creator != sb.currentParticipantId,
		WorkspaceId:       sb.space.DerivedIDs().Workspace,
	}
}

func (sb *smartBlock) Show() (*model.ObjectView, error) {
	sb.updateRestrictions()

	details, err := sb.fetchMeta()
	if err != nil {
		return nil, err
	}

	undo, redo := sb.History().Counters()

	// todo: sb.Relations() makes extra query to read objectType which we already have here
	// the problem is that we can have an extra object type of the set in the objectTypes so we can't reuse it
	return &model.ObjectView{
		RootId:       sb.RootId(),
		Type:         sb.Type().ToProto(),
		Blocks:       sb.Blocks(),
		Details:      details,
		Restrictions: sb.restrictions.Proto(),
		History: &model.ObjectViewHistorySize{
			Undo: undo,
			Redo: redo,
		},
	}, nil
}

func (sb *smartBlock) fetchMeta() (details []*model.ObjectViewDetailsSet, err error) {
	if sb.closeRecordsSub != nil {
		sb.closeRecordsSub()
		sb.closeRecordsSub = nil
	}

	depIds := sb.dependentSmartIds(sb.includeRelationObjectsAsDependents, true, true)
	sb.setDependentIDs(depIds)

	perSpace := sb.partitionIdsBySpace(sb.depIds)

	recordsCh := make(chan *domain.Details, 10)
	sb.recordsSub = database.NewSubscription(nil, recordsCh)

	var records []database.Record
	closers := make([]func(), 0, len(perSpace))

	for spaceId, perSpaceDepIds := range perSpace {
		spaceIndex := sb.objectStore.SpaceIndex(spaceId)

		recs, closeRecordsSub, err := spaceIndex.QueryByIdsAndSubscribeForChanges(perSpaceDepIds, sb.recordsSub)
		if err != nil {
			for _, closer := range closers {
				closer()
			}
			// datastore unavailable, cancel the subscription
			sb.recordsSub.Close()
			sb.closeRecordsSub = nil
			return nil, fmt.Errorf("subscribe: %w", err)
		}

		closers = append(closers, closeRecordsSub)
		records = append(records, recs...)
	}
	sb.closeRecordsSub = func() {
		for _, closer := range closers {
			closer()
		}
	}

	details = make([]*model.ObjectViewDetailsSet, 0, len(records)+1)

	// add self details
	details = append(details, &model.ObjectViewDetailsSet{
		Id:      sb.Id(),
		Details: sb.CombinedDetails().ToProto(),
	})

	for _, rec := range records {
		recId := rec.Details.GetString(bundle.RelationKeyId)
		recDetails := rec.Details
		if recId != sb.Id() {
			// strip dependents only; a self-reference (rare) keeps full details,
			// matching the self entry added above and the onMetaChange self branch
			recDetails = rec.Details.CopyWithoutKeys(bundle.DefaultStrippedKeys...)
		}
		details = append(details, &model.ObjectViewDetailsSet{
			Id:      recId,
			Details: recDetails.ToProto(),
		})
	}
	go sb.metaListener(recordsCh)
	return
}

func (sb *smartBlock) partitionIdsBySpace(ids []string) map[string][]string {
	perSpace := map[string][]string{}
	for _, id := range ids {
		if dateObject, parseErr := dateutil.BuildDateObjectFromId(id); parseErr == nil {
			perSpace[sb.space.Id()] = append(perSpace[sb.space.Id()], dateObject.Id())
			continue
		}

		spaceId, err := sb.spaceIdResolver.ResolveSpaceID(id)
		if errors.Is(err, domain.ErrObjectNotFound) {
			perSpace[sb.space.Id()] = append(perSpace[sb.space.Id()], id)
			continue
		}

		if err != nil {
			perSpace[sb.space.Id()] = append(perSpace[sb.space.Id()], id)
			log.With("id", id).Warn("resolve space id", zap.Error(err))
			continue
		}
		perSpace[spaceId] = append(perSpace[spaceId], id)
	}
	return perSpace
}

func (sb *smartBlock) Lock() {
	sb.Locker.Lock()
}

func (sb *smartBlock) TryLock() bool {
	return sb.Locker.TryLock()
}

func (sb *smartBlock) Unlock() {
	sb.Locker.Unlock()
}

func (sb *smartBlock) metaListener(ch chan *domain.Details) {
	for {
		rec, ok := <-ch
		if !ok {
			return
		}
		sb.Lock()
		sb.onMetaChange(rec)
		sb.Unlock()
	}
}

func (sb *smartBlock) onMetaChange(details *domain.Details) {
	if details == nil {
		return
	}
	id := details.GetString(bundle.RelationKeyId)
	if id != sb.Id() {
		// dependents never carry strip-by-default keys (sync/usage churn);
		// strip before diffing/storing so a later change to those keys produces
		// an empty diff and no event for the client
		details = details.CopyWithoutKeys(bundle.DefaultStrippedKeys...)
	}
	var msgs []*pb.EventMessage
	if v, exists := sb.lastDepDetails[id]; exists {
		diff, keysToUnset := domain.StructDiff(v, details)
		if id == sb.Id() {
			// if we've got update for ourselves, we are only interested in local-only details, because the rest details changes will be appended when applying records in the current sb
			diff = diff.CopyOnlyKeys(bundle.LocalRelationsKeys...)
		}

		msgs = append(msgs, state.StructDiffIntoEvents(sb.SpaceID(), id, diff, keysToUnset)...)
	} else {
		msgs = append(msgs, event.NewMessage(sb.SpaceID(), &pb.EventMessageValueOfObjectDetailsSet{
			ObjectDetailsSet: &pb.EventObjectDetailsSet{
				Id:      id,
				Details: details.ToProto(),
			},
		}))
	}
	sb.lastDepDetails[id] = details

	if len(msgs) == 0 {
		return
	}

	sb.sendEvent(&pb.Event{
		Messages:  msgs,
		ContextId: sb.Id(),
	})
}

// dependentSmartIds returns list of dependent objects in this order: Simple blocks(Link, mentions in Text), Relations. Both of them are returned in the order of original blocks/relations
func (sb *smartBlock) dependentSmartIds(includeRelations, includeObjTypes, includeCreatorModifier bool) (ids []string) {
	return objectlink.DependentObjectIDs(sb.Doc.(*state.State), sb.Space(), sb.formatFetcher, objectlink.Flags{
		Blocks:                   true,
		Details:                  true,
		Relations:                includeRelations,
		Types:                    includeObjTypes,
		CreatorModifierWorkspace: includeCreatorModifier,
	})
}

func (sb *smartBlock) RegisterSession(ctx session.Context) {
	sb.sessions[ctx.ID()] = ctx
}

func (sb *smartBlock) IsLocked() bool {
	var activeCount int
	for _, s := range sb.sessions {
		if sb.eventSender.IsActive(s.ID()) {
			activeCount++
		}
	}
	return activeCount > 0
}

func (sb *smartBlock) EnableLayouts() {
	sb.enableLayouts = true
}

func (sb *smartBlock) IsLayoutsEnabled() bool {
	return sb.enableLayouts
}

func (sb *smartBlock) EnabledRelationAsDependentObjects() {
	sb.includeRelationObjectsAsDependents = true
}

func (sb *smartBlock) Apply(s *state.State, flags ...ApplyFlag) (err error) {
	if sb.IsDeleted() {
		return domain.ErrObjectIsDeleted
	}
	var (
		sendEvent               = true
		addHistory              = true
		doSnapshot              = false
		checkRestrictions       = true
		hooks                   = true
		keepInternalFlags       = false
		ignoreNoPermissions     = false
		notPushChanges          = false
		allowApplyWithEmptyTree = false
		noSpaceConfigCheck      = false
		shapeNewObjectLayout    = false
	)
	for _, f := range flags {
		switch f {
		case NoEvent:
			sendEvent = false
		case NoHistory:
			addHistory = false
		case DoSnapshot:
			doSnapshot = true
		case NoRestrictions:
			checkRestrictions = false
		case NoHooks:
			hooks = false
		case KeepInternalFlags:
			keepInternalFlags = true
		case IgnoreNoPermissions:
			ignoreNoPermissions = true
		case NotPushChanges:
			notPushChanges = true
		case AllowApplyWithEmptyTree:
			allowApplyWithEmptyTree = true
		case NoSpaceConfigCheck:
			noSpaceConfigCheck = true
		case ShapeNewObjectLayout:
			shapeNewObjectLayout = true
		}
	}
	if sb.ObjectTree != nil &&
		len(sb.ObjectTree.Heads()) == 1 &&
		sb.ObjectTree.Heads()[0] == sb.ObjectTree.Id() &&
		!allowApplyWithEmptyTree &&
		!sb.Type().IsStoreBacked() {
		// protection for applying migrations on empty tree
		log.With("sbType", sb.Type().String(), "objectId", sb.Id()).Warnf("apply on empty tree discarded")
		return ErrApplyOnEmptyTreeDisallowed
	}

	// Capture current links before applying changes (for GC)
	var linksBefore []string
	if parent := s.ParentState(); parent != nil {
		linksBefore = parent.LocalDetails().GetStringList(bundle.RelationKeyLinks)
	}

	// Inject derived details to make sure we have consistent state.
	// For example, we have to set ObjectTypeID into Type relation according to ObjectTypeKey from the state
	sb.injectDerivedDetails(s, sb.SpaceID(), sb.Type())
	oldLayout, newLayout, layoutIsKnown := sb.resolveLayout(s)
	if shapeNewObjectLayout && layoutIsKnown {
		convertNewObjectLayoutBlocks(s, oldLayout, newLayout)
	}

	if hooks {
		if err = sb.execHooks(HookBeforeApply, ApplyInfo{State: s}); err != nil {
			return nil
		}
	}
	if checkRestrictions && s.ParentState() != nil {
		if err = s.ParentState().CheckRestrictions(); err != nil {
			return
		}
	}

	var lastModified = time.Now()
	if s.ParentState() != nil && s.ParentState().IsTheHeaderChange() {
		// for the first change allow to set the last modified date from the state
		// this used for the object imports
		lastModifiedFromState := s.LocalDetails().GetInt64(bundle.RelationKeyLastModifiedDate)
		if lastModifiedFromState > 0 {
			lastModified = time.Unix(lastModifiedFromState, 0)
		}

		if existingCreatedDate := s.LocalDetails().GetInt64(bundle.RelationKeyCreatedDate); existingCreatedDate == 0 || existingCreatedDate > lastModified.Unix() {
			// this can happen if we don't have creation date in the root change
			s.SetLocalDetail(bundle.RelationKeyCreatedDate, domain.Int64(lastModified.Unix()))
		}
	}

	if !keepInternalFlags {
		removeInternalFlags(s)
	}

	var (
		migrationVersionUpdated = true
		parent                  = s.ParentState()
		changeType              = s.GetChangeType()
		// captured from the INCOMING state before ApplyState merges it away:
		// the doc state never carries the integration name, so only an apply
		// whose own state was stamped — explicitly, or by the session context
		// of the local-API request it was created for — pushes it
		// (docs/ApiChangeAttribution.md). Taking CONSUMES the explicit stamp
		// (review F6): one stamped push per stamped state is a structural
		// guarantee, not a caller invariant — without it the state object
		// keeps the name after it becomes the doc, and applying the same
		// stamped state twice pushes the value twice.
		integrationName = s.TakeIntegrationName()
	)

	if parent != nil {
		migrationVersionUpdated = s.MigrationVersion() != parent.MigrationVersion()
	}

	// lastModifiedVia is derived, never written by content: whatever path
	// built the applied state (a details RPC, an API op, a whole-document
	// write, a creation state), a value no derivation put there is replaced
	// by the document's. The setters refuse the key with an error of their
	// own; this is the one place none of them can bypass.
	s.EnforceLastModifiedVia()

	msgs, act, err := state.ApplyState(sb.SpaceID(), s, sb.enableLayouts)
	if err != nil {
		return
	}
	// we may have layout changed, so we need to update restrictions
	sb.updateRestrictions()
	sb.setRestrictionsDetail(s)

	st := sb.Doc.(*state.State)

	if sendEvent {
		events := msgsToEvents(msgs)
		if ctx := s.Context(); ctx != nil {
			// TODO: sessionContext.SetMessages replaces (not appends), so a second Apply
			// against a different smartblock under the same sctx silently drops the first
			// smartblock's events. The response slot can only carry events for one smartblock,
			// but today we let the second writer win. Decide on the right behavior (route the
			// mismatched writer through sb.sendEvent, or model multi-smartblock responses
			// explicitly) and remove this warning. See GO-7152.
			if prevId := ctx.ObjectID(); prevId != "" && prevId != sb.Id() {
				log.With("prevSmartBlockId", prevId, "smartBlockId", sb.Id()).
					Warnf("session context already holds events for a different smartblock; previous events will be discarded")
			}
			ctx.SetMessages(sb.Id(), events)
		} else {
			sb.sendEvent(&pb.Event{
				Messages:  events,
				ContextId: sb.RootId(),
			})
		}
	}

	changes := st.GetChanges()
	var changeId string
	if len(changes) == 0 && !migrationVersionUpdated {
		if hasDetailsMsgs(msgs) {
			// means we have only local details changed, so lets index but skip full text
			sb.runIndexer(st, SkipFullTextIfHeadsNotChanged)
		} else {
			// we may skip indexing in case we are sure that we have previously indexed the same version of object
			sb.runIndexer(st, SkipIfHeadsNotChanged)
		}
		return nil
	}
	pushChange := func() error {
		if notPushChanges {
			return nil
		}
		if !noSpaceConfigCheck {
			if err := sb.checkSpaceConfigLock(changeType); err != nil {
				return err
			}
		}
		if !sb.source.ReadOnly() && changeType == domain.ChangeTypeUserChange {
			// We can set details directly in object's state, they'll be indexed correctly.
			// The app goes in with the author, from the same change: set when this change is
			// made for a local-API request, REMOVED when it is not. Store-backed objects (chats)
			// never show it: their details live in a store whose replay derives no author, so
			// the name would be there until reopen and on no other device.
			via := integrationName
			if sb.Type().IsStoreBacked() {
				via = ""
			}
			st.SetLastModified(state.LastModified{
				Timestamp:       lastModified.Unix(),
				By:              sb.currentParticipantId,
				IntegrationName: via,
			})
		}
		fileDetailsKeys := st.FileRelationKeys(sb.formatFetcher)
		var fileDetailsKeysFiltered []domain.RelationKey
		for _, ch := range changes {
			if ds := ch.GetDetailsSet(); ds != nil {
				if slice.FindPos(fileDetailsKeys, domain.RelationKey(ds.Key)) != -1 {
					fileDetailsKeysFiltered = append(fileDetailsKeysFiltered, domain.RelationKey(ds.Key))
				}
			}
		}
		pushChangeParams := source.PushChangeParams{
			Time:              lastModified,
			State:             st,
			Changes:           changes,
			FileChangedHashes: getChangedFileHashes(s, fileDetailsKeysFiltered, act),
			DoSnapshot:        doSnapshot,
			ChangeType:        changeType,
			IntegrationName:   integrationName,
		}
		changeId, err = sb.source.PushChange(pushChangeParams)
		// For read-only mode
		if errors.Is(err, list.ErrInsufficientPermissions) && ignoreNoPermissions {
			return nil
		}
		if err != nil {
			return err
		}

		if changeId != "" {
			sb.Doc.(*state.State).SetChangeId(changeId)
		}
		return nil
	}

	if !act.IsEmpty() {
		if len(changes) == 0 && !doSnapshot {
			log.With("sbType", sb.Type().String()).Errorf("apply 0 changes %s: %v", st.RootId(), anonymize.Events(msgsToEvents(msgs)))
		}
		err = pushChange()
		if err != nil {
			return err
		}
		if sb.undo != nil && addHistory {
			if !sb.source.ReadOnly() {
				act.Group = s.GroupId()
				sb.undo.Add(act)
			}
		}
	} else if hasChangesToPush(changes) || migrationVersionUpdated { // TODO: change to len(changes) > 0
		// log.Errorf("sb apply %s: store changes %s", sb.Id(), pbtypes.Sprint(&pb.Change{Content: changes}))
		err = pushChange()
		if err != nil {
			return err
		}
	}

	if changeId == "" && len(msgs) == 0 {
		// means we probably don't have any actual change being made
		// in case the heads are not changed, we may skip indexing
		sb.runIndexer(st, SkipIfHeadsNotChanged)
	} else {
		sb.runIndexer(st)
	}

	if sb.hasDepIds(&act) {
		sb.CheckSubscriptions()
	}

	// Check for file GC after successful apply.
	// Note: do NOT guard on len(linksBefore) > 0 — undo can add links from an empty state
	// (linksBefore == []) and we must still detect those additions to restore archived files.
	if parent := s.ParentState(); parent != nil {
		linksAfter := st.LocalDetails().GetStringList(bundle.RelationKeyLinks)
		sctx := s.Context() // capture before goroutines; session.Context is immutable

		addedLinks := getAddedLinks(linksBefore, linksAfter)

		// Restore archived files whose links were re-added (e.g. via undo).
		if len(addedLinks) > 0 {
			// A fresh child context isolates accumulated events so they can be
			// pushed to the originating session once restore finishes, avoiding
			// a data race with the RPC handler reading ctx.GetResponseEvent().
			var restoreSctx session.Context
			if sctx != nil {
				restoreSctx = session.NewChildContext(sctx)
			}
			go func() {
				sb.restoreObjectsOnLinksAdded(restoreSctx, sb.SpaceID(), sb.Id(), addedLinks)
				if restoreSctx != nil && restoreSctx.ID() != "" {
					if msgs := restoreSctx.GetMessages(); len(msgs) > 0 {
						sb.eventSender.SendToSession(restoreSctx.ID(), &pb.Event{
							Messages:  msgs,
							ContextId: sb.Id(),
						})
					}
				}
			}()
		}

		removedLinks := getRemovedLinks(linksBefore, linksAfter)
		if len(removedLinks) > 0 {
			// Perform file GC asynchronously to not block the Apply and avoid
			// potential deadlock: Apply holds sb.Lock; GC needs archive.Lock; the
			// archive's own Apply can need sb.Lock via checkArchivedRestriction.
			// A fresh child context isolates accumulated events so they can be
			// pushed to the originating session once GC finishes.
			var gcSctx session.Context
			if sctx != nil {
				gcSctx = session.NewChildContext(sctx)
			}
			go func() {
				sb.performGCOnLinksRemoval(gcSctx, sb.SpaceID(), sb.Id(), removedLinks)
				if gcSctx != nil && gcSctx.ID() != "" {
					if msgs := gcSctx.GetMessages(); len(msgs) > 0 {
						sb.eventSender.SendToSession(gcSctx.ID(), &pb.Event{
							Messages:  msgs,
							ContextId: sb.Id(),
						})
					}
				}
			}()
		}
	}
	if hooks {
		var parentDetails *domain.Details
		if act.Details != nil {
			parentDetails = act.Details.Before
		}
		if e := sb.execHooks(HookAfterApply, ApplyInfo{
			State:         sb.Doc.(*state.State),
			ParentDetails: parentDetails,
			Events:        msgs,
			Changes:       changes,
			// only a user's own edit, or its undo/redo, cascades to other objects: migrations,
			// object init and layout syncs run on every device and must not each rewrite the
			// objects of a type
			ApplyOtherObjects: changeType == domain.ChangeTypeUserChange || changeType == domain.ChangeTypeHistoryOperation,
			IntegrationName:   integrationName,
		}); e != nil {
			log.With("objectID", sb.Id()).Warnf("after apply execHooks error: %v", e)
		}
	}

	return
}

// InitApplyFlags are the flags ObjectFactory.InitObject applies an object's
// init state with.
//
// NoSpaceConfigCheck: init is our own code, and its writes must never be able
// to fail object loading - this Apply's error is returned straight to the
// caller. The state also carries ChangeTypeObjectInit, so the guard would
// pass anyway; the flag says so explicitly rather than leaving object loading
// resting on an enum value someone may repurpose.
//
// AllowApplyWithEmptyTree is given to a NEW object's init only, and this is
// the one place that gives it: the creating apply is therefore the only
// apply that can write a root-only tree, i.e. the only one that can produce
// a tree's first change. The API's permanent-delete ownership rule reads
// that change and depends on this (docs/ApiChangeAttribution.md).
func InitApplyFlags(isNewObject bool) []ApplyFlag {
	flags := []ApplyFlag{NoHistory, NoEvent, NoRestrictions, KeepInternalFlags, IgnoreNoPermissions, NoSpaceConfigCheck}
	if isNewObject {
		// the creation migration may only now have given the object its type, and so its layout
		flags = append(flags, AllowApplyWithEmptyTree, ShapeNewObjectLayout)
	}
	return flags
}

func (sb *smartBlock) ResetToVersion(s *state.State) (err error) {
	source.NewSubObjectsAndProfileLinksMigration(sb.Type(), sb.space, sb.currentParticipantId, sb.spaceIndex, sb.formatFetcher).Migrate(s)
	// Ensure bundled relation links are present for all bundled detail keys.
	// Without this, imported states may lack relation links for details like setOf,
	// producing a RelationRemove change that wipes the detail on replay (GO-7217).
	var relKeys []domain.RelationKey
	for k := range s.Details().Iterate() {
		if bundle.HasRelation(k) {
			relKeys = append(relKeys, k)
		}
	}
	s.AddBundledRelationLinks(relKeys...)
	s.SetParent(sb.Doc.(*state.State))
	sb.storeFileKeys(s)
	sb.injectLocalDetails(s)
	if err = sb.Apply(s, NoHistory, DoSnapshot, NoRestrictions, ShapeNewObjectLayout); err != nil {
		return
	}
	if sb.undo != nil {
		sb.undo.Reset()
	}
	return
}

func (sb *smartBlock) CheckSubscriptions() (changed bool) {
	depIDs := sb.dependentSmartIds(sb.includeRelationObjectsAsDependents, true, true)
	changed = sb.setDependentIDs(depIDs)

	if sb.recordsSub == nil {
		return true
	}
	newIDs := sb.recordsSub.Subscribe(sb.depIds)

	perSpace := sb.partitionIdsBySpace(newIDs)

	for spaceId, ids := range perSpace {
		spaceIndex := sb.objectStore.SpaceIndex(spaceId)
		records, err := spaceIndex.QueryByIds(ids)
		if err != nil {
			log.Errorf("queryById error: %v", err)
		}
		for _, rec := range records {
			sb.onMetaChange(rec.Details)
		}
	}

	return true
}

func (sb *smartBlock) setDependentIDs(depIDs []string) (changed bool) {
	sort.Strings(depIDs)
	if slice.SortedEquals(sb.depIds, depIDs) {
		return false
	}
	// TODO Use algo for sorted strings
	removed, _ := slice.DifferenceRemovedAdded(sb.depIds, depIDs)
	for _, id := range removed {
		delete(sb.lastDepDetails, id)
	}
	sb.depIds = depIDs
	return true
}

func (sb *smartBlock) NewState() *state.State {
	s := sb.Doc.NewState().SetNoObjectType(sb.Type() == smartblock.SmartBlockTypeArchive)
	sb.execHooks(HookOnNewState, ApplyInfo{State: s})
	return s
}

func (sb *smartBlock) NewStateCtx(ctx session.Context) *state.State {
	s := sb.Doc.NewStateCtx(ctx).SetNoObjectType(sb.Type() == smartblock.SmartBlockTypeArchive)
	sb.execHooks(HookOnNewState, ApplyInfo{State: s})
	return s
}

func (sb *smartBlock) History() undo.History {
	return sb.undo
}

// TODO: GO-4284 remove
func (sb *smartBlock) AddRelationLinksToState(s *state.State, relationKeys ...domain.RelationKey) (err error) {
	if len(relationKeys) == 0 {
		return
	}
	relations, err := sb.spaceIndex.FetchRelationByKeys(relationKeys...)
	if err != nil {
		return
	}
	links := make([]*model.RelationLink, 0, len(relations))
	for _, r := range relations {
		links = append(links, r.RelationLink())
	}
	s.AddRelationLinks(links...)
	return
}

func (sb *smartBlock) SetVerticalAlign(ctx session.Context, align model.BlockVerticalAlign, ids ...string) (err error) {
	s := sb.NewStateCtx(ctx)
	for _, id := range ids {
		if b := s.Get(id); b != nil {
			b.Model().VerticalAlign = align
		}
	}
	return sb.Apply(s)
}

func (sb *smartBlock) RemoveRelations(ctx session.Context, relationIds []domain.RelationKey) (err error) {
	st := sb.NewStateCtx(ctx)
	st.RemoveRelation(relationIds...)

	return sb.Apply(st)
}

func (sb *smartBlock) StateAppend(f func(d state.Doc) (s *state.State, changes []*pb.ChangeContent, err error)) error {
	if sb.IsDeleted() {
		return domain.ErrObjectIsDeleted
	}
	s, changes, err := f(sb.Doc)
	if err != nil {
		return err
	}
	sb.updateRestrictions()
	sb.injectDerivedDetails(s, sb.SpaceID(), sb.Type())
	sb.resolveLayout(s)
	sb.execHooks(HookBeforeApply, ApplyInfo{State: s})
	msgs, act, err := state.ApplyState(sb.SpaceID(), s, sb.enableLayouts)
	if err != nil {
		return err
	}
	log.Infof("changes: stateAppend: %d events", len(msgs))

	if len(msgs) > 0 {
		sb.sendEvent(&pb.Event{
			Messages:  msgsToEvents(msgs),
			ContextId: sb.Id(),
		})
	}
	sb.storeFileKeys(s)
	if sb.hasDepIds(&act) || isBacklinksChanged(msgs) {
		sb.CheckSubscriptions()
	}
	sb.runIndexer(s)
	var parentDetails *domain.Details
	if s.ParentState() != nil {
		parentDetails = s.ParentState().Details()
	}
	if err = sb.execHooks(HookAfterApply, ApplyInfo{
		State:         s,
		ParentDetails: parentDetails,
		Events:        msgs,
		Changes:       changes,
	}); err != nil {
		log.Errorf("failed to execute smartblock hooks after apply on StateAppend: %v", err)
	}

	return nil
}

// TODO: need to test StateRebuild
func (sb *smartBlock) StateRebuild(d state.Doc) (err error) {
	if sb.IsDeleted() {
		return domain.ErrObjectIsDeleted
	}
	sb.updateRestrictions()
	sb.injectDerivedDetails(d.(*state.State), sb.SpaceID(), sb.Type())
	sb.resolveLayout(d.(*state.State))
	err = sb.injectLocalDetails(d.(*state.State))
	if err != nil {
		log.Errorf("failed to inject local details in StateRebuild: %v", err)
	}
	d.(*state.State).SetParent(sb.Doc.(*state.State))
	// todo: make store diff
	sb.execHooks(HookBeforeApply, ApplyInfo{State: d.(*state.State)})
	msgs, _, err := state.ApplyState(sb.SpaceID(), d.(*state.State), sb.enableLayouts)
	log.Infof("changes: stateRebuild: %d events", len(msgs))
	if err != nil {
		// can't make diff - reopen doc
		sb.Show()
	} else {
		if len(msgs) > 0 {
			sb.sendEvent(&pb.Event{
				Messages:  msgsToEvents(msgs),
				ContextId: sb.Id(),
			})
		}
	}
	sb.storeFileKeys(d)
	sb.CheckSubscriptions()
	sb.runIndexer(sb.Doc.(*state.State))
	applyInfo := ApplyInfo{State: sb.Doc.(*state.State), Events: msgs, Changes: d.(*state.State).GetChanges()}
	sb.execHooks(HookAfterApply, applyInfo)
	err = sb.execHooks(HookOnStateRebuild, applyInfo)
	if err != nil {
		log.With("objectId", sb.Id(), "error", err).Error("executing hook on state rebuild")
	}
	return nil
}

func (sb *smartBlock) ObjectClose(ctx session.Context) {
	sb.execHooks(HookOnBlockClose, ApplyInfo{State: sb.Doc.(*state.State)})
	delete(sb.sessions, ctx.ID())
}

func (sb *smartBlock) ObjectCloseAllSessions() {
	sb.execHooks(HookOnBlockClose, ApplyInfo{State: sb.Doc.(*state.State)})
	sb.sessions = make(map[string]session.Context)
}

func (sb *smartBlock) TryClose(objectTTL time.Duration) (res bool, err error) {
	if !sb.Locker.TryLock() {
		return false, nil
	}
	if sb.IsLocked() {
		sb.Unlock()
		return false, nil
	}
	return true, sb.closeLocked()
}

func (sb *smartBlock) Close() (err error) {
	sb.Lock()
	return sb.closeLocked()
}

func (sb *smartBlock) closeLocked() (err error) {
	sb.execHooks(HookOnClose, ApplyInfo{State: sb.Doc.(*state.State)})
	if sb.closeRecordsSub != nil {
		sb.closeRecordsSub()
		sb.closeRecordsSub = nil
	}
	sb.Unlock()

	sb.source.Close()
	log.Debugf("close smartblock %v", sb.Id())
	return
}

func (sb *smartBlock) hasDepIds(act *undo.Action) bool {
	if act == nil {
		return true
	}
	if act.ObjectTypes != nil {
		return true
	}
	if act.Details != nil {
		if act.Details.Before == nil || act.Details.After == nil {
			return true
		}

		for k, after := range act.Details.After.Iterate() {
			format, err := sb.formatFetcher.GetRelationFormatByKey(sb.SpaceID(), k)
			if err != nil {
				continue
			}
			if isObjectFormat(format) || isCoverId(k) {
				before := act.Details.Before.Get(k)
				// Check that value is actually changed
				if !before.Ok() || !before.Equal(after) {
					return true
				}
			}
		}
	}

	for _, edit := range act.Change {
		if ls, ok := edit.After.(linkSource); ok && ls.HasSmartIds() {
			return true
		}
		if ls, ok := edit.Before.(linkSource); ok && ls.HasSmartIds() {
			return true
		}
	}
	for _, add := range act.Add {
		if ls, ok := add.(linkSource); ok && ls.HasSmartIds() {
			return true
		}
	}
	for _, rem := range act.Remove {
		if ls, ok := rem.(linkSource); ok && ls.HasSmartIds() {
			return true
		}
	}
	return false
}

// We need to provide the author's name if we download an image with unsplash
// for the cover image inside an inner smartblock
// CoverId can be either a file, a gradient, an icon, or a color
func isCoverId(key domain.RelationKey) bool {
	return key == bundle.RelationKeyCoverId
}

func isObjectFormat(format model.RelationFormat) bool {
	return format == model.RelationFormat_status ||
		format == model.RelationFormat_tag ||
		format == model.RelationFormat_object ||
		format == model.RelationFormat_file
}

func getChangedFileHashes(s *state.State, fileDetailKeys []domain.RelationKey, act undo.Action) (hashes []string) {
	for _, nb := range act.Add {
		if fh, ok := nb.(simple.FileHashes); ok {
			hashes = fh.FillFileHashes(hashes)
		}
	}
	for _, eb := range act.Change {
		if fh, ok := eb.After.(simple.FileHashes); ok {
			hashes = fh.FillFileHashes(hashes)
		}
	}
	if act.Details != nil {
		det := act.Details.After
		if det != nil {
			for _, detKey := range fileDetailKeys {
				if list := det.GetStringList(detKey); len(list) > 0 {
					hashes = append(hashes, list...)
				} else if s := det.GetString(detKey); s != "" {
					hashes = append(hashes, s)
				}
			}
		}
	}

	// we may have temporary links in files, we need to ignore them
	// todo: remove after fixing of how import works
	return slice.FilterCID(hashes)
}

func (sb *smartBlock) storeFileKeys(doc state.Doc) {
	if doc == nil {
		return
	}
	keys := doc.GetAndUnsetFileKeys()
	if len(keys) == 0 {
		return
	}
	fileKeys := make([]domain.FileEncryptionKeys, len(keys))
	for i, k := range keys {
		fileKeys[i] = domain.FileEncryptionKeys{
			FileId:         domain.FileId(k.Hash),
			EncryptionKeys: k.Keys,
		}
	}
	if err := sb.objectStore.AddFileKeys(fileKeys...); err != nil {
		log.Warnf("can't store file keys: %v", err)
	}
}

func (sb *smartBlock) AddHook(f HookCallback, events ...Hook) {
	for _, e := range events {
		sb.hooks[e] = append(sb.hooks[e], f)
	}
}

// AddHookOnce adds hook only if it wasn't added before via this method with the same id
// it doesn't compare the list of events or the callback function
func (sb *smartBlock) AddHookOnce(id string, f HookCallback, events ...Hook) {
	if _, ok := sb.hooksOnce[id]; !ok {
		sb.AddHook(f, events...)
		sb.hooksOnce[id] = struct{}{}
	}
}

func (sb *smartBlock) execHooks(event Hook, info ApplyInfo) (err error) {
	for _, h := range sb.hooks[event] {
		if h != nil {
			if err = h(info); err != nil {
				return
			}
		}
	}
	return
}

func (sb *smartBlock) GetDocInfo() DocInfo {
	return sb.getDocInfo(sb.NewState())
}

func (sb *smartBlock) getDocInfo(st *state.State) DocInfo {
	creator := st.Details().GetString(bundle.RelationKeyCreator)

	// we don't want any hidden or internal relations here. We want to capture the meaningful outgoing links only
	links := sb.LocalDetails().GetStringList(bundle.RelationKeyLinks)
	// so links will have this order
	// 1. Simple blocks: links, mentions in the text
	// 2. Relations(format==Object)

	for _, link := range links {
		// sync backlinks of identity and profile objects in personal space
		if strings.HasPrefix(link, domain.ParticipantPrefix) && sb.space.IsPersonal() {
			links = append(links, sb.space.DerivedIDs().Profile)
			break
		}
	}

	// todo: heads in source and the state may be inconsistent?
	heads := sb.source.Heads()
	if len(heads) == 0 {
		lastChangeId := st.LocalDetails().GetString(bundle.RelationKeyLastChangeId)
		if lastChangeId != "" {
			heads = []string{lastChangeId}
		}
	}
	// Collect outgoing links with source information
	outgoingLinks := sb.collectOutgoingLinks(st)

	return DocInfo{
		Id:             sb.Id(),
		Space:          sb.Space(),
		Links:          links,
		Heads:          heads,
		Creator:        creator,
		Details:        sb.CombinedDetails(),
		Type:           sb.ObjectTypeKey(),
		SmartblockType: sb.Type(),
		OutgoingLinks:  outgoingLinks,
	}
}

func (sb *smartBlock) runIndexer(s *state.State, opts ...IndexOption) {
	docInfo := sb.getDocInfo(s)
	if err := sb.indexer.Index(docInfo, opts...); err != nil {
		log.Errorf("index object %s error: %s", sb.Id(), err)
	}
}

func removeInternalFlags(s *state.State) {
	flags := internalflag.NewFromState(s)

	// Run empty check only if any of these flags are present
	if flags.Has(model.InternalFlag_editorDeleteEmpty) || flags.Has(model.InternalFlag_editorSelectType) || flags.Has(model.InternalFlag_editorSelectTemplate) {
		if !s.IsEmpty(true) {
			flags.Remove(model.InternalFlag_editorDeleteEmpty)
		}
		flags.Remove(model.InternalFlag_editorSelectType)
		flags.Remove(model.InternalFlag_editorSelectTemplate)
		flags.AddToState(s)
	}
}

func msgsToEvents(msgs []simple.EventMessage) []*pb.EventMessage {
	events := make([]*pb.EventMessage, len(msgs))
	for i := range msgs {
		events[i] = msgs[i].Msg
	}
	return events
}

func ObjectApplyTemplate(sb SmartBlock, s *state.State, templates ...template.StateTransformer) (err error) {
	if s == nil {
		s = sb.NewState()
	}
	template.InitTemplate(s, templates...)

	return sb.Apply(s, NoHistory, NoEvent, NoRestrictions)
}

func hasChangesToPush(changes []*pb.ChangeContent) bool {
	for _, ch := range changes {
		if isSuitableChanges(ch) {
			return true
		}
	}
	return false
}

func isSuitableChanges(ch *pb.ChangeContent) bool {
	return ch.GetStoreKeySet() != nil ||
		ch.GetStoreKeyUnset() != nil ||
		ch.GetStoreSliceUpdate() != nil ||
		ch.GetNotificationCreate() != nil ||
		ch.GetNotificationUpdate() != nil ||
		ch.GetDeviceUpdate() != nil ||
		ch.GetDeviceAdd() != nil
}

func hasDetailsMsgs(msgs []simple.EventMessage) bool {
	for _, msg := range msgs {
		if msg.Msg.GetObjectDetailsSet() != nil ||
			msg.Msg.GetObjectDetailsUnset() != nil ||
			msg.Msg.GetObjectDetailsAmend() != nil {
			return true
		}
	}
	return false
}

type IndexOptions struct {
	SkipIfHeadsNotChanged         bool
	SkipFullTextIfHeadsNotChanged bool
}

type IndexOption func(*IndexOptions)

func SkipIfHeadsNotChanged(o *IndexOptions) {
	o.SkipIfHeadsNotChanged = true
}

func SkipFullTextIfHeadsNotChanged(o *IndexOptions) {
	o.SkipFullTextIfHeadsNotChanged = true
}

type InitFunc = func(id string) *InitContext

// getRemovedLinks returns links that were in linksBefore but not in linksAfter
func getRemovedLinks(linksBefore, linksAfter []string) []string {
	afterSet := make(map[string]struct{}, len(linksAfter))
	for _, link := range linksAfter {
		afterSet[link] = struct{}{}
	}

	var removed []string
	for _, link := range linksBefore {
		if _, exists := afterSet[link]; !exists {
			removed = append(removed, link)
		}
	}
	return removed
}

// getAddedLinks returns links that are in linksAfter but not in linksBefore
func getAddedLinks(linksBefore, linksAfter []string) []string {
	beforeSet := make(map[string]struct{}, len(linksBefore))
	for _, link := range linksBefore {
		beforeSet[link] = struct{}{}
	}

	var added []string
	for _, link := range linksAfter {
		if _, exists := beforeSet[link]; !exists {
			added = append(added, link)
		}
	}
	return added
}

// collectOutgoingLinks collects all outgoing links from blocks and relations with their source information
func (sb *smartBlock) collectOutgoingLinks(st *state.State) []OutgoingLink {
	var outgoingLinks []OutgoingLink
	linkSet := make(map[string]bool) // To avoid duplicates
	objectId := sb.Id()

	// Collect links from blocks
	if err := st.Iterate(func(b simple.Block) (isContinue bool) {
		blockModel := b.Model()
		if blockModel == nil {
			return true
		}

		// Extract links based on block content type
		// Skip self-references to avoid creating links from an object to itself
		if link := blockModel.GetLink(); link != nil && link.TargetBlockId != "" && link.TargetBlockId != objectId && !linkSet[link.TargetBlockId] {
			linkSet[link.TargetBlockId] = true
			outgoingLinks = append(outgoingLinks, OutgoingLink{
				TargetID:      link.TargetBlockId,
				SourceBlockID: blockModel.Id,
			})
		}

		if file := blockModel.GetFile(); file != nil && file.TargetObjectId != "" && file.TargetObjectId != objectId && !linkSet[file.TargetObjectId] {
			linkSet[file.TargetObjectId] = true
			outgoingLinks = append(outgoingLinks, OutgoingLink{
				TargetID:      file.TargetObjectId,
				SourceBlockID: blockModel.Id,
			})
		}

		// A bookmark block points at its bookmark object via TargetObjectId. Without this
		// the bookmark object gets no backlink from the containing page and objectgc
		// misclassifies it as an orphan (GO-7377).
		if bm := blockModel.GetBookmark(); bm != nil && bm.TargetObjectId != "" && bm.TargetObjectId != objectId && !linkSet[bm.TargetObjectId] {
			linkSet[bm.TargetObjectId] = true
			outgoingLinks = append(outgoingLinks, OutgoingLink{
				TargetID:      bm.TargetObjectId,
				SourceBlockID: blockModel.Id,
			})
		}

		if text := blockModel.GetText(); text != nil && text.Marks != nil {
			// Extract mentions and inline-object marks from text marks. Object marks
			// (e.g. @page references) are semantically equivalent to mentions for the
			// purpose of outgoing links.
			for _, mark := range text.Marks.Marks {
				if mark.Type != model.BlockContentTextMark_Mention && mark.Type != model.BlockContentTextMark_Object {
					continue
				}
				if mark.Param != "" && mark.Param != objectId && !linkSet[mark.Param] {
					linkSet[mark.Param] = true
					outgoingLinks = append(outgoingLinks, OutgoingLink{
						TargetID:      mark.Param,
						SourceBlockID: blockModel.Id,
					})
				}
			}
		}

		// Inline dataview embed (e.g. a Set/Collection embedded on a Page) — its
		// TargetObjectId is the embedded object. A standalone Set/Collection's own
		// dataview block has TargetObjectId == "" and is unaffected.
		if dv := blockModel.GetDataview(); dv != nil && dv.TargetObjectId != "" && dv.TargetObjectId != objectId && !linkSet[dv.TargetObjectId] {
			linkSet[dv.TargetObjectId] = true
			outgoingLinks = append(outgoingLinks, OutgoingLink{
				TargetID:      dv.TargetObjectId,
				SourceBlockID: blockModel.Id,
			})
		}

		return true
	}); err != nil {
		log.Warnf("failed to iterate state blocks: %v", err)
	}

	// Collect collection members (StoreSlice). A Collection points at its members via
	// a store slice, not via blocks or relations, so they need an explicit emission.
	if !internalflag.NewFromState(st).Has(model.InternalFlag_collectionDontIndexLinks) {
		for _, id := range st.GetStoreSlice(template.CollectionStoreKey) {
			if id != "" && id != objectId && !linkSet[id] {
				linkSet[id] = true
				outgoingLinks = append(outgoingLinks, OutgoingLink{TargetID: id})
			}
		}
	}

	// Collect links from object relations
	outgoingLinks = append(outgoingLinks, sb.collectLinksFromRelations(st, objectId, linkSet)...)

	return outgoingLinks
}

// collectLinksFromRelations extracts outgoing links from object relation values
func (sb *smartBlock) collectLinksFromRelations(st *state.State, objectId string, linkSet map[string]bool) []OutgoingLink {
	var outgoingLinks []OutgoingLink
	if st.Details() == nil {
		return outgoingLinks
	}
	for key, val := range st.Details().IterateSorted() {
		if slices.Contains(relationsToSkipLinksIndexing, key) {
			continue
		}
		format, err := sb.formatFetcher.GetRelationFormatByKey(sb.SpaceID(), key)
		if err != nil {
			log.Debugf("failed to get relation format for key %s: %v", key, err)
			format = guessRelationFormatFromValue(val)
		}

		if key == bundle.RelationKeyCoverId {
			// special hacky case for coverId
			coverType := st.Details().GetInt64(bundle.RelationKeyCoverType)
			if coverType == 1 {
				format = model.RelationFormat_file
			}
		}
		// Only process object relations
		if format != model.RelationFormat_object && format != model.RelationFormat_file {
			continue
		}

		// Extract target IDs based on value type
		targetIds, ok := val.TryWrapToStringList()
		if !ok {
			continue
		}

		// Add outgoing links for each target
		// Skip self-references to avoid creating links from an object to itself
		for _, targetId := range targetIds {
			if targetId != "" && targetId != objectId && !linkSet[targetId] {
				linkSet[targetId] = true
				outgoingLinks = append(outgoingLinks, OutgoingLink{
					TargetID:    targetId,
					RelationKey: key.String(),
				})
			}
		}
	}
	return outgoingLinks
}

// guessRelationFormatFromValue attempts to determine the relation format
// by inspecting the value's content when the format fetcher fails
func guessRelationFormatFromValue(val domain.Value) model.RelationFormat {
	var id string
	if s, ok := val.TryString(); ok {
		id = s
		if ids, ok := val.TryStringList(); ok && len(ids) > 0 {
			id = ids[0]
		}
	}
	if id == "" {
		return 0
	}
	sbt, err := typeprovider.SmartblockTypeFromID(id)
	if err != nil {
		return 0
	}
	switch sbt {
	case smartblock.SmartBlockTypePage,
		smartblock.SmartBlockTypeObjectType,
		smartblock.SmartBlockTypeParticipant:
		return model.RelationFormat_object
	case smartblock.SmartBlockTypeFileObject:
		return model.RelationFormat_file
	default:
		return 0
	}
}

// restoreObjectsOnLinksAdded unarchives objects that were GC'd when their link is re-added
// to the context (e.g. via undo).
func (sb *smartBlock) restoreObjectsOnLinksAdded(sctx session.Context, spaceId, contextId string, addedLinks []string) {
	if sb.objectGC == nil {
		return
	}
	restoredIds, err := sb.objectGC.RestoreOrphansOnLinksAdded(spaceId, contextId, addedLinks)
	if err != nil {
		log.With("objectId", contextId).Errorf("restore on links added failed: %v", err)
	}
	if sctx != nil && len(restoredIds) > 0 {
		msgs := sctx.GetMessages()
		msgs = append(msgs, &pb.EventMessage{
			Value: &pb.EventMessageValueOfObjectAutoRestore{
				ObjectAutoRestore: &pb.EventObjectAutoRestore{ObjectIds: restoredIds},
			},
		})
		sctx.SetMessages(contextId, msgs)
	}
}

// performGCOnLinksRemoval runs the object garbage collector for removed links
func (sb *smartBlock) performGCOnLinksRemoval(sctx session.Context, spaceId, contextId string, removedLinks []string) {
	if sb.objectGC == nil {
		return
	}
	if len(removedLinks) == 0 {
		return
	}
	res, err := sb.objectGC.ArchiveOrphansOnLinksRemoval(spaceId, contextId, removedLinks, false, nil)
	if err != nil {
		log.With("objectId", contextId).Errorf("object gc on links removal failed: %v", err)
	}
	if sctx != nil {
		msgs := sctx.GetMessages()
		changed := false
		if len(res.Files) > 0 {
			msgs = append(msgs, &pb.EventMessage{
				Value: &pb.EventMessageValueOfObjectAutoArchive{
					ObjectAutoArchive: &pb.EventObjectAutoArchive{ObjectIds: res.Files},
				},
			})
			changed = true
		}
		if len(res.Candidates) > 0 {
			msgs = append(msgs, &pb.EventMessage{
				Value: &pb.EventMessageValueOfObjectCleanupSuggestion{
					ObjectCleanupSuggestion: &pb.EventObjectCleanupSuggestion{
						ObjectIds: res.Candidates,
						ContextId: contextId,
						Trigger:   pb.EventObjectCleanupSuggestion_linkRemoval,
					},
				},
			})
			changed = true
		}
		if changed {
			sctx.SetMessages(contextId, msgs)
		}
	}
}
