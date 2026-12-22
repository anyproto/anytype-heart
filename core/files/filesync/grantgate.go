package filesync

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
)

// gateRecheckEvery is how often a loop at the gate looks again without being woken.
const gateRecheckEvery = time.Minute

// errFileWritesRefused tells why an upload step did nothing: the file node takes no
// writes of the account to the space. It is no failure of the step.
var errFileWritesRefused = errors.New("the file node refuses the writes of the account")

// uploadGate is where the upload loops wait while the file node takes no writes of the
// account. It keeps no state of its own: a waiter decides by looking at what the
// receipt client says, and wake only makes the waiters look again.
type uploadGate struct {
	mu     sync.Mutex
	wakeCh chan struct{}
	// after is time.After, for the tests; nil means time.After
	after func(d time.Duration) <-chan time.Time

	// waiters is the number of loops that wait now, waits the number of waits begun,
	// passed the number of times a loop was let through
	waiters atomic.Int32
	waits   atomic.Int64
	passed  atomic.Int64
}

// wait returns when writable says yes, or when ctx ends.
func (g *uploadGate) wait(ctx context.Context, writable func() bool) {
	if writable() {
		g.passed.Add(1)
		return
	}
	g.waits.Add(1)
	g.waiters.Add(1)
	defer g.waiters.Add(-1)
	for {
		wakeCh := g.wakeChan()
		// a wake that came before the channel was taken has changed what writable says
		if writable() {
			g.passed.Add(1)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-wakeCh:
		case <-g.recheck():
			// what the receipt client says can change with no notice, as when the
			// clock is set right: the waiter looks again by itself
		}
	}
}

func (g *uploadGate) wakeChan() chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wakeCh == nil {
		g.wakeCh = make(chan struct{})
	}
	return g.wakeCh
}

func (g *uploadGate) recheck() <-chan time.Time {
	if g.after != nil {
		return g.after(gateRecheckEvery)
	}
	return time.After(gateRecheckEvery)
}

// wake makes every waiter look again.
func (g *uploadGate) wake() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wakeCh != nil {
		close(g.wakeCh)
		g.wakeCh = nil
	}
}

// filesWritable reports whether the file node takes the writes of the account, as far
// as the receipt client knows. While it does not, no upload is begun.
func (s *fileSync) filesWritable() bool {
	return s.grants == nil || s.grants.Account().FileWrite
}

// spaceFilesWritable is filesWritable for one space: a node can refuse the writes to a
// space while the account's state says writable.
func (s *fileSync) spaceFilesWritable(spaceId string) bool {
	return s.grants == nil || s.grants.CanWrite(authproto.Permission_FileWrite, spaceId)
}
