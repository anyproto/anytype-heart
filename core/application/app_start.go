package application

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/anyproto/any-sync/app"

	"github.com/anyproto/anytype-heart/core/anytype"
	"github.com/anyproto/anytype-heart/core/recovery"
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
// Select and create publish their cancellation before waiting for s.lock. Selects of
// the same account and canonical root can all attach if the account is
// already running. Until one holds s.lock and can check the app and lease,
// keep those selects pending independently. If it needs a cold start, only
// the newest select may boot. A different target or a create supersedes the
// whole set immediately. A network restart waits for s.lock before publishing
// because it needs the currently running app.
//
// What is not covered. any-sync's Init loop takes no context, so a cancel
// fired during it is first seen by the Run loop; and a component that ignores
// its context keeps the start, and s.lock, for as long as it blocks — the
// stop still returns, the select does not. The deprecated legacy-export path
// (RecoverFromLegacy) boots its app without publishing itself and cannot be
// cancelled.

type startRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	// Nonempty only for a select that may attach to this running account.
	target string
}

func (s *Service) beginStart(ctx context.Context, target string) *startRun {
	ctx, cancel := context.WithCancel(ctx)
	s.startMu.Lock()
	defer s.startMu.Unlock()
	return s.publishStartLocked(ctx, cancel, target)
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
	defer s.startMu.Unlock()
	return s.publishStartLocked(ctx, cancel, "")
}

func (s *Service) publishStartLocked(ctx context.Context, cancel context.CancelFunc, target string) *startRun {
	if n := len(s.starting); n > 0 && (target == "" || s.starting[n-1].target != target) {
		log.Info("canceling account start: superseded by a newer start")
		s.cancelStartsLocked()
	}
	run := &startRun{ctx: ctx, cancel: cancel, target: target}
	s.starting = append(s.starting, run)
	return run
}

// Called under s.lock once a select has ruled out attaching. Any subsequent
// select must be able to supersede the boot, even for this same target.
func (s *Service) claimColdStart(run *startRun) bool {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	n := len(s.starting)
	if n == 0 || s.starting[n-1] != run {
		return false
	}
	for _, prev := range s.starting[:n-1] {
		prev.cancel()
	}
	s.starting = []*startRun{run}
	run.target = ""
	return true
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
func (s *Service) cancelStart() bool {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if len(s.starting) == 0 {
		return false
	}
	log.Info("canceling account start: stop requested")
	s.stopPending = true
	s.cancelStartsLocked()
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
// cancelled — a stop that landed during the lock wait, the previous app's
// close or the repo bootstrap boots nothing and opens no run — and brackets
// anytype.StartNewApp with the recovery tracker's run lifecycle: Begin before
// the start, so the tracker is registered ahead of every bootstrap component
// and its Init runs before any dial or space load; Fail on error, so the
// status stream ends with an account-level verdict. The tracker lives for the
// process and is reused across starts — each Begin opens a new run — which is
// what lets AccountRecoveryState serve it without touching s.lock.
func (s *Service) startNewApp(ctx context.Context, mode pb.EventAccountRecoveryMode, comps ...app.Component) (*app.App, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("account start cancelled before app start: %w", err)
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
	return a, nil
}

// startFailure prepares a start error for the tracker's classification. A
// start that returns after its context was cancelled was stopped, whatever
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
