// Package keyusage records when each API key was last used.
//
// Every authenticated use updates an in-memory time; the times are saved into
// the keys' own app-link files (wallet.UpdateAppLinkLastUsed) only in batches:
// on a timer, when the app starts closing, and when the API service closes.
// A key file is a signed credential, so it is rewritten at most once per
// batch, and only for keys used since their last save.
//
// Losing the newest times to a crash is accepted: the value is shown in the
// UI and never decides what a key may do.
package keyusage

import (
	"errors"
	"sync"
	"time"

	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

var log = logging.Logger("api-key-usage")

// Saver saves a key's last use. wallet.Wallet implements it.
type Saver interface {
	UpdateAppLinkLastUsed(appHash string, lastUsedAt int64) error
}

// Tracker holds the last use of every key seen by this process and saves the
// times that are newer than what it last saved.
type Tracker struct {
	saver Saver
	now   func() time.Time

	mu sync.Mutex
	// used is the last use seen by this process, in unix seconds, by app hash.
	used map[string]int64
	// saved is the time last handed to the saver for each key, so a flush
	// writes only the keys used since.
	saved map[string]int64

	// flushMu runs one flush at a time: the timer, the closing signal and
	// Close may all ask for one. It also guards closed.
	flushMu sync.Mutex
	// closed is set by Close; every later Flush is a no-op.
	closed bool

	loopMu sync.Mutex
	stop   chan struct{}
	done   chan struct{}
}

// New returns a tracker that saves through saver.
func New(saver Saver) *Tracker {
	return &Tracker{
		saver: saver,
		now:   time.Now,
		used:  make(map[string]int64),
		saved: make(map[string]int64),
	}
}

// Touch records that the key with this app hash was just used. It only
// updates memory and is cheap enough to call on every request.
func (t *Tracker) Touch(appHash string) {
	if appHash == "" {
		return
	}
	now := t.now().Unix()
	t.mu.Lock()
	if now > t.used[appHash] {
		t.used[appHash] = now
	}
	t.mu.Unlock()
}

// LastUsed returns the last use of the key seen since this tracker was
// created (one per account run), in unix seconds, or 0. The saved time in the
// key file can be older; callers show the newer of the two.
func (t *Tracker) LastUsed(appHash string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.used[appHash]
}

// Flush saves the last use of every key used since its last save.
//
// A key whose file is gone was revoked: it is forgotten, and its file is never
// recreated (the wallet refuses). A v0 key file cannot be rewritten; its time
// stays in memory only. Any other failure keeps the key pending for the next
// flush.
func (t *Tracker) Flush() {
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	if t.closed {
		return
	}
	t.flushLocked()
}

// Close stops the timer, saves what is pending one last time and makes every
// later Flush a no-op. A flush still queued behind it (a closing signal that
// stopped waiting for a slow disk) can then not write after the account has
// closed and its wallet is gone.
func (t *Tracker) Close() {
	t.Stop()
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	if t.closed {
		return
	}
	t.flushLocked()
	t.closed = true
}

// flushLocked does the saving for Flush and Close. The caller holds flushMu.
func (t *Tracker) flushLocked() {
	t.mu.Lock()
	pending := make(map[string]int64)
	for appHash, usedAt := range t.used {
		if usedAt > t.saved[appHash] {
			pending[appHash] = usedAt
		}
	}
	t.mu.Unlock()

	for appHash, usedAt := range pending {
		err := t.saver.UpdateAppLinkLastUsed(appHash, usedAt)
		switch {
		case err == nil, errors.Is(err, wallet.ErrAppLinkNotRewritable):
			t.mu.Lock()
			t.saved[appHash] = usedAt
			t.mu.Unlock()
		case errors.Is(err, wallet.ErrAppLinkNotFound):
			t.mu.Lock()
			delete(t.used, appHash)
			delete(t.saved, appHash)
			t.mu.Unlock()
		default:
			log.With("appHash", appHash, "error", err).Warn("save api key last use")
		}
	}
}

// Start flushes every interval until Stop. Calling Start again before Stop
// does nothing.
func (t *Tracker) Start(interval time.Duration) {
	t.loopMu.Lock()
	defer t.loopMu.Unlock()
	if t.stop != nil {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	t.stop, t.done = stop, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				t.Flush()
			}
		}
	}()
}

// Stop ends the timer started by Start and waits for a flush it is running.
// It does not flush; call Flush after it for the final save. loopMu is held
// until the timer goroutine has exited, so a concurrent Stop also waits and a
// concurrent Start cannot launch a second loop meanwhile; the goroutine
// itself never takes loopMu.
func (t *Tracker) Stop() {
	t.loopMu.Lock()
	defer t.loopMu.Unlock()
	if t.stop == nil {
		return
	}
	close(t.stop)
	<-t.done
	t.stop, t.done = nil, nil
}
