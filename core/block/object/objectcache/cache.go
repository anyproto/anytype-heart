package objectcache

import (
	"context"
	"errors"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace/object/tree/treestorage"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/object/payloadcreator"
	"github.com/anyproto/anytype-heart/core/block/source"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

var log = logging.Logger("anytype-mw-object-cache")

type ctxKey int

const (
	optsKey ctxKey = iota

	ObjectLoadTimeout = time.Minute * 3
)

type treeCreateCache struct {
	initFunc smartblock.InitFunc
}

type cacheOpts struct {
	spaceId      string
	createOption *treeCreateCache
	buildOption  source.BuildOptions
	putObject    smartblock.SmartBlock
}

type InitFunc = func(id string) *smartblock.InitContext

type ObjectFactory interface {
	InitObject(space smartblock.Space, id string, initCtx *smartblock.InitContext) (sb smartblock.SmartBlock, err error)
}

type Cache interface {
	payloadcreator.PayloadCreator

	CreateTreeObject(ctx context.Context, params TreeCreationParams) (sb smartblock.SmartBlock, err error)
	CreateTreeObjectWithPayload(ctx context.Context, payload treestorage.TreeStorageCreatePayload, initFunc InitFunc) (sb smartblock.SmartBlock, err error)
	DeriveTreeObject(ctx context.Context, params TreeDerivationParams) (sb smartblock.SmartBlock, err error)
	DeriveTreeObjectWithAccountSignature(ctx context.Context, params TreeDerivationParams) (sb smartblock.SmartBlock, err error)
	GetObject(ctx context.Context, id string) (sb smartblock.SmartBlock, err error)
	GetObjectWithTimeout(ctx context.Context, id string) (sb smartblock.SmartBlock, err error)
	DoLockedIfNotExists(objectID string, proc func() error) error
	// DoIfLoaded runs apply with the object locked if the object is in the cache, and
	// never loads it. An object that is being loaded is waited for, for as long as ctx
	// lasts; found tells whether apply ran.
	DoIfLoaded(ctx context.Context, objectID string, apply func(sb smartblock.SmartBlock) error) (found bool, err error)
	FilterNotExists(ids []string) []string
	Remove(ctx context.Context, objectID string) error
	TryRemove(objectId string) (bool, error)
	CloseBlocks()

	Close(ctx context.Context) error
}

type objectCache struct {
	personalSpaceId string
	objectFactory   ObjectFactory
	accountService  accountservice.Service
	cache           ocache.OCache
	closing         chan struct{}
	space           smartblock.Space
}

func New(accountService accountservice.Service, objectFactory ObjectFactory, personalSpaceId string, space smartblock.Space) Cache {
	c := &objectCache{
		personalSpaceId: personalSpaceId,
		accountService:  accountService,
		objectFactory:   objectFactory,
		closing:         make(chan struct{}),
		space:           space,
	}
	c.cache = ocache.New(
		c.cacheLoad,
		// ocache.WithLogger(log.Desugar()),
		ocache.WithGCPeriod(time.Minute),
		// TODO: [MR] Get ttl from config
		ocache.WithTTL(time.Duration(60)*time.Second),
	)
	return c
}

func (c *objectCache) Close(_ context.Context) error {
	close(c.closing)
	return c.cache.Close()
}

func ContextWithCreateOption(ctx context.Context, initFunc smartblock.InitFunc) context.Context {
	return context.WithValue(ctx, optsKey, cacheOpts{
		createOption: &treeCreateCache{
			initFunc: initFunc,
		},
	})
}

func ContextWithBuildOptions(ctx context.Context, buildOpts source.BuildOptions) context.Context {
	return context.WithValue(ctx,
		optsKey,
		cacheOpts{
			buildOption: buildOpts,
		},
	)
}

func (c *objectCache) cacheLoad(ctx context.Context, id string) (value ocache.Object, err error) {
	opts := ctx.Value(optsKey).(cacheOpts)
	buildObject := func(id string) (sb smartblock.SmartBlock, err error) {
		initCtx := &smartblock.InitContext{
			Ctx:       ctx,
			BuildOpts: opts.buildOption,
			SpaceID:   opts.spaceId,
		}
		return c.objectFactory.InitObject(c.space, id, initCtx)
	}
	createObject := func() (sb smartblock.SmartBlock, err error) {
		initCtx := opts.createOption.initFunc(id)
		initCtx.IsNewObject = true
		initCtx.Ctx = ctx
		initCtx.SpaceID = opts.spaceId
		initCtx.BuildOpts = opts.buildOption
		return c.objectFactory.InitObject(c.space, id, initCtx)
	}

	switch {
	case opts.createOption != nil:
		return createObject()
	case opts.putObject != nil:
		// putting object through cache
		return opts.putObject, nil
	default:
		break
	}

	return buildObject(id)
}

func (c *objectCache) GetObject(ctx context.Context, id string) (sb smartblock.SmartBlock, err error) {
	ctx = updateCacheOpts(ctx, func(opts cacheOpts) cacheOpts {
		opts.spaceId = c.space.Id()
		return opts
	})
	v, err := c.cache.Get(ctx, id)
	if err != nil {
		return
	}
	return v.(smartblock.SmartBlock), nil
}

func (c *objectCache) Remove(ctx context.Context, objectID string) error {
	_, err := c.cache.Remove(ctx, objectID)
	return err
}

func (c *objectCache) TryRemove(objectId string) (bool, error) {
	return c.cache.TryRemove(objectId)
}

func (c *objectCache) GetObjectWithTimeout(ctx context.Context, id string) (sb smartblock.SmartBlock, err error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ObjectLoadTimeout)
		defer cancel()
	}
	return c.GetObject(ctx, id)
}

func (c *objectCache) DoLockedIfNotExists(objectID string, proc func() error) error {
	return c.cache.DoLockedIfNotExists(objectID, proc)
}

// DoIfLoaded is DoCtx for an object that is in the cache, without the load: an id the
// cache does not hold gives found == false and no error. An entry that is being loaded
// is waited for; if its load fails, or ctx ends first, that is the error.
//
// An entry that is being closed is waited for as well, because DoLockedIfNotExists still
// counts it: after found == false the caller can take the cache lock and find the id
// gone (a close that begins right after the wait is waited for at the caller's next
// call). And apply
// only ever runs on the instance the cache holds at that moment: the instance is looked
// at again once its lock is taken, since the cache may have closed it, and loaded the
// object anew, while the lock was waited for. That look also counts as a use of the
// object, as a Get does.
func (c *objectCache) DoIfLoaded(ctx context.Context, objectID string, apply func(sb smartblock.SmartBlock) error) (found bool, err error) {
	peeker, canPeek := c.cache.(ocache.Peeker)
	for {
		if canPeek {
			if err = peeker.WaitClosing(ctx, objectID); err != nil {
				return false, err
			}
		}
		v, err := c.cache.Pick(ctx, objectID)
		if err != nil {
			if !errors.Is(err, ocache.ErrNotExists) {
				return false, err
			}
			return false, nil
		}
		sb := v.(smartblock.SmartBlock)
		sb.Lock()
		if canPeek {
			if current, state := peeker.Peek(objectID, true); state != ocache.PeekHit || current != v {
				sb.Unlock()
				continue
			}
		}
		err = apply(sb)
		sb.Unlock()
		return true, err
	}
}

// FilterNotExists returns the subset of ids that are not present in the cache
// (neither loaded nor currently loading), preserving input order.
//
// Unlike DoLockedIfNotExists it never holds the cache mutex across a callback,
// so callers can safely use it to pre-filter ids and then perform store writes
// (e.g. inside a write transaction) without nesting the cache lock and the
// any-store write connection — the lock-order inversion that otherwise
// deadlocks against object loads. It uses an already-cancelled context so
// ocache.Pick returns immediately: an absent id yields ErrNotExists; a
// loaded/loading id yields nil or context.Canceled. Only ErrNotExists is
// treated as "not in cache", matching DoLockedIfNotExists semantics (a loading
// entry counts as existing and is skipped).
func (c *objectCache) FilterNotExists(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	notExists := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, err := c.cache.Pick(ctx, id); errors.Is(err, ocache.ErrNotExists) {
			notExists = append(notExists, id)
		}
	}
	return notExists
}

func (c *objectCache) CloseBlocks() {
	c.cache.ForEach(func(v ocache.Object) (isContinue bool) {
		ob := v.(smartblock.SmartBlock)
		ob.Lock()
		ob.ObjectCloseAllSessions()
		ob.Unlock()
		return true
	})
}

func CacheOptsWithRemoteLoadDisabled(ctx context.Context) context.Context {
	return updateCacheOpts(ctx, func(opts cacheOpts) cacheOpts {
		opts.buildOption.DisableRemoteLoad = true
		return opts
	})
}

func updateCacheOpts(ctx context.Context, update func(opts cacheOpts) cacheOpts) context.Context {
	opts, ok := ctx.Value(optsKey).(cacheOpts)
	if !ok {
		opts = cacheOpts{}
	}
	return context.WithValue(ctx, optsKey, update(opts))
}
