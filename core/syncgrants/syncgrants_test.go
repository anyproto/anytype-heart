package syncgrants_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotov2"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"storj.io/drpc/drpcerr"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

const (
	syncWrite = authproto.Permission_SyncWrite
	fileWrite = authproto.Permission_FileWrite
)

var ctx = context.Background()

// recorder collects the changes a subscriber gets.
type recorder struct {
	mu      sync.Mutex
	changes []syncgrants.Change
}

func (r *recorder) add(c syncgrants.Change) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changes = append(r.changes, c)
}

func (r *recorder) all() []syncgrants.Change {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]syncgrants.Change(nil), r.changes...)
}

// waitFor waits for a subscriber to say it was called.
func waitFor(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("the subscriber was not called")
	}
}

func returnsWithin(d time.Duration, fn func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

func TestService_Account(t *testing.T) {
	t.Run("not enforced: account is writable and CanWrite passes through", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		want := syncgrants.Account{SyncWrite: true, FileWrite: true}

		// when
		got := fx.Account()

		// then
		assert.Equal(t, want, got)
		assert.True(t, fx.CanWrite(syncWrite, "space1"))
		assert.True(t, fx.CanWrite(fileWrite, "space1"))
	})
	t.Run("enforced without a grant: account is not writable", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.SetWritable(syncWrite, "", false)
		fx.SetWritable(fileWrite, "", false)
		want := syncgrants.Account{}

		// when
		got := fx.Account()

		// then
		assert.Equal(t, want, got)
	})
	t.Run("the account state is per permission", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.SetWritable(fileWrite, "", false)
		want := syncgrants.Account{SyncWrite: true}

		// when
		got := fx.Account()

		// then
		assert.Equal(t, want, got)
	})
	t.Run("CanWrite answers for the space and the permission asked", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.SetWritable(syncWrite, "space1", false)

		// then
		assert.False(t, fx.CanWrite(syncWrite, "space1"))
		assert.True(t, fx.CanWrite(syncWrite, "space2"))
		assert.True(t, fx.CanWrite(fileWrite, "space1"))
		assert.Equal(t, syncgrants.Account{SyncWrite: true, FileWrite: true}, fx.Account())
	})
}

func TestService_PassThrough(t *testing.T) {
	t.Run("WriteDenied, ExpectGrants and Refresh reach the client", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Client.EXPECT().WriteDenied("peer1", fileWrite, "space1").Times(1)
		fx.Client.EXPECT().ExpectGrants().Times(1)
		fx.Client.EXPECT().Refresh().Times(1)

		// when
		fx.WriteDenied("peer1", fileWrite, "space1")
		fx.ExpectGrants()
		fx.Refresh()
	})
}

func TestService_EnforcedWithoutGrant(t *testing.T) {
	refused := func(t *testing.T) *syncgrantstest.Fixture {
		fx := syncgrantstest.New(t)
		fx.SetWritable(syncWrite, "", false)
		fx.SetWritable(fileWrite, "", false)
		fx.SetWritable(syncWrite, "space1", false)
		fx.SetWritable(fileWrite, "space1", false)
		require.Equal(t, syncgrants.Account{}, fx.Account())
		return fx
	}
	t.Run("ExpectGrants, Refresh and WriteDenied still reach the client", func(t *testing.T) {
		// given
		fx := refused(t)
		fx.Client.EXPECT().ExpectGrants().Times(1)
		fx.Client.EXPECT().Refresh().Times(1)
		fx.Client.EXPECT().WriteDenied("peer1", syncWrite, "space1").Times(1)

		// when
		fx.ExpectGrants()
		fx.Refresh()
		fx.WriteDenied("peer1", syncWrite, "space1")
	})
	t.Run("the receipt is refreshed when the network is back", func(t *testing.T) {
		// given
		fx := refused(t)
		network := &networkStateStub{}
		a := new(app.App)
		a.Register(network)
		fx.Register(a)
		require.NoError(t, a.Start(ctx))
		defer func() { require.NoError(t, a.Close(ctx)) }()
		require.Len(t, network.hooks, 1)
		fx.Client.EXPECT().Refresh().Times(1)

		// when
		network.hooks[0](true)
	})
	t.Run("a grant that arrives is delivered as a change", func(t *testing.T) {
		// given
		fx := refused(t)
		rec := &recorder{}
		fx.Subscribe(syncgrants.StageStatus, rec.add)
		fx.Start(t)
		writable := syncgrants.Account{SyncWrite: true, FileWrite: true}
		want := []syncgrants.Change{
			{Prev: writable, Cur: syncgrants.Account{}},
			{Prev: syncgrants.Account{}, Cur: writable},
		}

		// when
		fx.SetWritable(syncWrite, "", true)
		fx.SetWritable(fileWrite, "", true)
		fx.Fire(t)

		// then
		assert.Equal(t, want, rec.all())
	})
}

func TestService_Subscribe(t *testing.T) {
	t.Run("Run delivers the initial change", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.SetWritable(syncWrite, "", false)
		fx.SetWritable(fileWrite, "", false)
		rec := &recorder{}
		fx.Subscribe(syncgrants.StageStatus, rec.add)
		want := syncgrants.Change{Prev: syncgrants.Account{SyncWrite: true, FileWrite: true}, Cur: syncgrants.Account{}}

		// when
		fx.Start(t)

		// then
		got := rec.all()
		require.NotEmpty(t, got)
		assert.Equal(t, want, got[0])
	})
	t.Run("not enforced: the initial change says writable", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		rec := &recorder{}
		fx.Subscribe(syncgrants.StageStatus, rec.add)
		writable := syncgrants.Account{SyncWrite: true, FileWrite: true}
		want := []syncgrants.Change{{Prev: writable, Cur: writable}}

		// when
		fx.Start(t)

		// then
		assert.Equal(t, want, rec.all())
	})
	t.Run("a change carries the previous and the current account state", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		rec := &recorder{}
		fx.Subscribe(syncgrants.StageStatus, rec.add)
		fx.Start(t)
		writable := syncgrants.Account{SyncWrite: true, FileWrite: true}
		want := []syncgrants.Change{
			{Prev: writable, Cur: writable},
			{Prev: writable, Cur: syncgrants.Account{FileWrite: true}},
			{Prev: syncgrants.Account{FileWrite: true}, Cur: writable},
		}

		// when
		fx.SetWritable(syncWrite, "", false)
		fx.Fire(t)
		fx.SetWritable(syncWrite, "", true)
		fx.Fire(t)

		// then
		assert.Equal(t, want, rec.all())
	})
	t.Run("a change reaches the stages in order", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		var (
			mu  sync.Mutex
			got []syncgrants.Stage
		)
		// registered out of order: the stage decides, not the registration
		for _, stage := range []syncgrants.Stage{syncgrants.StageResume, syncgrants.StageWriters, syncgrants.StageRoutes, syncgrants.StageStatus} {
			fx.Subscribe(stage, func(syncgrants.Change) {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, stage)
			})
		}
		want := []syncgrants.Stage{syncgrants.StageRoutes, syncgrants.StageStatus, syncgrants.StageWriters, syncgrants.StageResume}

		// when
		fx.Fire(t)

		// then
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, want, got)
	})
	t.Run("the subscribers of one stage are called in the order they subscribed", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		var (
			mu  sync.Mutex
			got []int
		)
		for i := range 3 {
			fx.Subscribe(syncgrants.StageWriters, func(syncgrants.Change) {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, i)
			})
		}
		want := []int{0, 1, 2}

		// when
		fx.Fire(t)

		// then
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, want, got)
	})
	t.Run("a change with the same account state is still delivered", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		rec := &recorder{}
		fx.Subscribe(syncgrants.StageStatus, rec.add)
		fx.Start(t)
		initial := len(rec.all())

		// when
		fx.Fire(t)
		afterFirst := len(rec.all())
		fx.Fire(t)
		afterSecond := len(rec.all())

		// then
		assert.Greater(t, afterFirst, initial)
		assert.Greater(t, afterSecond, afterFirst)
	})
	t.Run("calls during a pass are coalesced", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		var calls atomic.Int32
		entered := make(chan struct{}, 16)
		release := make(chan struct{})
		fx.Subscribe(syncgrants.StageRoutes, func(syncgrants.Change) {
			calls.Add(1)
			entered <- struct{}{}
			<-release
		})
		// the pass in flight and one more for everything that arrived during it
		want := int32(2)

		// when
		fx.Notify()
		waitFor(t, entered)
		for range 10 {
			fx.Notify()
		}
		close(release)
		fx.WaitIdle(t)

		// then
		assert.Equal(t, want, calls.Load())
	})
	t.Run("a pass that runs is neither idle nor counted", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		counter := fx.Service.(interface {
			Passes() uint64
			Idle() bool
		})
		entered := make(chan struct{}, 16)
		release := make(chan struct{})
		fx.Subscribe(syncgrants.StageResume, func(syncgrants.Change) {
			entered <- struct{}{}
			<-release
		})
		before := counter.Passes()

		// when
		fx.Notify()
		waitFor(t, entered)
		idleDuring, passesDuring := counter.Idle(), counter.Passes()
		close(release)
		fx.WaitIdle(t)

		// then
		assert.False(t, idleDuring)
		assert.Equal(t, before, passesDuring)
		assert.Equal(t, before+1, counter.Passes())
	})
	t.Run("a pass that began before a change does not acknowledge it", func(t *testing.T) {
		// given: pass 1 runs and pass 2 is due
		fx := syncgrantstest.New(t)
		fx.Start(t)
		counter := fx.Service.(interface {
			Notified() uint64
			Acked() uint64
		})
		entered := make(chan struct{}, 16)
		release := make(chan struct{}, 16)
		fx.Subscribe(syncgrants.StageRoutes, func(syncgrants.Change) {
			entered <- struct{}{}
			<-release
		})
		fx.Notify()
		waitFor(t, entered)
		fx.Notify()
		release <- struct{}{}
		waitFor(t, entered)

		// when: a change arrives while pass 2 runs, pass 2 ends and pass 3 begins
		fx.Notify()
		target := counter.Notified()
		release <- struct{}{}
		waitFor(t, entered)
		ackedDuringThird := counter.Acked()
		release <- struct{}{}
		fx.WaitIdle(t)

		// then: only the end of pass 3 acknowledges it
		assert.Less(t, ackedDuringThird, target)
		assert.Equal(t, target, counter.Acked())
	})
	t.Run("Fire waits for a pass that began after it", func(t *testing.T) {
		// given: a pass runs
		fx := syncgrantstest.New(t)
		fx.Start(t)
		entered := make(chan struct{}, 16)
		release := make(chan struct{}, 16)
		fx.Subscribe(syncgrants.StageRoutes, func(syncgrants.Change) {
			entered <- struct{}{}
			<-release
		})
		// whatever fails below, no pass stays blocked when the service is closed
		t.Cleanup(func() { close(release) })
		fx.Notify()
		waitFor(t, entered)

		// when
		fired := make(chan bool, 1)
		go func() {
			fired <- fx.FireWithin(10 * time.Second)
		}()
		// Fire has notified once the service counts two signals more than the start did
		counter := fx.Service.(interface{ Notified() uint64 })
		require.Eventually(t, func() bool { return counter.Notified() >= 3 }, 10*time.Second, time.Millisecond)
		release <- struct{}{}
		waitFor(t, entered)
		returnedEarly := false
		select {
		case <-fired:
			returnedEarly = true
		case <-time.After(50 * time.Millisecond):
		}
		release <- struct{}{}

		// then
		require.False(t, returnedEarly, "Fire returned when the pass that ran before it ended")
		select {
		case ok := <-fired:
			assert.True(t, ok, "no pass after the change")
		case <-time.After(15 * time.Second):
			t.Fatal("Fire did not return")
		}
	})
	t.Run("the observer never blocks", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		entered := make(chan struct{}, 16)
		release := make(chan struct{})
		defer close(release)
		fx.Subscribe(syncgrants.StageRoutes, func(syncgrants.Change) {
			entered <- struct{}{}
			<-release
		})
		fx.Notify()
		waitFor(t, entered)

		// when
		returned := returnsWithin(100*time.Millisecond, func() {
			for range 10 {
				fx.Notify()
			}
		})

		// then
		assert.True(t, returned)
	})
	t.Run("cancel stops delivery", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		kept, canceled := &recorder{}, &recorder{}
		cancel := fx.Subscribe(syncgrants.StageStatus, canceled.add)
		fx.Subscribe(syncgrants.StageStatus, kept.add)
		fx.Fire(t)
		require.Len(t, canceled.all(), 1)

		// when
		cancel()
		fx.Fire(t)

		// then
		assert.Len(t, canceled.all(), 1)
		assert.Len(t, kept.all(), 2)
	})
	t.Run("cancel waits for the call in flight", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		entered := make(chan struct{}, 16)
		release := make(chan struct{})
		var finished atomic.Bool
		cancel := fx.Subscribe(syncgrants.StageStatus, func(syncgrants.Change) {
			entered <- struct{}{}
			<-release
			finished.Store(true)
		})
		fx.Notify()
		waitFor(t, entered)

		// when
		canceled := make(chan bool, 1)
		go func() {
			cancel()
			canceled <- finished.Load()
		}()

		// then
		returnedEarly := false
		select {
		case <-canceled:
			returnedEarly = true
		case <-time.After(50 * time.Millisecond):
		}
		close(release)
		require.False(t, returnedEarly, "cancel returned while the subscriber was still running")
		select {
		case sawFinished := <-canceled:
			assert.True(t, sawFinished)
		case <-time.After(5 * time.Second):
			t.Fatal("cancel did not return")
		}
	})
	t.Run("a subscriber canceled during a pass is not called in it", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		entered := make(chan struct{}, 16)
		release := make(chan struct{})
		fx.Subscribe(syncgrants.StageRoutes, func(syncgrants.Change) {
			entered <- struct{}{}
			<-release
		})
		later := &recorder{}
		cancel := fx.Subscribe(syncgrants.StageResume, later.add)
		fx.Notify()
		waitFor(t, entered)

		// when
		cancel()
		close(release)
		fx.WaitIdle(t)

		// then
		assert.Empty(t, later.all())
	})
	t.Run("cancel twice is harmless", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Start(t)
		kept := &recorder{}
		cancel := fx.Subscribe(syncgrants.StageStatus, func(syncgrants.Change) {})
		fx.Subscribe(syncgrants.StageStatus, kept.add)

		// when
		cancel()
		cancel()
		fx.Fire(t)

		// then
		assert.Len(t, kept.all(), 1)
	})
}

func TestService_Lifecycle(t *testing.T) {
	t.Run("Close before Run returns", func(t *testing.T) {
		// given: New has run Init
		fx := syncgrantstest.New(t)

		// when
		closed := make(chan error, 1)
		go func() { closed <- fx.Close(ctx) }()

		// then
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(100 * time.Millisecond):
			t.Fatal("Close did not return")
		}
	})
	t.Run("Close stops the loop: no pass after it", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		rec := &recorder{}
		fx.Subscribe(syncgrants.StageStatus, rec.add)
		require.NoError(t, fx.Run(ctx))
		fx.WaitIdle(t)
		before := len(rec.all())

		// when
		require.NoError(t, fx.Close(ctx))
		fx.Notify()
		time.Sleep(20 * time.Millisecond)

		// then
		assert.Len(t, rec.all(), before)
	})
	t.Run("Close waits for the pass in flight", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		entered := make(chan struct{}, 16)
		release := make(chan struct{})
		var finished atomic.Bool
		fx.Subscribe(syncgrants.StageWriters, func(syncgrants.Change) {
			entered <- struct{}{}
			<-release
			finished.Store(true)
		})
		require.NoError(t, fx.Run(ctx))
		waitFor(t, entered)

		// when
		closed := make(chan bool, 1)
		go func() {
			assert.NoError(t, fx.Close(ctx))
			closed <- finished.Load()
		}()

		// then
		returnedEarly := false
		select {
		case <-closed:
			returnedEarly = true
		case <-time.After(50 * time.Millisecond):
		}
		close(release)
		require.False(t, returnedEarly, "Close returned while a subscriber was still running")
		select {
		case sawFinished := <-closed:
			assert.True(t, sawFinished)
		case <-time.After(10 * time.Second):
			t.Fatal("Close did not return")
		}
	})
	t.Run("runs inside an app", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		rec := &recorder{}
		fx.Subscribe(syncgrants.StageStatus, rec.add)
		a := new(app.App)
		fx.Register(a)

		// when
		require.NoError(t, a.Start(ctx))
		fx.WaitIdle(t)
		fx.Fire(t)

		// then: the initial change and the fired one
		assert.Same(t, fx.Service, syncgrants.FromApp(a))
		assert.Len(t, rec.all(), 2)
		require.NoError(t, a.Close(ctx))
	})
}

func TestService_CoordinatorDenied(t *testing.T) {
	t.Run("CoordinatorDenied refreshes once a minute while CanWrite is true", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.Client.EXPECT().Refresh().Times(1)

		// when
		fx.CoordinatorDenied("space1")
		fx.CoordinatorDenied("space1")
	})
	t.Run("CoordinatorDenied does not refresh while CanWrite is false", func(t *testing.T) {
		// given: no Refresh is expected
		fx := syncgrantstest.New(t)
		fx.SetWritable(syncWrite, "space1", false)

		// when
		fx.CoordinatorDenied("space1")
	})
}

func TestFromApp(t *testing.T) {
	t.Run("FromApp without the component is writable", func(t *testing.T) {
		// given
		grants := syncgrants.FromApp(new(app.App))
		want := syncgrants.Account{SyncWrite: true, FileWrite: true}

		// then
		assert.True(t, grants.CanWrite(syncWrite, "s"))
		assert.True(t, grants.CanWrite(fileWrite, "s"))
		assert.Equal(t, want, grants.Account())
		cancel := grants.Subscribe(syncgrants.StageRoutes, func(syncgrants.Change) { t.Error("the no-op never calls") })
		cancel()
		grants.WriteDenied("peer1", syncWrite, "s")
		grants.CoordinatorDenied("s")
		grants.ExpectGrants()
		grants.Refresh()
	})
}

// fileV2GrantDenied is a denial code that auth.IsGrantDenied knows and that is not auth.ErrGrantRequired.
const fileV2GrantDenied = uint64(fileprotov2.ErrCodes_ErrorOffset) + uint64(fileprotov2.ErrCodes_WriteGrantDenied)

func TestIsDenied(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "the grant error", err: auth.ErrGrantRequired, want: true},
		{name: "wrapped once", err: fmt.Errorf("a: %w", auth.ErrGrantRequired), want: true},
		{name: "wrapped next to another error", err: fmt.Errorf("a: %w, %w", auth.ErrGrantRequired, errors.New("x")), want: true},
		{name: "wrapped after another error", err: fmt.Errorf("a: %w, %w", errors.New("x"), auth.ErrGrantRequired), want: true},
		{name: "a denial known by its code only", err: drpcerr.WithCode(errors.New("denied"), fileV2GrantDenied), want: true},
		{name: "another code", err: drpcerr.WithCode(errors.New("other"), fileV2GrantDenied+1), want: false},
		{name: "nil", err: nil, want: false},
		{name: "another error", err: io.EOF, want: false},
		{name: "another auth error", err: auth.ErrUnexpected, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, syncgrants.IsDenied(tc.err))
		})
	}
}

// networkStateStub stands for the device network state: it keeps the hooks it is given.
type networkStateStub struct {
	hooks []func(online bool)
}

func (n *networkStateStub) Name() string        { return syncgrants.DeviceNetworkStateCName }
func (n *networkStateStub) Init(*app.App) error { return nil }
func (n *networkStateStub) RegisterConnectivityHook(hook func(online bool)) {
	n.hooks = append(n.hooks, hook)
}

func TestService_Reconnect(t *testing.T) {
	newApp := func(t *testing.T) (*syncgrantstest.Fixture, *networkStateStub) {
		fx := syncgrantstest.New(t)
		network := &networkStateStub{}
		a := new(app.App)
		a.Register(network)
		fx.Register(a)
		require.NoError(t, a.Start(ctx))
		t.Cleanup(func() { require.NoError(t, a.Close(ctx)) })
		return fx, network
	}
	t.Run("the receipt is refreshed when the network is back", func(t *testing.T) {
		// given
		fx, network := newApp(t)
		require.Len(t, network.hooks, 1)
		fx.Client.EXPECT().Refresh().Times(1)

		// when
		network.hooks[0](true)
	})
	t.Run("going offline refreshes nothing", func(t *testing.T) {
		// given: no Refresh is expected
		_, network := newApp(t)
		require.Len(t, network.hooks, 1)

		// when
		network.hooks[0](false)
	})
	t.Run("a network state without connectivity hooks is left alone", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		a := new(app.App)
		a.Register(&namedComponent{name: syncgrants.DeviceNetworkStateCName})
		fx.Register(a)

		// then
		require.NoError(t, a.Start(ctx))
		require.NoError(t, a.Close(ctx))
	})
}

type namedComponent struct{ name string }

func (c *namedComponent) Name() string        { return c.name }
func (c *namedComponent) Init(*app.App) error { return nil }

func TestService_Refused(t *testing.T) {
	t.Run("not enforced: Refused is false", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)

		// then
		assert.False(t, fx.Refused(syncWrite, "space1"))
		assert.False(t, fx.Refused(syncWrite, ""))
		assert.False(t, fx.Refused(fileWrite, "space1"))
		assert.True(t, fx.CanWrite(syncWrite, "space1"))
	})

	t.Run("forwards the client's answer per permission and space", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)

		// when
		fx.SetRefused(syncWrite, "space1", true)

		// then
		assert.True(t, fx.Refused(syncWrite, "space1"))
		assert.False(t, fx.Refused(syncWrite, "space2"))
		// the client of the fixture answers as the real one: a refusal for a space is one
		// for the account too
		assert.True(t, fx.Refused(syncWrite, ""))
		assert.False(t, fx.Refused(fileWrite, "space1"))
		assert.False(t, fx.Refused(fileWrite, ""))
	})

	t.Run("a lapsed receipt: not writable and not refused", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)

		// when
		fx.SetWritable(syncWrite, "space1", false)

		// then
		assert.False(t, fx.CanWrite(syncWrite, "space1"))
		assert.False(t, fx.Refused(syncWrite, "space1"))
	})

	t.Run("a refusal is taken back", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)
		fx.SetRefused(syncWrite, "space1", true)

		// when
		fx.SetRefused(syncWrite, "space1", false)

		// then
		assert.False(t, fx.Refused(syncWrite, "space1"))
	})

	t.Run("before Init and on Nop it is false", func(t *testing.T) {
		// given
		service := syncgrants.New()
		nop := syncgrants.FromApp(new(app.App))

		// then
		assert.False(t, service.Refused(syncWrite, "space1"))
		assert.False(t, nop.Refused(syncWrite, "space1"))
		assert.False(t, nop.Refused(syncWrite, ""))
	})
}

func TestErrWriteGrantRequired(t *testing.T) {
	t.Run("errors.Is(ErrWriteGrantRequired, list.ErrInsufficientPermissions)", func(t *testing.T) {
		assert.ErrorIs(t, syncgrants.ErrWriteGrantRequired, list.ErrInsufficientPermissions)
	})

	t.Run("a wrapped ErrWriteGrantRequired is still both", func(t *testing.T) {
		// given
		err := fmt.Errorf("push change: %w", syncgrants.ErrWriteGrantRequired)

		// then
		assert.ErrorIs(t, err, syncgrants.ErrWriteGrantRequired)
		assert.ErrorIs(t, err, list.ErrInsufficientPermissions)
	})

	t.Run("a reader's refusal is no missing write grant", func(t *testing.T) {
		assert.NotErrorIs(t, list.ErrInsufficientPermissions, syncgrants.ErrWriteGrantRequired)
		assert.False(t, syncgrants.IsDenied(syncgrants.ErrWriteGrantRequired), "it is no denial of a node")
	})
}
