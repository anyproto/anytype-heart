package accountp2p

import (
	"context"
	"errors"
	"fmt"
	gonet "net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/dnsserver"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/net/accountp2p/internal/account"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

// recorded is a Recorder that writes down what it is told, one line per
// call, and lets a test wait for a line.
type recorded struct {
	p2pobs.Nop
	mu    sync.Mutex
	lines []string
	plans []p2pobs.Plan
	heard chan struct{}
}

func newRecorded() *recorded { return &recorded{heard: make(chan struct{}, 1024)} }

func (r *recorded) add(format string, args ...any) {
	r.mu.Lock()
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
	r.mu.Unlock()
	select {
	case r.heard <- struct{}{}:
	default:
	}
}

func (r *recorded) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

func (r *recorded) reset() {
	r.mu.Lock()
	r.lines, r.plans = nil, nil
	r.mu.Unlock()
}

// await waits until the line was recorded. Other lines may follow it: the
// producers report from several goroutines. The timeout only bounds a test
// that fails; a test that passes never waits for it.
func (r *recorded) await(t *testing.T, want string) {
	t.Helper()
	r.awaitNth(t, want, 1)
}

// awaitNth waits until the line was recorded n times.
func (r *recorded) awaitNth(t *testing.T, want string, n int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		got := r.got()
		seen := 0
		for _, line := range got {
			if line == want {
				seen++
			}
		}
		if seen >= n {
			return
		}
		select {
		case <-r.heard:
		case <-deadline:
			t.Fatalf("the recorder never heard %q; it heard %v", want, got)
		}
	}
}

func (r *recorded) AccountActive(active bool)  { r.add("active:%v", active) }
func (r *recorded) SessionStarted(dead uint64) { r.add("session-started:%d", dead) }
func (r *recorded) SessionEnded(reason p2pobs.SessionEnd) {
	r.add("session-ended:%s", [...]string{"background", "disabled", "stopped"}[reason])
}
func (r *recorded) Adoption(state p2pobs.Adoption) { r.add("adoption:%s", state) }
func (r *recorded) WithdrawalPending(since time.Time) {
	if since.IsZero() {
		r.add("withdrawal:none")
		return
	}
	r.add("withdrawal:%d", since.Unix())
}
func (r *recorded) EndpointOpenAttempt() { r.add("open-attempt") }
func (r *recorded) EndpointOpenFailed(stage p2pobs.EndpointStage) {
	r.add("open-failed:%s", [...]string{"setup", "bind"}[stage])
}
func (r *recorded) EndpointOpened()           { r.add("opened") }
func (r *recorded) EndpointClosed(gen uint64) { r.add("closed:%d", gen) }
func (r *recorded) DeviceLive(id string, gen uint64, inbound bool) {
	r.add("live:%s:%d:inbound=%v", id, gen, inbound)
}
func (r *recorded) DeviceGone(id string, gen uint64) { r.add("gone:%s:%d", id, gen) }
func (r *recorded) RecordTickets(usable int)         { r.add("tickets:%d", usable) }
func (r *recorded) RecordReset()                     { r.add("tickets-reset") }
func (r *recorded) DialStarted()                     { r.add("dial-started") }
func (r *recorded) DialSettled(o p2pobs.DialOutcome, handshake time.Duration) {
	r.add("dial:%s:timed=%v", o, handshake > 0)
}
func (r *recorded) Planned(p p2pobs.Plan) {
	r.mu.Lock()
	r.plans = append(r.plans, p)
	r.mu.Unlock()
}
func (r *recorded) IncomingFilter(v p2pobs.IncomingResult)   { r.add("incoming:%s", v) }
func (r *recorded) HandshakeFilter(v p2pobs.HandshakeResult) { r.add("handshake:%s", v) }
func (r *recorded) Lookup(o p2pobs.LookupOutcome, cache p2pobs.CacheEvidence, _ time.Duration, answered bool) {
	r.add("lookup:%s:cache=%s:answered=%v", o, [...]string{"none", "usable", "empty"}[cache], answered)
}
func (r *recorded) WithdrawalLookup() { r.add("withdrawal-lookup") }
func (r *recorded) RelayGet(relay int, res p2pobs.RelayGetResult, _ time.Duration) {
	r.add("get:%d:%s", relay, res)
}
func (r *recorded) RelayPut(relay int, res p2pobs.RelayPutResult) { r.add("put:%d:%s", relay, res) }

func (r *recorded) lastPlan(t *testing.T) p2pobs.Plan {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.plans)
	return r.plans[len(r.plans)-1]
}

// only keeps the lines with one of the prefixes.
func only(lines []string, prefixes ...string) []string {
	out := []string{}
	for _, line := range lines {
		for _, prefix := range prefixes {
			if len(line) >= len(prefix) && line[:len(prefix)] == prefix {
				out = append(out, line)
				break
			}
		}
	}
	return out
}

func recordingFixture(t *testing.T, self string) (*fixture, *recorded) {
	t.Helper()
	fx := newFixture(t, self)
	rec := newRecorded()
	fx.rec = rec
	fx.layer.observe(rec, true)
	return fx, rec
}

func TestEveryDialHasOneOutcome(t *testing.T) {
	const id = "z-device"
	for _, tc := range []struct {
		name string
		self string
		dial func(fx *fixture, cancel context.CancelFunc) (peer.Peer, error)
		want string
	}{
		{
			name: "a connection that outlives the refusal window",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) { return irohPeer(id), nil },
			want: "dial:ok_stable:timed=true",
		},
		{
			name: "a LAN connection is in the pool at the handoff",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.pool.put(lanPeer(id))
				return irohPeer(id), nil
			},
			want: "dial:lan_won:timed=false",
		},
		{
			name: "the tie-break winner's connection is in the pool at the handoff",
			self: "zz-self",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.pool.put(irohPeer(id))
				return irohPeer(id), nil
			},
			want: "dial:inbound_won:timed=false",
		},
		{
			name: "refused, and a LAN connection shows up in the pool",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.pool.put(lanPeer(id))
				return nil, errors.New("refused")
			},
			want: "dial:lan_won:timed=false",
		},
		{
			name: "refused, and discovery marked the device, with no LAN connection",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.book.SetLANActive(id, true)
				return nil, errors.New("refused")
			},
			want: "dial:lan_discovery:timed=false",
		},
		{
			name: "refused, and another iroh connection to the device is in the pool",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.pool.put(irohPeer(id))
				return nil, errors.New("refused")
			},
			want: "dial:inbound_won:timed=false",
		},
		{
			name: "the handshake showed another account's key",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) { return nil, errAccountKeyMismatch },
			want: "dial:failed_account:timed=false",
		},
		{
			name: "no key was seen: not counted against the account",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) { return nil, errDifferentAccount },
			want: "dial:failed_refused:timed=false",
		},
		{
			name: "the early data of a resumed session was rejected, in an error that names an address",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) {
				return nil, errors.New("iroh dial: https://relay.example/ 203.0.113.7:443: 0-RTT rejected")
			},
			want: "dial:failed_zero_rtt:timed=false",
		},
		{
			name: "the dial ran out of time",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) {
				return nil, fmt.Errorf("iroh dial: %w", context.DeadlineExceeded)
			},
			want: "dial:failed_timeout:timed=false",
		},
		{
			name: "the device answered and refused",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) { return nil, errors.New("refused") },
			want: "dial:failed_refused:timed=false",
		},
		{
			name: "the dial never left this device",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) { return nil, iroh.ErrNotRunning },
			want: "dial:failed_other:timed=false",
		},
		{
			name: "the network changed under the dial",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.connectivityChanged(true)
				return nil, errors.New("unreachable")
			},
			want: "dial:superseded:timed=false",
		},
		{
			name: "the record moved the device to another ticket under the dial",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.book.setTickets([]deviceTicket{{peerId: id, ticket: "another"}})
				return nil, errors.New("unreachable")
			},
			want: "dial:superseded:timed=false",
		},
		{
			name: "the caller ended the dial, also when the network changed as well",
			dial: func(fx *fixture, cancel context.CancelFunc) (peer.Peer, error) {
				fx.connectivityChanged(true)
				cancel()
				return nil, context.Canceled
			},
			want: "dial:canceled:timed=false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			shortRefusedWindow(t)
			self := tc.self
			if self == "" {
				self = "a-self"
			}
			fx, rec := recordingFixture(t, self)
			fx.markOpen()
			fx.know(id)
			ctx, cancel := context.WithCancel(fx.ctx)
			defer cancel()
			fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return tc.dial(fx, cancel) }
			want := []string{"dial-started", tc.want}
			_, ticket, _ := fx.nextDial(time.Now())

			// when
			fx.dial(ctx, id, ticket)

			// then: one start, one outcome
			assert.Equal(t, want, only(rec.got(), "dial"))
		})
	}
}

func TestIncomingFilterGivesOneVerdictPerCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		given func(fx *fixture)
		want  string
	}{
		{"the account is not ready", func(fx *fixture) { fx.accountReady.Store(false) }, "incoming:not_ready"},
		{"a node's id", func(fx *fixture) { fx.nodeIds = func(string) bool { return true } }, "incoming:node_id"},
		{"a LAN connection is pooled", func(fx *fixture) { fx.pool.put(lanPeer("sibling")) }, "incoming:lan_pooled"},
		{"the id failed the identity check before", func(fx *fixture) {
			fx.admission.settle(time.Now(), "sibling", false)
		}, "incoming:denied"},
		{"the endpoint is closed", func(fx *fixture) {
			fx.mu.Lock()
			fx.opened = false
			fx.mu.Unlock()
		}, "incoming:closed"},
		{"no slot is left", func(fx *fixture) {
			fx.mu.Lock()
			for i := 0; i < maxConnections; i++ {
				fx.live[deviceIDFor(i)] = irohPeer(deviceIDFor(i))
			}
			fx.mu.Unlock()
		}, "incoming:capacity"},
		{"the budget for unknown ids is used up", func(fx *fixture) {
			fx.book.setTickets(nil)
			for i := 0; i < unknownInflight; i++ {
				require.True(t, fx.admission.allow(time.Now(), deviceIDFor(i)))
			}
		}, "incoming:budget"},
		{"a known sibling", func(fx *fixture) {}, "incoming:pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx, rec := recordingFixture(t, "m-self")
			fx.markOpen()
			fx.know("sibling")
			tc.given(fx)
			want := []string{tc.want}

			// when
			allowed := fx.allowIncoming("sibling")

			// then: the verdict that was counted is the one that was given
			assert.Equal(t, want, only(rec.got(), "incoming", "handshake", "live"))
			assert.Equal(t, tc.want == "incoming:pass", allowed)
		})
	}
}

func TestHandshakeFilterGivesOneVerdictPerCall(t *testing.T) {
	for _, tc := range []struct {
		name        string
		self        string
		sameAccount bool
		given       func(fx *fixture)
		want        string
	}{
		{"another account", "m-self", false, func(fx *fixture) {}, "handshake:other_account"},
		{"a node's id", "m-self", true, func(fx *fixture) { fx.nodeIds = func(string) bool { return true } }, "handshake:node_id"},
		{"the account is not ready", "m-self", true, func(fx *fixture) { fx.accountReady.Store(false) }, "handshake:not_ready"},
		{"a LAN connection came up meanwhile", "m-self", true, func(fx *fixture) { fx.pool.put(lanPeer("sibling")) }, "handshake:lan_recheck"},
		{"the endpoint closed meanwhile", "m-self", true, func(fx *fixture) {
			fx.mu.Lock()
			fx.opened = false
			fx.mu.Unlock()
		}, "handshake:other"},
		{"this device holds the winning side of the tie", "a-self", true, func(fx *fixture) {
			fx.mu.Lock()
			fx.dialing = "sibling"
			fx.mu.Unlock()
		}, "handshake:tie_break"},
		{"no slot is left", "m-self", true, func(fx *fixture) {
			fx.mu.Lock()
			for i := 0; i < maxConnections; i++ {
				fx.live[deviceIDFor(i)] = irohPeer(deviceIDFor(i))
			}
			fx.mu.Unlock()
		}, "handshake:capacity"},
		{"a sibling", "m-self", true, func(fx *fixture) {}, "handshake:pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx, rec := recordingFixture(t, tc.self)
			fx.markOpen()
			fx.know("sibling")
			tc.given(fx)
			want := []string{tc.want}

			// when
			allowed := fx.allowHandshake("sibling", tc.sameAccount)

			// then: a pass at the filter is no live connection
			assert.Equal(t, want, only(rec.got(), "incoming", "handshake", "live"))
			assert.Equal(t, tc.want == "handshake:pass", allowed)
		})
	}
}

func TestPlannerReportsWhatItSaw(t *testing.T) {
	t.Run("the home relay is away", func(t *testing.T) {
		// given
		fx, rec := recordingFixture(t, "a-self")
		fx.markOpen()
		fx.know("b", "c")
		fx.endpoints.relayUp.Store(false)
		want := p2pobs.Plan{NoHomeRelay: true, Dialable: 2}

		// when
		fx.nextDial(time.Now())

		// then
		assert.Equal(t, want, rec.lastPlan(t))
	})
	t.Run("the dial budget is used up", func(t *testing.T) {
		// given
		fx, rec := recordingFixture(t, "a-self")
		fx.markOpen()
		fx.know("b")
		now := time.Now()
		fx.mu.Lock()
		for i := 0; i < dialsPerMinute; i++ {
			fx.attempts = append(fx.attempts, now)
		}
		fx.mu.Unlock()
		want := p2pobs.Plan{RateLimited: true, Dialable: 1}

		// when
		fx.nextDial(now)

		// then
		assert.Equal(t, want, rec.lastPlan(t))
	})
	t.Run("candidates in backoff, admitted and on the LAN are passed over, and the next is dialed", func(t *testing.T) {
		// given: one device per reason, and a last one that can be dialed
		fx, rec := recordingFixture(t, "a-self")
		fx.markOpen()
		fx.know("backoff", "live", "on-lan", "pending", "x-free", "y-unseen")
		now := time.Now()
		// the first sample of the relay clears every backoff: taken before
		fx.sampleRelay(now)
		fx.pool.put(lanPeer("on-lan"))
		fx.mu.Lock()
		fx.retry["backoff"] = retry{next: now.Add(time.Minute)}
		fx.live["live"] = irohPeer("live")
		fx.pending["pending"] = now.Add(time.Minute)
		fx.mu.Unlock()
		want := p2pobs.Plan{Dialable: 6, Considered: 5, Backoff: 1, Pending: 1, LANPooled: 1}

		// when
		id, _, _ := fx.nextDial(now)

		// then: the one after the dialed device was not looked at
		assert.Equal(t, "x-free", id)
		assert.Equal(t, want, rec.lastPlan(t))
	})
	t.Run("no slot is left", func(t *testing.T) {
		// given: one known device is live, two are not
		fx, rec := recordingFixture(t, "a-self")
		fx.markOpen()
		fx.know("slot-a", "y", "z")
		fx.mu.Lock()
		for i := 0; i < maxConnections; i++ {
			fx.live[deviceIDFor(i)] = irohPeer(deviceIDFor(i))
		}
		fx.mu.Unlock()
		want := p2pobs.Plan{Dialable: 3, Considered: 3, Capacity: 2}

		// when
		fx.nextDial(time.Now())

		// then
		assert.Equal(t, want, rec.lastPlan(t))
	})
	t.Run("a device marked as on the LAN is not dialable", func(t *testing.T) {
		// given
		fx, rec := recordingFixture(t, "a-self")
		fx.markOpen()
		fx.know("b")
		fx.book.SetLANActive("b", true)
		want := p2pobs.Plan{}

		// when
		fx.nextDial(time.Now())

		// then
		assert.Equal(t, want, rec.lastPlan(t))
	})
}

func TestLiveSetIsReportedWithGenerations(t *testing.T) {
	// given
	fx, rec := recordingFixture(t, "a-self")
	fx.markOpen()
	first, second := irohPeer("sibling"), irohPeer("sibling")
	want := []string{
		"live:sibling:1:inbound=false",
		"live:sibling:2:inbound=true",
		"gone:sibling:1",
	}

	// when: a reconnect replaces a dialed connection, whose close comes last
	fx.addLive(first, true)
	fx.addLive(second, false)
	fx.addLive(second, false)
	fx.addLive(lanPeer("lan-device"), false)
	_ = first.Close()
	rec.await(t, "gone:sibling:1")

	// then: each connection once, the LAN one never, and the close names the
	// connection that closed
	assert.Equal(t, want, only(rec.got(), "live", "gone"))
}

func TestRecordTicketsAreReported(t *testing.T) {
	// given: one of the entries of the record names a node
	fx, rec := recordingFixture(t, "a-self")
	fx.nodeIds = func(id string) bool { return id == "node" }
	want := []string{"tickets:2"}

	// when: before the endpoint is open nothing is installed, and nothing
	// reported; nor is a list that comes before the record was ever read
	fx.onDevices([]deviceTicket{{peerId: "b", ticket: "ticket-b"}})
	fx.markOpen()
	fx.onDevices(nil)
	fx.layer.observed.Store(true)
	fx.onDevices([]deviceTicket{{peerId: "b", ticket: "ticket-b"}, {peerId: "c", ticket: "ticket-c"}, {peerId: "node", ticket: "ticket-node"}})

	// then
	assert.Equal(t, want, only(rec.got(), "tickets"))
}

func TestAdoptionState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cfgErr   error
		offered  bool
		optedOut bool
		want     p2pobs.Adoption
	}{
		{"the block is unusable, whatever else holds", errors.New("bad block"), true, true, p2pobs.AdoptionInvalid},
		{"the network does not offer it, also to a device that opted out", nil, false, true, p2pobs.AdoptionNetworkUnavailable},
		{"the device opted out", nil, true, true, p2pobs.AdoptionUserOptOut},
		{"on", nil, true, false, p2pobs.AdoptionOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t, "a-self")
			fx.conf.cfgErr = tc.cfgErr
			fx.cfg.Enabled = tc.offered
			fx.conf.optedOut = tc.optedOut

			// when
			got := fx.adoption()

			// then
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestToggleReportsTheAdoptionState(t *testing.T) {
	// given
	fx, rec := recordingFixture(t, "a-self")
	want := []string{"adoption:user_opt_out", "adoption:on"}

	// when
	require.NoError(t, fx.SetEnabled(false))
	require.NoError(t, fx.SetEnabled(true))

	// then
	assert.Equal(t, want, only(rec.got(), "adoption"))
}

func TestSessionsFollowTheLifecycle(t *testing.T) {
	sessionLines := func(rec *recorded) []string {
		return only(rec.got(), "active", "session", "open", "closed", "tickets-reset")
	}
	t.Run("a start, the opt-out and the stop", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx, rec := recordingFixture(t, "m-self")
		want := []string{
			"active:true", "session-started:0", "open-attempt", "opened",
			"session-ended:disabled", "closed:0", "tickets-reset",
			"session-started:0", "open-attempt", "opened",
		}

		// when
		require.NoError(t, fx.Run(context.Background()))
		rec.await(t, "opened")
		require.NoError(t, fx.SetEnabled(false))
		rec.await(t, "tickets-reset")
		require.NoError(t, fx.SetEnabled(true))
		rec.awaitNth(t, "opened", 2)

		// then
		assert.Equal(t, want, sessionLines(rec))

		// and the stop ends the session after its endpoint
		rec.reset()
		require.NoError(t, fx.Close(context.Background()))
		assert.Equal(t, []string{"session-ended:stopped", "closed:0", "tickets-reset"}, sessionLines(rec))
	})
	t.Run("an endpoint that does not bind: the session starts, the opens fail", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx, rec := recordingFixture(t, "m-self")
		fx.endpoints.failBinds.Store(2)
		want := []string{
			"active:true", "session-started:0",
			"open-attempt", "open-failed:bind",
			"open-attempt", "open-failed:bind",
			"open-attempt", "opened",
		}

		// when
		require.NoError(t, fx.Run(context.Background()))
		rec.await(t, "opened")

		// then: one session, not one per attempt
		assert.Equal(t, want, sessionLines(rec))
	})
	t.Run("mobile: a long background ends the session, and the next starts after the old endpoint is gone", func(t *testing.T) {
		// given: a live device on the first endpoint
		shortLifecycle(t)
		before := appInBackground.Load()
		t.Cleanup(func() { appInBackground.Store(before) })
		fx, rec := recordingFixture(t, "m-self")
		fx.mobile = true
		require.NoError(t, fx.Run(context.Background()))
		rec.await(t, "opened")
		fx.addLive(irohPeer("sibling"), false)
		rec.reset()
		want := []string{
			"active:false", "session-ended:background", "closed:1", "tickets-reset",
			"active:true", "session-started:1", "open-attempt", "opened",
		}

		// when
		fx.StateChange(int(domain.CompStateAppWentBackground))
		rec.await(t, "tickets-reset")
		fx.StateChange(int(domain.CompStateAppWentForeground))
		rec.await(t, "opened")

		// then: the start names the connections that went with the endpoint
		assert.Equal(t, want, sessionLines(rec))
	})
	t.Run("mobile: a suspension that the grace timer slept through still closes before the next session", func(t *testing.T) {
		// given: the grace timer never fires, as in a suspended process
		grace := backgroundGrace
		backgroundGrace = time.Hour
		t.Cleanup(func() { backgroundGrace = grace })
		before := appInBackground.Load()
		t.Cleanup(func() { appInBackground.Store(before) })
		fx, rec := recordingFixture(t, "m-self")
		fx.mobile = true
		require.NoError(t, fx.Run(context.Background()))
		rec.await(t, "opened")
		fx.addLive(irohPeer("sibling"), false)
		rec.reset()
		want := []string{
			"session-ended:background", "closed:1", "tickets-reset",
			"session-started:1", "open-attempt", "opened",
		}

		// when: the app was in the background for long, by the wall clock
		fx.StateChange(int(domain.CompStateAppWentBackground))
		fx.mu.Lock()
		fx.backgroundSince = time.Now().Add(-2 * time.Hour)
		fx.mu.Unlock()
		fx.StateChange(int(domain.CompStateAppWentForeground))
		rec.await(t, "opened")

		// then: the foreground report alone started nothing
		assert.Equal(t, want, sessionLines(rec))
	})
	t.Run("desktop: the flush after a sleep is reported as a session start", func(t *testing.T) {
		// given
		shortLifecycle(t)
		fx, rec := recordingFixture(t, "m-self")
		require.NoError(t, fx.Run(context.Background()))
		rec.await(t, "opened")
		fx.addLive(irohPeer("sibling"), false)
		rec.reset()
		want := []string{"session-started:1"}

		// when: the connectivity hook runs, which follows the pool's flush
		fx.connectivityChanged(false)

		// then
		assert.Equal(t, want, sessionLines(rec))
	})
	t.Run("a network without global P2P: only the clocks are told", func(t *testing.T) {
		// given
		before := appInBackground.Load()
		t.Cleanup(func() { appInBackground.Store(before) })
		fx, rec := recordingFixture(t, "m-self")
		fx.mobile = true
		fx.cfg.Enabled = false
		want := []string{"adoption:network_unavailable", "active:true", "active:false", "active:true"}

		// when
		require.NoError(t, fx.Run(context.Background()))
		fx.StateChange(int(domain.CompStateAppWentBackground))
		fx.StateChange(int(domain.CompStateAppWentForeground))

		// then
		assert.Equal(t, want, only(rec.got(), "active", "session", "open", "adoption"))
	})
}

func TestHomeRelaySamplesAreReported(t *testing.T) {
	// given
	fx := newFixture(t, "a-self")
	rec := &sampledRelay{}
	fx.rec = rec
	fx.markOpen()
	want := []bool{true, false, false}

	// when: the poll, the poll again, and the planner
	fx.sampleRelay(time.Now())
	fx.endpoints.relayUp.Store(false)
	fx.sampleRelay(time.Now())
	fx.nextDial(time.Now())

	// then
	assert.Equal(t, want, rec.got())
}

type sampledRelay struct {
	p2pobs.Nop
	mu      sync.Mutex
	samples []bool
}

func (s *sampledRelay) HomeRelay(up bool) {
	s.mu.Lock()
	s.samples = append(s.samples, up)
	s.mu.Unlock()
}

func (s *sampledRelay) got() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.samples...)
}

func TestEndpointOpenFailureNamesItsStage(t *testing.T) {
	t.Run("before the bind", func(t *testing.T) {
		// given: a transport the peer service never gave an accepter
		tr := newTransport()

		// when
		err := tr.open(context.Background())

		// then
		var failed *openError
		require.ErrorAs(t, err, &failed)
		assert.Equal(t, p2pobs.EndpointSetup, failed.stage)
	})
	t.Run("in the bind", func(t *testing.T) {
		// given
		fx := newFixture(t, "a-self")
		fx.endpoints.failBinds.Store(1)

		// when
		err := fx.transport.open(context.Background())

		// then
		var failed *openError
		require.ErrorAs(t, err, &failed)
		assert.Equal(t, p2pobs.EndpointBind, failed.stage)
	})
}

// lookupDevice is a device's account layer that reports to a recorder.
func lookupDevice(t *testing.T, identity crypto.PrivKey, packaged bool, urls ...string) (*testDevice, *recorded) {
	t.Helper()
	d := testLayer(t, identity, t.TempDir(), urls...)
	rec := newRecorded()
	d.observe(rec, packaged)
	return d, rec
}

func TestLookupsAreCounted(t *testing.T) {
	ctx := context.Background()
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)

	t.Run("no relay holds a record", func(t *testing.T) {
		// given
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		d, rec := lookupDevice(t, identity, true, relay.URL)
		want := []string{"get:0:not_found", "lookup:fresh_empty:cache=none:answered=false"}

		// when
		require.NoError(t, d.cycle(ctx))

		// then: a 404 is an answer
		assert.Equal(t, want, only(rec.got(), "get", "lookup"))
	})
	t.Run("a sibling is found, and the next lookup has it in the cache", func(t *testing.T) {
		// given: a sibling published itself
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		sibling, _ := lookupDevice(t, identity, true, relay.URL)
		sibling.online(t)
		require.NoError(t, sibling.cycle(ctx))
		d, rec := lookupDevice(t, identity, true, relay.URL)
		want := []string{
			"lookup:fresh_found:cache=none:answered=true",
			"lookup:fresh_found:cache=usable:answered=true",
		}

		// when
		require.NoError(t, d.cycle(ctx))
		require.NoError(t, d.cycle(ctx))

		// then
		assert.Equal(t, want, only(rec.got(), "lookup"))
	})
	t.Run("the only record names this device alone: nobody to connect to", func(t *testing.T) {
		// given
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		d, rec := lookupDevice(t, identity, true, relay.URL)
		d.online(t)
		require.NoError(t, d.cycle(ctx))
		rec.reset()
		want := []string{"lookup:fresh_empty:cache=empty:answered=false"}

		// when
		require.NoError(t, d.cycle(ctx))

		// then
		assert.Equal(t, want, only(rec.got(), "lookup"))
	})
	t.Run("no relay answers", func(t *testing.T) {
		// given
		down := httptest.NewServer(http.NotFoundHandler())
		down.Close()
		d, rec := lookupDevice(t, identity, true, down.URL)
		want := []string{"get:0:error", "lookup:failed:cache=none:answered=false"}

		// when
		require.Error(t, d.cycle(ctx))

		// then
		assert.Equal(t, want, only(rec.got(), "get", "lookup"))
	})
	t.Run("a lookup that its caller ended", func(t *testing.T) {
		// given
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		d, rec := lookupDevice(t, identity, true, relay.URL)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		want := []string{"lookup:canceled:cache=none:answered=false"}

		// when
		require.Error(t, d.cycle(canceled))

		// then: and nothing is held against the relay
		assert.Equal(t, want, only(rec.got(), "get", "lookup"))
	})
	t.Run("a withdrawal is no lookup for siblings", func(t *testing.T) {
		// given: a device that published itself
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		d, rec := lookupDevice(t, identity, true, relay.URL)
		d.online(t)
		require.NoError(t, d.cycle(ctx))
		rec.reset()
		want := []string{"withdrawal-lookup"}

		// when
		require.NoError(t, d.withdrawOnce(ctx))

		// then
		assert.Equal(t, want, only(rec.got(), "lookup", "withdrawal"))
	})
}

func TestRelaysAreCountedByTheirPlaceInThePackagedList(t *testing.T) {
	ctx := context.Background()
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	first := httptest.NewServer(dnsserver.New())
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom at https://relay.example/secret", http.StatusInternalServerError)
	}))
	defer second.Close()

	t.Run("the packaged network: by index, and only the relay that was written is counted as written", func(t *testing.T) {
		// given
		d, rec := lookupDevice(t, identity, true, first.URL, second.URL)
		d.online(t)
		want := []string{"get:0:not_found", "get:1:error", "put:0:ok"}

		// when
		require.Error(t, d.cycle(ctx))

		// then
		assert.ElementsMatch(t, want, only(rec.got(), "get", "put"))
	})
	t.Run("any other network: one index for all, whatever the relays are", func(t *testing.T) {
		// given
		d, rec := lookupDevice(t, identity, false, first.URL, second.URL)
		want := []string{"get:-1:ok", "get:-1:error"}

		// when
		require.Error(t, d.cycle(ctx))

		// then
		assert.ElementsMatch(t, want, only(rec.got(), "get", "put"))
	})
	t.Run("a relay that holds a newer packet", func(t *testing.T) {
		// given
		stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer stale.Close()
		d, rec := lookupDevice(t, identity, true, stale.URL)
		d.online(t)

		// when
		require.ErrorIs(t, d.cycle(ctx), account.ErrStale)

		// then: one cycle asks twice after a stale write
		assert.Equal(t, []string{"put:0:stale", "put:0:stale"}, only(rec.got(), "put"))
	})
}

// debtConf is a configuration that knows since when a withdrawal is owed.
type debtConf struct {
	*fakeConf
	since time.Time
}

func (c *debtConf) GlobalP2PWithdrawalPendingSince() (time.Time, bool) {
	return c.since, !c.since.IsZero()
}

func TestFailedWithdrawalReportsTheDebt(t *testing.T) {
	// given: an opted-out device that owes a withdrawal, and relays that are down
	fx, rec := recordingFixture(t, "a-self")
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	client, err := account.NewClient([]string{down.URL})
	require.NoError(t, err)
	fx.layer.client = client
	require.NoError(t, fx.conf.SetGlobalP2POptOut(true))
	require.NoError(t, fx.conf.SetGlobalP2PPublishedOn(fx.layer.scope, true))
	fx.Service.conf = &debtConf{fakeConf: fx.conf, since: time.Unix(1_800_000_000, 0)}
	want := []string{"withdrawal:1800000000"}

	// when
	settled := fx.withdrawIfOwed()

	// then: the debt that stays is reported
	assert.False(t, settled)
	assert.Equal(t, want, only(rec.got(), "withdrawal:"))
}

func TestDialOutcomePrecedenceOnEveryPath(t *testing.T) {
	const id = "z-device"
	for _, tc := range []struct {
		name string
		dial func(fx *fixture, cancel context.CancelFunc) (peer.Peer, error)
		want string
	}{
		{
			name: "connected, and the record moved the device to another ticket in the refusal window",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.beforePoolAdd = func(peer.Peer) { fx.book.setTickets([]deviceTicket{{peerId: id, ticket: "another"}}) }
				return irohPeer(id), nil
			},
			want: "dial:superseded:timed=false",
		},
		{
			name: "connected, and the network changed in the refusal window",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.beforePoolAdd = func(peer.Peer) { fx.connectivityChanged(true) }
				return irohPeer(id), nil
			},
			want: "dial:superseded:timed=false",
		},
		{
			name: "the caller ended a dial whose device is marked as on the LAN",
			dial: func(fx *fixture, cancel context.CancelFunc) (peer.Peer, error) {
				fx.book.SetLANActive(id, true)
				cancel()
				return nil, context.Canceled
			},
			want: "dial:canceled:timed=false",
		},
		{
			name: "gave way to a pooled LAN connection while the network changed",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.pool.put(lanPeer(id))
				fx.connectivityChanged(true)
				return irohPeer(id), nil
			},
			want: "dial:superseded:timed=false",
		},
		{
			name: "refused, the device is marked as on the LAN and its LAN connection is pooled: the LAN won",
			dial: func(fx *fixture, _ context.CancelFunc) (peer.Peer, error) {
				fx.book.SetLANActive(id, true)
				fx.pool.put(lanPeer(id))
				return nil, errors.New("refused")
			},
			want: "dial:lan_won:timed=false",
		},
		{
			name: "the remote device closed the connection to refuse it",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) {
				return nil, fmt.Errorf("iroh dial: %w", remoteClose{})
			},
			want: "dial:failed_refused:timed=false",
		},
		{
			name: "this device closed the connection itself",
			dial: func(*fixture, context.CancelFunc) (peer.Peer, error) {
				return nil, fmt.Errorf("iroh dial: Application error 0x1 (local): refused: %w", gonet.ErrClosed)
			},
			want: "dial:failed_other:timed=false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			shortRefusedWindow(t)
			fx, rec := recordingFixture(t, "a-self")
			fx.markOpen()
			fx.know(id)
			ctx, cancel := context.WithCancel(fx.ctx)
			defer cancel()
			fx.dialer.dial = func(context.Context, string) (peer.Peer, error) { return tc.dial(fx, cancel) }
			want := []string{"dial-started", tc.want}
			_, ticket, _ := fx.nextDial(time.Now())

			// when
			fx.dial(ctx, id, ticket)

			// then
			assert.Equal(t, want, only(rec.got(), "dial"))
		})
	}
}

// remoteClose reads and unwraps as go-iroh's error for a connection the
// remote side closed with any-sync's refusal.
type remoteClose struct{}

func (remoteClose) Error() string { return "Application error 0x1 (remote): refused" }
func (remoteClose) Unwrap() error { return gonet.ErrClosed }

func TestFilterCountersMatchWhatTheTransportReturns(t *testing.T) {
	// filters returns the filters the transport gave its endpoint, with an
	// account key the handshake filter takes as this account's.
	filters := func(t *testing.T, fx *fixture) (incoming func(string) bool, handshake func(string, crypto.PubKey) bool, account crypto.PubKey) {
		_, account, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		fx.transport.account = account
		fx.markOpen()
		fx.know("sibling")
		fx.endpoints.filterMu.Lock()
		defer fx.endpoints.filterMu.Unlock()
		return fx.endpoints.incoming, fx.endpoints.handshake, account
	}
	t.Run("an incoming connection on an endpoint that was retired", func(t *testing.T) {
		// given
		fx, rec := recordingFixture(t, "m-self")
		incoming, _, _ := filters(t, fx)
		fx.transport.close()
		want := []string{"incoming:closed"}

		// when
		allowed := incoming("sibling")

		// then: refused, and counted as that
		assert.False(t, allowed)
		assert.Equal(t, want, only(rec.got(), "incoming", "handshake"))
	})
	t.Run("a handshake that passed on an endpoint that closed meanwhile", func(t *testing.T) {
		// given
		fx, rec := recordingFixture(t, "m-self")
		_, handshake, account := filters(t, fx)
		fx.transport.close()
		want := []string{"handshake:other"}

		// when
		allowed := handshake("sibling", account)

		// then: what is counted is what the transport is told
		assert.False(t, allowed)
		assert.Equal(t, want, only(rec.got(), "incoming", "handshake"))
	})
	t.Run("a handshake on the open endpoint passes, counted once", func(t *testing.T) {
		// given
		fx, rec := recordingFixture(t, "m-self")
		incoming, handshake, account := filters(t, fx)
		want := []string{"incoming:pass", "handshake:pass"}

		// when
		allowed := incoming("sibling") && handshake("sibling", account)

		// then
		assert.True(t, allowed)
		assert.Equal(t, want, only(rec.got(), "incoming", "handshake"))
	})
}

// cancelAfterAnswers ends the lookup's context once every relay answered,
// as the app going to the background does while a slow relay is outstanding.
type cancelAfterAnswers struct {
	relayClient
	cancel context.CancelFunc
}

func (c *cancelAfterAnswers) ResolveAll(ctx context.Context, key account.PublicKey, early func(*account.SignedPacket)) []account.RelayResult {
	results := c.relayClient.ResolveAll(ctx, key, early)
	c.cancel()
	return results
}

func TestLookupAccuracy(t *testing.T) {
	ctx := context.Background()
	identity, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)

	t.Run("a canceled lookup keeps the first answer it got", func(t *testing.T) {
		// given: a sibling is published, and the lookup is cut after the answer
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		sibling, _ := lookupDevice(t, identity, true, relay.URL)
		sibling.online(t)
		require.NoError(t, sibling.cycle(ctx))
		d, rec := lookupDevice(t, identity, true, relay.URL)
		cut, cancel := context.WithCancel(ctx)
		d.client = &cancelAfterAnswers{relayClient: d.client, cancel: cancel}
		want := []string{"lookup:canceled:cache=none:answered=true"}

		// when
		require.Error(t, d.cycle(cut))

		// then
		assert.Equal(t, want, only(rec.got(), "lookup"))
	})
	t.Run("a record that names only a node has no sibling", func(t *testing.T) {
		// given
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		node, _ := lookupDevice(t, identity, true, relay.URL)
		node.online(t)
		require.NoError(t, node.cycle(ctx))
		d, rec := lookupDevice(t, identity, true, relay.URL)
		d.isNode = func(id string) bool { return id == node.id }
		want := []string{"lookup:fresh_empty:cache=none:answered=false"}

		// when
		require.NoError(t, d.cycle(ctx))

		// then
		assert.Equal(t, want, only(rec.got(), "lookup"))
	})
	t.Run("a lookup that reached no relay leaves the record unobserved", func(t *testing.T) {
		// given
		down := httptest.NewServer(http.NotFoundHandler())
		down.Close()
		d, _ := lookupDevice(t, identity, true, down.URL)

		// when
		require.Error(t, d.cycle(ctx))

		// then: the empty list it exposed is not a count of devices
		assert.Positive(t, d.exposed)
		assert.False(t, d.observed.Load())
	})
	t.Run("a relay that answered, also with nothing, makes it observed", func(t *testing.T) {
		// given
		relay := httptest.NewServer(dnsserver.New())
		defer relay.Close()
		d, _ := lookupDevice(t, identity, true, relay.URL)

		// when
		require.NoError(t, d.cycle(ctx))

		// then
		assert.True(t, d.observed.Load())
	})
}

func TestPlannerDoesNotCountANodeAsDialable(t *testing.T) {
	// given: the record names a sibling and a node
	fx, rec := recordingFixture(t, "a-self")
	fx.markOpen()
	fx.know("b", "node")
	fx.nodeIds = func(id string) bool { return id == "node" }
	fx.endpoints.relayUp.Store(false)
	want := p2pobs.Plan{NoHomeRelay: true, Dialable: 1}

	// when
	fx.nextDial(time.Now())

	// then
	assert.Equal(t, want, rec.lastPlan(t))
}
