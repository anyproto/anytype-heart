// Package syncgrantstest gives tests the real syncgrants service over a mock receipt client.
package syncgrantstest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/anyproto/any-sync/auth/authclient/mock_authclient"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants"
)

const waitTimeout = 10 * time.Second

// writeKey names a permission in a space; "" is the account.
func writeKey(perm authproto.Permission, spaceId string) string {
	return perm.String() + "/" + spaceId
}

// passCounter is the part of the concrete service that tells which signals its passes have covered.
type passCounter interface {
	Notified() uint64
	Acked() uint64
	Idle() bool
}

// Fixture is the real service, wired to Client. CanWrite answers true unless SetWritable
// says otherwise, Refused false unless SetRefused says otherwise (for the account also when it
// is set for a space): the two are independent; Refresh, ExpectGrants and WriteDenied have no expectations: a test that
// lets them be called sets its own.
type Fixture struct {
	syncgrants.Service
	Client *mock_authclient.MockClient

	mu       sync.Mutex
	writable map[string]bool
	refused  map[string]bool
	observe  func(authclient.State)
	// afterCanWrite runs once, after the next answer of CanWrite
	afterCanWrite func()
}

// New returns a service that answers at once: it needs no Init. Its loop runs after
// Start, or after the start of an app it was put in with Register.
func New(t *testing.T) *Fixture {
	ctrl := gomock.NewController(t)
	fx := &Fixture{
		Service:  syncgrants.New(),
		Client:   mock_authclient.NewMockClient(ctrl),
		writable: map[string]bool{},
		refused:  map[string]bool{},
	}
	fx.Client.EXPECT().Name().Return(authclient.CName).AnyTimes()
	fx.Client.EXPECT().Init(gomock.Any()).Return(nil).AnyTimes()
	fx.Client.EXPECT().Run(gomock.Any()).Return(nil).AnyTimes()
	fx.Client.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()
	fx.Client.EXPECT().State().Return(authclient.State{}).AnyTimes()
	fx.Client.EXPECT().ProtoHeaders(gomock.Any()).Return(nil, uint64(0)).AnyTimes()
	fx.Client.EXPECT().Observe(gomock.Any()).DoAndReturn(func(fn func(authclient.State)) func() {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		fx.observe = fn
		return func() {}
	}).AnyTimes()
	fx.Client.EXPECT().CanWrite(gomock.Any(), gomock.Any()).DoAndReturn(func(perm authproto.Permission, spaceId string) bool {
		fx.mu.Lock()
		ok, set := fx.writable[writeKey(perm, spaceId)]
		after := fx.afterCanWrite
		fx.afterCanWrite = nil
		fx.mu.Unlock()
		if after != nil {
			after()
		}
		return ok || !set
	}).AnyTimes()
	fx.Client.EXPECT().Refused(gomock.Any(), gomock.Any()).DoAndReturn(func(perm authproto.Permission, spaceId string) bool {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		if spaceId != "" {
			return fx.refused[writeKey(perm, spaceId)]
		}
		// as the client answers: a refusal for a space is one for the account too (a
		// grant for all spaces would cover the space)
		for key, refused := range fx.refused {
			if refused && strings.HasPrefix(key, writeKey(perm, "")) {
				return true
			}
		}
		return false
	}).AnyTimes()

	a := new(app.App)
	a.Register(fx.Client)
	require.NoError(t, fx.Init(a))
	return fx
}

// SetWritable sets the answer of CanWrite for the permission and the space; "" is the account.
func (fx *Fixture) SetWritable(perm authproto.Permission, spaceId string, writable bool) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.writable[writeKey(perm, spaceId)] = writable
}

// AfterNextCanWrite runs fn once, after the next question to CanWrite was answered and
// before the answer is returned: what the asker reads next sees what fn changed.
func (fx *Fixture) AfterNextCanWrite(fn func()) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.afterCanWrite = fn
}

// SetRefused sets the answer of Refused for the permission and the space; "" is the
// account. It does not change CanWrite: a receipt that ended without a renewal is
// SetWritable(false) alone, a clear refusal of the coordinator is both.
func (fx *Fixture) SetRefused(perm authproto.Permission, spaceId string, refused bool) {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.refused[writeKey(perm, spaceId)] = refused
}

// WriteGate answers as the write gate of a member's space that can be locked: closed
// exactly while the coordinator has refused the account's sync writes to it.
func (fx *Fixture) WriteGate(spaceId string) func() error {
	return func() error {
		if fx.Refused(authproto.Permission_SyncWrite, spaceId) {
			return syncgrants.ErrWriteGrantRequired
		}
		return nil
	}
}

// Register puts the client and the service into an app the test starts itself.
func (fx *Fixture) Register(a *app.App) {
	a.Register(fx.Client).Register(fx.Service)
}

// Start runs the loop of a service that is in no app and stops it with the test.
func (fx *Fixture) Start(t *testing.T) {
	require.NoError(t, fx.Run(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, fx.Close(context.Background()))
	})
	fx.WaitIdle(t)
}

// Notify calls the observer the service gave the client and does not wait.
func (fx *Fixture) Notify() {
	fx.mu.Lock()
	observe := fx.observe
	fx.mu.Unlock()
	observe(authclient.State{})
}

// Fire tells the service of a change and waits for the end of a pass that began after it.
// A pass that was running, or one that began before the change, does not acknowledge it.
func (fx *Fixture) Fire(t *testing.T) {
	require.True(t, fx.FireWithin(waitTimeout), "no pass after the change")
}

// FireWithin is Fire for a goroutine of the test: it reports a timeout instead of failing.
func (fx *Fixture) FireWithin(timeout time.Duration) bool {
	counter := fx.Service.(passCounter)
	fx.Notify()
	// the count includes this change, and later ones only make the wait longer
	target := counter.Notified()
	deadline := time.Now().Add(timeout)
	for counter.Acked() < target {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}

// WaitIdle waits until no pass runs and none is due.
func (fx *Fixture) WaitIdle(t *testing.T) {
	counter := fx.Service.(passCounter)
	require.Eventually(t, counter.Idle, waitTimeout, time.Millisecond, "the service is not idle")
}
