package payments

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/atomic"
)

var (
	// hintMaxAttempts bounds the fetches for one hint; forced polling goes on
	hintMaxAttempts = 4
	// hintFetchBudget bounds one hint fetch, the wait for the status limiter
	// included. It is well under getStatusV2Budget: the limiter is shared
	// with the forced polls.
	hintFetchBudget = 5 * time.Second
	// hintSettleWait bounds the wait, with the limiter held, for the commit
	// of the fetch that held it before
	hintSettleWait = 200 * time.Millisecond
	hintSettleStep = 2 * time.Millisecond
	// hintRetryBackoff: the waits between the attempts
	hintRetryBackoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
)

type hintStats struct {
	ok     atomic.Int64
	failed atomic.Int64
	// a hint that needed no fetch: one that started after it had succeeded
	satisfiedByOther atomic.Int64
}

// hintFetcher runs the status-only fetches the status stream asks for. A
// hint is satisfied by a successful status fetch that started after it and
// whose result is published: its own, a forced poll or a user call. The result goes through commitV2, like
// every other fetch; the forced-poll cadence is not touched.
type hintFetcher struct {
	s      *service
	ctx    context.Context
	cancel context.CancelFunc
	wakeCh chan struct{}
	done   chan struct{}

	mu sync.Mutex
	// target: the lowest status fetch order that satisfies the latest hint
	target uint64

	// owned by the loop: budgetTarget is the target the attempts count for
	budgetTarget uint64
	attempts     int

	stats hintStats
}

func newHintFetcher(parent context.Context, s *service) *hintFetcher {
	ctx, cancel := context.WithCancel(parent)
	return &hintFetcher{
		s:      s,
		ctx:    ctx,
		cancel: cancel,
		wakeCh: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
}

func (f *hintFetcher) Start() {
	go f.loop()
}

// Stop cancels a fetch in flight and waits for the loop
func (f *hintFetcher) Stop() {
	if f == nil {
		return
	}
	f.cancel()
	<-f.done
}

// request asks for a status fetch that starts after the call: a fetch in
// flight now doesn't count. It never blocks on the network.
func (f *hintFetcher) request() {
	target := f.s.hintTarget()
	f.mu.Lock()
	f.target = max(f.target, target)
	f.mu.Unlock()
	select {
	case f.wakeCh <- struct{}{}:
	default:
	}
}

func (f *hintFetcher) currentTarget() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.target
}

func (f *hintFetcher) loop() {
	defer close(f.done)
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.wakeCh:
			f.run()
		}
	}
}

// run fetches until the latest hint is satisfied. Each target gets
// hintMaxAttempts: a wake for a target whose attempts are spent starts
// nothing, a newer target starts over. An attempt that gave way to another
// fetch at the limiter is not one.
func (f *hintFetcher) run() {
	for f.ctx.Err() == nil {
		target := f.currentTarget()
		if target != f.budgetTarget {
			f.budgetTarget, f.attempts = target, 0
		}
		if f.s.hintSatisfied(target) {
			if f.attempts == 0 {
				f.stats.satisfiedByOther.Inc()
				log.Infow("membership watch: fetch not needed", "origin", originHint.String())
			}
			return
		}
		if f.attempts >= hintMaxAttempts {
			// given up: the ordinary refresh fetches for it, fresh cache or not
			f.s.v2OweHint(target)
			return
		}
		if !f.fetch(target) {
			// it queues behind the fetch it gave way to, and looks again
			continue
		}
		f.attempts++
		switch {
		case f.currentTarget() != target:
			// a newer hint: at once
		case f.attempts >= hintMaxAttempts || f.s.hintSatisfied(target):
			// the top of the loop ends the run
		case !f.backoff(target, hintRetryBackoff[min(f.attempts, len(hintRetryBackoff))-1]):
			return
		}
	}
}

// needed is nil while the hint still wants a fetch
func (f *hintFetcher) needed(target uint64) error {
	if f.s.hintSatisfied(target) {
		return errHintNotNeeded
	}
	return nil
}

// backoff waits for d, or less if a newer hint than target arrives; false
// when stopped. Wakes for the same target are consumed.
func (f *hintFetcher) backoff(target uint64, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return false
		case <-timer.C:
			return true
		case <-f.wakeCh:
			if f.currentTarget() != target {
				return true
			}
		}
	}
}

var (
	// errHintNotNeeded: a fetch that covers the hint succeeded while this one
	// waited for the limiter
	errHintNotNeeded = errors.New("hint fetch not needed")
	// errHintGaveWay: a fetch of another origin waits for the limiter
	errHintGaveWay = errors.New("hint fetch gave way")
	errHintBudget  = errors.New("hint fetch budget exceeded")
)

// fetch is one status-only attempt for target; false means it did not ask
// the node: it gave way to another fetch, or one that covers the hint has
// succeeded meanwhile
func (f *hintFetcher) fetch(target uint64) (attempted bool) {
	s := f.s
	start := time.Now()
	startSeq := s.refreshCtrlV2.AdmitSeq()
	// the attempt's own end is never the node's failure: its budget is short
	// so that it can't hold the limiter for long, and a fetch of another
	// origin that comes to wait cancels it
	fetchCtx, cancel := context.WithCancelCause(f.ctx)
	budget := time.AfterFunc(hintFetchBudget, func() { cancel(errHintBudget) })
	r := s.fetchV2StatusGated(fetchCtx, originHint, func() error {
		// from here on a fetch of another origin that comes to wait gets
		// the limiter at once
		if !s.hintGate.occupy(func() { cancel(errHintGaveWay) }) {
			return errHintGaveWay
		}
		// the fetch that just left the limiter may cover the hint: its
		// commit follows at once
		settled := time.NewTimer(hintSettleWait)
		defer settled.Stop()
		for s.hintPending(target) {
			select {
			case <-fetchCtx.Done():
				return errHintGaveWay
			case <-settled.C:
				return f.needed(target)
			case <-time.After(hintSettleStep):
			}
		}
		return f.needed(target)
	})
	s.hintGate.vacate()
	budget.Stop()
	cause := context.Cause(fetchCtx)
	cancel(nil)
	switch {
	case errors.Is(r.err, errHintNotNeeded):
		return false
	case r.err != nil && (errors.Is(r.err, errHintGaveWay) || errors.Is(cause, errHintGaveWay)):
		log.Infow("membership watch: fetch gave way", "origin", originHint.String())
		return false
	case r.err != nil && errors.Is(cause, errHintBudget):
		r.err = errHintBudget
	}
	// logged before the commit publishes: the event of this fetch follows
	// its line
	log.Infow("membership watch: fetch",
		"origin", originHint.String(),
		"seq", r.seq,
		"tookMs", time.Since(start).Milliseconds(),
		"error", r.err)
	if r.err != nil {
		f.stats.failed.Inc()
		if s.hintSatisfied(target) {
			// a fetch that covers the hint was committed meanwhile: this
			// failure says nothing about the status it brought
			s.v2DropSeq(v2Status, r.seq)
			return true
		}
	}
	// as the controller's own changed fetch would, a changed hint fetch ends
	// forced polling for the windows admitted before it began: in the commit
	// that publishes the change
	r.stopsForced, r.stopSeq = true, startSeq
	// not a paired refresh: the shared expiry is not renewed
	_, changed := s.commitV2(f.ctx, []v2Result{r}, false, false)
	if r.err != nil {
		return true
	}
	f.stats.ok.Inc()
	log.Infow("membership watch: fetch committed", "seq", r.seq, "changed", changed, "published", s.hintPublished(r.seq))
	return true
}

func (f *hintFetcher) stat() map[string]int64 {
	if f == nil {
		return nil
	}
	return map[string]int64{
		"ok":               f.stats.ok.Load(),
		"failed":           f.stats.failed.Load(),
		"satisfiedByOther": f.stats.satisfiedByOther.Load(),
	}
}
