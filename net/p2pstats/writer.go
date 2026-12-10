package p2pstats

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/metrics/anymetry"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
	"github.com/anyproto/anytype-heart/util/keyvaluestore"
)

// CName is the component name; the producers look the collector up by it.
const CName = p2pobs.CName

var log = logger.NewNamed(CName)

const (
	// collectionName is the collection of the account's common database that
	// holds the window; it goes with the account.
	collectionName = "p2p_stats"
	windowKey      = "window"
	// checkInterval is how often an active collector checks its window and
	// writes a checkpoint.
	checkInterval = time.Hour
)

// storeTimeout bounds one write of the window. A variable so tests can
// shorten it.
var storeTimeout = 10 * time.Second

// closeBudget bounds Close as a whole, within the caller's context: the
// account stop waits no longer for the database. A variable so tests can
// shorten it.
var closeBudget = 2 * time.Second

// sender is the part of metrics.Service the collector uses.
type sender interface {
	IsEnabled() bool
	// SendWithEnvelope takes the envelope of an event from its caller
	// instead of the identity the process has at that moment. The window of
	// an account is sent with that account's own identity, whichever account
	// the process has moved on to.
	SendWithEnvelope(ev anymetry.Event, env anymetry.Envelope)
	GetAppVersion() string
	GetStartVersion() string
	GetPlatform() string
}

// windowStore keeps the one stored window.
type windowStore interface {
	Load(ctx context.Context) (w *Window, found bool, err error)
	Save(ctx context.Context, w *Window) error
	Delete(ctx context.Context) error
}

type kvWindowStore struct {
	kv keyvaluestore.Store[[]byte]
}

func (s kvWindowStore) Load(ctx context.Context) (*Window, bool, error) {
	data, err := s.kv.Get(ctx, windowKey)
	if errors.Is(err, anystore.ErrDocNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read p2p stats window: %w", err)
	}
	w, err := decodeWindow(data)
	if err != nil {
		return nil, true, err
	}
	return w, true, nil
}

func (s kvWindowStore) Save(ctx context.Context, w *Window) error {
	data, err := encodeWindow(w)
	if err != nil {
		return err
	}
	if err = s.kv.Set(ctx, windowKey, data); err != nil {
		return fmt.Errorf("write p2p stats window: %w", err)
	}
	return nil
}

func (s kvWindowStore) Delete(ctx context.Context) error {
	if err := s.kv.Delete(ctx, windowKey); err != nil && !errors.Is(err, anystore.ErrDocNotFound) {
		return fmt.Errorf("delete p2p stats window: %w", err)
	}
	return nil
}

// Service is the collector as an app component. It is registered once, for
// the account, before the components that report to it, whether or not the
// network offers global P2P; it becomes active in Run, when it is known that
// analytics are allowed. Nothing it does can fail the start of the account:
// a collector that cannot count stays inactive.
type Service struct {
	*Collector

	sender sender
	// commonDb opens the account's common database; store is the window in
	// it, opened in Run
	commonDb func() anystore.DB
	store    windowStore
	// userId and deviceId are the account and the device this collector
	// counts for: the envelope of what it sends
	userId, deviceId string
	// deleteOwed: analytics are off and the stored window could not be
	// deleted; Close tries again
	deleteOwed bool

	// due is the window of an earlier day or version that Run found stored.
	// The writer sends it, then stores the new window over it, before any
	// checkpoint; until then the stored document is that window. finished
	// is a day that ended unsent while the collector closes: every check
	// from then on stores it in place of the open window, once
	// (finishedStored). All three are guarded by mu.
	due            *Window
	finished       *Window
	finishedStored bool

	// writes is what every write of the window runs within, from Run on;
	// Close cancels it when its budget is used up (stopWrites), and only
	// then (budgetSpent).
	writes     context.Context
	stopWrites context.CancelFunc

	// packagedRelays tells the number of relays in the packaged list (New)
	packagedRelays func() int

	// checkMu runs the checks one at a time
	checkMu sync.Mutex
	kickCh  chan struct{}
	stop    chan struct{}
	done    chan struct{}
	// manual: no writer goroutine; the test runs the checks itself
	manual bool
}

// heartbeatInterval is how often the collector reads its clocks while the
// process runs (Collector.heartbeat).
const heartbeatInterval = 10 * time.Second

// newSender returns what a collector sends through: the analytics service of
// the process. The acceptance tests replace it (integration.go).
var newSender = func() sender { return metrics.Service }

// New returns the collector component. packagedRelays tells the number of
// account-record relays in the network packaged with the app: each is
// counted on its own. It is asked in Run, and only by a collector that
// counts.
func New(packagedRelays func() int) *Service {
	s := &Service{
		Collector:      newCollector(time.Now, afterFunc, runtime.GOOS == "android" || runtime.GOOS == "ios", 0),
		sender:         newSender(),
		kickCh:         make(chan struct{}, 1),
		packagedRelays: packagedRelays,
	}
	s.Collector.heartbeat = heartbeatInterval
	s.Collector.kick = s.requestWrite
	return s
}

func afterFunc(d time.Duration, f func()) (stop func()) {
	t := time.AfterFunc(d, f)
	return func() { t.Stop() }
}

func (s *Service) Name() string { return CName }

// Init only looks its neighbours up. It touches no storage and returns no
// error.
func (s *Service) Init(a *app.App) error {
	if provider, err := app.GetComponent[anystoreprovider.Provider](a); err == nil && s.commonDb == nil {
		s.commonDb = provider.GetCommonDb
	}
	if account, err := app.GetComponent[accountservice.Service](a); err == nil {
		if keys := account.Account(); keys != nil {
			s.deviceId = keys.PeerId
			if keys.SignKey != nil {
				s.userId = keys.SignKey.GetPublic().Account()
			}
		}
	}
	return nil
}

// newWindowStore keeps the window in a collection of the account's common
// database.
func newWindowStore(db anystore.DB) (windowStore, error) {
	kv, err := keyvaluestore.New(db, collectionName, keyvaluestore.BytesMarshal, keyvaluestore.BytesUnmarshal)
	if err != nil {
		return nil, fmt.Errorf("open the p2p stats collection: %w", err)
	}
	return kvWindowStore{kv: kv}, nil
}

// existingWindowStore opens the collection only if it is there: a device
// without analytics consent creates nothing.
func existingWindowStore(ctx context.Context, db anystore.DB) (store windowStore, found bool, err error) {
	coll, err := db.OpenCollection(ctx, collectionName)
	if errors.Is(err, anystore.ErrCollectionNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open the p2p stats collection: %w", err)
	}
	return kvWindowStore{kv: keyvaluestore.NewFromCollection(coll, keyvaluestore.BytesMarshal, keyvaluestore.BytesUnmarshal)}, true, nil
}

// deleteStored deletes the window of a device without analytics consent.
func (s *Service) deleteStored(ctx context.Context) error {
	store := s.store
	if store == nil {
		if s.commonDb == nil {
			return nil
		}
		existing, found, err := existingWindowStore(ctx, s.commonDb())
		if err != nil || !found {
			return err
		}
		store = existing
	}
	return store.Delete(ctx)
}

// Run decides, once, whether the collector counts. Analytics consent cannot
// change while the process runs: a device that did not give it keeps nothing,
// and what an earlier run of this account stored is deleted. Run never
// returns an error: whatever fails, the account starts, and the collector
// stays inactive.
func (s *Service) Run(ctx context.Context) error {
	if !s.sender.IsEnabled() {
		if err := s.deleteStored(ctx); err != nil {
			// tried again in Close; and a later run that has consent sends
			// nothing it finds before it could not have deleted it either
			s.deleteOwed = true
			log.Warn("delete the p2p stats window of a device without analytics consent", zap.Error(err))
		}
		return nil
	}
	if s.store == nil {
		if s.commonDb == nil {
			log.Warn("p2p stats inactive: no common database")
			return nil
		}
		store, err := newWindowStore(s.commonDb())
		if err != nil {
			log.Warn("p2p stats inactive", zap.Error(err))
			return nil
		}
		s.store = store
	}
	stored, found, err := s.store.Load(ctx)
	if err != nil && !errors.Is(err, errInvalidWindow) {
		// The database did not answer. Starting from zero would write over a
		// window that is stored and fine: nothing is counted in this run.
		log.Warn("p2p stats inactive: the stored window cannot be read", zap.Error(err))
		return nil
	}
	if err != nil {
		// a document that is not the typed one is not carried on
		log.Warn("p2p stats window dropped", zap.Error(err))
		found = false
	}
	if s.packagedRelays != nil {
		s.relays = min(max(s.packagedRelays(), 0), maxPackagedRelays)
	}
	now := s.now()
	version := collectedVersion(s.sender.GetAppVersion())
	win := newWindow(dayOf(now), version, s.relays)
	var due *Window
	switch {
	case found && stored.Day == win.Day && stored.Version == version:
		// a window goes on with the relays it has, and with the ones the
		// packaged list has gained: this run counts each of them on its own
		relays := max(stored.Relays, win.Relays)
		win = *stored
		win.Relays = relays
	case found:
		// The window of an earlier day or version is closed here, before a
		// single callback can reach it, and sent as that run left it. Run
		// writes nothing: the writer sends it and stores the new window.
		due = stored
	}
	s.mu.Lock()
	s.version = version
	s.setWindowLocked(win)
	s.due = due
	if due != nil {
		s.dirty = true
		s.requestWrite()
	}
	s.last = now
	// desktop runs from here on; mobile hears from the lifecycle owner
	s.running = !s.mobile
	s.mu.Unlock()
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	s.writes, s.stopWrites = context.WithCancel(context.Background())
	s.active.Store(true)
	if s.manual {
		return nil
	}
	go s.writeLoop()
	return nil
}

// send hands a closed window to the analytics service, with the envelope of
// this collector's own account.
func (s *Service) send(w *Window) {
	ev := newEvent(w)
	s.sender.SendWithEnvelope(ev, anymetry.Envelope{
		AppVersion:   s.sender.GetAppVersion(),
		StartVersion: s.sender.GetStartVersion(),
		DeviceId:     s.deviceId,
		Platform:     s.sender.GetPlatform(),
		UserId:       s.userId,
	})
}

// Close writes a last checkpoint. It sends nothing: a window is sent only
// when its day is over, and never by a collector that is closing.
//
// Close is bounded: by the caller's context, and by closeBudget in all. A
// write the database does not take within that is given up, the one in
// flight included, and none is tried after it: what was counted since the
// last checkpoint is lost, and the account stop does not wait for it.
func (s *Service) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, closeBudget)
	defer cancel()
	if s.deleteOwed {
		if err := s.deleteStored(ctx); err != nil {
			log.Warn("delete the p2p stats window of a device without analytics consent", zap.Error(err))
		} else {
			s.deleteOwed = false
		}
	}
	if !s.active.Load() {
		return nil
	}
	// the writes, the one in flight included, end with the budget
	stopWrites := context.AfterFunc(ctx, s.stopWrites)
	defer stopWrites()
	defer s.stopWrites()
	// From here on no check rotates or sends, also one that is asked for
	// already and waits for the check that runs right now. Only that one,
	// which began before Close, can still send.
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	if s.manual {
		s.check(false)
	} else {
		close(s.stop)
		<-s.done
	}
	s.active.Store(false)
	return nil
}

func (s *Service) requestWrite() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

// writeLoop is the one writer: every checkpoint and every send of a closed
// window is its own, one after the other. It also beats the heart of the
// clocks.
func (s *Service) writeLoop() {
	defer close(s.done)
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	beat := time.NewTicker(heartbeatInterval)
	defer beat.Stop()
	for {
		select {
		case <-s.stop:
			s.check(false)
			return
		case <-beat.C:
			s.Heartbeat()
			continue
		case <-s.kickCh:
		case <-ticker.C:
		}
		s.check(true)
	}
}

// checkpoint is a copy of a window as of one generation.
type checkpoint struct {
	win Window
	gen uint64
}

// check sends the windows that were closed and writes a checkpoint of the
// open one when it changed. With rotate it also closes a window whose day is
// over. The counters are swapped under the lock; the database and the sender
// are used outside it. A collector that is closing rotates and sends
// nothing.
func (s *Service) check(rotate bool) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	if !s.active.Load() {
		// without consent nothing is counted, stored or sent
		return
	}
	s.mu.Lock()
	if s.due != nil && s.closing {
		// the stored document is the due window: the next start sends it
		s.mu.Unlock()
		return
	}
	due := s.due
	s.due = nil
	now := s.now()
	if rotate && !s.closing {
		s.advanceLocked(now)
	} else {
		s.accrueLocked(now)
	}
	s.foldHotLocked()
	s.expireHandoversLocked(now)
	closed := s.closed
	s.closed = nil
	dirty := s.dirty || len(closed) > 0
	s.dirty = false
	cp := checkpoint{win: s.win, gen: s.gen}
	// A collector that closes and has used up its budget, under the write in
	// flight or before, tries no fresh write. A write that ran out of its
	// own time earlier says nothing about the budget: the database may have
	// recovered since.
	spent := s.closing && s.budgetSpent()
	if spent {
		dirty = false
	}
	keep := false
	if s.closing {
		// A day ended and its window was not sent before the collector
		// closes. It is not sent now. The complete day is what is kept: the
		// next start sends it, and what the new day has counted, also in a
		// later check, is given up for it.
		if len(closed) > 0 && s.finished == nil {
			finished := closed[0]
			s.finished = &finished
		}
		closed = nil
		if s.finished != nil {
			if s.finishedStored {
				s.mu.Unlock()
				return
			}
			cp.win, keep, dirty = *s.finished, true, !spent
		}
	}
	s.mu.Unlock()

	if due != nil {
		s.send(due)
	}
	for i := range closed {
		s.send(&closed[i])
	}
	if !dirty {
		return
	}
	writes := s.writes
	if writes == nil {
		writes = context.Background()
	}
	ctx, cancel := context.WithTimeout(writes, storeTimeout)
	defer cancel()
	var err error
	if keep {
		if err = s.store.Save(ctx, &cp.win); err == nil {
			s.mu.Lock()
			s.finishedStored = true
			s.mu.Unlock()
		}
	} else {
		err = s.writeCheckpoint(ctx, cp)
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
	if err != nil {
		log.Warn("p2p stats checkpoint", zap.Error(err))
	}
}

// budgetSpent reports whether Close has used up its budget: it cancels the
// writes then, and nothing else does.
func (s *Service) budgetSpent() bool {
	return s.writes != nil && s.writes.Err() != nil
}

// writeCheckpoint stores a checkpoint unless the window it was taken of has
// been rotated since: a checkpoint that is late must not bring a window back
// that was sent.
func (s *Service) writeCheckpoint(ctx context.Context, cp checkpoint) error {
	s.mu.Lock()
	stale := cp.gen != s.gen
	s.mu.Unlock()
	if stale {
		return nil
	}
	return s.store.Save(ctx, &cp.win)
}

var _ app.ComponentRunnable = (*Service)(nil)
