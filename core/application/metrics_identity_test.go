package application

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	walletComp "github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/metrics"
)

// keepMetricsIdentity restores the process telemetry identity after the test.
func keepMetricsIdentity(t *testing.T) {
	t.Helper()
	userId, deviceId := metrics.Service.GetUserId(), metrics.Service.GetDeviceId()
	t.Cleanup(func() {
		metrics.Service.SetIdentity(userId, deviceId)
	})
}

func metricsIdentity() []string {
	return []string{metrics.Service.GetUserId(), metrics.Service.GetDeviceId()}
}

// startedApp is an app as a successful start leaves it: its wallet is
// initialised. It returns the identity the app's account has.
func startedApp(t *testing.T) (*app.App, []string) {
	t.Helper()
	accountKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	deviceKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	a := new(app.App)
	w := walletComp.NewWithRepoPathAndKeys(t.TempDir(), accountKey, deviceKey)
	require.NoError(t, w.Init(a))
	a.Register(w)
	return a, []string{accountKey.GetPublic().Account(), deviceKey.GetPublic().PeerId()}
}

func TestMetricsIdentity(t *testing.T) {
	t.Run("a started account becomes the process telemetry identity", func(t *testing.T) {
		// given
		keepMetricsIdentity(t)
		metrics.Service.ClearIdentity()
		a, want := startedApp(t)

		// when
		New().publishMetricsIdentity(context.Background(), a)

		// then
		assert.Equal(t, want, metricsIdentity())
	})

	t.Run("a start cancelled before it publishes leaves the identity alone", func(t *testing.T) {
		// given
		keepMetricsIdentity(t)
		metrics.Service.ClearIdentity()
		a, _ := startedApp(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		want := []string{"", ""}

		// when
		New().publishMetricsIdentity(ctx, a)

		// then
		assert.Equal(t, want, metricsIdentity())
	})

	t.Run("closing the account app clears the process telemetry identity", func(t *testing.T) {
		// given: the close path itself, below AccountStop, whose mobile
		// branch needs the push notification component an empty app lacks
		keepMetricsIdentity(t)
		fx := newStartFixture(t)
		fx.app = new(app.App)
		metrics.Service.SetIdentity("stopped account", "stopped device")
		want := []string{"", ""}

		// when
		fx.lock.Lock()
		err := fx.Service.stop()
		fx.lock.Unlock()

		// then
		require.NoError(t, err)
		assert.Equal(t, want, metricsIdentity())
	})

	t.Run("a stop that cancels an in-flight start clears the identity before it returns", func(t *testing.T) {
		// given: a select holding s.lock inside app.Start, its account
		// already published as the identity
		keepMetricsIdentity(t)
		fx := newStartFixture(t)
		selected := make(chan error, 1)
		go func() {
			_, err := fx.AccountSelect(context.Background(), fx.selectRequest())
			selected <- err
		}()
		<-fx.entered
		metrics.Service.SetIdentity("starting account", "starting device")
		want := []string{"", ""}

		// when: the stop returns while the start still holds s.lock
		err := fx.stop(t)
		got := metricsIdentity()

		// then
		require.NoError(t, err, "cancelling a pending start is a successful stop")
		assert.Equal(t, want, got)
		errInit := errors.New("init gave up")
		fx.release <- errInit // the start unwinds
		require.ErrorIs(t, <-selected, errInit)
	})

	t.Run("a start superseded while a stop cancels the newer one does not republish the identity", func(t *testing.T) {
		// given: start A in flight, its app booted and about to publish its
		// identity
		keepMetricsIdentity(t)
		metrics.Service.ClearIdentity()
		s := New()
		a, _ := startedApp(t)
		ctxA, cancelA := context.WithCancel(context.Background())
		var stopped bool
		s.starting = []*startRun{{ctx: ctxA, cancel: func() {
			// start B has taken A's place and cancels A now. If startMu is
			// free at this boundary, a stop and A's publish can run in
			// between: run them here.
			if s.startMu.TryLock() {
				s.startMu.Unlock()
				stopped = s.cancelStart()
				s.publishMetricsIdentity(ctxA, a)
			}
			cancelA()
		}}}
		want := []string{"", ""}

		// when: start B supersedes A, a stop cancels B, A tries to publish
		runB := s.beginStart(context.Background(), "")
		if !stopped {
			stopped = s.cancelStart()
			s.publishMetricsIdentity(ctxA, a)
		}

		// then
		require.True(t, stopped, "the stop cancelled start B")
		assert.Equal(t, want, metricsIdentity())
		s.lock.Lock()
		s.endStart(runB, nil)
		s.lock.Unlock()
	})
}
