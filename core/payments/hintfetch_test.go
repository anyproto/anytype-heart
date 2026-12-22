package payments

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net"
	psp "github.com/anyproto/any-sync/paymentservice/paymentserviceproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// newTestHintFetcher is a fetcher that is not started: tests call run
func newTestHintFetcher(t *testing.T, fx *fixture) *hintFetcher {
	f := newHintFetcher(context.Background(), fx.service)
	t.Cleanup(f.cancel)
	return f
}

func setHintBackoff(t *testing.T, steps ...time.Duration) {
	prev := hintRetryBackoff
	hintRetryBackoff = steps
	t.Cleanup(func() { hintRetryBackoff = prev })
}

// forcedState is what schedules the next forced poll
type forcedState struct {
	lastForcedFetch, lastFetch clockReading
	hasLastForcedFetch         bool
}

func (rc *refreshController) forcedState() forcedState {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return forcedState{lastForcedFetch: rc.lastForcedFetch, lastFetch: rc.lastFetch, hasLastForcedFetch: rc.hasLastForcedFetch}
}

func (fx *fixture) hintAttempts() int64 {
	return fx.stats.resource(v2Status).attempts[originHint].Load()
}

func TestHintFetcher(t *testing.T) {
	t.Run("a hint fetches the status only and commits it like any fetch", func(t *testing.T) {
		// given: no GetProducts is expected
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).Times(1)

		// when
		f.request()
		f.run()

		// then
		assert.Equal(t, map[string]int64{"ok": 1, "failed": 0, "satisfiedByOther": 0}, f.stat())
		assert.Equal(t, int64(1), fx.hintAttempts())
		assert.Equal(t, []string{"status:FRESH:1"}, eventSummaries(fx.events.all()))
		resp, err := fx.getStatus(t, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"p1"}, purchasedIds(resp.Data))
	})

	t.Run("a fetch in flight before the hint doesn't satisfy it: a second one runs", func(t *testing.T) {
		// given: a user fetch that holds the node's answer from before the change
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		inFlight := make(chan struct{})
		release := make(chan struct{})
		gomock.InOrder(
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
				func(callCtx context.Context, _ *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
					close(inFlight)
					select {
					case <-release:
						return statusResponse("p1"), nil
					case <-callCtx.Done():
						return nil, callCtx.Err()
					}
				}),
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1", "p2"), nil),
		)
		userDone := make(chan struct{})
		go func() {
			defer close(userDone)
			_, _ = fx.V2GetStatus(ctx, &pb.RpcMembershipV2GetStatusRequest{NoCache: true})
		}()
		waitClosed(t, inFlight)

		// when: the hint arrives, then the old fetch completes
		f.request()
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			f.run()
		}()
		close(release)
		waitClosed(t, userDone)
		waitClosed(t, ran)

		// then
		assert.Equal(t, map[string]int64{"ok": 1, "failed": 0, "satisfiedByOther": 0}, f.stat())
		resp, err := fx.getStatus(t, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"p1", "p2"}, purchasedIds(resp.Data))
	})

	t.Run("another successful fetch that started after the hint satisfies it", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).Times(1)

		// when: a user fetch runs between the hint and the fetcher
		f.request()
		_, err := fx.getStatus(t, true)
		require.NoError(t, err)
		f.run()

		// then: no second call to the node
		assert.Equal(t, map[string]int64{"ok": 0, "failed": 0, "satisfiedByOther": 1}, f.stat())
		assert.Zero(t, fx.hintAttempts())
	})

	t.Run("a failed fetch after the hint doesn't satisfy it", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		gomock.InOrder(
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect),
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil),
		)

		// when: a user fetch fails between the hint and the fetcher
		f.request()
		_, _ = fx.getStatus(t, true)
		f.run()

		// then
		assert.Equal(t, map[string]int64{"ok": 1, "failed": 0, "satisfiedByOther": 0}, f.stat())
	})

	t.Run("at most 4 attempts with the backoff between them, then the next hint tries again", func(t *testing.T) {
		// given
		setHintBackoff(t, 10*time.Millisecond, 20*time.Millisecond, 40*time.Millisecond)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		failing := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).Times(4)

		// when
		f.request()
		start := time.Now()
		f.run()

		// then
		assert.GreaterOrEqual(t, time.Since(start), 70*time.Millisecond, "1 + 2 + 4 backoff steps")
		assert.Equal(t, map[string]int64{"ok": 0, "failed": 4, "satisfiedByOther": 0}, f.stat())
		assert.Equal(t, int64(4), fx.hintAttempts())

		// when: the next hint
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).After(failing)
		f.request()
		f.run()

		// then
		assert.Equal(t, int64(1), f.stats.ok.Load())
	})

	t.Run("a retry that succeeds ends the attempts", func(t *testing.T) {
		// given
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		gomock.InOrder(
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).Times(2),
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil),
		)

		// when
		f.request()
		f.run()

		// then
		assert.Equal(t, map[string]int64{"ok": 1, "failed": 2, "satisfiedByOther": 0}, f.stat())
	})

	t.Run("a stopped fetcher doesn't retry", func(t *testing.T) {
		// given
		setHintBackoff(t, time.Hour, time.Hour, time.Hour)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		f.Start()
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).Times(1)

		// when: stopped while it waits for the retry
		f.request()
		require.Eventually(t, func() bool { return f.stats.failed.Load() == 1 }, watchTestTimeout, time.Millisecond)
		stopped := make(chan struct{})
		go func() {
			f.Stop()
			close(stopped)
		}()

		// then
		select {
		case <-stopped:
		case <-time.After(watchTestTimeout):
			t.Fatal("Stop did not interrupt the backoff")
		}
	})
}

// newIdleHintFixture has a known status and a controller that admits windows
// but doesn't poll
func newIdleHintFixture(t *testing.T) (*fixture, *hintFetcher) {
	fx := newV2Fixture(t)
	fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).Times(1)
	_, err := fx.getStatus(t, true)
	require.NoError(t, err)
	fx.refreshCtrlV2.Stop()
	return fx, newTestHintFetcher(t, fx)
}

// TestHintFetcherForcedWindow: what a hint fetch does to forced polling
func TestHintFetcherForcedWindow(t *testing.T) {

	t.Run("a change ends the windows admitted before the fetch, not the ones admitted during it", func(t *testing.T) {
		// given
		fx, f := newIdleHintFixture(t)
		defer fx.finish(t)
		rc := fx.refreshCtrlV2
		rc.Force(30 * time.Minute)
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
				require.True(t, rc.AdmitManual(3*time.Minute))
				return statusResponse("p1", "p2"), nil
			})

		// when
		f.request()
		f.run()

		// then
		assert.False(t, rc.intent(forceOriginPurchase).active, "forced polling ends on the change")
		assert.True(t, rc.intent(forceOriginManual).active, "the newer window stays")
		assert.Equal(t, int64(1), rc.stats.stoppedOnChange.Load())
	})

	t.Run("no change, or a failure: the window stays and the forced poll time doesn't move", func(t *testing.T) {
		// given
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		fx, f := newIdleHintFixture(t)
		defer fx.finish(t)
		rc := fx.refreshCtrlV2
		rc.Force(30 * time.Minute)
		before := rc.forcedState()
		wait, ok := rc.nextWait()
		require.True(t, ok)

		// when: a hint fetch fails on every attempt
		failing := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).Times(4)
		f.request()
		f.run()

		// then
		require.Equal(t, int64(4), f.stats.failed.Load())
		assert.Equal(t, before, rc.forcedState(), "a failed poke doesn't advance lastForcedFetch")
		assert.True(t, rc.intent(forceOriginPurchase).active)
		nextWait, _ := rc.nextWait()
		assert.Equal(t, wait, nextWait)

		// when: a hint fetch succeeds with the same status
		unchanged := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).After(failing)
		f.request()
		f.run()

		// then
		require.Equal(t, int64(1), f.stats.ok.Load())
		assert.Equal(t, before, rc.forcedState())
		assert.True(t, rc.intent(forceOriginPurchase).active)

		// when: a hint fetch sees a change
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1", "p2"), nil).After(unchanged)
		f.request()
		f.run()

		// then: the window ends, and still nothing moved the forced poll time
		assert.False(t, rc.intent(forceOriginPurchase).active)
		assert.Equal(t, before, rc.forcedState())
	})
}

func setHintBudget(t *testing.T, d time.Duration) {
	prev := hintFetchBudget
	hintFetchBudget = d
	t.Cleanup(func() { hintFetchBudget = prev })
}

// TestHintFetcherLoop runs the fetcher's own loop
func TestHintFetcherLoop(t *testing.T) {
	// never reports whether cond stays false for a while
	never := func(t *testing.T, cond func() bool, msg string) {
		t.Helper()
		assert.Never(t, cond, 100*time.Millisecond, 5*time.Millisecond, msg)
	}

	t.Run("a second hint for the same target doesn't restart the attempts", func(t *testing.T) {
		// given: the first attempt waits for the status limiter
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		f.Start()
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).AnyTimes()
		fx.getStatusV2Limiter <- struct{}{}
		f.request()
		require.Eventually(t, func() bool { return fx.hintAttempts() == 1 }, watchTestTimeout, time.Millisecond)

		// when: another event arrives before the fetch could start, then the node fails
		f.request()
		<-fx.getStatusV2Limiter

		// then: 4 attempts, not 8
		require.Eventually(t, func() bool { return f.stats.failed.Load() == 4 }, watchTestTimeout, time.Millisecond)
		never(t, func() bool { return f.stats.failed.Load() > 4 }, "the queued wake restarted the attempts")
		f.Stop()
	})

	t.Run("a newer hint during a backoff is fetched at once, with attempts of its own", func(t *testing.T) {
		// given: the first attempt failed and waits an hour
		setHintBackoff(t, time.Hour, time.Millisecond, time.Millisecond)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		f.Start()
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).AnyTimes()
		f.request()
		require.Eventually(t, func() bool { return f.stats.failed.Load() == 1 }, watchTestTimeout, time.Millisecond)

		// when
		f.request()

		// then: its first attempt runs now; the hour applies after it
		require.Eventually(t, func() bool { return f.stats.failed.Load() == 2 }, watchTestTimeout, time.Millisecond)
		never(t, func() bool { return f.stats.failed.Load() > 2 }, "the backoff of the new hint is the first step again")
		f.Stop()
	})
}

func TestHintFetcherLimiter(t *testing.T) {
	t.Run("a stalled hint fetch ends on its own budget: canceled, the limiter free, the status still fresh, then retried", func(t *testing.T) {
		// given: a fresh status, and a node that doesn't answer the hint fetch; nobody else fetches
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		setHintBudget(t, 50*time.Millisecond)
		fx, f := newIdleHintFixture(t)
		defer fx.finish(t)
		canceled := make(chan time.Duration, 1)
		gomock.InOrder(
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
				func(callCtx context.Context, _ *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
					start := time.Now()
					select {
					case <-callCtx.Done():
						canceled <- time.Since(start)
						// the limiter is given back only after the call returns
						assert.Len(t, fx.getStatusV2Limiter, 1)
						return nil, callCtx.Err()
					case <-time.After(watchTestTimeout):
						return nil, errors.New("the hint fetch was not canceled")
					}
				}),
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
					// the retry: the first attempt is over, and it was no failure of the node
					resp, err := fx.getStatus(t, false)
					assert.NoError(t, err)
					assert.Equal(t, model.MembershipV2_FRESH, resp.FetchState.Freshness)
					return statusResponse("p1"), nil
				}),
		)

		// when
		f.request()
		f.run()

		// then
		select {
		case took := <-canceled:
			assert.GreaterOrEqual(t, took, 20*time.Millisecond)
			assert.Less(t, took, 2*time.Second, "its own budget, not the 15s of a status fetch")
		default:
			t.Fatal("the stalled call was not canceled")
		}
		assert.Empty(t, fx.getStatusV2Limiter)
		assert.Equal(t, map[string]int64{"ok": 1, "failed": 1, "satisfiedByOther": 0}, f.stat())
		resp, err := fx.getStatus(t, false)
		require.NoError(t, err)
		assert.Equal(t, model.MembershipV2_FRESH, resp.FetchState.Freshness)
	})

	t.Run("a forced poll takes the limiter from a hint fetch: its slow answer still fits its budget", func(t *testing.T) {
		// given: a hint fetch the node doesn't answer, with most of a second to wait
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		setHintBudget(t, 700*time.Millisecond)
		prevBudget := getStatusV2Budget
		getStatusV2Budget = time.Second
		t.Cleanup(func() { getStatusV2Budget = prevBudget })
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		f.Start()
		stalled := make(chan struct{})
		gomock.InOrder(
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
				func(callCtx context.Context, _ *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
					close(stalled)
					<-callCtx.Done()
					return nil, callCtx.Err()
				}),
			// the forced poll: slow, and well inside its own budget
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
				func(callCtx context.Context, _ *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
					select {
					case <-callCtx.Done():
						return nil, callCtx.Err()
					case <-time.After(600 * time.Millisecond):
						return statusResponse("p1"), nil
					}
				}),
		)
		f.request()
		waitClosed(t, stalled)

		// when
		r := fx.fetchV2StatusAttempt(ctx, originForced)
		fx.commitV2(ctx, []v2Result{r}, false, false)

		// then: the poll succeeded, and it covers the hint: no third call
		require.NoError(t, r.err)
		require.Eventually(t, func() bool { return f.stats.satisfiedByOther.Load() == 1 }, watchTestTimeout, time.Millisecond)
		assert.Equal(t, map[string]int64{"ok": 0, "failed": 0, "satisfiedByOther": 1}, f.stat())
		resp, err := fx.getStatus(t, false)
		require.NoError(t, err)
		assert.Equal(t, model.MembershipV2_FRESH, resp.FetchState.Freshness, "the hint that gave way is no failure of the node")
		f.Stop()
	})

	t.Run("a hint fetch that gets the limiter while a forced poll waits gives it up", func(t *testing.T) {
		// given: both wait for the limiter, the hint first
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		f.Start()
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).Times(1)
		fx.getStatusV2Limiter <- struct{}{}
		f.request()
		require.Eventually(t, func() bool { return fx.hintAttempts() == 1 }, watchTestTimeout, time.Millisecond)
		forced := make(chan v2Result, 1)
		go func() {
			r := fx.fetchV2StatusAttempt(ctx, originForced)
			fx.commitV2(ctx, []v2Result{r}, false, false)
			forced <- r
		}()
		// the poll waits for the limiter
		require.Eventually(t, func() bool {
			fx.hintGate.mu.Lock()
			defer fx.hintGate.mu.Unlock()
			return fx.hintGate.waiters == 1
		}, watchTestTimeout, time.Millisecond)

		// when
		<-fx.getStatusV2Limiter

		// then: one call to the node, the poll's; it covers the hint
		select {
		case r := <-forced:
			require.NoError(t, r.err)
		case <-time.After(watchTestTimeout):
			t.Fatal("the forced poll did not run")
		}
		require.Eventually(t, func() bool { return f.stats.satisfiedByOther.Load() == 1 }, watchTestTimeout, time.Millisecond)
		assert.Equal(t, map[string]int64{"ok": 0, "failed": 0, "satisfiedByOther": 1}, f.stat())
		f.Stop()
	})

	t.Run("a forced poll that arrives while a hint fetch waits for a commit gets the limiter at once", func(t *testing.T) {
		// given: a fetch that could cover the hint is not committed, so the hint fetch holds the limiter and waits
		prevWait := hintSettleWait
		hintSettleWait = 2 * time.Second
		t.Cleanup(func() { hintSettleWait = prevWait })
		setHintBackoff(t, time.Hour, time.Hour, time.Hour)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil).Times(1)
		f.request()
		fx.v2AllocSeq(v2Status) // started after the hint, left the node, never committed
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			f.run()
		}()
		require.Eventually(t, func() bool { return len(fx.getStatusV2Limiter) == 1 }, watchTestTimeout, time.Millisecond, "the hint fetch holds the limiter")

		// when
		start := time.Now()
		r := fx.fetchV2StatusAttempt(ctx, originForced)
		fx.commitV2(ctx, []v2Result{r}, false, false)

		// then
		require.NoError(t, r.err)
		assert.Less(t, time.Since(start), time.Second, "the poll did not wait out the hint's settle wait")
		// and the poll covers the hint: the node is not asked again
		waitClosed(t, ran)
		assert.Equal(t, int64(1), f.stats.satisfiedByOther.Load())
	})

	t.Run("a hint that waited behind a fetch that covers it asks the node nothing", func(t *testing.T) {
		// given: the hint fetch waits for the limiter; no GetStatus is expected
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		f.Start()
		fx.getStatusV2Limiter <- struct{}{}
		f.request()
		require.Eventually(t, func() bool { return fx.hintAttempts() == 1 }, watchTestTimeout, time.Millisecond)

		// when: the fetch that held the limiter started after the hint and succeeds
		fx.commitStatus(v2Data(owned("p1")))
		<-fx.getStatusV2Limiter

		// then
		require.Eventually(t, func() bool { return f.stats.satisfiedByOther.Load() == 1 }, watchTestTimeout, time.Millisecond)
		assert.Equal(t, map[string]int64{"ok": 0, "failed": 0, "satisfiedByOther": 1}, f.stat())
		f.Stop()
	})

	t.Run("a hint fetch that fails after a newer fetch covered it leaves the status fresh", func(t *testing.T) {
		// given
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		fx := newV2Fixture(t)
		defer fx.finish(t)
		f := newTestHintFetcher(t, fx)
		var covering uint64
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
				// the fetch before it, which started after the hint, is committed now
				fx.commitV2(ctx, []v2Result{{res: v2Status, seq: covering, status: v2Data(owned("p1"))}}, false, false)
				return nil, net.ErrUnableToConnect
			}).Times(1)

		// when: a fetch that covers the hint has left the limiter and is not committed yet
		f.request()
		covering = fx.v2AllocSeq(v2Status)
		f.run()

		// then: its failure is dropped, and nothing is retried
		resp, err := fx.getStatus(t, false)
		require.NoError(t, err)
		assert.Equal(t, model.MembershipV2_FRESH, resp.FetchState.Freshness)
		assert.Equal(t, model.MembershipV2_RefreshErrorNull, resp.FetchState.LastRefreshError)
	})
}

func TestHintFetcherUnpublished(t *testing.T) {
	t.Run("a fetch committed behind a newer failure publishes nothing: it is retried, and only then ends the window", func(t *testing.T) {
		// given: a forced window, and a hint fetch that sees the change
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		fx, f := newIdleHintFixture(t)
		defer fx.finish(t)
		rc := fx.refreshCtrlV2
		rc.Force(30 * time.Minute)
		published := len(fx.events.all())
		gomock.InOrder(
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
					// a newer fetch fails and is committed first
					seq := fx.v2AllocSeq(v2Status)
					fx.commitV2(ctx, []v2Result{{res: v2Status, seq: seq, err: net.ErrUnableToConnect}}, false, false)
					return statusResponse("p1", "p2"), nil
				}),
			fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
					// the first fetch changed the data and told nobody
					assert.Empty(t, fx.events.all()[published:])
					assert.True(t, rc.intent(forceOriginPurchase).active, "forced polling goes on until the change is published")
					return statusResponse("p1", "p2"), nil
				}),
		)

		// when
		f.request()
		f.run()

		// then: the second fetch published it and ended the window
		assert.Equal(t, int64(2), f.stats.ok.Load())
		require.Len(t, fx.events.all()[published:], 1)
		assert.Len(t, fx.events.all()[published].GetMembershipV2Update().Data.Products, 2)
		assert.False(t, rc.intent(forceOriginPurchase).active)
		assert.Equal(t, int64(1), rc.stats.stoppedOnChange.Load())
	})

	t.Run("the retries run out, another fetch publishes the change: the window ends then, a newer one stays", func(t *testing.T) {
		// given: a hint fetch that sees the change behind a newer failure, and a node that fails after it
		setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
		fx, f := newIdleHintFixture(t)
		defer fx.finish(t)
		rc := fx.refreshCtrlV2
		rc.Force(30 * time.Minute)
		published := len(fx.events.all())
		changed := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
				seq := fx.v2AllocSeq(v2Status)
				fx.commitV2(ctx, []v2Result{{res: v2Status, seq: seq, err: net.ErrUnableToConnect}}, false, false)
				return statusResponse("p1", "p2"), nil
			})
		failing := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).Times(3).After(changed)
		f.request()
		f.run()
		require.Equal(t, int64(3), f.stats.failed.Load())
		require.Empty(t, fx.events.all()[published:])
		require.True(t, rc.intent(forceOriginPurchase).active)
		require.True(t, rc.AdmitManual(3*time.Minute)) // admitted after the hint fetch began

		// when: a fetch of another origin succeeds with the same data
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1", "p2"), nil).After(failing)
		_, err := fx.getStatus(t, true)
		require.NoError(t, err)

		// then: it publishes the change, which ends the window the hint fetch could end
		require.Len(t, fx.events.all()[published:], 1)
		assert.False(t, rc.intent(forceOriginPurchase).active)
		assert.True(t, rc.intent(forceOriginManual).active)
		assert.Equal(t, int64(1), rc.stats.stoppedOnChange.Load())
	})
}

// TestHintFetcherExhausted: a hint whose attempts all failed is left to the
// ordinary refresh, which must not rest on its fresh cache
func TestHintFetcherExhausted(t *testing.T) {
	// given: both resources fresh and the shared expiry ahead, forced polling over
	setHintBackoff(t, time.Millisecond, time.Millisecond, time.Millisecond)
	setHintBudget(t, 20*time.Millisecond)
	fx := newV2Fixture(t)
	defer fx.finish(t)
	fx.refreshCtrlV2.Stop()
	fx.ppclient2.EXPECT().GetProducts(gomock.Any(), gomock.Any()).Return(productsResponse("p1"), nil).AnyTimes()
	warm := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil)
	_, err := fx.refreshV2(ctx, true)
	require.NoError(t, err)
	require.False(t, fx.v2NeedsFetch(), "the cache is warm: the ordinary refresh rests for 10 min")
	f := newTestHintFetcher(t, fx)
	published := len(fx.events.all())

	// when: the node has a change, and every hint fetch runs out of its budget
	stalled := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).DoAndReturn(
		func(callCtx context.Context, _ *psp.MembershipV2_GetStatusRequest) (*psp.MembershipV2_GetStatusResponse, error) {
			<-callCtx.Done()
			return nil, callCtx.Err()
		}).Times(4).After(warm)
	f.request()
	f.run()
	require.Equal(t, int64(4), f.stats.failed.Load())

	// then: the next ordinary refresh goes to the node
	assert.True(t, fx.v2NeedsFetch(), "the hint is still owed a fetch")

	// when: it fails
	failing := fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(nil, net.ErrUnableToConnect).After(stalled)
	_, err = fx.refreshV2(ctx, false)
	require.Error(t, err)

	// then
	assert.True(t, fx.v2NeedsFetch())

	// when: it succeeds
	fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1", "p2"), nil).After(failing)
	changed, err := fx.refreshV2(ctx, false)
	require.NoError(t, err)

	// then: the change is published and the refresh rests again
	assert.True(t, changed)
	var statuses int
	for _, m := range fx.events.all()[published:] {
		if up := m.GetMembershipV2Update(); up != nil {
			statuses++
			assert.Len(t, up.Data.Products, 2)
		}
	}
	assert.Equal(t, 1, statuses)
	assert.False(t, fx.v2NeedsFetch())
}

// TestHintFetcherStopInCommit: the forced windows a changed hint fetch ends are
// ended by the commit that publishes its change
func TestHintFetcherStopInCommit(t *testing.T) {
	t.Run("the event of the change is sent with the window already ended", func(t *testing.T) {
		// given
		fx, f := newIdleHintFixture(t)
		defer fx.finish(t)
		rc := fx.refreshCtrlV2
		rc.Force(30 * time.Minute)
		var activeAtEvent []bool
		fx.events.onEvent = func() { activeAtEvent = append(activeAtEvent, rc.intent(forceOriginPurchase).active) }
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1", "p2"), nil)

		// when
		f.request()
		f.run()

		// then: nothing can come between the publication and the stop
		assert.Equal(t, []bool{false}, activeAtEvent)
		assert.Equal(t, int64(1), rc.stats.stoppedOnChange.Load())
	})

	t.Run("an unchanged hint fetch ends no window", func(t *testing.T) {
		// given
		fx, f := newIdleHintFixture(t)
		defer fx.finish(t)
		rc := fx.refreshCtrlV2
		rc.Force(30 * time.Minute)
		fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil)

		// when
		f.request()
		f.run()

		// then
		assert.True(t, rc.intent(forceOriginPurchase).active)
		fx.v2.mu.Lock()
		assert.False(t, fx.v2.stopOwed)
		fx.v2.mu.Unlock()
	})
}

// TestHintFetcherPublished: "published" of a hint fetch is its own event
func TestHintFetcherPublished(t *testing.T) {
	lastSeq := func(fx *fixture) uint64 {
		fx.v2.mu.Lock()
		defer fx.v2.mu.Unlock()
		return fx.v2.res[v2Status].nextSeq
	}
	fx, f := newIdleHintFixture(t)
	defer fx.finish(t)
	published := len(fx.events.all())

	// an unchanged status publishes nothing
	fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1"), nil)
	f.request()
	f.run()
	require.Empty(t, fx.events.all()[published:])
	assert.False(t, fx.hintPublished(lastSeq(fx)))

	// a changed one publishes
	fx.ppclient2.EXPECT().GetStatus(gomock.Any(), gomock.Any()).Return(statusResponse("p1", "p2"), nil)
	f.request()
	f.run()
	require.Len(t, fx.events.all()[published:], 1)
	assert.True(t, fx.hintPublished(lastSeq(fx)))
	assert.False(t, fx.hintPublished(lastSeq(fx)-1))
	assert.False(t, fx.hintPublished(0))
}

// TestHintFetcherDefaults pins the specified retry policy: the other tests
// shorten it
func TestHintFetcherDefaults(t *testing.T) {
	assert.Equal(t, 4, hintMaxAttempts)
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, hintRetryBackoff)
	assert.Equal(t, 5*time.Second, hintFetchBudget)
	assert.Less(t, hintFetchBudget, getStatusV2Budget)
}

func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(watchTestTimeout):
		t.Fatal("timed out")
	}
}
