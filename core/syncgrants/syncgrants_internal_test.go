package syncgrants

import (
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/anyproto/any-sync/auth/authclient/mock_authclient"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// clockFixture is the service with a clock the test moves. The tests of the behaviour
// are in syncgrants_test.go, over the shared fixture.
type clockFixture struct {
	*service
	client   *mock_authclient.MockClient
	now      time.Time
	canWrite bool
}

func newClockFixture(t *testing.T) *clockFixture {
	fx := &clockFixture{
		service:  New().(*service),
		client:   mock_authclient.NewMockClient(gomock.NewController(t)),
		now:      time.Unix(1_700_000_000, 0),
		canWrite: true,
	}
	fx.service.now = func() time.Time { return fx.now }
	fx.client.EXPECT().Name().Return(authclient.CName).AnyTimes()
	fx.client.EXPECT().Observe(gomock.Any()).Return(func() {}).AnyTimes()
	fx.client.EXPECT().CanWrite(authproto.Permission_SyncWrite, "space1").DoAndReturn(func(authproto.Permission, string) bool {
		return fx.canWrite
	}).AnyTimes()
	a := new(app.App)
	a.Register(fx.client)
	require.NoError(t, fx.Init(a))
	return fx
}

func TestService_CoordinatorDeniedPace(t *testing.T) {
	t.Run("a second refresh waits a minute", func(t *testing.T) {
		// given
		fx := newClockFixture(t)
		refreshes := 0
		fx.client.EXPECT().Refresh().Do(func() { refreshes++ }).AnyTimes()

		// when
		fx.CoordinatorDenied("space1")
		fx.now = fx.now.Add(time.Minute - time.Second)
		fx.CoordinatorDenied("space1")
		afterAlmostAMinute := refreshes
		fx.now = fx.now.Add(time.Second)
		fx.CoordinatorDenied("space1")

		// then
		assert.Equal(t, 1, afterAlmostAMinute)
		assert.Equal(t, 2, refreshes)
	})
	t.Run("a denial while CanWrite is false does not use up the minute", func(t *testing.T) {
		// given
		fx := newClockFixture(t)
		refreshes := 0
		fx.client.EXPECT().Refresh().Do(func() { refreshes++ }).AnyTimes()
		fx.canWrite = false
		fx.CoordinatorDenied("space1")
		require.Equal(t, 0, refreshes)

		// when
		fx.canWrite = true
		fx.CoordinatorDenied("space1")

		// then
		assert.Equal(t, 1, refreshes)
	})
}

func TestService_BeforeInit(t *testing.T) {
	t.Run("everything is allowed and nothing is forwarded", func(t *testing.T) {
		// given
		s := New()
		want := Account{SyncWrite: true, FileWrite: true}

		// then
		assert.True(t, s.CanWrite(authproto.Permission_SyncWrite, "space1"))
		assert.Equal(t, want, s.Account())
		s.WriteDenied("peer1", authproto.Permission_SyncWrite, "space1")
		s.ExpectGrants()
		s.Refresh()
		cancel := s.Subscribe(StageRoutes, func(Change) {})
		cancel()
	})
}

func TestService_Close(t *testing.T) {
	t.Run("Close ends the observation of the client", func(t *testing.T) {
		// given
		s := New().(*service)
		client := mock_authclient.NewMockClient(gomock.NewController(t))
		canceled := 0
		client.EXPECT().Name().Return(authclient.CName).AnyTimes()
		client.EXPECT().Observe(gomock.Any()).Return(func() { canceled++ }).Times(1)
		a := new(app.App)
		a.Register(client)
		require.NoError(t, s.Init(a))

		// when
		require.NoError(t, s.Close(ctx))

		// then
		assert.Equal(t, 1, canceled)
	})
}

func TestService_SignalBetweenWakeAndPass(t *testing.T) {
	t.Run("a signal after a pass has begun asks for one more", func(t *testing.T) {
		// given: a pass has run for the first signal
		s := New().(*service)
		s.signal()
		<-s.wake
		s.pass()

		// when
		s.signal()

		// then
		assert.False(t, s.Idle())
		assert.Len(t, s.wake, 1)
		assert.Equal(t, uint64(1), s.Acked())
		assert.Equal(t, uint64(2), s.Notified())
	})
	t.Run("a signal that arrives after the wake is taken leaves nothing queued behind an idle service", func(t *testing.T) {
		// given: the loop has taken the wake of a first signal and has not begun its pass
		s := New().(*service)
		s.signal()
		<-s.wake

		// when: a second signal arrives, then the pass of the first runs
		s.signal()
		s.pass()

		// then: the pass covered both, and an idle service has no wake left
		require.True(t, s.Idle())
		assert.Empty(t, s.wake)
		assert.Equal(t, uint64(2), s.Notified())
		assert.Equal(t, uint64(2), s.Acked())
	})
}
