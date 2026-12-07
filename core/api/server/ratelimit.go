package server

// ratelimit.go — the write rate limit: one token bucket per API key, drawn on
// by every write route of /v1 and /v2, and so by the MCP tools, whose writes
// are inner /v2 calls made with the caller's own key.
//
// The limit guards against accidental loops and broken client logic, not
// against a hostile client. So a write over the budget first waits a little
// for its slot, and only a write that would wait longer is refused: an agent
// reads a refusal as a failure and retries, which is the loop the limit is
// there to stop. The refusal says that nothing was applied and when the same
// request may be sent again.

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	"github.com/anyproto/anytype-heart/core/api/util"
)

// msgWriteWaitEnded answers a write whose request ended while it waited for
// its slot. Nobody is left to read it; it is written so the request ends
// the way every other refusal does.
const msgWriteWaitEnded = "the request ended while this write waited for its slot under the write rate limit: this write was not applied"

// writeLimiter holds the write budget of every API key.
//
// A budget nobody used for idle is forgotten. idle must be longer than a
// bucket takes to refill (burst / limit), or forgetting a bucket would hand
// its key a fresh burst early.
type writeLimiter struct {
	limit   rate.Limit
	burst   int
	maxWait time.Duration
	idle    time.Duration

	mu        sync.Mutex
	buckets   map[string]*writeBucket
	lastSweep time.Time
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

// reserve books key's next write slot at now, and returns the booking with
// the wait until the slot. A slot further away than maxWait is not kept: it
// is given back at once, and reserve returns no booking, only the wait the
// write would have had.
//
// Booking and giving back happen under one lock, so no other booking of the
// key comes in between and the whole slot goes back.
func (l *writeLimiter) reserve(key string, now time.Time) (*rate.Reservation, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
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
		return nil, rate.InfDuration
	}
	delay := reservation.DelayFrom(now)
	if delay > l.maxWait {
		reservation.CancelAt(now)
		return nil, delay
	}
	return reservation, delay
}

// cancel gives back the slot of a write that will not run, so the next
// write of the key does not wait behind it.
func (l *writeLimiter) cancel(reservation *rate.Reservation, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	reservation.CancelAt(now)
}

// sweepLocked forgets the buckets nobody drew on for l.idle. It walks the
// map at most once per l.idle, so a bucket lives at most twice that long
// after its last use.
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

// refusal is the message of a write refused for its key's budget. It says
// the write was not applied, so a client that reports writes whose reply was
// lost as unconfirmed cannot read it as one of those.
func (l *writeLimiter) refusal(retryAfter int) string {
	return fmt.Sprintf("write rate limit exceeded for this API key (%g writes per second, bursts of up to %d): this write was not applied; it is safe to retry it after %d s",
		float64(l.limit), l.burst, retryAfter)
}

// retryAfterSeconds is a wait in whole seconds, rounded up: retrying after
// it, the write's slot has come.
func retryAfterSeconds(d time.Duration) int {
	return int((d + time.Second - 1) / time.Second)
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
// limiter.maxWait away, and gives the slot back if its request ends first.
// A write whose slot is further away is refused with 429 and a Retry-After
// in whole seconds; the handler never runs.
//
// isRateLimitDisabled (ANYTYPE_API_DISABLE_RATE_LIMIT=1) lets every write
// through.
func ensureRateLimit(limiter *writeLimiter, isRateLimitDisabled bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if isRateLimitDisabled {
			c.Next()
			return
		}
		reservation, delay := limiter.reserve(writeRateKey(c), time.Now())
		if reservation == nil {
			retryAfter := retryAfterSeconds(delay)
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			c.AbortWithStatusJSON(http.StatusTooManyRequests,
				util.CodeToApiError(http.StatusTooManyRequests, limiter.refusal(retryAfter)))
			return
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-c.Request.Context().Done():
				timer.Stop()
				limiter.cancel(reservation, time.Now())
				c.AbortWithStatusJSON(http.StatusTooManyRequests,
					util.CodeToApiError(http.StatusTooManyRequests, msgWriteWaitEnded))
				return
			}
		}
		c.Next()
	}
}
