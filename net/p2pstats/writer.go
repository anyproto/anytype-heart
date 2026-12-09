package p2pstats

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	anystore "github.com/anyproto/any-store/v2"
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
	// storeTimeout bounds one write of the window.
	storeTimeout = 10 * time.Second
)

// sender is the part of metrics.Service the collector uses.
type sender interface {
	IsEnabled() bool
	Send(ev anymetry.Event)
	GetAppVersion() string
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
// analytics are allowed.
type Service struct {
	*Collector

	sender  sender
	store   windowStore
	version string

	kickCh chan struct{}
	stop   chan struct{}
	done   chan struct{}
	// manual: no writer goroutine; the test runs the checks itself
	manual bool
}

// newSender returns what a collector sends through: the analytics service of
// the process. The acceptance tests replace it (integration.go).
var newSender = func() sender { return metrics.Service }

// New returns the collector component.
func New() *Service {
	s := &Service{
		Collector: newCollector(time.Now, afterFunc, runtime.GOOS == "android" || runtime.GOOS == "ios"),
		sender:    newSender(),
		kickCh:    make(chan struct{}, 1),
	}
	s.Collector.kick = s.requestWrite
	return s
}

func afterFunc(d time.Duration, f func()) (stop func()) {
	t := time.AfterFunc(d, f)
	return func() { t.Stop() }
}

func (s *Service) Name() string { return CName }

func (s *Service) Init(a *app.App) error {
	if s.store == nil {
		store, err := newWindowStore(app.MustComponent[anystoreprovider.Provider](a).GetCommonDb())
		if err != nil {
			return fmt.Errorf("init p2p stats store: %w", err)
		}
		s.store = store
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

// Run decides, once, whether the collector counts. Analytics consent cannot
// change while the process runs: a device that did not give it keeps nothing,
// and what an earlier run of this account stored is deleted.
func (s *Service) Run(ctx context.Context) error {
	if !s.sender.IsEnabled() {
		if err := s.store.Delete(ctx); err != nil {
			log.Warn("delete the p2p stats window of a device without analytics consent", zap.Error(err))
		}
		return nil
	}
	s.version = sanitizeVersion(s.sender.GetAppVersion())
	now := s.now()
	win := newWindow(dayOf(now), s.version)
	stored, found, err := s.store.Load(ctx)
	switch {
	case err != nil:
		// a document that is not the typed one is not carried on
		log.Warn("p2p stats window dropped", zap.Error(err))
	case found:
		// also a window of an earlier day or version: the first check
		// closes and sends it
		win = *stored
	}
	s.mu.Lock()
	s.win = win
	s.last = now
	// desktop runs from here on; mobile hears from the lifecycle owner
	s.running = !s.mobile
	s.mu.Unlock()
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	s.active.Store(true)
	if s.manual {
		return nil
	}
	go s.writeLoop()
	// the check at activation
	s.requestWrite()
	return nil
}

// Close writes a last checkpoint. It sends nothing: a window is sent only
// when its day is over.
func (s *Service) Close(context.Context) error {
	if !s.active.Load() {
		return nil
	}
	if s.manual {
		s.check(false)
	} else {
		close(s.stop)
		<-s.done
	}
	s.active.Store(false)
	return nil
}

// Counters returns a copy of the open window's counters, brought up to now:
// exact, before anything is rounded for the wire. For the debug surface and
// the acceptance tests.
func (s *Service) Counters() Counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active.Load() {
		s.advanceLocked(s.now())
	}
	return s.win.Counters
}

// UseClock replaces the collector's clock, for an acceptance test that wants
// exact durations: from here on time passes only when that clock says so.
func (s *Service) UseClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active.Load() {
		s.advanceLocked(s.now())
	}
	s.now = now
	s.last = now()
}

func (s *Service) requestWrite() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

// writeLoop is the one writer: every checkpoint, every rotation and every
// delete of a sent window is its own, one after the other.
func (s *Service) writeLoop() {
	defer close(s.done)
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			s.check(false)
			return
		case <-s.kickCh:
		case <-ticker.C:
		}
		s.check(true)
	}
}

// checkpoint is a copy of the open window as of one generation.
type checkpoint struct {
	win Window
	gen uint64
}

// check closes the window when its day is over or the app version changed,
// and writes a checkpoint of the open one when it changed. The counters are
// swapped under the lock; the database and the sender are used outside it.
func (s *Service) check(rotate bool) {
	if !s.active.Load() {
		// without consent nothing is counted, stored or sent
		return
	}
	s.mu.Lock()
	now := s.now()
	var closed *Window
	if rotate {
		closed = s.rotateLocked(now)
	} else {
		s.advanceLocked(now)
	}
	dirty := s.dirty || closed != nil
	s.dirty = false
	cp := checkpoint{win: s.win, gen: s.gen}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	if closed != nil {
		s.sender.Send(newEvent(closed, now))
		// sent, then deleted: the checkpoint below puts the new window in
		// its place
		if err := s.store.Delete(ctx); err != nil {
			log.Warn("delete the sent p2p stats window", zap.Error(err))
		}
	}
	if !dirty {
		return
	}
	if err := s.writeCheckpoint(ctx, cp); err != nil {
		log.Warn("p2p stats checkpoint", zap.Error(err))
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
}

// rotateLocked closes the open window when it is due and returns it. Time is
// split at the end of the window's day: what ran before midnight stays in
// the window that closes.
func (s *Service) rotateLocked(now time.Time) (closed *Window) {
	if s.win.Day == dayOf(now) && s.win.Version == s.version {
		s.advanceLocked(now)
		return nil
	}
	if end, err := endOfDay(s.win.Day); err == nil && end.Before(now) && end.After(s.last) {
		s.advanceLocked(end)
	} else if s.win.Day == dayOf(now) {
		// closed early, for the version: everything up to now is its own
		s.advanceLocked(now)
	}
	old := s.win
	s.win = newWindow(dayOf(now), s.version)
	// what is known and still holds goes on into the next window
	s.win.Counters.Adoption = old.Counters.Adoption
	if !s.adoptionSet {
		s.win.Counters.Adoption = -1
	}
	s.win.Counters.DevicesKnown = old.Counters.DevicesKnown
	s.win.Counters.WithdrawalSince = old.Counters.WithdrawalSince
	s.gen++
	s.advanceLocked(now)
	return &old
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
