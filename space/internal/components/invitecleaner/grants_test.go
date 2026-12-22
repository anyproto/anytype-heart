package invitecleaner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/components/spaceloader/mock_spaceloader"
	"github.com/anyproto/anytype-heart/tests/testutil"
)

const (
	testSpaceId = "space1"
	testWait    = 10 * time.Second
)

// waitsError is what core/invitecleanup answers for a pass that waits for a write grant.
type waitsError struct{}

func (waitsError) Error() string            { return "waits" }
func (waitsError) WaitsForWriteGrant() bool { return true }

// fakeCleaner is core/invitecleanup in the app of the test: each pass is answered by the
// test, and announced when it begins and when it has ended.
type fakeCleaner struct {
	mu      sync.Mutex
	answer  func(ctx context.Context, pass int) error
	passes  int
	began   chan int
	ended   chan int
	spaceId string
}

func (c *fakeCleaner) Name() string        { return "fakeCleaner" }
func (c *fakeCleaner) Init(*app.App) error { return nil }
func (c *fakeCleaner) setAnswer(answer func(ctx context.Context, pass int) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answer = answer
}

func (c *fakeCleaner) CleanupSpace(ctx context.Context, sp clientspace.Space) error {
	c.mu.Lock()
	c.passes++
	pass, answer := c.passes, c.answer
	c.spaceId = sp.Id()
	c.mu.Unlock()
	c.began <- pass
	err := answer(ctx, pass)
	c.ended <- pass
	return err
}

type fixture struct {
	*inviteCleaner
	a       *app.App
	grants  *syncgrantstest.Fixture
	cleaner *fakeCleaner
	// load lets the space be loaded
	load func()
}

// newFixture builds the component as the space's app does: Init and Run are production's.
func newFixture(t *testing.T, holdLoad ...bool) *fixture {
	minDelay, maxDelay, recheck := startDelayMin, startDelayMax, recheckEvery
	startDelayMin, startDelayMax, recheckEvery = 0, time.Millisecond, time.Hour
	t.Cleanup(func() { startDelayMin, startDelayMax, recheckEvery = minDelay, maxDelay, recheck })

	sp := mock_clientspace.NewMockSpace(t)
	sp.EXPECT().Id().Return(testSpaceId).Maybe()
	loader := mock_spaceloader.NewMockSpaceLoader(t)
	loaded := make(chan struct{})
	loader.EXPECT().WaitLoad(mock.Anything).RunAndReturn(func(ctx context.Context) (clientspace.Space, error) {
		select {
		case <-loaded:
			return sp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}).Maybe()

	fx := &fixture{
		inviteCleaner: New().(*inviteCleaner),
		a:             new(app.App),
		grants:        syncgrantstest.New(t),
		cleaner:       &fakeCleaner{began: make(chan int, 16), ended: make(chan int, 16)},
	}
	// the space is loaded from the start, unless the test holds its load
	fx.load = sync.OnceFunc(func() { close(loaded) })
	if !slices.Contains(holdLoad, true) {
		fx.load()
	}
	fx.cleaner.answer = func(context.Context, int) error { return nil }
	fx.a.Register(testutil.PrepareMock(context.Background(), fx.a, loader)).Register(fx.cleaner)
	fx.grants.Register(fx.a)
	fx.a.Register(fx.inviteCleaner)
	return fx
}

func (fx *fixture) start(t *testing.T) {
	require.NoError(t, fx.a.Start(context.Background()))
	t.Cleanup(func() { _ = fx.a.Close(context.Background()) })
}

func (fx *fixture) refuse() {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, false)
}

func (fx *fixture) allow(t *testing.T) {
	fx.grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, true)
	fx.grants.Fire(t)
}

// passEnds waits for the end of the pass with the number.
func (fx *fixture) passEnds(t *testing.T, want int) {
	select {
	case pass := <-fx.cleaner.ended:
		require.Equal(t, want, pass)
	case <-time.After(testWait):
		t.Fatalf("pass %d of the cleanup did not end", want)
	}
}

func (fx *fixture) passBegins(t *testing.T, want int) {
	select {
	case pass := <-fx.cleaner.began:
		require.Equal(t, want, pass)
	case <-time.After(testWait):
		t.Fatalf("pass %d of the cleanup did not begin", want)
	}
}

// over waits until the component has no cleanup left to run.
func (fx *fixture) over(t *testing.T) {
	select {
	case <-fx.wait:
	case <-time.After(testWait):
		t.Fatal("the cleanup of the space is not over")
	}
}

func (fx *fixture) passCount() int {
	fx.cleaner.mu.Lock()
	defer fx.cleaner.mu.Unlock()
	return fx.cleaner.passes
}

// waitsWhileRefused answers a pass by what the receipt client says when it runs.
func (fx *fixture) waitsWhileRefused() {
	fx.cleaner.setAnswer(func(context.Context, int) error {
		if !fx.grants.CanWrite(authproto.Permission_SyncWrite, testSpaceId) {
			return fmt.Errorf("cleanup: %w", waitsError{})
		}
		return nil
	})
}

func TestInviteCleaner_WaitsForGrant(t *testing.T) {
	t.Run("not enforced: one pass, and the component is done", func(t *testing.T) {
		// given
		fx := newFixture(t)

		// when
		fx.start(t)

		// then
		fx.passEnds(t, 1)
		fx.over(t)
		assert.Equal(t, 1, fx.passCount())
	})
	t.Run("a pass that fails for another reason is not run again", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.cleaner.setAnswer(func(context.Context, int) error { return errors.New("read workspace") })

		// when
		fx.start(t)

		// then
		fx.passEnds(t, 1)
		fx.over(t)
	})
	t.Run("refused: the pass waits; a change that leaves the space refused runs nothing; the grant runs one more pass", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.refuse()
		fx.waitsWhileRefused()
		fx.start(t)
		fx.passEnds(t, 1)

		// when: changes of the grants with the space still refused
		fx.grants.Fire(t)
		fx.grants.Fire(t)

		// then
		assert.Equal(t, 1, fx.passCount())

		// when: the grant
		fx.allow(t)

		// then: one pass, and nothing is left to do
		fx.passEnds(t, 2)
		fx.over(t)
		assert.Equal(t, 2, fx.passCount())
	})
	t.Run("refused, granted, refused again in the pass, granted again: a pass after each grant", func(t *testing.T) {
		// given: the second pass finds the space refused again
		fx := newFixture(t)
		fx.refuse()
		fx.cleaner.setAnswer(func(_ context.Context, pass int) error {
			switch pass {
			case 1:
				return waitsError{}
			case 2:
				fx.refuse()
				return waitsError{}
			}
			return nil
		})
		fx.start(t)
		fx.passEnds(t, 1)

		// when
		fx.allow(t)

		// then: the second pass ran and waits again
		fx.passEnds(t, 2)

		// when
		fx.allow(t)

		// then
		fx.passEnds(t, 3)
		fx.over(t)
	})
	t.Run("a node denies the rotation and no change of the grants follows: the pass is run again when its time comes, not before", func(t *testing.T) {
		// given: a clock the test moves; the receipt client takes the space for writable
		// throughout and tells nobody anything; the first change of the grants is over
		// before the component starts
		fx := newFixture(t)
		ticks := make(chan time.Time)
		asked := make(chan time.Duration, 16)
		fx.after = func(d time.Duration) <-chan time.Time {
			asked <- d
			return ticks
		}
		fx.cleaner.setAnswer(func(_ context.Context, pass int) error {
			if pass < 3 {
				return waitsError{}
			}
			return nil
		})
		fx.grants.Start(t)

		// when
		fx.start(t)
		fx.passEnds(t, 1)

		// then: it waits for the interval, and no pass runs before it is up
		require.Equal(t, recheckEvery, <-asked)
		fx.grants.WaitIdle(t)
		assert.Equal(t, 1, fx.passCount())

		// when: the interval is up, twice
		ticks <- time.Now()
		fx.passEnds(t, 2)
		require.Equal(t, recheckEvery, <-asked)
		assert.Equal(t, 2, fx.passCount())
		ticks <- time.Now()

		// then: by itself, until the node takes the record
		fx.passEnds(t, 3)
		fx.over(t)
	})
	t.Run("refused and no change of the grants: when its time comes the component looks, and runs nothing while refused", func(t *testing.T) {
		// given
		fx := newFixture(t)
		ticks := make(chan time.Time)
		asked := make(chan time.Duration, 16)
		fx.after = func(d time.Duration) <-chan time.Time {
			asked <- d
			return ticks
		}
		fx.refuse()
		fx.waitsWhileRefused()
		fx.grants.Start(t)
		fx.start(t)
		fx.passEnds(t, 1)
		<-asked

		// when: its time comes three times
		for range 3 {
			ticks <- time.Now()
			<-asked
		}

		// then
		assert.Equal(t, 1, fx.passCount())

		// when: the receipt client says writable and tells nobody, and the time comes
		fx.grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, true)
		ticks <- time.Now()

		// then
		fx.passEnds(t, 2)
		fx.over(t)
	})
	t.Run("a change of the grants from before the first pass does not run a second one at once", func(t *testing.T) {
		// given: a wake is pending when the first pass begins; the node denies the rotation
		fx := newFixture(t, true)
		asked := make(chan time.Duration, 16)
		fx.after = func(d time.Duration) <-chan time.Time {
			asked <- d
			return nil
		}
		fx.cleaner.setAnswer(func(context.Context, int) error { return waitsError{} })
		fx.grants.Start(t)
		fx.start(t)
		// the change of the grants is told, and over, while the space still loads
		fx.grants.Fire(t)
		require.Len(t, fx.wake, 1)

		// when: the space is loaded, and the first pass ends waiting
		fx.load()
		fx.passBegins(t, 1)
		fx.passEnds(t, 1)

		// then: it waits for its time, and goes on waiting: the stale wake runs no pass
		<-asked
		select {
		case <-fx.cleaner.began:
			t.Fatal("the stale wake ran a second pass")
		case <-time.After(300 * time.Millisecond):
		}
		assert.Equal(t, 1, fx.passCount())
	})
	t.Run("a cleanup that is over no longer listens to the grants", func(t *testing.T) {
		// given: the first change of the grants is over before the component starts
		fx := newFixture(t)
		fx.grants.Start(t)
		fx.start(t)
		fx.passEnds(t, 1)
		fx.over(t)

		// when: changes of the grants
		fx.grants.Fire(t)
		fx.grants.Fire(t)

		// then: nobody took them
		assert.Empty(t, fx.wake)
	})
	t.Run("two changes of the grants while a pass runs: the passes never overlap, and one more follows at most", func(t *testing.T) {
		// given: the second pass is held by the test
		fx := newFixture(t)
		fx.refuse()
		release := make(chan struct{})
		fx.cleaner.setAnswer(func(_ context.Context, pass int) error {
			switch pass {
			case 1:
				return waitsError{}
			case 2:
				<-release
				return waitsError{}
			}
			return nil
		})
		fx.start(t)
		fx.passBegins(t, 1)
		fx.passEnds(t, 1)
		fx.allow(t)
		fx.passBegins(t, 2)

		// when: changes while it runs
		fx.grants.Fire(t)
		fx.grants.Fire(t)

		// then: no third pass begins beside it
		assert.Empty(t, fx.cleaner.began)

		// when
		close(release)

		// then
		fx.passEnds(t, 2)
		fx.passBegins(t, 3)
		fx.passEnds(t, 3)
		fx.over(t)
		assert.Equal(t, 3, fx.passCount())
	})
	t.Run("the space closes while a pass is stalled at the node: the pass is told to end, and Close returns", func(t *testing.T) {
		// given: a pass that ends only with its context
		fx := newFixture(t)
		fx.cleaner.setAnswer(func(ctx context.Context, _ int) error {
			<-ctx.Done()
			return ctx.Err()
		})
		require.NoError(t, fx.a.Start(context.Background()))
		fx.passBegins(t, 1)

		// when
		closed := make(chan error, 1)
		go func() { closed <- fx.a.Close(context.Background()) }()

		// then
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(testWait):
			t.Fatal("the space does not close")
		}
	})
	t.Run("the space closes while its cleanup waits for a grant: Close returns, and a later grant runs nothing", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.refuse()
		fx.waitsWhileRefused()
		require.NoError(t, fx.a.Start(context.Background()))
		fx.passEnds(t, 1)

		// when
		require.NoError(t, fx.Close(context.Background()))
		fx.grants.SetWritable(authproto.Permission_SyncWrite, testSpaceId, true)
		fx.grants.Fire(t)

		// then
		fx.over(t)
		assert.Equal(t, 1, fx.passCount())
		require.NoError(t, fx.a.Close(context.Background()))
	})
}
