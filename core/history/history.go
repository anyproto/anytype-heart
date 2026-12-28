package history

/*
AI generated

Name: Object Version History
Scope: global

## Responsibility
- Show object state at any historical version
- List versions with pagination and 5-minute grouping
- Diff changes between two versions (blocks, relations, details, dataview)
- Reset object to a previous version
- Track block-level authorship (which participant last modified each block)

## Documentation
Version IDs: Normally a single change ID. For parallel editing (multiple heads),
generates a blake3 hash of combined head IDs and caches the mapping for retrieval.
*/

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/tree/objecttree"
	"github.com/anyproto/any-sync/commonspace/objecttreebuilder"
	"github.com/samber/lo"
	"github.com/zeebo/blake3"

	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	history2 "github.com/anyproto/anytype-heart/core/block/history"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver"
	"github.com/anyproto/anytype-heart/core/block/object/objectlink"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/block/source/sourceimpl"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

const CName = "history"

const versionGroupInterval = time.Minute * 5

var log = logging.Logger("anytype-mw-history")

var hashersPool = &sync.Pool{
	New: func() any {
		return blake3.New()
	},
}

func New() History {
	return &history{versions: make(map[string]multiHeadVersion)}
}

type History interface {
	Show(id domain.FullID, versionId string) (bs *model.ObjectView, ver *pb.RpcHistoryVersion, err error)
	Versions(id domain.FullID, lastVersionId string, limit int, notIncludeVersion bool) (resp []*pb.RpcHistoryVersion, err error)
	SetVersion(id domain.FullID, versionId string) (err error)
	DiffVersions(req *pb.RpcHistoryDiffVersionsRequest) ([]*pb.EventMessage, *model.ObjectView, error)
	GetBlocksParticipants(id domain.FullID, versionId string, blocks []*model.Block) ([]*model.ObjectViewBlockParticipant, error)
	app.Component
}

type history struct {
	picker        cache.ObjectGetter
	objectStore   objectstore.ObjectStore
	spaceService  space.Service
	resolver      idresolver.Resolver
	formatFetcher relationutils.RelationFormatFetcher
	// versions holds what a synthetic (several-heads) version id stands
	// for. Versions writes it; Show, SetVersion and DiffVersions read it,
	// from other RPC goroutines — hence the lock.
	versionsMu sync.Mutex
	versions   map[string]multiHeadVersion
}

func (h *history) Init(a *app.App) (err error) {
	h.picker = app.MustComponent[cache.ObjectGetter](a)
	h.objectStore = a.MustComponent(objectstore.CName).(objectstore.ObjectStore)
	h.spaceService = app.MustComponent[space.Service](a)
	h.resolver = app.MustComponent[idresolver.Resolver](a)
	h.formatFetcher = app.MustComponent[relationutils.RelationFormatFetcher](a)
	return
}

func (h *history) Name() (name string) {
	return CName
}

func (h *history) Show(id domain.FullID, versionID string) (bs *model.ObjectView, ver *pb.RpcHistoryVersion, err error) {
	space, err := h.spaceService.Get(context.Background(), id.SpaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("get space: %w", err)
	}
	s, sbType, ver, err := h.buildState(id, versionID)
	if err != nil {
		return
	}

	if err = h.injectLocalDetails(s, id, space); err != nil {
		return nil, nil, fmt.Errorf("failed to inject local details to state: %w", err)
	}

	details, err := h.buildDetails(s, space)
	if err != nil {
		log.With("error", err).Errorf("failed to collect details of dependent objects")
	}

	blocksParticipants, err := h.GetBlocksParticipants(id, versionID, s.Blocks())
	if err != nil {
		return nil, nil, fmt.Errorf("get blocks modifiers: %w", err)
	}

	return &model.ObjectView{
		RootId:            id.ObjectID,
		Type:              model.SmartBlockType(sbType),
		Blocks:            s.Blocks(),
		Details:           details,
		BlockParticipants: blocksParticipants,
	}, ver, nil
}

func (h *history) Versions(id domain.FullID, lastVersionId string, limit int, notIncludeVersion bool) (resp []*pb.RpcHistoryVersion, err error) {
	hasher := hashersPool.Get().(*blake3.Hasher)
	defer hashersPool.Put(hasher)
	if limit <= 0 {
		limit = 100
	}
	var includeLastId = !notIncludeVersion

	reverse := func(vers []*pb.RpcHistoryVersion) []*pb.RpcHistoryVersion {
		for i, j := 0, len(vers)-1; i < j; i, j = i+1, j-1 {
			vers[i], vers[j] = vers[j], vers[i]
		}
		return vers
	}

	for len(resp) < limit {
		curHeads := make(map[string]struct{})
		tree, _, e := h.treeWithId(id, lastVersionId, includeLastId)
		if e != nil {
			return nil, e
		}
		var data []*pb.RpcHistoryVersion

		e = tree.IterateFrom(tree.Root().Id, sourceimpl.UnmarshalChange, func(c *objecttree.Change) (isContinue bool) {
			var participantId string
			if c.Identity != nil {
				participantId = domain.NewParticipantId(id.SpaceID, c.Identity.Account())
			}
			data = h.fillVersionData(c, curHeads, participantId, data, hasher)
			return true
		})
		if e != nil {
			return nil, e
		}
		if len(data) == 0 {
			break
		}
		if len(data[0].PreviousIds) == 0 {
			if data[0].Id == tree.Id() {
				data = data[1:]
			}
			resp = append(data, resp...)
			break
		} else {
			resp = append(data, resp...)
			lastVersionId = tree.Root().Id
			includeLastId = false
		}
	}

	resp = reverse(resp)

	var groupId int64
	var nextVersionTimestamp int64

	for i := 0; i < len(resp); i++ {
		// a group is a run of versions close in time AND of one authoring
		// origin: a change made through the local API never shares a row with
		// one made in an app, nor with another app's (versionAttribution)
		if nextVersionTimestamp-resp[i].Time > int64(versionGroupInterval.Seconds()) ||
			(i > 0 && attributionOf(resp[i]) != attributionOf(resp[i-1])) {
			groupId++
		}
		nextVersionTimestamp = resp[i].Time
		resp[i].GroupId = groupId
	}

	if len(resp) > limit {
		resp = resp[:limit]
	}
	return
}

// versionAttribution is what a change says about its own authoring, beyond
// who signed it. It is a comparable struct on purpose: version grouping
// splits wherever two neighbors differ in ANY member, so a new per-change
// attribute (the authoring device, say) joins the split rule by being added
// here and filled in changeAttribution and attributionOf.
type versionAttribution struct {
	// integrationName is pb.Change.IntegrationName: the RAW name of the
	// local-API app that authored the change, "" for a change made in an app.
	integrationName string
}

// changeAttribution reads a change's attribution from its payload. The tree
// must have been iterated with a convert func (the model is the unmarshalled
// pb.Change); a change without a model has no attribution.
func changeAttribution(change *objecttree.Change) versionAttribution {
	model, ok := change.Model.(*pb.Change)
	if !ok || model == nil {
		return versionAttribution{}
	}
	return versionAttribution{integrationName: model.IntegrationName}
}

func attributionOf(version *pb.RpcHistoryVersion) versionAttribution {
	return versionAttribution{integrationName: version.IntegrationName}
}

func (a versionAttribution) fill(version *pb.RpcHistoryVersion) {
	version.IntegrationName = a.integrationName
}

// multiHeadVersion is what a synthetic version id stands for: the heads that
// together make the version, and the ONE change Versions described the row
// by (its author, time and attribution) — recorded so that Show describes
// the same id by the same change. The two are stored and read as one value.
type multiHeadVersion struct {
	heads          []string
	representative string
}

// multiHeadVersionId is the id of the version made of heads. The heads are
// sorted first: the same set of heads is the same version, whatever order a
// map happened to yield them in.
func multiHeadVersionId(heads []string, hasher *blake3.Hasher) (id string, sorted []string) {
	sorted = slices.Clone(heads)
	slices.Sort(sorted)
	hasher.Reset()
	// nolint: errcheck
	hasher.Write([]byte(strings.Join(sorted, " "))) // it never returns an error
	return hex.EncodeToString(hasher.Sum(nil)), sorted
}

func (h *history) rememberMultiHeadVersion(id string, version multiHeadVersion) {
	h.versionsMu.Lock()
	defer h.versionsMu.Unlock()
	if h.versions == nil {
		h.versions = make(map[string]multiHeadVersion)
	}
	h.versions[id] = version
}

func (h *history) multiHeadVersion(id string) (multiHeadVersion, bool) {
	h.versionsMu.Lock()
	defer h.versionsMu.Unlock()
	version, ok := h.versions[id]
	return version, ok
}

// recordMultiHeadVersion gives a tree that ends in several heads its
// synthetic version id and records it, exactly as Versions does when it
// reaches the same heads: the canonical id of the sorted heads, represented
// by last, the last change in tree order — the one the state build visited
// last (state.ChangeId), so the tree is not walked again to find it.
func (h *history) recordMultiHeadVersion(heads []string, last string) (string, multiHeadVersion, bool) {
	if last == "" {
		return "", multiHeadVersion{}, false
	}
	hasher := hashersPool.Get().(*blake3.Hasher)
	defer hashersPool.Put(hasher)
	id, sorted := multiHeadVersionId(heads, hasher)
	version := multiHeadVersion{heads: sorted, representative: last}
	h.rememberMultiHeadVersion(id, version)
	return id, version, true
}

func (h *history) retrieveHeads(versionId string) []string {
	if version, ok := h.multiHeadVersion(versionId); ok {
		return slices.Clone(version.heads)
	}
	return []string{versionId}
}

func (h *history) fillVersionData(change *objecttree.Change, curHeads map[string]struct{}, participantId string, data []*pb.RpcHistoryVersion, hasher *blake3.Hasher) []*pb.RpcHistoryVersion {
	curHeads[change.Id] = struct{}{}
	for _, previousId := range change.PreviousIds {
		delete(curHeads, previousId)
	}
	version := &pb.RpcHistoryVersion{
		Id:          change.Id,
		PreviousIds: change.PreviousIds,
		AuthorId:    participantId,
		Time:        change.Timestamp,
	}
	changeAttribution(change).fill(version)
	if len(curHeads) > 1 {
		heads := make([]string, 0, len(curHeads))
		for head := range curHeads {
			heads = append(heads, head)
		}
		id, sorted := multiHeadVersionId(heads, hasher)
		// the row is described by the change being visited; remember which,
		// so Show answers for this id with the same author, time and app
		h.rememberMultiHeadVersion(id, multiHeadVersion{heads: sorted, representative: change.Id})
		version.Id = id
	}
	return append(data, version)
}

func (h *history) DiffVersions(req *pb.RpcHistoryDiffVersionsRequest) ([]*pb.EventMessage, *model.ObjectView, error) {
	id := domain.FullID{
		ObjectID: req.ObjectId,
		SpaceID:  req.SpaceId,
	}
	previousState, _, _, err := h.buildState(id, req.PreviousVersion)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get state of versions %s: %w", req.PreviousVersion, err)
	}

	currState, sbType, _, err := h.buildState(id, req.CurrentVersion)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get state of versions %s: %w", req.CurrentVersion, err)
	}

	currState.SetParent(previousState)
	msg, _, err := state.ApplyState(req.SpaceId, currState, false)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get history events for versions %s, %s: %w", req.CurrentVersion, req.PreviousVersion, err)
	}

	historyEvents := filterHistoryEvents(msg)
	spc, err := h.spaceService.Get(context.Background(), id.SpaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("get space: %w", err)
	}

	details, err := h.buildDetails(currState, spc)
	if err != nil {
		return nil, nil, fmt.Errorf("get details: %w", err)
	}

	objectView := &model.ObjectView{
		RootId:  id.ObjectID,
		Type:    model.SmartBlockType(sbType), // nolint:gosec
		Blocks:  currState.Blocks(),
		Details: details,
	}
	return historyEvents, objectView, nil
}

func (h *history) buildDetails(s *state.State, spc clientspace.Space) (details []*model.ObjectViewDetailsSet, resultErr error) {
	rootDetails := s.CombinedDetails()
	// the object's id, known whether or not its details were given an id
	// detail (Show injects one, DiffVersions does not): the historical row
	// and the self-link filter below must both be keyed by it
	rootId := s.RootId()
	details = []*model.ObjectViewDetailsSet{{
		Id:      rootId,
		Details: rootDetails.ToProto(),
	}}

	dependentObjectIds := objectlink.DependentObjectIDsPerSpace(spc.Id(), s, spc, h.resolver, h.formatFetcher, objectlink.Flags{
		Blocks:    true,
		Details:   true,
		Relations: false,
		Types:     true,
	})

	for spaceId, perSpaceDepIds := range dependentObjectIds {
		spaceIndex := h.objectStore.SpaceIndex(spaceId)

		records, err := spaceIndex.QueryByIds(perSpaceDepIds)
		if err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("failed to query dependencies for space %s: %w", spaceId, err))
			continue
		}

		for _, record := range records {
			if record.Details.GetString(bundle.RelationKeyId) == rootId {
				// an object that links to itself is its own dependency: the
				// row above is the HISTORICAL object, and the index's current
				// row must not follow it under the same id
				continue
			}
			// dependents are name/icon chips in the version view; strip the
			// high-churn strip-by-default keys, consistent with smartblock.fetchMeta
			details = append(details, &model.ObjectViewDetailsSet{
				Id:      record.Details.GetString(bundle.RelationKeyId),
				Details: record.Details.CopyWithoutKeys(bundle.DefaultStrippedKeys...).ToProto(),
			})
		}
	}

	return details, resultErr
}

func filterHistoryEvents(msg []simple.EventMessage) []*pb.EventMessage {
	var response []*pb.EventMessage
	for _, message := range msg {
		if message.Virtual {
			continue
		}
		if isSuitableChange(message) {
			response = append(response, message.Msg)
		}
	}
	return response
}

func isSuitableChange(message simple.EventMessage) bool {
	return isDataviewChange(message) ||
		isDetailsChange(message) ||
		isRelationsChange(message) ||
		isBlockPropertiesChange(message) ||
		isSimpleBlockChange(message) ||
		isBasicBlockChange(message)
}

func isDataviewChange(message simple.EventMessage) bool {
	return message.Msg.GetBlockDataviewRelationDelete() != nil ||
		message.Msg.GetBlockDataviewSourceSet() != nil ||
		message.Msg.GetBlockDataviewRelationSet() != nil ||
		message.Msg.GetBlockDataviewViewSet() != nil ||
		message.Msg.GetBlockDataviewViewOrder() != nil ||
		message.Msg.GetBlockDataviewViewDelete() != nil ||
		message.Msg.GetBlockDataViewObjectOrderUpdate() != nil ||
		message.Msg.GetBlockDataViewGroupOrderUpdate() != nil ||
		message.Msg.GetBlockDataviewViewUpdate() != nil ||
		message.Msg.GetBlockDataviewTargetObjectIdSet() != nil
}

func isRelationsChange(message simple.EventMessage) bool {
	filterLocalAndDerivedRelations(message.Msg.GetObjectRelationsAmend())
	filterLocalAndDerivedRelationsByKey(message.Msg.GetObjectRelationsRemove())
	return (message.Msg.GetObjectRelationsAmend() != nil && len(message.Msg.GetObjectRelationsAmend().RelationLinks) > 0) ||
		(message.Msg.GetObjectRelationsRemove() != nil && len(message.Msg.GetObjectRelationsRemove().RelationKeys) > 0)
}

func filterLocalAndDerivedRelationsByKey(removedRelations *pb.EventObjectRelationsRemove) {
	if removedRelations == nil {
		return
	}
	var relKeysWithoutLocal []string
	for _, key := range removedRelations.RelationKeys {
		if !slices.Contains(bundle.LocalAndDerivedRelationKeys, domain.RelationKey(key)) {
			relKeysWithoutLocal = append(relKeysWithoutLocal, key)
		}
	}
	removedRelations.RelationKeys = relKeysWithoutLocal
}

func filterLocalAndDerivedRelations(addedRelations *pb.EventObjectRelationsAmend) {
	if addedRelations == nil {
		return
	}
	var relLinksWithoutLocal pbtypes.RelationLinks
	for _, link := range addedRelations.RelationLinks {
		if !slices.Contains(bundle.LocalAndDerivedRelationKeys, domain.RelationKey(link.Key)) {
			relLinksWithoutLocal = relLinksWithoutLocal.Append(link)
		}
	}
	addedRelations.RelationLinks = relLinksWithoutLocal
}

func isDetailsChange(message simple.EventMessage) bool {
	return message.Msg.GetObjectDetailsAmend() != nil ||
		message.Msg.GetObjectDetailsUnset() != nil
}

func isBlockPropertiesChange(message simple.EventMessage) bool {
	return message.Msg.GetBlockSetAlign() != nil ||
		message.Msg.GetBlockSetChildrenIds() != nil ||
		message.Msg.GetBlockSetBackgroundColor() != nil ||
		message.Msg.GetBlockSetFields() != nil ||
		message.Msg.GetBlockSetVerticalAlign() != nil
}

func isSimpleBlockChange(message simple.EventMessage) bool {
	return message.Msg.GetBlockSetTableRow() != nil ||
		message.Msg.GetBlockSetRelation() != nil ||
		message.Msg.GetBlockSetText() != nil ||
		message.Msg.GetBlockSetLink() != nil ||
		message.Msg.GetBlockSetLatex() != nil ||
		message.Msg.GetBlockSetFile() != nil ||
		message.Msg.GetBlockSetDiv() != nil ||
		message.Msg.GetBlockSetBookmark() != nil
}

func isBasicBlockChange(message simple.EventMessage) bool {
	return message.Msg.GetBlockAdd() != nil ||
		message.Msg.GetBlockDelete() != nil
}

func (h *history) GetBlocksParticipants(id domain.FullID, versionId string, blocks []*model.Block) ([]*model.ObjectViewBlockParticipant, error) {
	if len(blocks) == 0 {
		return nil, nil
	}
	existingBlocks := lo.SliceToMap(blocks, func(item *model.Block) (string, struct{}) { return item.GetId(), struct{}{} })
	tree, _, err := h.treeWithId(id, versionId, true)
	if err != nil {
		return nil, err
	}

	blocksParticipantsMap := make(map[string]string, 0)
	err = tree.IterateFrom(tree.Root().Id, sourceimpl.UnmarshalChange, func(c *objecttree.Change) (isContinue bool) {
		h.fillBlockParticipantMap(c, id, blocksParticipantsMap, existingBlocks)
		return true
	})
	if err != nil {
		return nil, err
	}

	blocksParticipants := make([]*model.ObjectViewBlockParticipant, 0)
	for blockId, participantId := range blocksParticipantsMap {
		blocksParticipants = append(blocksParticipants, &model.ObjectViewBlockParticipant{
			BlockId:       blockId,
			ParticipantId: participantId,
		})
	}
	return blocksParticipants, nil
}

func (h *history) fillBlockParticipantMap(c *objecttree.Change,
	id domain.FullID,
	blocksToParticipant map[string]string,
	existingBlocks map[string]struct{},
) {
	// an unsigned derived root has no identity (and no pb.Change payload):
	// it authored no block
	changeContent, ok := c.Model.(*pb.Change)
	if c.Identity == nil || !ok || changeContent == nil {
		return
	}
	participantId := domain.NewParticipantId(id.SpaceID, c.Identity.Account())
	{
		blockChanges := h.getChangedBlockIds(changeContent.Content)
		for _, block := range blockChanges {
			if _, ok := existingBlocks[block]; !ok {
				continue
			}
			blocksToParticipant[block] = participantId
		}
	}
}

func (h *history) getChangedBlockIds(changeList []*pb.ChangeContent) []string {
	var blocksIds []string
	for _, content := range changeList {
		if c := content.GetBlockCreate(); c != nil {
			for _, bl := range c.Blocks {
				blocksIds = append(blocksIds, bl.Id)
			}
		}
		if c := content.GetBlockUpdate(); c != nil {
			for _, event := range c.Events {
				blocksIds = h.handleAddEvent(event, blocksIds)
				blocksIds = h.handleBlockSettingsEvents(event, blocksIds)
				blocksIds = h.handleSimpleBlockEvents(event, blocksIds)
			}
		}
	}
	return blocksIds
}

func (h *history) handleAddEvent(event *pb.EventMessage, blockId []string) []string {
	if blockAdd := event.GetBlockAdd(); blockAdd != nil {
		for _, bl := range event.GetBlockAdd().Blocks {
			blockId = append(blockId, bl.Id)
		}
	}
	return blockId
}

func (h *history) handleBlockSettingsEvents(event *pb.EventMessage, blockId []string) []string {
	if setVerticalAlign := event.GetBlockSetVerticalAlign(); setVerticalAlign != nil {
		blockId = append(blockId, setVerticalAlign.Id)
	}
	if setAlign := event.GetBlockSetAlign(); setAlign != nil {
		blockId = append(blockId, setAlign.Id)
	}
	if setBackgroundColor := event.GetBlockSetBackgroundColor(); setBackgroundColor != nil {
		blockId = append(blockId, setBackgroundColor.Id)
	}
	if setFields := event.GetBlockSetFields(); setFields != nil {
		blockId = append(blockId, setFields.Id)
	}
	return blockId
}

func (h *history) handleSimpleBlockEvents(event *pb.EventMessage, blockId []string) []string {
	if setTableRow := event.GetBlockSetTableRow(); setTableRow != nil {
		blockId = append(blockId, setTableRow.Id)
	}
	if setRelation := event.GetBlockSetRelation(); setRelation != nil {
		blockId = append(blockId, setRelation.Id)
	}
	if setText := event.GetBlockSetText(); setText != nil {
		blockId = append(blockId, setText.Id)
	}
	if setLink := event.GetBlockSetLink(); setLink != nil {
		blockId = append(blockId, setLink.Id)
	}
	if setLatex := event.GetBlockSetLatex(); setLatex != nil {
		blockId = append(blockId, setLatex.Id)
	}
	if setFile := event.GetBlockSetFile(); setFile != nil {
		blockId = append(blockId, setFile.Id)
	}
	if setDiv := event.GetBlockSetDiv(); setDiv != nil {
		blockId = append(blockId, setDiv.Id)
	}
	if setBookmark := event.GetBlockSetBookmark(); setBookmark != nil {
		blockId = append(blockId, setBookmark.Id)
	}
	return blockId
}

func (h *history) SetVersion(id domain.FullID, versionId string) (err error) {
	s, _, _, err := h.buildState(id, versionId)
	if err != nil {
		return
	}
	return cache.Do(h.picker, id.ObjectID, func(sb smartblock.SmartBlock) error {
		return history2.ResetToVersion(sb, s)
	})
}

func (h *history) treeWithId(id domain.FullID, versionId string, includeBeforeId bool) (ht objecttree.HistoryTree, sbt coresb.SmartBlockType, err error) {
	heads := h.retrieveHeads(versionId)
	spc, err := h.spaceService.Get(context.Background(), id.SpaceID)
	if err != nil {
		return
	}
	ht, err = spc.TreeBuilder().BuildHistoryTree(context.Background(), id.ObjectID, objecttreebuilder.HistoryTreeOpts{
		Heads:   heads,
		Include: includeBeforeId,
	})
	if err != nil {
		return
	}

	payload := &model.ObjectChangePayload{}
	err = payload.Unmarshal(ht.ChangeInfo().ChangePayload)
	if err != nil {
		return
	}

	// nolint:gosec
	sbt = coresb.SmartBlockType(payload.SmartBlockType)
	return
}

func (h *history) buildState(id domain.FullID, versionId string) (
	st *state.State, sbType coresb.SmartBlockType, ver *pb.RpcHistoryVersion, err error,
) {
	tree, sbType, err := h.treeWithId(id, versionId, true)
	if err != nil {
		return
	}

	st, _, _, _, err = sourceimpl.BuildState(id.SpaceID, nil, tree, true)
	if err != nil {
		return
	}
	if sbType.IsStoreBacked() {
		// a store-backed tree holds pb.StoreChange payloads; read as
		// pb.Change (every history read does) each looks like a user change
		// and would lend its app to the object's details. Store-backed
		// objects never show lastModifiedVia; the version row still names
		// the app (Version.integrationName).
		st.SetLastModifiedVia("")
	}
	if _, _, err = state.ApplyStateFast(id.SpaceID, st); err != nil {
		return
	}

	st.BlocksInit(st)
	heads := tree.Heads()
	if ch, e := tree.GetChange(heads[len(heads)-1]); e == nil {
		// A several-heads version is not one change. Versions listed it
		// under a synthetic id and described it by one change it recorded;
		// Show answers with that same row — the listed id, so that passing
		// it back (Show again, SetVersion, DiffVersions) selects ALL the
		// heads and not one branch of them, and that change's parents,
		// author, time and app. A single-head version is its head.
		described, versionRowId := ch, ch.Id
		multi, listed := h.multiHeadVersion(versionId)
		if !listed && len(heads) > 1 {
			// the tree was built for several heads without Versions having
			// listed them (Show of the latest version, "", on a branching
			// tree): the version gets the same canonical id a listing would
			// give it, and is described by the change a listing would
			// describe it by — the last one in tree order, which the build
			// above visited last
			versionId, multi, listed = h.recordMultiHeadVersion(heads, st.ChangeId())
		}
		if listed {
			versionRowId = versionId
			if representative, e := tree.GetChange(multi.representative); e == nil {
				described = representative
			}
		}
		var participantId string
		if described.Identity != nil {
			participantId = domain.NewParticipantId(id.SpaceID, described.Identity.Account())
		}
		ver = &pb.RpcHistoryVersion{
			Id:          versionRowId,
			PreviousIds: described.PreviousIds,
			AuthorId:    participantId,
			Time:        described.Timestamp,
		}
		changeAttribution(described).fill(ver)
	}
	return
}

func (h *history) injectLocalDetails(s *state.State, id domain.FullID, space clientspace.Space) error {
	s.SetDetailAndBundledRelation(bundle.RelationKeyId, domain.String(id.ObjectID))
	s.SetDetailAndBundledRelation(bundle.RelationKeySpaceId, domain.String(id.SpaceID))
	typeId, err := space.GetTypeIdByKey(context.Background(), s.ObjectTypeKey())
	if err != nil {
		return fmt.Errorf("get type id by key: %w", err)
	}
	s.SetDetailAndBundledRelation(bundle.RelationKeyType, domain.String(typeId))

	rawValue := s.Details().Get(bundle.RelationKeyLayout)
	if rawValue.Ok() {
		s.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, rawValue)
		return nil
	}

	typeObjectId := s.LocalDetails().GetString(bundle.RelationKeyType)
	if typeObjectId == "" {
		if currentValue := s.LocalDetails().Get(bundle.RelationKeyResolvedLayout); currentValue.Ok() {
			return nil
		}
		log.Errorf("failed to find id of object type. Falling back to basic layout")
		s.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_basic)))
		return nil
	}

	if currentValue := s.LocalDetails().Get(bundle.RelationKeyResolvedLayout); currentValue.Ok() {
		return nil
	}

	records, err := h.objectStore.SpaceIndex(id.SpaceID).QueryByIds([]string{typeObjectId})
	if err != nil || len(records) != 1 {
		log.Errorf("failed to query object %s: %v. Fallback to basic layout", typeObjectId, err)
		s.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_basic)))
		return nil
	}
	rawValue = records[0].Details.Get(bundle.RelationKeyRecommendedLayout)

	if !rawValue.Ok() {
		log.Errorf("failed to get recommended layout from details of type. Fallback to basic layout")
		s.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, domain.Int64(int64(model.ObjectType_basic)))
		return nil
	}

	s.SetDetailAndBundledRelation(bundle.RelationKeyResolvedLayout, rawValue)
	return nil
}
