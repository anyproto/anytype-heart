package payments

/*
AI generated

Name: Payments debug stats
Scope: part of the payments component

## Responsibility
- Retained counters for membership V2 fetch attempts, their outcomes
  (FRESH/STALE/NONE/error), ordering drops, recovery events and forced-poll
  admissions, and the status stream watch, exposed through debugstat (ProvideStat) so they survive renderer
  reloads. Counters carry denominators (attempts), so rates can be computed.
*/

import (
	stdatomic "sync/atomic"
	"time"
	"unicode/utf8"

	"go.uber.org/atomic"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// resourceStats counts one resource's network attempts and their outcomes.
// Every attempt ends as exactly one of: success, failure (accepted),
// superseded, queue exit or caller gone, so
// sum(attempts) = successes + failures + superseded + queueExits + callerGone.
// answered* count what user calls were told; cacheRead* count cache-only reads
// (no network attempt).
// The counters are sync/atomic types: those are 8-byte aligned on 32-bit
// targets, the 64-bit types of go.uber.org/atomic are not.
type resourceStats struct {
	attempts [originCount]stdatomic.Int64

	successes stdatomic.Int64
	// failures: accepted failed outcomes, including ones answered as STALE
	failures          stdatomic.Int64
	transientFailures stdatomic.Int64
	// network calls that hit the budget or a deadline
	timeouts stdatomic.Int64
	// outcomes dropped: an older success after a newer success, or a failure
	// older than the newest accepted outcome
	superseded stdatomic.Int64
	// attempts that left the limiter queue on the budget (or the caller's
	// own deadline) without reaching the network
	queueExits stdatomic.Int64
	// attempts ended by the caller's own cancellation
	callerGone stdatomic.Int64

	answeredFresh stdatomic.Int64
	answeredStale stdatomic.Int64
	answeredNone  stdatomic.Int64
	answeredError stdatomic.Int64

	cacheReadFresh stdatomic.Int64
	cacheReadStale stdatomic.Int64
	cacheReadNone  stdatomic.Int64

	eventsPublished stdatomic.Int64
	// events published for a success without a data difference, after an
	// error or a STALE answer
	recoveryEvents stdatomic.Int64

	inFlight    stdatomic.Int64
	lastQueueMs stdatomic.Int64
	lastTotalMs stdatomic.Int64
	maxTotalMs  stdatomic.Int64
	lastOutcome atomic.String
	lastError   atomic.String
}

func (r *resourceStats) observe(queued, total time.Duration) {
	r.lastQueueMs.Store(queued.Milliseconds())
	ms := total.Milliseconds()
	r.lastTotalMs.Store(ms)
	for {
		cur := r.maxTotalMs.Load()
		if ms <= cur || r.maxTotalMs.CompareAndSwap(cur, ms) {
			return
		}
	}
}

// failed records an accepted failed outcome
func (r *resourceStats) failed(err error) {
	r.failures.Add(1)
	if IsTransientError(err) {
		r.transientFailures.Add(1)
	}
	r.lastError.Store(truncateErr(err.Error()))
}

// maxLastErrorLen bounds the retained and reported error text
const maxLastErrorLen = 256

// truncateErr cuts msg to at most maxLastErrorLen bytes on a rune boundary
func truncateErr(msg string) string {
	if len(msg) <= maxLastErrorLen {
		return msg
	}
	cut := maxLastErrorLen
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut]
}

// answered records what a user call was told
func (r *resourceStats) answered(freshness model.MembershipV2Freshness, err error) {
	switch {
	case err != nil:
		r.answeredError.Add(1)
		r.lastOutcome.Store("error")
	case freshness == model.MembershipV2_FRESH:
		r.answeredFresh.Add(1)
		r.lastOutcome.Store("fresh")
	case freshness == model.MembershipV2_STALE:
		r.answeredStale.Add(1)
		r.lastOutcome.Store("stale")
	default:
		r.answeredNone.Add(1)
		r.lastOutcome.Store("none")
	}
}

func (r *resourceStats) cacheRead(freshness model.MembershipV2Freshness) {
	switch freshness {
	case model.MembershipV2_FRESH:
		r.cacheReadFresh.Add(1)
	case model.MembershipV2_STALE:
		r.cacheReadStale.Add(1)
	default:
		r.cacheReadNone.Add(1)
	}
}

type paymentsStats struct {
	resources           [v2ResourceCount]resourceStats
	persistFailures     stdatomic.Int64
	limitsNotifications stdatomic.Int64
	// forced refresh requests from MembershipV2GetStatus.forceRefreshSec
	manualRequests stdatomic.Int64
}

func (p *paymentsStats) resource(r v2Resource) *resourceStats {
	return &p.resources[r]
}

type resourceStat struct {
	Freshness         string           `json:"freshness"`
	Fetched           bool             `json:"fetched"`
	LastSuccessUnix   int64            `json:"lastSuccessUnix,omitempty"`
	LastErr           string           `json:"lastErr,omitempty"`
	Revision          uint64           `json:"revision"`
	RecoveryOwed      bool             `json:"recoveryOwed"`
	Attempts          map[string]int64 `json:"attempts"`
	Successes         int64            `json:"successes"`
	Failures          int64            `json:"failures"`
	TransientFailures int64            `json:"transientFailures"`
	Timeouts          int64            `json:"timeouts"`
	Superseded        int64            `json:"superseded"`
	QueueExits        int64            `json:"queueExits"`
	CallerGone        int64            `json:"callerGone"`
	AnsweredFresh     int64            `json:"answeredFresh"`
	AnsweredStale     int64            `json:"answeredStale"`
	AnsweredNone      int64            `json:"answeredNone"`
	AnsweredError     int64            `json:"answeredError"`
	CacheReadFresh    int64            `json:"cacheReadFresh"`
	CacheReadStale    int64            `json:"cacheReadStale"`
	CacheReadNone     int64            `json:"cacheReadNone"`
	EventsPublished   int64            `json:"eventsPublished"`
	RecoveryEvents    int64            `json:"recoveryEvents"`
	InFlight          int64            `json:"inFlight"`
	LastQueueMs       int64            `json:"lastQueueMs"`
	LastTotalMs       int64            `json:"lastTotalMs"`
	MaxTotalMs        int64            `json:"maxTotalMs"`
	LastOutcome       string           `json:"lastOutcome,omitempty"`
	LastError         string           `json:"lastError,omitempty"`
}

type forceStat struct {
	Admissions      map[string]int64 `json:"admissions"`
	Extended        map[string]int64 `json:"extended"`
	Expired         map[string]int64 `json:"expired"`
	ManualRejected  int64            `json:"manualRejected"`
	ForcedFetches   int64            `json:"forcedFetches"`
	StoppedOnChange int64            `json:"stoppedOnChange"`
	Active          map[string]bool  `json:"active"`
}

type paymentsStat struct {
	V2Enabled           bool          `json:"v2Enabled"`
	Epoch               uint64        `json:"epoch,omitempty"`
	Status              *resourceStat `json:"status,omitempty"`
	Products            *resourceStat `json:"products,omitempty"`
	PersistFailures     int64         `json:"persistFailures"`
	LimitsNotifications int64         `json:"limitsNotifications"`
	ManualRequests      int64         `json:"manualRequests"`
	Force               *forceStat    `json:"force,omitempty"`
	// Watch: the status stream (V2 mode)
	Watch *watchStat `json:"watch,omitempty"`
}

func (rc *refreshController) stat() *forceStat {
	if rc == nil {
		return nil
	}
	st := &forceStat{
		Admissions:      map[string]int64{},
		Extended:        map[string]int64{},
		Expired:         map[string]int64{},
		Active:          map[string]bool{},
		ManualRejected:  rc.stats.manualRejected.Load(),
		ForcedFetches:   rc.stats.forcedFetches.Load(),
		StoppedOnChange: rc.stats.stoppedOnChange.Load(),
	}
	rc.mu.Lock()
	for o := forceOrigin(0); o < forceOriginCount; o++ {
		st.Active[o.String()] = rc.intents[o].active
	}
	rc.mu.Unlock()
	for o := forceOrigin(0); o < forceOriginCount; o++ {
		st.Admissions[o.String()] = rc.stats.admissions[o].Load()
		st.Extended[o.String()] = rc.stats.extended[o].Load()
		st.Expired[o.String()] = rc.stats.expired[o].Load()
	}
	return st
}

func (s *service) ProvideStat() any {
	st := paymentsStat{
		V2Enabled:           s.cfg != nil && s.cfg.EnableMembershipV2,
		PersistFailures:     s.stats.persistFailures.Load(),
		LimitsNotifications: s.stats.limitsNotifications.Load(),
		ManualRequests:      s.stats.manualRequests.Load(),
	}
	s.v2.mu.Lock()
	st.Epoch = s.v2.epoch
	now := time.Now()
	var out [v2ResourceCount]*resourceStat
	for r := v2Resource(0); r < v2ResourceCount; r++ {
		rs := s.v2.res[r]
		c := s.stats.resource(r)
		rst := &resourceStat{
			Freshness:         s.v2FreshnessLocked(r, now).String(),
			Fetched:           rs.fetched,
			Revision:          rs.revision,
			RecoveryOwed:      rs.recoveryOwed,
			Attempts:          map[string]int64{},
			Successes:         c.successes.Load(),
			Failures:          c.failures.Load(),
			TransientFailures: c.transientFailures.Load(),
			Timeouts:          c.timeouts.Load(),
			Superseded:        c.superseded.Load(),
			QueueExits:        c.queueExits.Load(),
			CallerGone:        c.callerGone.Load(),
			AnsweredFresh:     c.answeredFresh.Load(),
			AnsweredStale:     c.answeredStale.Load(),
			AnsweredNone:      c.answeredNone.Load(),
			AnsweredError:     c.answeredError.Load(),
			CacheReadFresh:    c.cacheReadFresh.Load(),
			CacheReadStale:    c.cacheReadStale.Load(),
			CacheReadNone:     c.cacheReadNone.Load(),
			EventsPublished:   c.eventsPublished.Load(),
			RecoveryEvents:    c.recoveryEvents.Load(),
			InFlight:          c.inFlight.Load(),
			LastQueueMs:       c.lastQueueMs.Load(),
			LastTotalMs:       c.lastTotalMs.Load(),
			MaxTotalMs:        c.maxTotalMs.Load(),
			LastOutcome:       c.lastOutcome.Load(),
			LastError:         c.lastError.Load(),
		}
		if !rs.lastSuccessAt.IsZero() {
			rst.LastSuccessUnix = rs.lastSuccessAt.Unix()
		}
		if rs.lastErr != nil {
			rst.LastErr = truncateErr(rs.lastErr.Error())
		}
		for o := fetchOrigin(0); o < originCount; o++ {
			rst.Attempts[o.String()] = c.attempts[o].Load()
		}
		out[r] = rst
	}
	s.v2.mu.Unlock()
	st.Status, st.Products = out[v2Status], out[v2Products]
	if s.refreshCtrlV2 != nil {
		st.Force = s.refreshCtrlV2.stat()
	} else if s.refreshCtrl != nil {
		st.Force = s.refreshCtrl.stat()
	}
	if st.Watch = s.watch.Load().stat(); st.Watch != nil {
		st.Watch.HintFetches = s.hints.stat()
	}
	return st
}

func (s *service) StatId() string { return CName }

func (s *service) StatType() string { return CName }
