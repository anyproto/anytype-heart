package server

// ratelimit.go — the write rate limit: one token bucket per API key, drawn on
// by every write route of /v1 and /v2, and so by the MCP tools, whose writes
// are inner /v2 calls made with the caller's own key.
//
// The limit guards against accidental loops and broken client logic, not
// against a hostile client. So a write over the budget first waits a little
// for its slot, and only a write that would wait longer is refused: an agent
// reads a refusal as a failure and retries, which is the loop the limit is
// there to stop. Every refusal says that this write was not applied and when
// to send it again.

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	"github.com/anyproto/anytype-heart/core/api/util"
)

// The reasons a write is refused, each followed by the limit and the advice
// (writeLimiter.refuse).
const (
	reasonWriteRateExceeded = "write rate limit exceeded for this API key"
	reasonEndedBeforeSlot   = "the request ended before this write was given a slot under the write rate limit"
	reasonEndedWhileWaiting = "the request ended while this write waited for its slot under the write rate limit"
)

// writeLimiter holds the write budget of every API key.
//
// A budget nobody used for idle is forgotten. idle must be longer than a
// bucket takes to refill (burst / limit), or forgetting a bucket would hand
// its key a fresh burst early.
//
// Every time the limiter books or gives back a slot is read under mu, so the
// buckets see their times in order: x/time/rate counts the refill from the
// last time it was given, and a time older than that would count a stretch
// twice.
type writeLimiter struct {
	limit   rate.Limit
	burst   int
	maxWait time.Duration
	idle    time.Duration

	mu        sync.Mutex
	buckets   map[string]*writeBucket
	lastSweep time.Time

	// afterWait, when set, runs when a write's wait for its slot ends,
	// before the write is let through: a test seam, nil in production
	afterWait func()
}

// writeBucket is one key's budget and when the key last drew on it.
type writeBucket struct {
	limiter  *rate.Limiter
	lastUsed time.Time
}

func newWriteLimiter(limit rate.Limit, burst int, maxWait, idle time.Duration) *writeLimiter {
	if burst < 1 {
		burst = 1
	}
	return &writeLimiter{limit: limit, burst: burst, maxWait: maxWait, idle: idle, buckets: map[string]*writeBucket{}}
}

// booking is what reserve decided for one write.
type booking struct {
	// reservation is the write's slot; nil when the write is refused and
	// nothing stays booked
	reservation *rate.Reservation
	// wait is how long the write had to wait for its slot when it was booked
	wait time.Duration
	// remaining is the whole writes left in the key's budget after this one,
	// never below zero; zero for a refused write
	remaining int
}

// reserve books key's next write slot. A slot further away than maxWait, or
// not before deadline (zero for none), is not kept: it is given back at
// once, and the booking carries no reservation, only the wait the write
// would have had.
//
// Booking and giving back happen under one lock, so no other booking of the
// key comes in between and the whole slot goes back.
//
// The wait is measured from when the lock is taken. Time spent waiting for
// the lock, held only for map and bucket arithmetic, is not counted against
// maxWait.
func (l *writeLimiter) reserve(key string, deadline time.Time) booking {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.sweepLocked(now)
	bucket, ok := l.buckets[key]
	if !ok {
		bucket = &writeBucket{limiter: rate.NewLimiter(l.limit, l.burst)}
		l.buckets[key] = bucket
	}
	bucket.lastUsed = now
	reservation := bucket.limiter.ReserveN(now, 1)
	if !reservation.OK() {
		// unreachable: a burst of at least one always books one slot
		return booking{wait: rate.InfDuration}
	}
	wait := reservation.DelayFrom(now)
	if wait > l.maxWait || (!deadline.IsZero() && !deadline.After(now.Add(wait))) {
		// a write that cannot wait for its slot, or whose request ends
		// first, is refused now, while its caller can still read why
		reservation.CancelAt(now)
		return booking{wait: wait}
	}
	remaining := int(bucket.limiter.TokensAt(now))
	return booking{reservation: reservation, wait: wait, remaining: max(remaining, 0)}
}

// cancel gives back the slot of a write that will not run, so the next
// write of the key does not wait behind it.
//
// x/time/rate gives back only what no later booking already counted on: a
// slot whose time has come is spent, and an earlier waiter's slot stays
// spent while later writes of the key are booked behind it, so a newcomer
// does not inherit it. That errs toward refusing a write, never toward
// letting one more through.
func (l *writeLimiter) cancel(reservation *rate.Reservation) {
	l.mu.Lock()
	defer l.mu.Unlock()
	reservation.CancelAt(time.Now())
}

// sweepLocked forgets the buckets nobody drew on for l.idle. It walks the
// map at most once per l.idle and only when a write comes, so a bucket
// lives up to twice that long after its last use, or until the next write.
// A bucket idle that long is full again, so only its memory is at stake.
func (l *writeLimiter) sweepLocked(now time.Time) {
	if now.Sub(l.lastSweep) < l.idle {
		return
	}
	l.lastSweep = now
	for key, bucket := range l.buckets {
		if now.Sub(bucket.lastUsed) >= l.idle {
			delete(l.buckets, key)
		}
	}
}

// refuse answers a write that was not run, whatever the reason: 429, the
// pacing headers with none remaining, Retry-After in whole seconds, and the
// shared error envelope. The advice is about this write alone: it was not
// applied, which says nothing of an earlier send of the same request whose
// reply was lost.
func (l *writeLimiter) refuse(c *gin.Context, reason string, wait time.Duration) {
	l.setPacingHeaders(c, 0)
	retryAfter := retryAfterSeconds(wait)
	c.Header("Retry-After", strconv.Itoa(retryAfter))
	message := fmt.Sprintf("%s (%g writes per second, bursts of up to %d): this write was not applied; retry it after %d s",
		reason, float64(l.limit), l.burst, retryAfter)
	c.AbortWithStatusJSON(http.StatusTooManyRequests, util.CodeToApiError(http.StatusTooManyRequests, message))
}

// setPacingHeaders sends the budget headers the limiter has always sent
// (it used to be tollbooth's), under the same names and with the same
// meanings, for the key's budget: the sustained rate per second, a one
// second window, and the whole writes left, zero on a refusal. The
// X-Rate-Limit-Request-* pair echoes the request's own addresses.
func (l *writeLimiter) setPacingHeaders(c *gin.Context, remaining int) {
	header := c.Writer.Header()
	header.Set("X-Rate-Limit-Limit", fmt.Sprintf("%.2f", float64(l.limit)))
	header.Set("X-Rate-Limit-Duration", "1")
	if forwardedFor := c.GetHeader("X-Forwarded-For"); strings.TrimSpace(forwardedFor) != "" {
		header.Set("X-Rate-Limit-Request-Forwarded-For", forwardedFor)
	}
	header.Set("X-Rate-Limit-Request-Remote-Addr", c.Request.RemoteAddr)
	header.Set("RateLimit-Limit", strconv.Itoa(int(math.Round(float64(l.limit)))))
	header.Set("RateLimit-Reset", "1")
	header.Set("RateLimit-Remaining", strconv.Itoa(remaining))
}

// retryAfterSeconds is a wait in whole seconds, rounded up and at least
// one: retrying after it, the write's slot has come.
func retryAfterSeconds(d time.Duration) int {
	return max(int((d+time.Second-1)/time.Second), 1)
}

// writeRateKey names the budget a write draws on: its API key's. On every
// route the limiter guards it runs after ensureAuthenticated, which stores
// the session. The key's id is stable for the key's life; the session token
// stands in for it on a session that carries none. The remote address is the
// fallback for a request with no session, and on loopback it is one budget
// for every local client.
func writeRateKey(c *gin.Context) string {
	if value, ok := c.Get(apiSessionContextKey); ok {
		if session, ok := value.(ApiSessionEntry); ok {
			switch {
			case session.KeyId != "":
				return "key:" + session.KeyId
			case session.Token != "":
				return "session:" + session.Token
			}
		}
	}
	host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil {
		host = c.Request.RemoteAddr
	}
	return "addr:" + host
}

// ensureRateLimit holds every write to its key's budget. A write within the
// budget runs at once; one over it waits for its slot if the slot is at most
// limiter.maxWait away and before the request's deadline. Any other write
// is refused with 429 and Retry-After, and the handler never runs: one whose
// slot is too far or past its deadline, one whose request had already
// ended, and one whose request ends while it waits, which gives its slot
// back.
//
// isRateLimitDisabled (ANYTYPE_API_DISABLE_RATE_LIMIT=1) lets every write
// through.
func ensureRateLimit(limiter *writeLimiter, isRateLimitDisabled bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if isRateLimitDisabled {
			c.Next()
			return
		}
		ctx := c.Request.Context()
		if ctx.Err() != nil {
			limiter.refuse(c, reasonEndedBeforeSlot, 0)
			return
		}
		// Accepted: a request canceled between the check above and the
		// booking below may spend a slot that cannot be given back.
		deadline, _ := ctx.Deadline()
		booked := limiter.reserve(writeRateKey(c), deadline)
		if booked.reservation == nil {
			limiter.refuse(c, reasonWriteRateExceeded, booked.wait)
			return
		}
		limiter.setPacingHeaders(c, booked.remaining)
		// The wait left now, not when the slot was booked: the time since
		// counts against it.
		//
		// Go's HTTP/1 server notices a client that hangs up only once the
		// request body has been read to its end, which the handler does
		// after this wait. So a write sent whole whose client leaves during
		// the wait still runs, as it would without the limiter.
		if wait := booked.reservation.Delay(); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
			}
			timer.Stop()
			if limiter.afterWait != nil {
				limiter.afterWait()
			}
		}
		// Checked whichever way the wait ended: when the slot and the end of
		// the request arrive together, select may pick the slot. Accepted: a
		// late wakeup past the deadline, before the context reports it, runs.
		//
		// Over the in-process transport, a caller that canceled may get
		// its own context's error before this refusal, and the MCP client
		// then reports the write as unconfirmed. Only a caller that
		// canceled can see that.
		if ctx.Err() != nil {
			limiter.cancel(booked.reservation)
			limiter.refuse(c, reasonEndedWhileWaiting, booked.reservation.Delay())
			return
		}
		c.Next()
	}
}
