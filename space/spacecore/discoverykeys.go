package spacecore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/clientspaceproto"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/space/spacecore/storage"
	"github.com/anyproto/anytype-heart/util/keyvaluestore"
)

// negativeRetryAfter bounds how often a space whose key could not be derived
// from storage is retried. A context that ended is no such failure: the
// space is retried at the next chance.
const negativeRetryAfter = time.Minute

// discoveryKeysCollection is the collection of the account's common database
// that keeps the discovery keys: space id → key.
const discoveryKeysCollection = "space_discovery_keys"

// discoveryKeySize is the size of a discovery key
// (clientspaceproto.DeriveDiscoveryKey); a stored value of another size is
// not one.
const discoveryKeySize = 32

// discoveryKeyLoadTimeout bounds the one read of the stored keys, and
// discoveryKeyStoreTimeout one write.
const (
	discoveryKeyLoadTimeout  = 10 * time.Second
	discoveryKeyStoreTimeout = 5 * time.Second
)

// Timings of the backfill; variables so tests can shorten them.
var (
	// discoveryKeyBackfillDelay is how long after the start the backfill
	// waits: the start, and the spaces it loads, go first
	discoveryKeyBackfillDelay = 30 * time.Second
	// discoveryKeyBackfillTimeout bounds the derivation of one space
	discoveryKeyBackfillTimeout = 30 * time.Second
)

// discoveryKeySource keeps the per-space LAN discovery keys the
// SpaceExchangeV2 tokens are built from. The key is HKDF over the space's
// first ACL read key, which never rotates, so a key once derived holds for
// good: it is kept in the account's common database and never expires.
//
// The exchanges open no space database for a key: a space without one is
// left out of the exchange. A key becomes known when the space loads, or at
// an exchange while it is loaded (fromAcl, over the ACL in memory), from the
// derived tech space (seed), and, for the spaces that are on disk and never
// loaded, from the backfill that reads their ACL from storage once (get).
type discoveryKeySource struct {
	storage storage.ClientStorage
	keys    *accountdata.AccountKeys
	// db is the common database the keys are kept in; nil keeps them in
	// memory only
	db func() anystore.DB

	mu       sync.Mutex
	derived  map[string][]byte
	failedAt map[string]time.Time
	// loaded: the stored keys were read; store is their collection, nil
	// without a database
	loaded bool
	store  keyvaluestore.Store[[]byte]
}

func newDiscoveryKeySource(store storage.ClientStorage, keys *accountdata.AccountKeys) *discoveryKeySource {
	return &discoveryKeySource{
		storage:  store,
		keys:     keys,
		derived:  map[string][]byte{},
		failedAt: map[string]time.Time{},
	}
}

// keepIn makes the source keep the keys in the common database db returns.
// Call it before the first use.
func (d *discoveryKeySource) keepIn(db func() anystore.DB) {
	d.db = db
}

// load reads the stored keys now, so that no later use waits for the read.
func (d *discoveryKeySource) load() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked()
}

// loadLocked reads the stored keys, once: one read of one collection, and
// no space database.
func (d *discoveryKeySource) loadLocked() {
	if d.loaded {
		return
	}
	d.loaded = true
	if d.db == nil {
		return
	}
	db := d.db()
	if db == nil {
		return
	}
	store, err := keyvaluestore.New(db, discoveryKeysCollection, keyvaluestore.BytesMarshal, keyvaluestore.BytesUnmarshal)
	if err != nil {
		log.Warn("open the discovery keys collection", zap.Error(err))
		return
	}
	d.store = store
	ctx, cancel := context.WithTimeout(context.Background(), discoveryKeyLoadTimeout)
	defer cancel()
	it := store.Iterator(ctx)
	for spaceId, key := range it.All() {
		if len(key) != discoveryKeySize {
			continue
		}
		if _, known := d.derived[spaceId]; !known {
			d.derived[spaceId] = bytes.Clone(key)
		}
	}
	if err = it.Err(); err != nil {
		// what was read is used; the rest comes back as the spaces load
		log.Warn("read the stored discovery keys", zap.Error(err))
	}
}

// seed records a key derived without storage (the derived tech space, whose
// ACL root follows from the account keys). It is not stored: it is derived
// again at every start, without a database.
func (d *discoveryKeySource) seed(spaceId string, key []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked()
	d.derived[spaceId] = key
	delete(d.failedAt, spaceId)
}

// DiscoveryKeys returns the known discovery keys of the given spaces, keyed by
// spaceId. It opens no space database: a space without a known key is absent
// from the result.
func (d *discoveryKeySource) DiscoveryKeys(_ context.Context, spaceIds []string) map[string][]byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked()
	out := make(map[string][]byte, len(spaceIds))
	for _, id := range spaceIds {
		if key, ok := d.derived[id]; ok {
			out[id] = key
		}
	}
	return out
}

// cached returns the known key of the space, nil when there is none.
func (d *discoveryKeySource) cached(spaceId string) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked()
	return d.derived[spaceId]
}

// remember records a derived key and stores it. It reports whether the key
// was new.
func (d *discoveryKeySource) remember(spaceId string, key []byte) bool {
	d.mu.Lock()
	d.loadLocked()
	if known, ok := d.derived[spaceId]; ok && bytes.Equal(known, key) {
		d.mu.Unlock()
		return false
	}
	d.derived[spaceId] = key
	delete(d.failedAt, spaceId)
	store := d.store
	d.mu.Unlock()
	if store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), discoveryKeyStoreTimeout)
		defer cancel()
		if err := store.Set(ctx, spaceId, key); err != nil {
			// known for this run; the next one derives it again
			log.Warn("store the discovery key", zap.String("spaceId", spaceId), zap.Error(err))
		}
	}
	return true
}

// fromAcl takes the key of a space from its ACL in memory: the space is
// loaded, so no database is opened for it. It reports whether the key was
// new.
func (d *discoveryKeySource) fromAcl(spaceId string, acl list.AclList) (bool, error) {
	if d.cached(spaceId) != nil {
		return false, nil
	}
	acl.RLock()
	key, err := discoveryKeyOf(acl, spaceId)
	acl.RUnlock()
	if err != nil {
		return false, err
	}
	return d.remember(spaceId, key), nil
}

// get returns the key of the space, and derives it from the space's storage
// when it is not known. Only the backfill calls it: it opens the space's
// database.
func (d *discoveryKeySource) get(ctx context.Context, spaceId string) ([]byte, error) {
	d.mu.Lock()
	d.loadLocked()
	if key, ok := d.derived[spaceId]; ok {
		d.mu.Unlock()
		return key, nil
	}
	if at, ok := d.failedAt[spaceId]; ok && time.Since(at) < negativeRetryAfter {
		d.mu.Unlock()
		return nil, errDiscoveryKeyFailedRecently
	}
	d.mu.Unlock()

	key, err := d.derive(ctx, spaceId)
	if err != nil {
		log.Debug("discovery key unavailable", zap.String("spaceId", spaceId), zap.Error(err))
		// a context that ended says nothing about the space: it is not held
		// against it
		if ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			d.mu.Lock()
			d.failedAt[spaceId] = time.Now()
			d.mu.Unlock()
		}
		return nil, fmt.Errorf("derive discovery key: %w", err)
	}
	d.remember(spaceId, key)
	return key, nil
}

var errDiscoveryKeyFailedRecently = errors.New("discovery key derivation failed recently")

// derive reads the space's ACL from storage and takes the first read key — the
// one minted at space creation, held by every member and never rotated.
func (d *discoveryKeySource) derive(ctx context.Context, spaceId string) ([]byte, error) {
	// WaitSpaceStorage opens a fresh anystore db on every call — it keeps no
	// cache — so this handle is ours to close, separately from any handle the
	// loaded space holds on the same file
	st, err := d.storage.WaitSpaceStorage(ctx, spaceId)
	if err != nil {
		return nil, fmt.Errorf("wait space storage: %w", err)
	}
	defer func() {
		// closed also when ctx ended meanwhile: the handle is ours
		if closeErr := st.Close(context.WithoutCancel(ctx)); closeErr != nil {
			log.Warn("close space storage after discovery key derive",
				zap.String("spaceId", spaceId), zap.Error(closeErr))
		}
	}()
	aclStorage, err := st.AclStorage()
	if err != nil {
		return nil, fmt.Errorf("acl storage: %w", err)
	}
	aclList, err := list.BuildAclListWithIdentity(d.keys, aclStorage, recordverifier.NewValidateFull())
	if err != nil {
		return nil, fmt.Errorf("build acl list: %w", err)
	}
	return discoveryKeyOf(aclList, spaceId)
}

// discoveryKeyOf derives the discovery key of the space from its ACL. The
// caller holds the ACL's lock when others may use it.
func discoveryKeyOf(acl list.AclList, spaceId string) ([]byte, error) {
	firstKeys, ok := acl.AclState().Keys()[acl.Id()]
	if !ok || firstKeys.ReadKey == nil {
		return nil, list.ErrNoReadKey
	}
	key, err := clientspaceproto.DeriveDiscoveryKey(firstKeys.ReadKey, spaceId)
	if err != nil {
		return nil, fmt.Errorf("derive discovery key: %w", err)
	}
	return key, nil
}

// keyWork tracks the work on discovery keys that runs in the background, so
// that Close can stop and wait for it.
type keyWork struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// start runs fn in the background unless the service closes.
func (w *keyWork) start(fn func()) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.wg.Add(1)
	w.mu.Unlock()
	go func() {
		defer w.wg.Done()
		fn()
	}()
}

// close starts nothing more and waits for what runs.
func (w *keyWork) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.wg.Wait()
}

// learnDiscoveryKeyOfLoaded takes the discovery key of a space that was just
// loaded, unless it is known already: the ACL is not even looked at then. It
// runs in the background: the cache load does not wait for the ACL's lock or
// for the write of the key.
func (s *service) learnDiscoveryKeyOfLoaded(spaceId string, sp commonspace.Space) {
	if s.discoveryKeys == nil || s.discoveryKeys.cached(spaceId) != nil {
		return
	}
	acl := sp.Acl()
	if acl == nil {
		return
	}
	s.keyWork.start(func() { s.learnDiscoveryKey(spaceId, acl) })
}

// learnDiscoveryKey takes the discovery key of a loaded space from its ACL in
// memory. A key that is new starts a re-exchange: the devices and LAN peers
// asked before did not hear about the space.
func (s *service) learnDiscoveryKey(spaceId string, acl list.AclList) {
	if s.discoveryKeys == nil || acl == nil {
		return
	}
	added, err := s.discoveryKeys.fromAcl(spaceId, acl)
	if err != nil || !added {
		// a space without a read key yet gets its key at a later load
		return
	}
	if s.reexchange != nil {
		s.reexchange.trigger()
	}
}

// exchangeDiscoveryKeys returns the discovery keys an exchange sends for the
// given spaces: the known ones, and, for a loaded space without one (its read
// key came after it loaded, as when a join is accepted), the key from its ACL
// in memory. It loads no space and opens no database.
func (s *service) exchangeDiscoveryKeys(ctx context.Context, spaceIds []string) map[string][]byte {
	keys := s.discoveryKeys.DiscoveryKeys(ctx, spaceIds)
	if len(keys) == len(spaceIds) {
		return keys
	}
	peeker, ok := s.spaceCache.(ocache.Peeker)
	if !ok {
		return keys
	}
	added := false
	for _, id := range spaceIds {
		if _, known := keys[id]; known {
			continue
		}
		v, state := peeker.Peek(id, false)
		if state != ocache.PeekHit {
			continue
		}
		sp, ok := v.(*AnySpace)
		if !ok {
			continue
		}
		acl := sp.Acl()
		if acl == nil {
			continue
		}
		if fresh, err := s.discoveryKeys.fromAcl(id, acl); err == nil && fresh {
			keys[id] = s.discoveryKeys.cached(id)
			added = true
		}
	}
	if added && s.reexchange != nil {
		// the peers asked before did not hear about these spaces
		s.reexchange.trigger()
	}
	return keys
}

// runDiscoveryKeyBackfill starts the backfill after discoveryKeyBackfillDelay.
// Close stops it and waits for it.
func (s *service) runDiscoveryKeyBackfill() {
	s.keyWork.start(func() {
		timer := time.NewTimer(discoveryKeyBackfillDelay)
		defer timer.Stop()
		select {
		case <-s.componentCtx.Done():
			return
		case <-timer.C:
		}
		s.backfillDiscoveryKeys(s.componentCtx)
	})
}

// backfillDiscoveryKeys derives, from storage, the key of every space on disk
// that has none: the spaces that were never loaded since keys are kept. One
// space at a time, each once: a key that is stored is never derived again.
// A key that is new starts one re-exchange at the end.
func (s *service) backfillDiscoveryKeys(ctx context.Context) {
	// the tech space's key needs no storage
	s.techSpaceExchangeInfo()
	ids, err := s.spaceStorageProvider.AllSpaceIds()
	if err != nil {
		log.Warn("discovery key backfill: all space ids", zap.Error(err))
		return
	}
	derived := false
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if s.discoveryKeys.cached(id) != nil {
			continue
		}
		spaceCtx, cancel := context.WithTimeout(ctx, discoveryKeyBackfillTimeout)
		_, err := s.discoveryKeys.get(spaceCtx, id)
		cancel()
		if err == nil {
			derived = true
		}
	}
	if derived && ctx.Err() == nil && s.reexchange != nil {
		s.reexchange.trigger()
	}
}
