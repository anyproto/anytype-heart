package invitecleaner

/*
Name: Revoked Invite Cleaner
Scope: space

## Responsibility
- Triggers the deletion of the space's revoked invite files from the file node, once per space.

## Background Tasks
- process: waits for space load, then a jittered delay, then runs the cleanup unless the spaceview
  says it already ran. A cleanup that stopped at a read key rotation for a missing write grant is run
  again by the same goroutine when the grants change and the space is writable, and every few
  minutes while it is: one cleanup of the space at a time, ended with the space.

## Documentation
The work itself lives in core/invitecleanup, which cannot be imported from here: it depends on
core/invitestore, which depends on the space package. It is resolved through the cleaner interface
below, which app.MustComponent type-asserts against the registered components.

The outcome is recorded on the spaceview, which syncs across the account's devices, so exactly one
device does the work.
*/

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/auth/authproto"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/internal/components/spaceloader"
)

const CName = "client.components.invitecleaner"

var log = logger.NewNamed(CName)

// The cleanup waits somewhere in this range before it starts, which keeps it off the critical path
// of a freshly loaded space. The wait is drawn per space rather than fixed: an account can have
// hundreds of spaces, and they all load at once, so a fixed delay would fire every one of their
// coordinator requests in the same second.
var (
	startDelayMin = 20 * time.Second
	startDelayMax = 80 * time.Second
)

// recheckEvery is how often a cleanup that waits for a write grant looks again without being told
// of a change: what the receipt client says can change with no notice.
var recheckEvery = 3 * time.Minute

func startDelay() time.Duration {
	// nolint: gosec // no need for a cryptographic random here
	return startDelayMin + time.Duration(rand.Int63n(int64(startDelayMax-startDelayMin)))
}

type InviteCleaner interface {
	app.ComponentRunnable
}

// cleaner is core/invitecleanup.Service.
type cleaner interface {
	CleanupSpace(ctx context.Context, sp clientspace.Space) error
}

func New() InviteCleaner {
	return &inviteCleaner{}
}

type inviteCleaner struct {
	ctx     context.Context
	cancel  context.CancelFunc
	wait    chan struct{}
	started bool

	spaceLoader spaceloader.SpaceLoader
	cleaner     cleaner
	// grants tells whether the nodes take the writes of the account to the space; a change
	// of them wakes a cleanup that waits
	grants       syncgrants.Service
	cancelGrants func()
	wake         chan struct{}
	// after is time.After, for the tests; nil means time.After
	after func(d time.Duration) <-chan time.Time
}

func (i *inviteCleaner) Init(a *app.App) (err error) {
	i.spaceLoader = app.MustComponent[spaceloader.SpaceLoader](a)
	i.cleaner = app.MustComponent[cleaner](a)
	i.grants = syncgrants.FromApp(a)
	i.wait = make(chan struct{})
	i.wake = make(chan struct{}, 1)
	return nil
}

func (i *inviteCleaner) Name() (name string) {
	return CName
}

func (i *inviteCleaner) Run(ctx context.Context) (err error) {
	i.started = true
	i.ctx, i.cancel = context.WithCancel(context.Background())
	cancelGrants := i.grants.Subscribe(syncgrants.StageWriters, func(syncgrants.Change) {
		select {
		case i.wake <- struct{}{}:
		default:
		}
	})
	// called by the cleanup when it is over, and by Close
	i.cancelGrants = sync.OnceFunc(cancelGrants)
	go i.process()
	return nil
}

func (i *inviteCleaner) Close(ctx context.Context) (err error) {
	if !i.started {
		return nil
	}
	i.cancel()
	i.cancelGrants()
	<-i.wait
	return nil
}

func (i *inviteCleaner) process() {
	defer close(i.wait)
	// a cleanup that is over has nothing to be woken for
	defer i.cancelGrants()

	sp, err := i.spaceLoader.WaitLoad(i.ctx)
	if err != nil {
		return
	}
	select {
	case <-i.ctx.Done():
		return
	case <-time.After(startDelay()):
	}

	// what the grants told before the first pass, the pass sees for itself
	select {
	case <-i.wake:
	default:
	}
	for {
		if i.ctx.Err() != nil {
			return
		}
		err = i.cleaner.CleanupSpace(i.ctx, sp)
		if !waitsForWriteGrant(err) {
			if err != nil {
				log.Warn("cleanup revoked invites", zap.String("spaceId", sp.Id()), zap.Error(err))
			}
			return
		}
		// The pass stopped at a rotation the nodes would refuse, or have denied. It is run
		// again, as it runs at load, once the space is writable.
		if !i.waitWritable(sp.Id()) {
			return
		}
	}
}

// waitWritable returns true when the cleanup is worth running again: a change of the grants or the
// time of a look has come, and the nodes take the writes of the account to the space. It returns
// false when the space is closing.
func (i *inviteCleaner) waitWritable(spaceId string) bool {
	for {
		select {
		case <-i.ctx.Done():
			return false
		case <-i.wake:
		case <-i.recheck():
		}
		if i.grants.CanWrite(authproto.Permission_SyncWrite, spaceId) {
			return true
		}
	}
}

func (i *inviteCleaner) recheck() <-chan time.Time {
	if i.after != nil {
		return i.after(recheckEvery)
	}
	return time.After(recheckEvery)
}

// waitsForWriteGrant reports whether the cleanup stopped for a missing write grant. The error is
// core/invitecleanup's, which this package cannot import.
func waitsForWriteGrant(err error) bool {
	var waits interface{ WaitsForWriteGrant() bool }
	return errors.As(err, &waits) && waits.WaitsForWriteGrant()
}
