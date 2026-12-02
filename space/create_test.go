package space

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/mock_commonspace"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller/mock_spacecontroller"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacedomain"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
	"github.com/anyproto/anytype-heart/space/techspace/mock_techspace"
)

const createdSpaceId = "bafyreicreatedwhilethecallerleft.3aop5yrnf383q"

// heldLoad is a space's first load. It finishes when the test releases it
// and, like the real spaceloader, stops waiting when its waiter's context
// ends.
type heldLoad struct {
	sp      clientspace.Space
	once    sync.Once
	started chan struct{} // closed when the first waiter arrives
	release chan struct{}
}

func newHeldLoad(sp clientspace.Space) *heldLoad {
	return &heldLoad{sp: sp, started: make(chan struct{}), release: make(chan struct{})}
}

func (l *heldLoad) WaitLoad(ctx context.Context) (clientspace.Space, error) {
	l.once.Do(func() { close(l.started) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.release:
		return l.sp, nil
	}
}

// newSpace is one create the test drives: its controller, its first load
// and, when held, the factory step.
type newSpace struct {
	ctrl *mock_spacecontroller.MockSpaceController
	load *heldLoad
	// inFactory is closed when the factory starts the controller; the
	// factory then waits for factoryRelease (both nil unless held)
	inFactory, factoryRelease chan struct{}
	create                    func(ctx context.Context) (clientspace.Space, error)
}

// expectCreate expects one create of createdSpaceId, regular or one-to-one.
// The controller it starts must be closed exactly once, by whoever owns it
// when the service closes.
func expectCreate(t *testing.T, fx *fixture, oneToOne, holdFactory bool) *newSpace {
	core := mock_commonspace.NewMockSpace(fx.ctrl)
	core.EXPECT().Id().Return(createdSpaceId).AnyTimes()
	anySpace := &spacecore.AnySpace{Space: core}
	ns := &newSpace{
		ctrl: mock_spacecontroller.NewMockSpaceController(t),
		load: newHeldLoad(mock_clientspace.NewMockSpace(t)),
	}
	ns.ctrl.EXPECT().SpaceId().Return(createdSpaceId).Maybe()
	ns.ctrl.EXPECT().Current().Return(ns.load).Maybe()
	ns.ctrl.EXPECT().Close(mock.Anything).Return(nil).Once()
	fx.updater.EXPECT().UpdateCoordinatorStatus().Maybe()
	if holdFactory {
		ns.inFactory, ns.factoryRelease = make(chan struct{}), make(chan struct{})
	}
	start := func() (spacecontroller.SpaceController, error) {
		if holdFactory {
			close(ns.inFactory)
			<-ns.factoryRelease
		}
		return ns.ctrl, nil
	}
	if oneToOne {
		bob, err := accountdata.NewRandom()
		require.NoError(t, err)
		// derived: a second create of the same pair reaches the core again
		fx.spaceCore.EXPECT().CreateOneToOneSpace(mock.Anything, mock.Anything).Return(anySpace, nil)
		fx.factory.EXPECT().CreateOneToOneSpace(mock.Anything, createdSpaceId, mock.Anything, mock.Anything).
			RunAndReturn(func(context.Context, string, *spaceinfo.SpaceDescription, spaceinfo.OneToOneParticipantData) (spacecontroller.SpaceController, error) {
				return start()
			}).Once()
		ns.create = func(ctx context.Context) (clientspace.Space, error) {
			return fx.CreateOneToOne(ctx, &spaceinfo.SpaceDescription{Name: "Bob"},
				&model.IdentityProfileWithKey{IdentityProfile: &model.IdentityProfile{Identity: bob.SignKey.GetPublic().Account()}})
		}
	} else {
		fx.spaceCore.EXPECT().Create(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(anySpace, nil).Once()
		fx.factory.EXPECT().CreateShareableSpace(mock.Anything, createdSpaceId, mock.Anything).
			RunAndReturn(func(context.Context, string, *spaceinfo.SpaceDescription) (spacecontroller.SpaceController, error) {
				return start()
			}).Once()
		ns.create = func(ctx context.Context) (clientspace.Space, error) {
			return fx.Create(ctx, &spaceinfo.SpaceDescription{Name: "Film Club"})
		}
	}
	return ns
}

type created struct {
	sp  clientspace.Space
	err error
}

func (ns *newSpace) start(ctx context.Context) <-chan created {
	done := make(chan created, 1)
	go func() {
		sp, err := ns.create(ctx)
		done <- created{sp, err}
	}()
	return done
}

func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal(what)
		var zero T
		return zero
	}
}

var createKinds = []struct {
	name     string
	oneToOne bool
}{{"regular", false}, {"one-to-one", true}}

// A creator that stops waiting during the first load (an API client past its
// deadline, a reset gRPC stream) gets its own error back at once, and leaves
// a space every later Get serves: every write goes through Get. The
// creator's "context canceled" used to be kept as the space's load error,
// so the space was listed and named and every write to it failed until a
// restart.
func TestCreateKeepsASpaceWhoseCreatorStoppedWaiting(t *testing.T) {
	for _, kind := range createKinds {
		t.Run(kind.name, func(t *testing.T) {
			fx := newFixture(t, nil)
			ns := expectCreate(t, fx, kind.oneToOne, false)
			caller, hangUp := context.WithCancel(context.Background())
			done := ns.start(caller)
			await(t, ns.load.started, "the first load never started")

			hangUp()
			res := await(t, done, "the create kept waiting after its caller left")
			require.ErrorIs(t, res.err, context.Canceled)

			close(ns.load.release)
			got, err := fx.Get(context.Background(), createdSpaceId)
			require.NoError(t, err, "the creator's cancellation must not become the space's load error")
			require.Equal(t, ns.load.sp, got)
			fx.closeApp(t) // and the controller is closed with the service
		})
	}
}

// A caller that has already gone when its create starts gets nothing made:
// a create it no longer waits for would leave a space its own retry
// duplicates.
func TestCreateRefusesACallerAlreadyGone(t *testing.T) {
	fx := newFixture(t, nil)
	gone, leave := context.WithCancel(context.Background())
	leave()
	// no expectation is set on the core or the factory: any call fails the test
	_, err := fx.Create(gone, &spaceinfo.SpaceDescription{Name: "Film Club"})
	require.ErrorIs(t, err, context.Canceled)
	bob, err := accountdata.NewRandom()
	require.NoError(t, err)
	_, err = fx.CreateOneToOne(gone, &spaceinfo.SpaceDescription{Name: "Bob"},
		&model.IdentityProfileWithKey{IdentityProfile: &model.IdentityProfile{Identity: bob.SignKey.GetPublic().Account()}})
	require.ErrorIs(t, err, context.Canceled)
}

// Readers that wait on a space while it is being made get the controller as
// soon as it is started; each waits on the load itself, so one that gives up
// affects nobody else.
func TestGetWaitingOnACreateGetsTheSpace(t *testing.T) {
	fx := newFixture(t, nil)
	ns := expectCreate(t, fx, false, true)
	waiting := make(chan struct{}, 2)
	fx.waitHook = func(id string) {
		if id == createdSpaceId {
			waiting <- struct{}{}
		}
	}
	done := ns.start(context.Background())
	await(t, ns.inFactory, "the factory was never reached")

	leaving, leave := context.WithCancel(context.Background())
	read := func(ctx context.Context) <-chan created {
		out := make(chan created, 1)
		go func() {
			sp, err := fx.Get(ctx, createdSpaceId)
			out <- created{sp, err}
		}()
		return out
	}
	gaveUp, stayed := read(leaving), read(context.Background())
	await(t, waiting, "the first reader never waited on the create")
	await(t, waiting, "the second reader never waited on the create")

	leave()
	require.ErrorIs(t, await(t, gaveUp, "a reader could not give up its own wait").err, context.Canceled)

	close(ns.factoryRelease)
	close(ns.load.release)
	require.NoError(t, await(t, done, "the create never finished").err)
	res := await(t, stayed, "the reader that stayed never got the space")
	require.NoError(t, res.err)
	require.Equal(t, ns.load.sp, res.sp)
	fx.closeApp(t)
}

// Close must account for a create in flight: it ends the create's wait on
// its first load, and the controller the create started is closed exactly
// once, whether Close took it from the registry or the create published it
// too late and closed it itself.
func TestCloseDuringACreate(t *testing.T) {
	for _, kind := range createKinds {
		t.Run(kind.name+", during the first load", func(t *testing.T) {
			fx := newFixture(t, nil)
			ns := expectCreate(t, fx, kind.oneToOne, false)
			done := ns.start(context.Background())
			await(t, ns.load.started, "the first load never started")

			fx.closeApp(t)
			require.Error(t, await(t, done, "Close left the create waiting on its load").err)
		})
		t.Run(kind.name+", before the controller is published", func(t *testing.T) {
			fx := newFixture(t, nil)
			ns := expectCreate(t, fx, kind.oneToOne, true)
			done := ns.start(context.Background())
			await(t, ns.inFactory, "the factory was never reached")

			fx.appClosed = true
			closed := make(chan error, 1)
			go func() { closed <- fx.a.Close(ctx) }()
			require.Eventually(t, fx.isClosing.Load, 5*time.Second, time.Millisecond)
			close(ns.factoryRelease)

			require.ErrorIs(t, await(t, done, "the create never returned").err, ErrSpaceIsClosing)
			require.NoError(t, await(t, closed, "Close did not wait for the create in flight"))
		})
	}
}

// A one-to-one space's id is derived from the two identities, so a retry
// while the first attempt is still loading joins it instead of starting a
// second controller for the same space (the factory runs once).
func TestOneToOneCreateJoinsTheAttemptInFlight(t *testing.T) {
	fx := newFixture(t, nil)
	ns := expectCreate(t, fx, true, false)
	joined := make(chan struct{}, 1)
	fx.waitHook = func(id string) {
		if id == createdSpaceId {
			joined <- struct{}{}
		}
	}
	first := ns.start(context.Background())
	await(t, ns.load.started, "the first load never started")
	retry := ns.start(context.Background())
	await(t, joined, "the retry did not join the attempt in flight")

	close(ns.load.release)
	a := await(t, first, "the first attempt never finished")
	b := await(t, retry, "the retry never finished")
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.Equal(t, ns.load.sp, a.sp)
	require.Equal(t, ns.load.sp, b.sp)
	fx.closeApp(t)
}

// AccountStop cancels an account start; a new account's first space is made
// inside that start, while AccountCreate holds the application lock. The
// start must stop waiting on the first load at once, and the first space's
// controller must be closed with the services the start ran.
func TestCancelledAccountStartStopsWaitingForTheFirstSpace(t *testing.T) {
	start, stop := context.WithCancel(context.Background())
	fx := prepareFixture(t, true, start)
	fx.spaceCore.EXPECT().DeriveID(mock.Anything, spacedomain.SpaceTypeRegular).Return(fx.spaceId, nil).Once()
	fx.spaceCore.EXPECT().DeriveID(mock.Anything, spacedomain.SpaceTypeTech).Return("techSpaceId", nil).Once()
	fx.updater.EXPECT().UpdateCoordinatorStatus().Maybe()
	mpCtrl := mock_spacecontroller.NewMockSpaceController(t)
	fx.factory.EXPECT().CreateMarketplaceSpace(mock.Anything).Return(mpCtrl, nil)
	mpCtrl.EXPECT().Start(mock.Anything).Return(nil)
	mpCtrl.EXPECT().Close(mock.Anything).Return(nil)
	ts := mock_techspace.NewMockTechSpace(t)
	fx.techSpace = ts
	fx.factory.EXPECT().CreateAndSetTechSpace(mock.Anything).Return(&clientspace.TechSpace{TechSpace: ts}, nil)
	core := mock_commonspace.NewMockSpace(fx.ctrl)
	core.EXPECT().Id().Return(fx.spaceId).AnyTimes()
	fx.spaceCore.EXPECT().Create(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(&spacecore.AnySpace{Space: core}, nil).Once()
	load := newHeldLoad(nil) // never released: a first load that keeps retrying
	firstCtrl := mock_spacecontroller.NewMockSpaceController(t)
	firstCtrl.EXPECT().SpaceId().Return(fx.spaceId).Maybe()
	firstCtrl.EXPECT().Current().Return(load)
	firstCtrl.EXPECT().Close(mock.Anything).Return(nil).Once()
	fx.factory.EXPECT().CreateShareableSpace(mock.Anything, fx.spaceId, mock.Anything).Return(firstCtrl, nil).Once()

	started := make(chan error, 1)
	go func() { started <- fx.a.Start(start) }()
	await(t, load.started, "the first space's load never started")

	stop()
	err := await(t, started, "the start kept waiting on the first space after it was cancelled")
	require.ErrorIs(t, err, context.Canceled)
}
