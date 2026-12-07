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
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// The write rate limit tests run in synctest bubbles: the waits are real
// timers on a fake clock, so a test asserts the exact wait a write had
// without sleeping for it.

// limitedWrite is one write's outcome as the caller sees it.
type limitedWrite struct {
	status int
	header http.Header
	body   string
	waited time.Duration
}

// limitedEngine serves POST /write behind the write limiter, after a
// stand-in for ensureAuthenticated that stores the session of the key the
// request names (X-Test-Key; none stores no session). ran counts the writes
// that reached the handler.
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

func (e *limitedEngine) send(req *http.Request) limitedWrite {
	w := httptest.NewRecorder()
	start := time.Now()
	e.engine.ServeHTTP(w, req)
	return limitedWrite{status: w.Code, header: w.Header(), body: w.Body.String(), waited: time.Since(start)}
}

func (e *limitedEngine) write(ctx context.Context, key, remoteAddr string) limitedWrite {
	req := httptest.NewRequest(http.MethodPost, "/write", nil).WithContext(ctx)
	if key != "" {
		req.Header.Set("X-Test-Key", key)
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	return e.send(req)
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

// refusalText is a refusal's message for the production numbers.
func refusalText(reason string, retryAfter int) string {
	return fmt.Sprintf("%s (5 writes per second, bursts of up to 60): this write was not applied; retry it after %d s", reason, retryAfter)
}

// assertPacingHeaders checks the pacing headers for the production numbers.
func assertPacingHeaders(t *testing.T, got limitedWrite, remaining string) {
	t.Helper()
	assert.Equal(t, "5", got.header.Get("RateLimit-Limit"))
	assert.Equal(t, "1", got.header.Get("RateLimit-Reset"))
	assert.Equal(t, remaining, got.header.Get("RateLimit-Remaining"))
	assert.Equal(t, "5.00", got.header.Get("X-Rate-Limit-Limit"))
	assert.Equal(t, "1", got.header.Get("X-Rate-Limit-Duration"))
	assert.NotEmpty(t, got.header.Get("X-Rate-Limit-Request-Remote-Addr"))
}

// assertWriteRefusal checks a refusal: 429 in the shared error shape, with
// Retry-After and the pacing headers with none remaining, saying this write
// was not applied and when to send it again.
func assertWriteRefusal(t *testing.T, got limitedWrite, reason string, retryAfter int) {
	t.Helper()
	assert.Equal(t, http.StatusTooManyRequests, got.status)
	assert.Equal(t, fmt.Sprint(retryAfter), got.header.Get("Retry-After"))
	assertPacingHeaders(t, got, "0")
	var body util.RateLimitError
	require.NoError(t, json.Unmarshal([]byte(got.body), &body), got.body)
	assert.Equal(t, "error", body.Object)
	assert.Equal(t, http.StatusTooManyRequests, body.Status)
	assert.Equal(t, "rate_limit_exceeded", body.Code)
	assert.Equal(t, refusalText(reason, retryAfter), body.Message)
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
						assert.Empty(t, got.header.Get("Retry-After"))
					case http.StatusTooManyRequests:
						refused++
						assert.Zero(t, got.waited, "a refusal answers at once")
						// a 1.2 s wait rounds up to 2 s
						assertWriteRefusal(t, got, reasonWriteRateExceeded, 2)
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

	// The cutoff is exact: five writes book every slot up to 1 s away, and a
	// write that comes d later finds its slot 1.2 s - d away.
	for _, tc := range []struct {
		name       string
		later      time.Duration
		wantStatus int
		wantWaited time.Duration
	}{
		{name: "a slot 1.001 s away is refused", later: 199 * time.Millisecond, wantStatus: http.StatusTooManyRequests},
		{name: "a slot exactly 1 s away is waited for", later: 200 * time.Millisecond, wantStatus: http.StatusNoContent, wantWaited: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newLimitedEngine(newProductionLimiter(), false)
				e.spendBurst(t, "keyA")
				var wg sync.WaitGroup
				for range maxWriteRequestsPerSecond {
					wg.Add(1)
					go func() {
						defer wg.Done()
						e.write(context.Background(), "keyA", "")
					}()
				}
				synctest.Wait()
				time.Sleep(tc.later)

				got := e.write(context.Background(), "keyA", "")

				assert.Equal(t, tc.wantStatus, got.status, got.body)
				assert.Equal(t, tc.wantWaited, got.waited)
				if tc.wantStatus == http.StatusTooManyRequests {
					assertWriteRefusal(t, got, reasonWriteRateExceeded, 2)
				}
				wg.Wait()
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
					assertWriteRefusal(t, got, reasonWriteRateExceeded, 2)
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
			assertWriteRefusal(t, got, reasonEndedWhileWaiting, 1)
			assert.Equal(t, int32(maxBurstRequests), e.ran.Load(), "the cancelled write never reached the handler")

			// and: its slot went back, so the next write waits for that slot,
			// not for the one after it
			next := e.write(context.Background(), "keyA", "")
			assert.Equal(t, http.StatusNoContent, next.status)
			assert.Equal(t, 200*time.Millisecond, next.waited)
		})
	})

	t.Run("a write whose request ends as its slot comes never runs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: a key past its burst, and a write whose request ends
			// after its wait is over and before it is let through
			limiter := newProductionLimiter()
			e := newLimitedEngine(limiter, false)
			e.spendBurst(t, "keyA")
			ctx, cancel := context.WithCancel(context.Background())
			limiter.afterWait = cancel

			// when
			got := e.write(ctx, "keyA", "")

			// then
			assert.Equal(t, 200*time.Millisecond, got.waited, "the slot came")
			assertWriteRefusal(t, got, reasonEndedWhileWaiting, 1)
			assert.Equal(t, int32(maxBurstRequests), e.ran.Load(), "the write never reached the handler")
		})
	})

	t.Run("a request that has already ended books nothing and never runs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: a key with its whole burst free
			e := newLimitedEngine(newProductionLimiter(), false)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			// when
			got := e.write(ctx, "keyA", "")

			// then
			assertWriteRefusal(t, got, reasonEndedBeforeSlot, 1)
			assert.Zero(t, e.ran.Load(), "the write never reached the handler")
			// and the burst is whole
			e.spendBurst(t, "keyA")
		})
	})

	t.Run("a write whose slot comes after its request's deadline is refused at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: a key past its burst, so the next slot is 200 ms away
			e := newLimitedEngine(newProductionLimiter(), false)
			e.spendBurst(t, "keyA")

			// when: a write whose request has 100 ms left
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			got := e.write(ctx, "keyA", "")
			cancel()

			// then: refused while its caller can still read why
			assert.Zero(t, got.waited)
			assertWriteRefusal(t, got, reasonWriteRateExceeded, 1)
			assert.Equal(t, int32(maxBurstRequests), e.ran.Load())

			// and its slot went back: a write with time to wait gets it
			ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
			next := e.write(ctx, "keyA", "")
			cancel()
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

// The pacing headers tollbooth sent, kept with its names and meanings: the
// sustained rate, a one second window and the key's whole writes left
// (zero on a refusal), on every write the limiter decides, let through or
// refused.
func TestWriteRateLimitPacingHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newLimitedEngine(newProductionLimiter(), false)
		send := func(key, forwardedFor string) limitedWrite {
			req := httptest.NewRequest(http.MethodPost, "/write", nil)
			req.Header.Set("X-Test-Key", key)
			req.RemoteAddr = "127.0.0.1:50000"
			if forwardedFor != "" {
				req.Header.Set("X-Forwarded-For", forwardedFor)
			}
			return e.send(req)
		}
		assertPacing := func(t *testing.T, got limitedWrite, remaining string) {
			t.Helper()
			assertPacingHeaders(t, got, remaining)
			assert.Equal(t, "127.0.0.1:50000", got.header.Get("X-Rate-Limit-Request-Remote-Addr"))
		}

		// a write let through at once: the writes left after it
		first := send("keyA", "")
		require.Equal(t, http.StatusNoContent, first.status)
		assertPacing(t, first, "59")
		assert.Empty(t, first.header.Values("X-Rate-Limit-Request-Forwarded-For"))
		forwarded := send("keyA", "203.0.113.7")
		assertPacing(t, forwarded, "58")
		assert.Equal(t, "203.0.113.7", forwarded.header.Get("X-Rate-Limit-Request-Forwarded-For"))
		// another key's budget is its own
		assertPacing(t, send("keyB", ""), "59")

		// a write that waits for its slot, past the burst: none left
		for range maxBurstRequests - 2 {
			send("keyA", "")
		}
		waited := send("keyA", "")
		require.Equal(t, http.StatusNoContent, waited.status)
		require.Equal(t, 200*time.Millisecond, waited.waited)
		assertPacing(t, waited, "0")

		// a refused write: none left. Six at once: five fill the next
		// second's slots, the sixth is refused
		results := make([]limitedWrite, 6)
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = send("keyA", "")
			}()
		}
		wg.Wait()
		refusals := 0
		for _, got := range results {
			if got.status == http.StatusTooManyRequests {
				refusals++
				assertPacing(t, got, "0")
			}
		}
		assert.Equal(t, 1, refusals)
	})
}

// One engine and one limiter serve /v1, /v2 and the MCP tools, and the
// budget is the key's on all three: key A spends its burst on /v1 and then
// waits on /v2 and through MCP, while key B never waits. A's session is
// minted again midway with a new token, which must not hand it a fresh
// budget: the budget is the key's, not the session's.
func TestWriteRateLimitIsOneBudgetPerKeyAcrossV1V2AndMCP(t *testing.T) {
	t.Setenv("ANYTYPE_API_DISABLE_RATE_LIMIT", "0")
	fx := newV2ServerFixture(t)
	fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()
	fx.KeyToToken = map[string]ApiSessionEntry{
		"keyA": {Token: "tokA", KeyId: "idA", AppName: "host A", Scope: model.AccountAuth_JsonAPI},
		"keyB": {Token: "tokB", KeyId: "idB", AppName: "host B", Scope: model.AccountAuth_JsonAPI},
	}
	fx.mwMock.On("WalletCreateSession", mock.Anything, &pb.RpcWalletCreateSessionRequest{
		Auth: &pb.RpcWalletCreateSessionRequestAuthOfAppKey{AppKey: "keyA"},
	}).Return(&pb.RpcWalletCreateSessionResponse{
		Token: "tokA-reminted", AppName: "host A", AppHash: "idA", AccountScope: model.AccountAuth_JsonAPI,
		Error: &pb.RpcWalletCreateSessionResponseError{Code: pb.RpcWalletCreateSessionResponseError_NULL},
	}).Once()
	// the caches are not under test, and the closing signal belongs outside
	// the bubble
	fx.initOnce.Do(func() {})
	fx.mcpClosing()

	synctest.Test(t, func(t *testing.T) {
		engine := fx.NewRouter(fx.mwMock, fx.eventMock, nil, nil)
		// the MCP tools' inner calls reach this same engine
		fx.engine = engine

		post := func(path, key, body string) (*httptest.ResponseRecorder, time.Duration) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Host = localApiHost
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			start := time.Now()
			engine.ServeHTTP(w, req)
			return w, time.Since(start)
		}
		// a body no handler accepts: the handler refuses each write after
		// the limiter has counted it
		restWrite := func(path, key string) time.Duration {
			w, waited := post(path, key, "{")
			require.NotEqual(t, http.StatusTooManyRequests, w.Code, w.Body.String())
			return waited
		}
		// create_space with a blank name, which the service refuses
		mcpWrite := func(key string) (string, time.Duration) {
			w, waited := post("/mcp/full", key, toolCall(t, 1, "create_space", map[string]any{"name": "   "}))
			result := rpcResult(t, w)
			return result["content"].([]any)[0].(map[string]any)["text"].(string), waited
		}

		for i := range maxBurstRequests {
			require.Zero(t, restWrite("/v1/spaces", "keyA"), "v1 burst write %d", i+1)
		}

		// A's session is minted again, with a new token for the same key
		fx.mu.Lock()
		delete(fx.KeyToToken, "keyA")
		fx.mu.Unlock()

		assert.Equal(t, 200*time.Millisecond, restWrite("/v2/spaces", "keyA"), "A is past its burst on v2")
		assert.Zero(t, restWrite("/v2/spaces", "keyB"), "B draws on its own budget on v2")

		text, waited := mcpWrite("keyA")
		assert.Equal(t, 200*time.Millisecond, waited, "A is past its burst through MCP")
		assert.Contains(t, text, "space name is required", "the write reached the handler after its wait")
		text, waited = mcpWrite("keyB")
		assert.Zero(t, waited, "B draws on its own budget through MCP")
		assert.Contains(t, text, "space name is required")
	})
}

// mcpToolText runs one full-tier tool call over the in-process client, the
// way an /mcp session's tools reach the engine, and returns the text the
// model reads.
func mcpToolText(t *testing.T, ctx context.Context, engine http.Handler, tool string, args map[string]any) string {
	t.Helper()
	table, err := testFullTable(t)()
	require.NoError(t, err)
	client := wrapper.NewClient(InProcessBaseURL, "keyA")
	client.HTTP = &http.Client{Transport: NewInProcessTransport(func() (http.Handler, error) { return engine, nil }), Timeout: mcpCallTimeout}
	server := wrapper.NewMCPServerOver(full.NewExecutor(client, table), wrapper.TierFull, InProcessBaseURL)
	params, err := json.Marshal(map[string]any{"name": tool, "arguments": args})
	require.NoError(t, err)
	handled := server.HandleMessage(ctx, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":%s}`, params)))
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
	return resp.Result.Content[0].Text
}

// createSpaceEngine serves POST /v2/spaces behind limiter for key idA.
func createSpaceEngine(limiter *writeLimiter, ran *atomic.Int32) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(apiSessionContextKey, ApiSessionEntry{Token: "tok", KeyId: "idA"})
		c.Next()
	})
	engine.POST("/v2/spaces", ensureRateLimit(limiter, false), func(c *gin.Context) {
		ran.Add(1)
		c.JSON(http.StatusCreated, gin.H{"id": "fc0001", "name": "Film Club"})
	})
	return engine
}

// What an MCP caller reads when the limiter refuses a tool's write: the
// refusal, saying the write was not applied, never that it is unconfirmed.
func TestWriteRateLimitRefusalAsAnMCPToolResult(t *testing.T) {
	t.Run("every attempt refused: the client's three tries, then the last refusal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: one write per 10 s, spent at the start by another
			// writer of the key, which also takes each next slot half a
			// second before the client's retry would get it
			limiter := newWriteLimiter(rate.Every(10*time.Second), 1, maxWriteRateLimitWait, writeRateLimitIdle)
			var ran atomic.Int32
			var refusedAttempts atomic.Int32
			gin.SetMode(gin.TestMode)
			engine := gin.New()
			engine.Use(func(c *gin.Context) {
				c.Set(apiSessionContextKey, ApiSessionEntry{Token: "tok", KeyId: "idA"})
				c.Next()
				// the client's attempts carry its idempotency key; the other
				// writer's do not
				if c.GetHeader("Idempotency-Key") != "" && c.Writer.Status() == http.StatusTooManyRequests {
					refusedAttempts.Add(1)
				}
			})
			engine.POST("/v2/spaces", ensureRateLimit(limiter, false), func(c *gin.Context) {
				ran.Add(1)
				c.JSON(http.StatusCreated, gin.H{"id": "fc0001", "name": "Film Club"})
			})
			other := func() {
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/spaces", strings.NewReader(`{"name":"other"}`)))
				require.Equal(t, http.StatusCreated, w.Code)
			}
			other()
			start := time.Now()
			done := make(chan struct{})
			go func() {
				defer close(done)
				for _, at := range []time.Duration{9500 * time.Millisecond, 19500 * time.Millisecond} {
					time.Sleep(time.Until(start.Add(at)))
					other()
				}
			}()

			// when
			text := mcpToolText(t, context.Background(), engine, "create_space", map[string]any{"name": "Film Club"})
			<-done

			// then: three attempts, each refused, 10 s apart as Retry-After
			// asked, and the last refusal is what the model reads
			assert.Equal(t, int32(3), refusedAttempts.Load())
			assert.Equal(t, 20*time.Second, time.Since(start))
			assert.Regexp(t, regexp.MustCompile(`^write rate limit exceeded for this API key \(0\.1 writes per second, bursts of up to 1\): `+
				`this write was not applied; retry it after \d+ s$`), text)
			assert.NotContains(t, text, "did not confirm")
			assert.NotContains(t, text, "may have been applied")
			assert.Equal(t, int32(3), ran.Load(), "only the other writer's writes reached the handler")
		})
	})

	t.Run("a slot that comes after the call's deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: a key past its burst, so its next slot is 200 ms away,
			// and a call with 100 ms left
			var ran atomic.Int32
			engine := createSpaceEngine(newProductionLimiter(), &ran)
			for range maxBurstRequests {
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/spaces", strings.NewReader(`{"name":"x"}`)))
				require.Equal(t, http.StatusCreated, w.Code)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()

			// when
			text := mcpToolText(t, ctx, engine, "create_space", map[string]any{"name": "Film Club"})

			// then: refused while the caller could still read it, not left
			// to lose the race to the deadline
			assert.Zero(t, time.Since(start), "answered at once")
			assert.Equal(t, refusalText(reasonWriteRateExceeded, 1), text)
			assert.NotContains(t, text, "did not confirm")
			assert.Equal(t, int32(maxBurstRequests), ran.Load(), "the refused write never reached the handler")
		})
	})
}
