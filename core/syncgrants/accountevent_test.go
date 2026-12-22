package syncgrants_test

import (
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/event/mock_event"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
)

// toEveryone marks a recorded account event that was broadcast.
const toEveryone = ""

type sentAccount struct {
	// session is the token of the session the event was sent to; toEveryone for a broadcast
	session string
	update  pb.EventAccountSyncGrantsUpdate
}

// eventFixture is the service in an app with an event sender and the session hooks. It
// records the account events in the order they were sent.
type eventFixture struct {
	*syncgrantstest.Fixture
	app      *app.App
	sessions session.HookRunner

	mu   sync.Mutex
	sent []sentAccount
	// beforeSend runs once, in the next send to a session, before the event is recorded
	beforeSend func()
	// closeApp closes the app before the test ends
	closeApp func()
}

func newEventFixture(t *testing.T, before func(fx *eventFixture)) *eventFixture {
	fx := &eventFixture{
		Fixture:  syncgrantstest.New(t),
		app:      new(app.App),
		sessions: session.NewHookRunner(),
	}
	record := func(session string, ev *pb.Event) {
		update := ev.Messages[0].GetAccountSyncGrantsUpdate()
		require.NotNil(t, update, "an event of another kind was sent")
		fx.mu.Lock()
		defer fx.mu.Unlock()
		fx.sent = append(fx.sent, sentAccount{session: session, update: *update})
	}
	sender := mock_event.NewMockSender(t)
	sender.EXPECT().Name().Return(event.CName).Maybe()
	sender.EXPECT().Init(mock.Anything).Return(nil).Maybe()
	sender.EXPECT().Broadcast(mock.Anything).Run(func(ev *pb.Event) { record(toEveryone, ev) }).Maybe()
	sender.EXPECT().SendToSession(mock.Anything, mock.Anything).Run(func(token string, ev *pb.Event) {
		fx.mu.Lock()
		hook := fx.beforeSend
		fx.beforeSend = nil
		fx.mu.Unlock()
		if hook != nil {
			hook()
		}
		record(token, ev)
	}).Maybe()
	fx.app.Register(sender).Register(fx.sessions)
	fx.Register(fx.app)
	if before != nil {
		before(fx)
	}
	require.NoError(t, fx.app.Start(ctx))
	closed := false
	t.Cleanup(func() {
		if !closed {
			require.NoError(t, fx.app.Close(ctx))
		}
	})
	fx.closeApp = func() {
		closed = true
		require.NoError(t, fx.app.Close(ctx))
	}
	fx.WaitIdle(t)
	return fx
}

// setWrites sets what the receipt says of the account's writes.
func (fx *eventFixture) setWrites(sync, file bool) {
	fx.SetWritable(syncWrite, "", sync)
	fx.SetWritable(fileWrite, "", file)
}

// seenBy returns the account events a client of the session has seen, in order: the
// broadcasts, and what was sent to that session alone.
func (fx *eventFixture) seenBy(session string) []pb.EventAccountSyncGrantsUpdate {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	var res []pb.EventAccountSyncGrantsUpdate
	for _, sent := range fx.sent {
		if sent.session == toEveryone || sent.session == session {
			res = append(res, sent.update)
		}
	}
	return res
}

func (fx *eventFixture) broadcasts() []pb.EventAccountSyncGrantsUpdate {
	return fx.seenBy(toEveryone)
}

func (fx *eventFixture) join(token string) {
	fx.sessions.RunHooks(session.NewContext(session.WithSession(token)))
}

func TestService_AccountEvent(t *testing.T) {
	var (
		writable = pb.EventAccountSyncGrantsUpdate{SyncWrite: true, FileWrite: true}
		refused  = pb.EventAccountSyncGrantsUpdate{}
	)
	const token = "token1"

	t.Run("not enforced: the initial event says writable", func(t *testing.T) {
		// given
		want := []pb.EventAccountSyncGrantsUpdate{{SyncWrite: true, FileWrite: true}}

		// when
		fx := newEventFixture(t, nil)

		// then
		assert.Equal(t, want, fx.broadcasts())
	})

	t.Run("enforced without a grant from the start: the initial event says so", func(t *testing.T) {
		// when
		fx := newEventFixture(t, func(fx *eventFixture) { fx.setWrites(false, false) })

		// then
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{refused}, fx.broadcasts())
	})

	t.Run("the account loses and regains writes: one event each way", func(t *testing.T) {
		// given
		fx := newEventFixture(t, nil)

		// when
		fx.setWrites(false, false)
		fx.Fire(t)
		fx.Fire(t)
		fx.setWrites(true, true)
		fx.Fire(t)
		fx.Fire(t)

		// then
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{writable, refused, writable}, fx.broadcasts())
	})

	t.Run("the event is per permission", func(t *testing.T) {
		// given
		fx := newEventFixture(t, nil)
		want := pb.EventAccountSyncGrantsUpdate{SyncWrite: true, FileWrite: false}

		// when
		fx.setWrites(true, false)
		fx.Fire(t)

		// then
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{writable, want}, fx.broadcasts())
	})

	t.Run("a change that leaves the account state alone sends no event", func(t *testing.T) {
		// given: a space is refused on its own; the account is not
		fx := newEventFixture(t, nil)

		// when
		fx.SetWritable(syncWrite, "space1", false)
		fx.Fire(t)

		// then
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{writable}, fx.broadcasts())
	})

	t.Run("the event is sent after the subscribers of the change were told", func(t *testing.T) {
		// given
		fx := newEventFixture(t, nil)
		var broadcastsAtCall int
		cancel := fx.Subscribe(syncgrants.StageResume, func(syncgrants.Change) { broadcastsAtCall = len(fx.broadcasts()) })
		defer cancel()

		// when
		fx.setWrites(false, false)
		fx.Fire(t)

		// then
		assert.Equal(t, 1, broadcastsAtCall)
		assert.Len(t, fx.broadcasts(), 2)
	})

	t.Run("a change in the middle of a pass is announced after the subscribers of its own pass", func(t *testing.T) {
		// given: a subscriber of the last stage, during whose call the account loses its writes
		fx := newEventFixture(t, nil)
		var mu sync.Mutex
		armed := true
		var announcedBeforeTold, told bool
		cancel := fx.Subscribe(syncgrants.StageResume, func(change syncgrants.Change) {
			mu.Lock()
			defer mu.Unlock()
			if armed {
				armed = false
				fx.setWrites(false, false)
				fx.Notify()
				return
			}
			if !change.Cur.SyncWrite && !told {
				told = true
				announcedBeforeTold = len(fx.broadcasts()) > 1
			}
		})
		defer cancel()

		// when: a pass that finds no change, and the pass of the change after it
		fx.Fire(t)
		require.Eventually(t, func() bool { return len(fx.broadcasts()) == 2 }, 10*time.Second, time.Millisecond)

		// then
		mu.Lock()
		defer mu.Unlock()
		assert.True(t, told, "the subscriber was not told of the change")
		assert.False(t, announcedBeforeTold, "the app was told before the subscribers of the change")
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{writable, refused}, fx.broadcasts())
	})

	t.Run("a new session gets the current state", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			sync, file bool
		}{
			{"writable", true, true},
			{"no file writes", true, false},
			{"no writes", false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				fx := newEventFixture(t, func(fx *eventFixture) { fx.setWrites(tc.sync, tc.file) })
				want := pb.EventAccountSyncGrantsUpdate{SyncWrite: tc.sync, FileWrite: tc.file}

				// when
				fx.join(token)

				// then: the session is told, and nobody else is told again
				assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{want, want}, fx.seenBy(token))
				fx.WaitIdle(t)
				assert.Len(t, fx.broadcasts(), 1)
			})
		}
	})

	t.Run("a session that joined on a value the loop never broadcast gets the next pass's broadcast", func(t *testing.T) {
		// given: everyone was told the account is writable. The receipt ends and its
		// renewal is fetched: the answer has changed and no pass has run. The renewal
		// arrives while the session is being told
		fx := newEventFixture(t, nil)
		fx.setWrites(false, false)
		fx.mu.Lock()
		fx.beforeSend = func() { fx.setWrites(true, true) }
		fx.mu.Unlock()

		// when
		fx.join(token)

		// then: the pass that follows sees the state everyone has, and still broadcasts
		require.Eventually(t, func() bool { return len(fx.broadcasts()) == 2 }, 10*time.Second, time.Millisecond)
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{writable, refused, writable}, fx.seenBy(token))

		// when: a later pass finds the same state
		fx.Fire(t)

		// then: once was enough
		assert.Len(t, fx.broadcasts(), 2)
	})

	t.Run("a broadcast does not come between what a new session is read and what it is sent", func(t *testing.T) {
		// given: the session is being sent the writable state
		fx := newEventFixture(t, nil)
		sending, release := make(chan struct{}), make(chan struct{})
		fx.mu.Lock()
		fx.beforeSend = func() {
			close(sending)
			<-release
		}
		fx.mu.Unlock()
		joined := make(chan struct{})
		go func() {
			defer close(joined)
			fx.join(token)
		}()
		waitFor(t, sending)

		// when: the account loses its writes meanwhile
		fx.setWrites(false, false)

		// then: the pass of the change does not end while the session is being sent to,
		// and the newer state is broadcast after the session got the older one
		assert.False(t, fx.FireWithin(200*time.Millisecond), "the pass did not wait for the send to the session")
		assert.Len(t, fx.broadcasts(), 1, "the broadcast overtook the send to the session")
		close(release)
		waitFor(t, joined)
		require.Eventually(t, func() bool { return len(fx.broadcasts()) == 2 }, 10*time.Second, time.Millisecond)
		assert.Equal(t, []pb.EventAccountSyncGrantsUpdate{writable, writable, refused}, fx.seenBy(token))
	})

	t.Run("after Close the hook sends nothing", func(t *testing.T) {
		// given: the hook runner keeps the hook of an app that was replaced
		fx := newEventFixture(t, nil)
		fx.closeApp()
		sentBefore := len(fx.seenBy(token))

		// when
		fx.join(token)

		// then
		assert.Len(t, fx.seenBy(token), sentBefore)
	})

	t.Run("an app without an event sender or session hooks: the service runs", func(t *testing.T) {
		// given
		fx := syncgrantstest.New(t)

		// when
		fx.Start(t)
		fx.SetWritable(syncWrite, "", false)

		// then
		fx.Fire(t)
	})
}
