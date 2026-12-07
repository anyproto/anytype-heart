package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/anyproto/anytype-heart/core/api/util"
	"github.com/anyproto/anytype-heart/core/api/wrapper"
	"github.com/anyproto/anytype-heart/core/api/wrapper/full"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// The write rate limit tests run in synctest bubbles: the waits are real
// timers on a fake clock, so a test asserts the exact wait a write had
// without sleeping for it.

// limitedWrite is one write's outcome as the caller sees it.
type limitedWrite struct {
	status     int
	retryAfter string
	body       string
	waited     time.Duration
}

// limitedEngine serves POST /write behind the write limiter with the
// production numbers, after a stand-in for ensureAuthenticated that stores
// the session of the key the request names (X-Test-Key; none stores no
// session). ran counts the writes that reached the handler.
type limitedEngine struct {
	engine  *gin.Engine
	limiter *writeLimiter
	ran     atomic.Int32
}

func newLimitedEngine(limiter *writeLimiter, disabled bool) *limitedEngine {
	gin.SetMode(gin.TestMode)
	e := &limitedEngine{engine: gin.New(), limiter: limiter}
	e.engine.Use(func(c *gin.Context) {
		if key := c.GetHeader("X-Test-Key"); key != "" {
			c.Set(apiSessionContextKey, ApiSessionEntry{Token: "tok-" + key, KeyId: key})
		}
		c.Next()
	})
	e.engine.POST("/write", ensureRateLimit(limiter, disabled), func(c *gin.Context) {
		e.ran.Add(1)
		c.Status(http.StatusNoContent)
	})
	return e
}

func newProductionLimiter() *writeLimiter {
	return newWriteLimiter(maxWriteRequestsPerSecond, maxBurstRequests, maxWriteRateLimitWait, writeRateLimitIdle)
}

func (e *limitedEngine) write(ctx context.Context, key, remoteAddr string) limitedWrite {
	req := httptest.NewRequest(http.MethodPost, "/write", nil).WithContext(ctx)
	if key != "" {
		req.Header.Set("X-Test-Key", key)
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	start := time.Now()
	e.engine.ServeHTTP(w, req)
	return limitedWrite{status: w.Code, retryAfter: w.Header().Get("Retry-After"), body: w.Body.String(), waited: time.Since(start)}
}

// together sends n writes of key at the same instant and returns them once
// every one has finished.
func (e *limitedEngine) together(key string, n int) []limitedWrite {
	results := make([]limitedWrite, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = e.write(context.Background(), key, "")
		}()
	}
	wg.Wait()
	return results
}

// spendBurst sends key's whole burst, one write after another, and checks
// that none of it waited.
func (e *limitedEngine) spendBurst(t *testing.T, key string) {
	t.Helper()
	for i := range maxBurstRequests {
		got := e.write(context.Background(), key, "")
		require.Equal(t, http.StatusNoContent, got.status, "burst write %d", i+1)
		require.Zero(t, got.waited, "burst write %d waited", i+1)
	}
}

func TestWriteRateLimit(t *testing.T) {
	t.Run("the burst of 60 passes at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newLimitedEngine(newProductionLimiter(), false)

			e.spendBurst(t, "keyA")

			assert.Equal(t, int32(maxBurstRequests), e.ran.Load())
		})
	})

	// Past the burst, writes that arrive together book the next slots, one
	// every 200 ms at 5 per second. A slot up to 1 s away is waited for; the
	// next one, 1.2 s away, is refused.
	for _, tc := range []struct {
		name            string
		together        int
		wantPassed      int
		wantRefused     int
		wantLongestWait time.Duration
	}{
		{name: "the write just past the burst waits for its slot, then runs",
			together: 1, wantPassed: 1, wantLongestWait: 200 * time.Millisecond},
		{name: "writes past the burst wait up to 1 s, then run",
			together: 5, wantPassed: 5, wantLongestWait: time.Second},
		{name: "a write whose slot is over 1 s away is refused with Retry-After",
			together: 6, wantPassed: 5, wantRefused: 1, wantLongestWait: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newLimitedEngine(newProductionLimiter(), false)
				e.spendBurst(t, "keyA")

				results := e.together("keyA", tc.together)

				var passed, refused int
				var longest time.Duration
				for _, got := range results {
					switch got.status {
					case http.StatusNoContent:
						passed++
						longest = max(longest, got.waited)
						assert.Empty(t, got.retryAfter)
					case http.StatusTooManyRequests:
						refused++
						assert.Zero(t, got.waited, "a refusal answers at once")
						assert.Equal(t, "2", got.retryAfter, "a 1.2 s wait rounds up to 2 s")
						assertWriteRefusal(t, got.body, 2)
					default:
						t.Fatalf("unexpected status %d: %s", got.status, got.body)
					}
				}
				assert.Equal(t, tc.wantPassed, passed)
				assert.Equal(t, tc.wantRefused, refused)
				assert.Equal(t, tc.wantLongestWait, longest)
				assert.Equal(t, int32(maxBurstRequests+tc.wantPassed), e.ran.Load(), "a refused write never reaches the handler")
			})
		})
	}

	t.Run("a sustained overload is refused with Retry-After and never runs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: a key past its burst, sending 10 writes a second, twice
			// its sustained rate
			e := newLimitedEngine(newProductionLimiter(), false)
			e.spendBurst(t, "keyA")

			for round := range 5 {
				// when
				results := e.together("keyA", 10)

				// then: each second, the five writes the rate allows wait
				// for their slots and run; the other five are refused
				var passed int32
				for _, got := range results {
					if got.status == http.StatusNoContent {
						passed++
						continue
					}
					require.Equal(t, http.StatusTooManyRequests, got.status, "round %d", round)
					assert.Equal(t, "2", got.retryAfter, "round %d", round)
					assertWriteRefusal(t, got.body, 2)
				}
				assert.Equal(t, int32(maxWriteRequestsPerSecond), passed, "round %d", round)
			}
			assert.Equal(t, int32(maxBurstRequests+5*maxWriteRequestsPerSecond), e.ran.Load(),
				"only the writes that were let through reached the handler")
		})
	})

	t.Run("a write whose request ends while it waits returns at once and gives its slot back", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: a key past its burst, and a write waiting 200 ms for
			// the next slot
			e := newLimitedEngine(newProductionLimiter(), false)
			e.spendBurst(t, "keyA")
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan limitedWrite, 1)
			go func() { done <- e.write(ctx, "keyA", "") }()
			synctest.Wait()

			// when
			cancel()
			got := <-done

			// then: it ended without waiting further, and nothing ran
			assert.Zero(t, got.waited, "the cancelled write returned at once")
			assert.Equal(t, http.StatusTooManyRequests, got.status)
			assert.Contains(t, got.body, "this write was not applied")
			assert.Equal(t, int32(maxBurstRequests), e.ran.Load(), "the cancelled write never reached the handler")

			// and: its slot went back, so the next write waits for that slot,
			// not for the one after it
			next := e.write(context.Background(), "keyA", "")
			assert.Equal(t, http.StatusNoContent, next.status)
			assert.Equal(t, 200*time.Millisecond, next.waited)
		})
	})

	t.Run("two API keys do not share a budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: keyA has spent its burst
			e := newLimitedEngine(newProductionLimiter(), false)
			e.spendBurst(t, "keyA")

			// when / then: keyB still has its own, whole
			e.spendBurst(t, "keyB")
			// and keyA still waits for its next slot
			assert.Equal(t, 200*time.Millisecond, e.write(context.Background(), "keyA", "").waited)
		})
	})

	t.Run("a request with no session draws on its remote address's budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newLimitedEngine(newProductionLimiter(), false)
			for i := range maxBurstRequests {
				// one host, many ports: one budget
				got := e.write(context.Background(), "", fmt.Sprintf("10.0.0.1:%d", 40000+i))
				require.Equal(t, http.StatusNoContent, got.status)
				require.Zero(t, got.waited)
			}

			assert.Equal(t, 200*time.Millisecond, e.write(context.Background(), "", "10.0.0.1:1").waited)
			assert.Zero(t, e.write(context.Background(), "", "10.0.0.2:1").waited, "another host has its own budget")
			assert.Zero(t, e.write(context.Background(), "keyA", "10.0.0.1:1").waited, "a key's budget is not its address's")
		})
	})

	t.Run("the disabled switch lets every write through", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newLimitedEngine(newProductionLimiter(), true)

			results := e.together("keyA", 3*maxBurstRequests)

			for _, got := range results {
				assert.Equal(t, http.StatusNoContent, got.status)
				assert.Zero(t, got.waited)
			}
			assert.Equal(t, int32(3*maxBurstRequests), e.ran.Load())
		})
	})

	t.Run("an idle key's budget is forgotten", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given
			limiter := newProductionLimiter()
			e := newLimitedEngine(limiter, false)
			e.write(context.Background(), "keyA", "")
			e.write(context.Background(), "keyB", "")
			time.Sleep(writeRateLimitIdle / 2)
			e.write(context.Background(), "keyB", "")

			// when: keyA has been idle for longer than the idle bound
			time.Sleep(writeRateLimitIdle/2 + time.Second)
			e.write(context.Background(), "keyC", "")

			// then
			limiter.mu.Lock()
			defer limiter.mu.Unlock()
			assert.NotContains(t, limiter.buckets, "key:keyA")
			assert.Contains(t, limiter.buckets, "key:keyB", "keyB was used within the idle bound")
			assert.Contains(t, limiter.buckets, "key:keyC")
		})
	})
}

// assertWriteRefusal checks a refusal body: the shared error shape, saying
// the write was not applied and when to send it again.
func assertWriteRefusal(t *testing.T, body string, retryAfter int) {
	t.Helper()
	var got util.RateLimitError
	require.NoError(t, json.Unmarshal([]byte(body), &got), body)
	assert.Equal(t, "error", got.Object)
	assert.Equal(t, http.StatusTooManyRequests, got.Status)
	assert.Equal(t, "rate_limit_exceeded", got.Code)
	assert.Equal(t, fmt.Sprintf("write rate limit exceeded for this API key (5 writes per second, bursts of up to 60): "+
		"this write was not applied; it is safe to retry it after %d s", retryAfter), got.Message)
}

// The limiter keys on the session ensureAuthenticated stores, so on every
// route it guards it must run after authentication. This runs the real
// router: were the limiter before authentication on either version, both
// keys would draw on the loopback address's one budget.
func TestWriteRateLimitKeysOnTheAuthenticatedKey(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture func(t *testing.T) *fixture
		path    string
	}{
		{name: "v1", fixture: newFixture, path: "/v1/spaces"},
		{name: "v2", fixture: newV2ServerFixture, path: "/v2/spaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := tc.fixture(t)
			fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()
			fx.KeyToToken = map[string]ApiSessionEntry{
				"keyA": {Token: "tokA", KeyId: "idA", AppName: "host A", Scope: model.AccountAuth_JsonAPI},
				"keyB": {Token: "tokB", KeyId: "idB", AppName: "host B", Scope: model.AccountAuth_JsonAPI},
			}
			// the caches are not under test
			fx.initOnce.Do(func() {})

			synctest.Test(t, func(t *testing.T) {
				engine := fx.NewRouter(fx.mwMock, fx.eventMock, nil, nil)
				// a body no handler accepts: every write is refused by the
				// handler, after the limiter has counted it
				write := func(key string) (int, time.Duration) {
					req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("{"))
					req.Host = localApiHost
					req.RemoteAddr = "127.0.0.1:50000"
					req.Header.Set("Authorization", "Bearer "+key)
					req.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					start := time.Now()
					engine.ServeHTTP(w, req)
					return w.Code, time.Since(start)
				}

				for i := range maxBurstRequests {
					status, waited := write("keyA")
					require.NotEqual(t, http.StatusTooManyRequests, status, "burst write %d", i+1)
					require.Zero(t, waited, "burst write %d", i+1)
				}
				status, waited := write("keyA")
				assert.NotEqual(t, http.StatusTooManyRequests, status)
				assert.Equal(t, 200*time.Millisecond, waited, "keyA is past its burst")

				status, waited = write("keyB")
				assert.NotEqual(t, http.StatusTooManyRequests, status)
				assert.Zero(t, waited, "keyB draws on its own budget")
			})
		})
	}
}

// What an MCP caller reads when the limiter refuses a tool's write: the full
// tier's create_space over the in-process client, against a limiter whose
// budget stays spent across the client's retries. The refusal must say the
// write was not applied, never that it is unconfirmed.
func TestWriteRateLimitRefusalAsAnMCPToolResult(t *testing.T) {
	table, err := testFullTable(t)()
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		// given: one write per 100 s, already spent
		gin.SetMode(gin.TestMode)
		var ran atomic.Int32
		engine := gin.New()
		engine.Use(func(c *gin.Context) {
			c.Set(apiSessionContextKey, ApiSessionEntry{Token: "tok", KeyId: "idA"})
			c.Next()
		})
		engine.POST("/v2/spaces", ensureRateLimit(newWriteLimiter(rate.Every(100*time.Second), 1, maxWriteRateLimitWait, writeRateLimitIdle), false),
			func(c *gin.Context) {
				ran.Add(1)
				c.JSON(http.StatusCreated, gin.H{"id": "fc0001", "name": "Film Club"})
			})
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/spaces", strings.NewReader(`{"name":"first"}`)))
		require.Equal(t, http.StatusCreated, w.Code)

		client := wrapper.NewClient(InProcessBaseURL, "keyA")
		client.HTTP = &http.Client{Transport: NewInProcessTransport(func() (http.Handler, error) { return engine, nil }), Timeout: mcpCallTimeout}
		server := wrapper.NewMCPServerOver(full.NewExecutor(client, table), wrapper.TierFull, InProcessBaseURL)

		// when
		params, err := json.Marshal(map[string]any{"name": "create_space", "arguments": map[string]any{"name": "Film Club"}})
		require.NoError(t, err)
		handled := server.HandleMessage(context.Background(), []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":%s}`, params)))

		// then
		raw, err := json.Marshal(handled.Response)
		require.NoError(t, err)
		var resp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(raw, &resp), "%s", raw)
		require.True(t, resp.Result.IsError, "%s", raw)
		require.Len(t, resp.Result.Content, 1)
		text := resp.Result.Content[0].Text
		assert.Regexp(t, regexp.MustCompile(`^write rate limit exceeded for this API key \(0\.01 writes per second, bursts of up to 1\): `+
			`this write was not applied; it is safe to retry it after \d+ s$`), text)
		assert.NotContains(t, text, "did not confirm")
		assert.NotContains(t, text, "may have been applied")
		assert.Equal(t, int32(1), ran.Load(), "the refused write never reached the handler")
	})
}
