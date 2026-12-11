package application

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/anyproto/any-sync/app"

	"github.com/anyproto/anytype-heart/core/anytype"
	"github.com/anyproto/anytype-heart/core/recovery"
	walletComp "github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/space"
)

// Start/stop protocol.
//
// Why not the lock. s.lock serialises every lifecycle call, and a start holds
// it for its whole duration: minutes on a cold sync, and in local-only mode
// for as long as it takes the account to appear on the LAN, which is by
// design unbounded. AccountStop therefore never uses s.lock to reach a start:
// a stop queued on it as a writer would block for that long and, s.lock being
// an RWMutex, would hold every reader — GetApp, so every RPC and every new
// event session — behind it. What a stop can do without the lock is cancel
// the start's context, which is safe because the context is the one thing a
// start shares by design: any-sync hands it to every component's Run, and the
// space service's tech-space load, the wait that blocks in local-only mode,
// runs under it.
//
// Select and create publish their cancellation before waiting for s.lock.
// Selects of the same account and canonical root never cancel each other:
// they stay pending independently, and whichever takes s.lock first either
// attaches to the running account or boots it. The others wait for s.lock
// and attach to what it booted. If the boot fails, the selects that waited
// for it return its error instead of booting again one by one; a boot that
// ended because its own caller went away is not an answer for anybody else,
// so the next select in line boots. A different target or a create
// supersedes the whole set immediately, and so does an explicit stop. A
// network restart waits for s.lock before publishing because it needs the
// currently running app.
//
// What is not covered. any-sync's Init loop takes no context, so a cancel
// fired during it is first seen by the Run loop; and a component that ignores
// its context keeps the start, and s.lock, for as long as it blocks — the
// stop still returns, the select does not. The deprecated legacy-export path
// (RecoverFromLegacy) boots its app without publishing itself and cannot be
// canceled.

type startRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	// Nonempty only for a select: the account and canonical root it wants.
	target string
	// Set under startMu on a select that waited for a boot of its target
	// which failed: the error it returns instead of booting again.
	bootErr error
}

func (s *Service) beginStart(ctx context.Context, target string) *startRun {
	ctx, cancel := context.WithCancel(ctx)
	s.startMu.Lock()
	run, superseded := s.publishStartLocked(ctx, cancel, target)
	s.startMu.Unlock()
	// logged after the unlock: a stalled log sink must not hold up the
	// starts and stops that wait for startMu
	if superseded {
		log.Info("canceled the account start in flight: superseded by a newer start")
	}
	return run
}

// A restart needs the currently running app. Check for an outstanding stop
// in the same critical section that would supersede any queued selects:
// a select published after the stop must survive the rejected restart.
func (s *Service) beginRestart(ctx context.Context) *startRun {
	ctx, cancel := context.WithCancel(ctx)
	s.startMu.Lock()
	if s.stopPending {
		s.startMu.Unlock()
		cancel()
		return nil
	}
	run, superseded := s.publishStartLocked(ctx, cancel, "")
	s.startMu.Unlock()
	if superseded {
		log.Info("canceled the account start in flight: superseded by a newer start")
	}
	return run
}

// publishStartLocked runs under startMu. The starts it supersedes are
// canceled under startMu, together with losing their place: a stop that then
// cancels the new start finds them canceled already, so none of them can
// publish its telemetry identity after the stop cleared it
// (publishMetricsIdentity checks under startMu). It reports whether it
// superseded anything, for the caller to log after the unlock.
func (s *Service) publishStartLocked(ctx context.Context, cancel context.CancelFunc, target string) (*startRun, bool) {
	superseded := false
	if n := len(s.starting); n > 0 && (target == "" || s.starting[n-1].target != target) {
		s.cancelStartsLocked()
		superseded = true
	}
	run := &startRun{ctx: ctx, cancel: cancel, target: target}
	s.starting = append(s.starting, run)
	return run, superseded
}

// shareBootFailure hands the error of a failed boot to the selects of the
// same target that are waiting for s.lock behind it. Called under s.lock by
// the select that booted.
func (s *Service) shareBootFailure(run *startRun, err error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	for _, waiting := range s.starting {
		if waiting != run && waiting.target == run.target {
			waiting.bootErr = err
		}
	}
}

// sharedBootFailure is the error of the boot this select waited for, nil if
// it has to boot itself.
func (s *Service) sharedBootFailure(run *startRun) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	return run.bootErr
}

// endStart runs under s.lock. Only a start that supplies the running app
// keeps its context: any-sync handed it to every component's Run. Canceling
// an ordinary attach ends just that request.
func (s *Service) endStart(run *startRun, original *app.App) {
	s.startMu.Lock()
	s.starting = slices.DeleteFunc(s.starting, func(r *startRun) bool { return r == run })
	s.startMu.Unlock()
	s.finishPendingStop()
	ownsApp := s.app != nil && s.app != original
	if ownsApp && run.ctx.Err() != nil {
		log.Info("closing the app of a canceled account start")
		if err := s.stop(); err != nil {
			log.Errorf("failed to stop the app after start cancellation: %v", err)
		}
	}
	if !ownsApp || s.app == nil {
		run.cancel()
	}
}

func (s *Service) cancelStartsLocked() {
	for _, run := range s.starting {
		run.cancel()
	}
	s.starting = nil
}

// An explicit stop must close the running app even when all it interrupted
// were attaches. The current lock holder fulfills it on exit, or a newer
// start that wins the lock first fulfills it before using the app.
//
// It also clears the telemetry identity a start may have published: the stop
// can return before that start unwinds to closeApp. The cancel and the clear
// happen under startMu, where a start publishes its identity only while its
// context is alive (publishMetricsIdentity), so a start either published
// before the clear or sees the cancel and publishes nothing.
func (s *Service) cancelStart() bool {
	s.startMu.Lock()
	if len(s.starting) == 0 {
		s.startMu.Unlock()
		return false
	}
	s.stopPending = true
	s.cancelStartsLocked()
	clearMetricsIdentity()
	s.startMu.Unlock()
	// logged after the unlock, like a superseded start in beginStart
	log.Info("canceled the account start in flight: stop requested")
	return true
}

func (s *Service) finishPendingStop() {
	s.startMu.Lock()
	stop := s.stopPending
	s.stopPending = false
	s.startMu.Unlock()
	if stop && s.app != nil {
		if err := s.stop(); err != nil {
			log.Errorf("failed to finish pending account stop: %v", err)
		}
	}
}

// startNewApp is where every start boots its app, the cancellable ones and
// the legacy-export path alike. It refuses a start whose context is already
// canceled — a stop that landed during the lock wait, the previous app's
// close or the repo bootstrap boots nothing and opens no run — and brackets
// anytype.StartNewApp with the recovery tracker's run lifecycle: Begin before
// the start, so the tracker is registered ahead of every bootstrap component
// and its Init runs before any dial or space load; Fail on error, so the
// status stream ends with an account-level verdict. The tracker lives for the
// process and is reused across starts — each Begin opens a new run — which is
// what lets AccountRecoveryState serve it without touching s.lock.
func (s *Service) startNewApp(ctx context.Context, mode pb.EventAccountRecoveryMode, comps ...app.Component) (*app.App, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("account start canceled before app start: %w", err)
	}
	if s.recovery != nil {
		s.recovery.Begin(recovery.Run{Mode: mode, Sender: s.eventSender})
		comps = append(comps, s.recovery)
	}
	a, err := anytype.StartNewApp(ctx, s.clientWithVersion, comps...)
	if err != nil {
		if s.recovery != nil {
			s.recovery.Fail(startFailure(ctx, err))
		}
		return nil, err
	}
	s.publishMetricsIdentity(ctx, a)
	return a, nil
}

// publishMetricsIdentity makes the started account the process telemetry
// identity, unless its start was canceled meanwhile. The check and the set
// share startMu with cancelStart, which cancels and clears under it.
func (s *Service) publishMetricsIdentity(ctx context.Context, a *app.App) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	setMetricsIdentity(a)
}

// setMetricsIdentity makes the account of the started app a the process
// telemetry identity. Only an account start does this: a migration app runs
// its own wallet next to a running account and must not take it over.
func setMetricsIdentity(a *app.App) {
	w := app.MustComponent[walletComp.Wallet](a)
	metrics.Service.SetIdentity(w.GetAccountPrivkey().GetPublic().Account(), w.GetDevicePrivkey().GetPublic().PeerId())
}

// clearMetricsIdentity drops the process telemetry identity when the account
// app closes, so nothing sent afterwards is attributed to that account. It
// only resets two fields under the metrics lock: it never blocks on I/O, and
// running it in place keeps it ordered before the next account's start.
func clearMetricsIdentity() {
	metrics.Service.ClearIdentity()
}

// startFailure prepares a start error for the tracker's classification. A
// start that returns after its context was canceled was stopped, whatever
// the failing component reported, so the context's error is joined in and the
// tracker sees the cancel. Otherwise sentinels defined above core/recovery
// that replace the any-sync error chain are joined with the tracker's own, so
// it can name the failure without importing the space tree:
// space.ErrSpaceNotExists is what createAccount reports when the network has
// no space for this account — the wrong-mnemonic / wrong-network case, which
// must not read as Unexpected.
func startFailure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(err, ctxErr)
	}
	if errors.Is(err, space.ErrSpaceNotExists) {
		return errors.Join(recovery.ErrAccountNotFound, err)
	}
	return err
}
