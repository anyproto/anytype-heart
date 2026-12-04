package indexer

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/samber/lo"

	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/block/chats/chatmodel"
	"github.com/anyproto/anytype-heart/core/block/editor"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/block/simple/text"
	"github.com/anyproto/anytype-heart/core/block/source/sourceimpl"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	coresb "github.com/anyproto/anytype-heart/pkg/lib/core/smartblock"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/ftsearch"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/spacecore/typeprovider"
	"github.com/anyproto/anytype-heart/util/pbtypes"
	"github.com/anyproto/anytype-heart/util/slice"
)

const maxErrorsPerSession = 100

// errBatcherUpsert marks failures of the tantivy batcher itself, as opposed to
// errors preparing an object's docs: the batch is broken, so the indexing run
// must abort instead of skipping the object and continuing.
var errBatcherUpsert = errors.New("batcher upsert")

var (
	ftIndexInterval              = 10 * time.Second
	ftMaxIndexInterval           = time.Second * 60
	ftIndexForceMinInterval      = time.Second * 10
	ftBatchLimit            uint = 1000
	ftBlockMaxSize               = 1024 * 1024
	maxErrSent              atomic.Int32
)

var filesLayouts = map[model.ObjectTypeLayout]struct{}{
	model.ObjectType_file:  {},
	model.ObjectType_image: {},
	model.ObjectType_audio: {},
	model.ObjectType_video: {},
	model.ObjectType_pdf:   {},
}

func (i *indexer) ForceFTIndex() {
	select {
	case i.forceFt <- struct{}{}:
	default:
	}
}

// ftLoop runs full-text indexer
// MUST NOT be called more than once
func (i *indexer) ftLoopRoutine(ctx context.Context) {
	tickerDuration := ftIndexInterval
	ticker := time.NewTicker(tickerDuration)

	var err error
	i.ftsearchLastIndexSeq, err = i.ftsearch.LastDbState()
	if err != nil {
		log.Errorf("get last db state: %v", err)
	} else {
		err = i.store.FtQueueReconcileWithSeq(ctx, i.ftsearchLastIndexSeq)
		if err != nil {
			log.Errorf("readd after ft seq: %v", err)
		}
	}
	prevError := i.runFullTextIndexer(ctx)
	defer close(i.ftQueueFinished)
	var lastForceIndex time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := i.runFullTextIndexer(ctx)
			if err != nil {
				if prevError != nil {
					// we have an error in the previous run
					// double the ticker duration, but not more than ftMaxIndexInterval
					if tickerDuration*2 <= ftMaxIndexInterval {
						tickerDuration *= 2
						ticker.Reset(tickerDuration)
					}
				}
			} else if tickerDuration != ftIndexInterval {
				// reset ticker to the initial value
				tickerDuration = ftIndexInterval
				ticker.Reset(tickerDuration)
			}
			prevError = err
		case <-i.forceFt:
			if time.Since(lastForceIndex) > ftIndexForceMinInterval {
				prevError = i.runFullTextIndexer(ctx)
				lastForceIndex = time.Now()
			}
		}
	}
}

func (i *indexer) OnSpaceLoad(spaceId string) {
	i.spacesLock.Lock()
	defer i.spacesLock.Unlock()
	if i.spaces == nil {
		i.spaces = map[string]struct{}{}
	}
	i.spaces[spaceId] = struct{}{}
	i.ForceFTIndex()
}

func (i *indexer) OnSpaceUnload(spaceId string) {
	i.spacesLock.Lock()
	defer i.spacesLock.Unlock()
	delete(i.spaces, spaceId)
}

func (i *indexer) activeSpaces() []string {
	i.spacesLock.RLock()
	defer i.spacesLock.RUnlock()
	return lo.Keys(i.spaces)
}

func (i *indexer) runFullTextIndexer(ctx context.Context) error {
	batcher := i.ftsearch.NewAutoBatcher()

	// upsertDoc feeds one doc to the auto-flushing batcher; invalid utf-8 only
	// skips the doc, any other batcher error is fatal for the whole run
	var upsertDoc = func(objectId string, doc ftsearch.SearchDoc) error {
		err := batcher.UpsertDoc(doc)
		if err != nil {
			if strings.Contains(err.Error(), "invalid utf-8 sequence") {
				log.With("id", objectId).Warnf(err.Error())
				return nil
			}
			return fmt.Errorf("%w: %w", errBatcherUpsert, err)
		}
		return nil
	}

	var processQueuedObjects = func(objects []domain.FullTextQueuedObject) (succeed []domain.FullTextQueuedObject, ftIndexSeq uint64, err error) {
		if len(objects) == 0 {
			return nil, 0, nil
		}

		for _, object := range objects {
			select {
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			default:
			}
			// chat message docs are streamed straight into the batcher instead of
			// being returned: a queue entry can cover the whole chat history, and
			// materializing it would defeat the batcher's memory cap
			objDocs, isChat, err := i.prepareSearchDocs(ctx, object, func(doc ftsearch.SearchDoc) error {
				return upsertDoc(object.ObjectId, doc)
			})
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, errBatcherUpsert) {
					return nil, 0, err
				}
				if !errors.Is(err, domain.ErrObjectNotFound) &&
					!errors.Is(err, space.ErrSpaceNotExists) &&
					!errors.Is(err, treestorage.ErrUnknownTreeId) &&
					!errors.Is(err, sourceimpl.ErrSpaceWithoutTreeBuilder) && // rare error because of marketplace
					!errors.Is(err, editor.ErrUnexpectedSmartblockType) && // this version doesn't support some new smartblocktype
					!errors.Is(err, spacestorage.ErrTreeStorageAlreadyDeleted) {
					// some error that doesn't mean object is no longer exists
					log.With("id", object.FullId()).Errorf("prepare document for full-text indexing: %s", err)
					continue
				}
			}

			removedDocIds := make([]string, 0, len(object.DeletedMsgIds))
			if !isChat {
				objDocs, removedDocIds, err = i.filterOutNotChangedDocuments(object.ObjectId, objDocs)
			}

			// Add deleted message IDs from the queue to the removal list
			if len(object.DeletedMsgIds) > 0 {
				for _, msgId := range object.DeletedMsgIds {
					docId := domain.NewObjectPathWithMessage(object.ObjectId, msgId).String()
					removedDocIds = append(removedDocIds, docId)
				}
			}
			if err != nil {
				log.With("id", object.FullId()).Errorf("filter not changed error:: %s", err)
				// try to process the other returned values.
				continue
			}
			for _, removeId := range removedDocIds {
				err = batcher.DeleteDoc(removeId)
				if err != nil {
					return nil, 0, fmt.Errorf("batcher delete: %w", err)
				}
			}

			for _, doc := range objDocs {
				err = upsertDoc(object.ObjectId, doc)
				if err != nil {
					return nil, 0, fmt.Errorf("batcher add: %w", err)
				}
			}

			succeed = append(succeed, object)
		}

		ftIndexSeq, err = batcher.Finish()
		if err != nil {
			return nil, 0, fmt.Errorf("finish batch failed: %w", err)
		}
		if ftIndexSeq > 0 {
			// we can have 0 ftIndexSeq if all documents were filtered-out as not changed, so the batch were empty
			// as a result of this filter-out workaround we can return newer Seq for some objects and persist them in the queue
			// but it's not a big problem, in case of db corruption we may just try to reindex more objects than needed
			i.ftsearchLastIndexSeq = ftIndexSeq
		}
		return succeed, i.ftsearchLastIndexSeq, nil
	}

	err := i.store.BatchProcessFullTextQueue(i.activeSpaces, ftBatchLimit, processQueuedObjects)
	if err != nil && maxErrSent.Load() < maxErrorsPerSession {
		maxErrSent.Add(1)
		log.Errorf("list ids from full-text queue: %v", err)
	}

	// When queue processing succeeds (queue is empty or fully processed),
	// check if we need to run the FT consistency check
	if err == nil {
		i.maybeRunFTConsistencyCheck(ctx)
	}

	return err
}

func (i *indexer) filterOutNotChangedDocuments(id string, newDocs []ftsearch.SearchDoc) (changed []ftsearch.SearchDoc, removedIds []string, err error) {
	var (
		changedDocs []ftsearch.SearchDoc
		removeDocs  []string
		// todo: return new docs as a separate slice so we can avoid deletion operations in tantivy
	)

	var fields []string
	if len(newDocs) > 0 {
		// no need to query fields if we have no documents to compare (means the whole object is deleted)
		fields = []string{"Title", "Text"}
	}
	seenIds := make(map[string]struct{})
	err = i.ftsearch.Iterate(id, fields, func(doc *ftsearch.SearchDoc) bool {
		seenIds[doc.Id] = struct{}{}
		newDocIndex := slice.Find(newDocs, func(d ftsearch.SearchDoc) bool {
			return d.Id == doc.Id
		})

		if newDocIndex == -1 {
			// doc got removed
			removeDocs = append(removeDocs, doc.Id)
			return true
		} else {
			if newDocs[newDocIndex].Text != doc.Text || newDocs[newDocIndex].Title != doc.Title {
				changedDocs = append(changedDocs, newDocs[newDocIndex])
			}
		}
		return true
	})
	if err != nil {
		return nil, nil, fmt.Errorf("iterate over existing objects: %w", err)
	}

	for _, doc := range newDocs {
		if _, exists := seenIds[doc.Id]; !exists {
			// doc is new as it doesn't exist in the index
			changedDocs = append(changedDocs, doc)
		}
	}
	return changedDocs, removeDocs, nil
}

// prepareSearchDocs returns the fulltext docs for a queued object. Chat
// message docs are not returned: they are streamed into chatSink one at a
// time, because a single queue entry can cover an arbitrarily large history.
func (i *indexer) prepareSearchDocs(ctx context.Context, object domain.FullTextQueuedObject, chatSink func(doc ftsearch.SearchDoc) error) (docs []ftsearch.SearchDoc, isChat bool, err error) {
	// shortcut for deleted objects via objectstore
	// otherwise we can have race condition when object is marked as deleted but the tree is not yet deleted
	details, err := i.store.SpaceIndex(object.SpaceId).GetDetails(object.ObjectId)
	if err != nil {
		log.With("id", object.FullId()).Errorf("prepareSearchDocs: get details: %v", err)
	} else if details.GetBool(bundle.RelationKeyIsDeleted) {
		// object is deleted, no need to index it
		return
	}

	// store-owned objects (e.g. participants): fulltext docs derive from details alone,
	// loading them into the object cache would build a smartblock for nothing
	if sbType, sbTypeErr := typeprovider.SmartblockTypeFromID(object.ObjectId); sbTypeErr == nil && sbType.DetailsStoreOwned() {
		if err != nil {
			return nil, false, fmt.Errorf("get details for details-only fulltext: %w", err)
		}
		// an empty record means the object is gone from the store: no docs are
		// returned and filterOutNotChangedDocuments drops the stale ones
		return i.prepareDetailsOnlySearchDocs(object.SpaceId, object.ObjectId, details), false, nil
	}

	ctx = context.WithValue(ctx, metrics.CtxKeyEntrypoint, "index_fulltext")

	if object.MsgOrderId != "" || len(object.DeletedMsgIds) > 0 {
		return nil, true, i.indexChatMessages(ctx, object, chatSink)
	}

	var fulltextSkipped bool

	err = cache.DoContextFullID(i.picker, ctx, domain.FullID{SpaceID: object.SpaceId, ObjectID: object.ObjectId}, func(sb smartblock.SmartBlock) error {
		sbType := sb.Type()
		isChat = sbType == coresb.SmartBlockTypeChatDerivedObject || sbType == coresb.SmartBlockTypeDiscussionObject
		fulltext, _, _ := sbType.Indexable()
		if !fulltext {
			fulltextSkipped = true
			return nil
		}
		docs = append(docs, i.prepareRelationSearchDocs(object.FullId(), sb)...)
		docs = append(docs, prepareBlockSearchDocs(ctx, sb)...)
		return nil
	})

	if fulltextSkipped {
		// todo: this should be removed. objects which is not supposed to be added to fulltext index should not be added to the queue
		// but now it happens in the ftInit that some objects still can be added to the queue
		// we need to avoid TryRemoveFromCache in this case
		return docs, isChat, nil
	}
	if err != nil {
		return nil, isChat, err
	}
	_, cacheErr := i.picker.TryRemoveFromCache(ctx, object.ObjectId)
	if cacheErr != nil &&
		!errors.Is(err, domain.ErrObjectNotFound) {
		log.With("objectId", object.FullId()).Errorf("object cache remove: %v", err)
	}

	return docs, isChat, nil
}

// prepareDetailsOnlySearchDocs builds fulltext docs from objectstore details without
// loading the object, applying the same relation-doc filtering as the smartblock path.
func (i *indexer) prepareDetailsOnlySearchDocs(spaceId, objectId string, details *domain.Details) []ftsearch.SearchDoc {
	//nolint:gosec
	layout := model.ObjectTypeLayout(details.GetInt64(bundle.RelationKeyResolvedLayout))
	return i.prepareRelationSearchDocsFromDetails(domain.FullID{SpaceID: spaceId, ObjectID: objectId}, layout, details)
}

// indexChatMessages streams the queued range of chat messages (the whole
// history for FtAllOrderId) into sink as fulltext docs, one message at a time.
func (i *indexer) indexChatMessages(ctx context.Context, object domain.FullTextQueuedObject, sink func(doc ftsearch.SearchDoc) error) error {
	var afterOrderId string
	switch object.MsgOrderId {
	case "":
		return nil // only deleted messages in this queue entry, no new search docs
	case objectstore.FtAllOrderId:
		afterOrderId = ""
	default:
		afterOrderId = object.MsgOrderId
	}

	repository, err := i.chatRepository.Repository(object.SpaceId, object.ObjectId)
	if err != nil {
		return fmt.Errorf("get chat repository: %w", err)
	}

	err = repository.IterateMessagesForIndexing(ctx, afterOrderId, func(msg *chatmodel.Message) error {
		return sink(chatMessageToSearchDoc(object.ObjectId, object.SpaceId, msg))
	})
	if err != nil {
		return fmt.Errorf("iterate messages for indexing: %w", err)
	}
	return nil
}

func chatMessageToSearchDoc(objectId, spaceId string, msg *chatmodel.Message) ftsearch.SearchDoc {
	text := msg.Message.Text
	if blocksText := msg.BlocksText(); blocksText != "" {
		if text != "" {
			text += "\n"
		}
		text += blocksText
	}
	return ftsearch.SearchDoc{
		Id:        domain.NewObjectPathWithMessage(objectId, msg.Id).String(),
		SpaceId:   spaceId,
		Text:      text,
		Author:    msg.Creator,
		OrderId:   msg.OrderId,
		MessageId: msg.Id,
		Timestamp: strconv.Itoa(int(msg.CreatedAt)),
	}
}

func (i *indexer) prepareRelationSearchDocs(fullId domain.FullID, sb smartblock.SmartBlock) (docs []ftsearch.SearchDoc) {
	layout, _ := sb.Layout()
	docs = i.prepareRelationSearchDocsFromDetails(fullId, layout, sb.Details())

	if layout == model.ObjectType_note {
		snippet := sb.LocalDetails().GetString(bundle.RelationKeySnippet)
		docs = append(docs, ftsearch.SearchDoc{
			Id:      domain.NewObjectPathWithRelation(fullId.ObjectID, bundle.RelationKeySnippet.String()).String(),
			SpaceId: fullId.SpaceID,
			Text:    snippet,
		})
	}

	return docs
}

func (i *indexer) prepareRelationSearchDocsFromDetails(fullId domain.FullID, layout model.ObjectTypeLayout, details *domain.Details) (docs []ftsearch.SearchDoc) {
	for key, value := range details.Iterate() {
		format, err := i.formatFetcher.GetRelationFormatByKey(fullId.SpaceID, key)
		if err == nil && !isIndexableFormat(format) {
			continue
		}
		val := value.String()
		if format == model.RelationFormat_number {
			f := value.Float64()
			val = strconv.FormatFloat(f, 'f', -1, 64)
		}
		if val == "" {
			continue
		}
		// skip hidden relations
		bundledRel, _ := bundle.PickRelation(key) // nolint:errcheck
		if !isName(key) && bundledRel != nil && bundledRel.Hidden {
			continue
		}

		doc := ftsearch.SearchDoc{
			Id:      domain.NewObjectPathWithRelation(fullId.ObjectID, key.String()).String(),
			SpaceId: fullId.SpaceID,
			Text:    val,
		}

		_, isFile := filesLayouts[layout]
		if isName(key) && !isFile {
			doc.Title = val
			doc.Text = ""
		}

		docs = append(docs, doc)
	}

	return docs
}

func prepareBlockSearchDocs(ctx context.Context, sb smartblock.SmartBlock) (docs []ftsearch.SearchDoc) {
	// nolint:errcheck
	_ = sb.Iterate(func(b simple.Block) (isContinue bool) {
		if ctx.Err() != nil {
			return false
		}
		if tb := b.Model().GetText(); tb != nil {
			if len(strings.TrimSpace(tb.Text)) == 0 {
				return true
			}

			if len(pbtypes.GetStringList(b.Model().GetFields(), text.DetailsKeyFieldName)) > 0 {
				// block doesn't store the value itself, but it's a reference to relation
				return true
			}
			doc := ftsearch.SearchDoc{
				Id:      domain.NewObjectPathWithBlock(sb.Id(), b.Model().Id).String(),
				SpaceId: sb.SpaceID(),
			}
			if len(tb.Text) > ftBlockMaxSize {
				doc.Text = tb.Text[:ftBlockMaxSize]
			} else {
				doc.Text = tb.Text
			}
			docs = append(docs, doc)

		}
		return true
	})
	return docs
}

func isName(key domain.RelationKey) bool {
	return key == bundle.RelationKeyName || key == bundle.RelationKeyPluralName
}

func isIndexableFormat(format model.RelationFormat) bool {
	switch format {
	case model.RelationFormat_shorttext, model.RelationFormat_longtext,
		model.RelationFormat_number, model.RelationFormat_url,
		model.RelationFormat_email, model.RelationFormat_phone:
		return true
	default:
		return false
	}
}

func (i *indexer) ftInit() error {
	if ft := i.ftsearch; ft != nil {
		docCount, err := ft.DocCount()
		if err != nil {
			return err
		}
		if docCount == 0 {
			// means db got removed, lets remove the queue and reindex all objects
			err = i.store.ClearFullTextQueue(nil)
			if err != nil {
				return err
			}
			// EnqueueAllForFulltextIndexing waits for the objectstore warm-up
			// so the rebuild covers every space, not just those already open.
			// Run it off the Run path: ftInit is called synchronously from
			// StartFullTextIndex (component Run), and blocking on warm-up here
			// would stall startup / workspace open. The FT loop (started right
			// after) drains the queue as it fills. Objects not yet in the
			// store are indexed later via reindexOutdatedObjects or on
			// receiving via any-sync.
			i.goBackground(func() {
				enqErr := i.store.EnqueueAllForFulltextIndexing(i.runCtx)
				if enqErr != nil && !errors.Is(enqErr, context.Canceled) {
					log.Errorf("enqueue all for fulltext indexing: %v", enqErr)
				}
			})
		}
	}
	return nil
}

// maybeRunFTConsistencyCheck runs a one-time consistency check when the FT queue becomes empty.
// It compares objects in the object store against the FT index and enqueues missing ones.
func (i *indexer) maybeRunFTConsistencyCheck(ctx context.Context) {
	// Only run once per session
	if i.ftConsistencyCheckDone.Load() {
		return
	}

	// Check if counter needs update
	currentCounter, err := i.store.GetFTRecheckCounter(ctx)
	if err != nil {
		log.Errorf("get ft recheck counter: %v", err)
		return
	}

	if currentCounter >= ForceFTRecheckCounter {
		i.ftConsistencyCheckDone.Store(true)
		return // already up to date
	}

	// Mark as started (prevent concurrent runs)
	if !i.ftConsistencyCheckDone.CompareAndSwap(false, true) {
		return
	}

	// The check iterates only spaces registered so far; running it against a
	// partial registry would permanently skip the not-yet-opened spaces and
	// could misclassify their docs. Probe the warm-up without blocking the FT
	// loop: if stores are still loading, retry at a later queue drain.
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err = i.store.WaitStoresLoaded(waitCtx)
	cancel()
	if err != nil {
		i.ftConsistencyCheckDone.Store(false)
		return
	}

	start := time.Now()
	checked, enqueued, complete, err := i.store.RunFTConsistencyCheck(i.runCtx, i.ftsearch)
	if err != nil {
		log.Errorf("ft consistency check failed: %v", err)
		return
	}

	// Persist the counter only when the whole index was covered; an incomplete
	// run (truncated listing, skipped space, capped orphan GC) must be retried
	// next session, otherwise the remainder is never collected — the counter
	// gate short-circuits every future run.
	if complete {
		err = i.store.SetFTRecheckCounter(i.runCtx, ForceFTRecheckCounter)
		if err != nil {
			log.Errorf("save ft recheck counter: %v", err)
			return
		}
	}

	var l = log.With("checked", checked, "enqueued", enqueued, "complete", complete, "duration", time.Since(start))
	if enqueued > 0 || !complete {
		l.Warn("ft consistency check completed")
	} else {
		l.Info("ft consistency check completed")
	}
}
