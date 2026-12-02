package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/util/pbtypes"
	"github.com/gogo/protobuf/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/api/wrapper/full"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

var (
	testTableOnce sync.Once
	testTable     *full.Table
	testTableErr  error
)

// testFullTable derives the full table from the document on disk, the way
// the composition root does from the embedded bytes.
func testFullTable(t *testing.T) func() (*full.Table, error) {
	t.Helper()
	return func() (*full.Table, error) {
		testTableOnce.Do(func() {
			doc, err := os.ReadFile(filepath.Join("..", "docs", "v2", "openapi.json"))
			if err != nil {
				testTableErr = err
				return
			}
			testTable, testTableErr = full.Derive(full.Inputs{OpenAPI: doc})
		})
		return testTable, testTableErr
	}
}

// mcpFixture is a server with two full-scope keys.
func mcpFixture(t *testing.T) *fixture {
	t.Helper()
	fx := newV2ServerFixture(t)
	fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()
	fx.KeyToToken = map[string]ApiSessionEntry{
		"keyA":       {Token: "tokA", AppName: "host A", Scope: model.AccountAuth_Full},
		"keyB":       {Token: "tokB", AppName: "host B", Scope: model.AccountAuth_JsonAPI},
		"limitedKey": {Token: "tokL", AppName: "clipper", Scope: model.AccountAuth_Limited},
	}
	return fx
}

type mcpCall struct {
	method  string
	tier    string
	key     string
	session string
	headers map[string]string
	body    string
}

func (fx *fixture) mcpDo(t *testing.T, call mcpCall) *httptest.ResponseRecorder {
	t.Helper()
	if call.method == "" {
		call.method = http.MethodPost
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(call.method, "/mcp/"+call.tier, strings.NewReader(call.body))
	req.Host = localApiHost
	req.Header.Set("Content-Type", "application/json")
	if call.key != "" {
		req.Header.Set("Authorization", "Bearer "+call.key)
	}
	if call.session != "" {
		req.Header.Set(mcpSessionHeader, call.session)
	}
	for k, v := range call.headers {
		req.Header.Set(k, v)
	}
	fx.Engine().ServeHTTP(w, req)
	return w
}

func rpcLine(t *testing.T, id any, method string, params any) string {
	t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != nil {
		msg["id"] = id
	}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	return string(raw)
}

func toolCall(t *testing.T, id int, name string, args map[string]any) string {
	return rpcLine(t, id, "tools/call", map[string]any{"name": name, "arguments": args})
}

func rpcResult(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Nil(t, resp["error"], "JSON-RPC error: %v", resp["error"])
	result, ok := resp["result"].(map[string]any)
	require.True(t, ok, w.Body.String())
	return result
}

func TestMCPRouteGates(t *testing.T) {
	fx := mcpFixture(t)
	init := rpcLine(t, 1, "initialize", map[string]any{"protocolVersion": "2025-06-18"})

	t.Run("no key is 401 at the HTTP layer, never in-band", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", body: init})
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.NotContains(t, w.Body.String(), "jsonrpc")
	})
	t.Run("a Limited key is refused by the scope gate", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "limitedKey", body: init})
		assert.Equal(t, http.StatusForbidden, w.Code)
	})
	t.Run("unknown tier", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "huge", key: "keyA", body: init})
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "small, large, full")
	})
	t.Run("GET is 405 with Allow", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{method: http.MethodGet, tier: "full", key: "keyA"})
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
		assert.Equal(t, "POST, DELETE", w.Header().Get("Allow"))
	})
	t.Run("an unsupported protocol version header is 400", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: init, headers: map[string]string{mcpProtocolHeader: "2024-11-05"}})
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "2025-06-18, 2025-11-25")
		w = fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: init, headers: map[string]string{mcpProtocolHeader: "2025-11-25"}})
		assert.Equal(t, http.StatusOK, w.Code)
	})
	t.Run("a batch is refused", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: "[" + init + "]"})
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), `"code":-32600`)
	})
	t.Run("a notification is 202 with no body and runs nothing", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: rpcLine(t, nil, "notifications/initialized", nil)})
		assert.Equal(t, http.StatusAccepted, w.Code)
		assert.Empty(t, w.Body.String())
		w = fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: rpcLine(t, nil, "tools/call", map[string]any{"name": "list_spaces"})})
		assert.Equal(t, http.StatusAccepted, w.Code, "an id-less call is a notification")
	})
	t.Run("a body past the limit is 413", func(t *testing.T) {
		big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", 9<<20) + `"}}`
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: big})
		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	})
}

func TestMCPFullTier(t *testing.T) {
	fx := mcpFixture(t)

	t.Run("initialize issues no session and serves the full instructions", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: rpcLine(t, 1, "initialize", map[string]any{"protocolVersion": "2025-06-18"})})
		result := rpcResult(t, w)
		assert.Empty(t, w.Header().Get(mcpSessionHeader))
		assert.Equal(t, "2025-06-18", result["protocolVersion"])
		assert.Contains(t, result["instructions"], "op envelopes")
	})
	t.Run("tools/list is the derived table", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: rpcLine(t, 2, "tools/list", nil)})
		result := rpcResult(t, w)
		table, err := testFullTable(t)()
		require.NoError(t, err)
		assert.Len(t, result["tools"], len(table.Tools))
	})
	t.Run("a call runs as the caller and answers with structured content", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: toolCall(t, 3, "list_spaces", map[string]any{"limit": 5})})
		result := rpcResult(t, w)
		assert.Nil(t, result["isError"], "the inner /v2 call was authenticated as the caller: %v", result)
		require.NotNil(t, result["structuredContent"])
		content := result["content"].([]any)[0].(map[string]any)
		assert.Contains(t, content["text"], `"data"`)
	})
	t.Run("a refusal is in-band", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: toolCall(t, 4, "get_object", map[string]any{"space_id": "s"})})
		result := rpcResult(t, w)
		assert.Equal(t, true, result["isError"])
		content := result["content"].([]any)[0].(map[string]any)
		assert.Contains(t, content["text"], `get_object needs "object_id"`)
	})
	t.Run("DELETE has nothing to end", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{method: http.MethodDelete, tier: "full", key: "keyA", session: "x"})
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

func TestMCPCuratedSessions(t *testing.T) {
	fx := mcpFixture(t)
	init := rpcLine(t, 1, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	list := rpcLine(t, 2, "tools/list", nil)

	t.Run("a request before initialize is 400", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: list})
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), mcpSessionHeader)
	})

	w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: init})
	result := rpcResult(t, w)
	sid := w.Header().Get(mcpSessionHeader)
	require.Len(t, sid, 32, "a 128-bit id")
	assert.Contains(t, result["instructions"], "find")

	t.Run("the session serves its tier", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", session: sid, body: list})
		result := rpcResult(t, w)
		assert.Len(t, result["tools"], 8)
	})
	t.Run("a call runs as the caller", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", session: sid, body: toolCall(t, 3, "spaces", nil)})
		result := rpcResult(t, w)
		assert.Nil(t, result["isError"], "%v", result)
	})
	t.Run("another key cannot use it", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyB", session: sid, body: list})
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
	t.Run("another tier cannot use it", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "large", key: "keyA", session: sid, body: list})
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
	t.Run("an unknown id is 404", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", session: strings.Repeat("0", 32), body: list})
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
	t.Run("DELETE ends it, by its owner only", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{method: http.MethodDelete, tier: "small", key: "keyB", session: sid})
		assert.Equal(t, http.StatusNotFound, w.Code)
		w = fx.mcpDo(t, mcpCall{method: http.MethodDelete, tier: "small", key: "keyA"})
		assert.Equal(t, http.StatusBadRequest, w.Code)
		w = fx.mcpDo(t, mcpCall{method: http.MethodDelete, tier: "small", key: "keyA", session: sid})
		assert.Equal(t, http.StatusNoContent, w.Code)
		w = fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", session: sid, body: list})
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
	t.Run("an idle session expires", func(t *testing.T) {
		w := fx.mcpDo(t, mcpCall{tier: "large", key: "keyA", body: init})
		expiring := w.Header().Get(mcpSessionHeader)
		require.NotEmpty(t, expiring)
		fx.Server.mcp.now = func() time.Time { return time.Now().Add(mcpSessionIdle + time.Minute) }
		defer func() { fx.Server.mcp.now = time.Now }()
		w = fx.mcpDo(t, mcpCall{tier: "large", key: "keyA", session: expiring, body: list})
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
	t.Run("caps refuse new sessions with 429", func(t *testing.T) {
		fx.Server.mcp.maxPerKey = 1
		defer func() { fx.Server.mcp.maxPerKey = mcpMaxSessionsPerKey }()
		w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyB", body: init})
		require.Equal(t, http.StatusOK, w.Code)
		w = fx.mcpDo(t, mcpCall{tier: "small", key: "keyB", body: init})
		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		fx.Server.mcp.maxTotal = 0
		defer func() { fx.Server.mcp.maxTotal = mcpMaxSessions }()
		w = fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: init})
		assert.Equal(t, http.StatusTooManyRequests, w.Code)
	})
}

// TestMCPInnerCallsCarryTheCallersKey is the security property of §3.3:
// the inner /v2 call is the caller's own. A key without the JSON-API scope
// cannot reach /mcp at all (the gate), and a valid key's call succeeds
// only because the transport passed that key through. Forcing a different
// bearer in the transport fails this test and the transport's own.
func TestMCPInnerCallsCarryTheCallersKey(t *testing.T) {
	fx := mcpFixture(t)
	w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyB", body: toolCall(t, 1, "list_spaces", nil)})
	result := rpcResult(t, w)
	assert.Nil(t, result["isError"], "%v", result)

	// the same request through a client that carries no key at all is
	// refused inside: proof the outer key is what authenticated the call
	client := fx.inProcessClient("")
	resp, err := client.HTTP.Get(InProcessBaseURL + "/v2/spaces")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

// TestMCPSessionsAreMintedOnlyForAValidInitializeRequest: an initialize
// notification and a malformed initialize allocate nothing, so neither can
// fill the key's session cap.
func TestMCPSessionsAreMintedOnlyForAValidInitializeRequest(t *testing.T) {
	fx := mcpFixture(t)
	for i := 0; i < mcpMaxSessionsPerKey+1; i++ {
		w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: rpcLine(t, nil, "initialize", map[string]any{"protocolVersion": "2025-06-18"})})
		require.Equal(t, http.StatusAccepted, w.Code)
		assert.Empty(t, w.Header().Get(mcpSessionHeader))
		w = fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: `{"jsonrpc":"2.0","id":null,"method":"initialize"}`})
		require.Equal(t, http.StatusBadRequest, w.Code)
	}
	fx.Server.mcp.mu.Lock()
	held := len(fx.Server.mcp.byId)
	fx.Server.mcp.mu.Unlock()
	assert.Zero(t, held, "nothing was reserved")
	w := fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: rpcLine(t, 1, "initialize", nil)})
	assert.Equal(t, http.StatusOK, w.Code, "the key is not locked out")
	assert.NotEmpty(t, w.Header().Get(mcpSessionHeader))
}

// TestMCPAdmissionBeforeTheBody: a key's call slots are taken before the
// body is read — on every tier — and a body that does not arrive in time
// is refused instead of holding a slot.
func TestMCPAdmissionBeforeTheBody(t *testing.T) {
	t.Run("a key at its call limit is refused before its body is read, full tier included", func(t *testing.T) {
		fx := mcpFixture(t)
		fx.Server.mcp.callsPer = 1
		fx.Server.mcp.admitWait = 20 * time.Millisecond
		release, refused := fx.Server.mcp.admit(context.Background(), nil, "keyB")
		require.Nil(t, refused)
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyB", body: rpcLine(t, 1, "tools/list", nil)})
		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		release()
		w = fx.mcpDo(t, mcpCall{tier: "full", key: "keyB", body: rpcLine(t, 1, "tools/list", nil)})
		assert.Equal(t, http.StatusOK, w.Code, "the slot came back")
	})
	t.Run("a slow body is refused with 408 and its slot returned", func(t *testing.T) {
		fx := mcpFixture(t)
		prev := mcpBodyTimeout
		mcpBodyTimeout = 50 * time.Millisecond
		defer func() { mcpBodyTimeout = prev }()
		fx.Server.mcp.callsPer = 1
		pr, pw := io.Pipe()
		defer pw.Close()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/full", pr)
		req.Host = localApiHost
		req.Header.Set("Authorization", "Bearer keyA")
		fx.Engine().ServeHTTP(w, req)
		assert.Equal(t, http.StatusRequestTimeout, w.Code)
		fx.Server.mcp.admitWait = 20 * time.Millisecond
		release, refused := fx.Server.mcp.admit(context.Background(), nil, "keyA")
		assert.Nil(t, refused, "the timed-out request gave its slot back")
		if refused == nil {
			release()
		}
	})
}

// TestMCPCallsOverTheKeyLimitQueue: a call past the key's in-flight limit
// waits for a slot instead of being refused at once — a client's parallel
// read burst is served in turn — and is refused only when the bounded wait
// runs out, when its request ends first, or when too many calls already
// wait. The limit itself holds throughout.
func TestMCPCallsOverTheKeyLimitQueue(t *testing.T) {
	t.Run("a call over the limit runs once a slot frees", func(t *testing.T) {
		fx := mcpFixture(t)
		fx.Server.mcp.callsPer = 1
		fx.Server.mcp.admitWait = 5 * time.Second
		release, refused := fx.Server.mcp.admit(context.Background(), nil, "keyB")
		require.Nil(t, refused)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- fx.mcpDo(t, mcpCall{tier: "full", key: "keyB", body: rpcLine(t, 1, "tools/list", nil)})
		}()
		waitQueued(t, fx.Server.mcp, "keyB", 1)
		select {
		case <-done:
			t.Fatal("the call ran while the only slot was held")
		default:
		}
		release()
		select {
		case w := <-done:
			assert.Equal(t, http.StatusOK, w.Code, "the queued call was served")
		case <-time.After(5 * time.Second):
			t.Fatal("the queued call never ran after the slot freed")
		}
	})
	t.Run("the limit holds while calls queue", func(t *testing.T) {
		m := newMCPSessions()
		m.callsPer = 2
		m.admitWait = 5 * time.Second
		var running, peak atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				release, refused := m.admit(context.Background(), nil, "keyA")
				if refused != nil {
					t.Errorf("refused: %s", refused.message)
					return
				}
				n := running.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				running.Add(-1)
				release()
			}()
		}
		wg.Wait()
		assert.LessOrEqual(t, peak.Load(), int32(2), "never more than the key's limit at once")
	})
	t.Run("a wait that runs out is refused with 429 naming the limit", func(t *testing.T) {
		fx := mcpFixture(t)
		fx.Server.mcp.callsPer = 1
		fx.Server.mcp.admitWait = 30 * time.Millisecond
		release, refused := fx.Server.mcp.admit(context.Background(), nil, "keyB")
		require.Nil(t, refused)
		defer release()
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyB", body: rpcLine(t, 1, "tools/list", nil)})
		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		assert.Contains(t, w.Body.String(), "at most 1 run at once")
		assert.Contains(t, w.Body.String(), "this call waited 30ms for one without getting it")
		assert.NotContains(t, w.Body.String(), "none finished", "earlier waiters may have had the slots that freed")
	})
	t.Run("a waiting call gives up when its request ends", func(t *testing.T) {
		m := newMCPSessions()
		m.callsPer = 1
		release, refused := m.admit(context.Background(), nil, "keyA")
		require.Nil(t, refused)
		defer release()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, refused = m.admit(ctx, nil, "keyA")
		require.NotNil(t, refused)
		assert.Contains(t, refused.message, "the request ended while it waited")
		assert.Less(t, time.Since(start), 5*time.Second, "it did not wait out the whole admission window")
	})
	t.Run("past the waiting bound a call is refused at once", func(t *testing.T) {
		m := newMCPSessions()
		m.callsPer = 1
		m.maxWaiting = 1
		release, refused := m.admit(context.Background(), nil, "keyA")
		require.Nil(t, refused)
		defer release()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		waiting := make(chan *mcpRefusal, 1)
		go func() {
			_, r := m.admit(ctx, nil, "keyA")
			waiting <- r
		}()
		waitQueued(t, m, "keyA", 1)
		start := time.Now()
		_, refused = m.admit(context.Background(), nil, "keyA")
		require.NotNil(t, refused)
		assert.Contains(t, refused.message, "1 more are already waiting")
		assert.Equal(t, http.StatusTooManyRequests, refused.status)
		assert.Less(t, time.Since(start), time.Second)
		cancel()
		<-waiting
	})
	t.Run("another key is not held up by a busy one", func(t *testing.T) {
		m := newMCPSessions()
		m.callsPer = 1
		release, refused := m.admit(context.Background(), nil, "keyA")
		require.Nil(t, refused)
		defer release()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		other, refused := m.admit(ctx, nil, "keyB")
		require.Nil(t, refused)
		other()
	})
}

// waitQueued blocks until n calls of key are waiting for a slot: the
// ordering a queue test needs, observed rather than slept for.
func waitQueued(t *testing.T, m *mcpSessions, key string, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		gate := m.gates[key]
		return gate != nil && gate.waiting == n
	}, 5*time.Second, time.Millisecond, "%d calls of %s never queued", n, key)
}

// receive is the next value from ch, or a failure after d.
func receive[T any](t *testing.T, ch <-chan T, d time.Duration, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Fatalf("%s did not happen within %s", what, d)
	}
	var zero T
	return zero
}

// TestMCPAdmissionQueueRecovers: whatever ends the call that holds a slot,
// or the call that waits for one, the slot and the waiting place come back,
// and a call that can no longer be answered holds neither.
func TestMCPAdmissionQueueRecovers(t *testing.T) {
	// failFirst makes the first full-tier call fail inside its handler, after
	// it was admitted, once the test lets it go on
	failFirst := func(fx *fixture, fail func() (*full.Table, error)) (entered, proceed chan struct{}) {
		entered, proceed = make(chan struct{}), make(chan struct{})
		served := fx.Server.fullTable
		var calls atomic.Int32
		fx.Server.fullTable = func() (*full.Table, error) {
			if calls.Add(1) == 1 {
				close(entered)
				<-proceed
				return fail()
			}
			return served()
		}
		return entered, proceed
	}
	for _, tc := range []struct {
		name string
		fail func() (*full.Table, error)
	}{
		{"a queued call runs after the admitted call panics", func() (*full.Table, error) { panic("the admitted handler failed") }},
		{"a queued call runs after the admitted call fails", func() (*full.Table, error) { return nil, errors.New("the admitted handler failed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := mcpFixture(t)
			fx.Server.mcp.callsPer = 1
			fx.Server.mcp.admitWait = 5 * time.Second
			entered, proceed := failFirst(fx, tc.fail)
			call := mcpCall{tier: "full", key: "keyB", body: rpcLine(t, 1, "tools/list", nil)}
			first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
			go func() { first <- fx.mcpDo(t, call) }()
			receive(t, entered, 5*time.Second, "the first call's admission")
			go func() { second <- fx.mcpDo(t, call) }()
			waitQueued(t, fx.Server.mcp, "keyB", 1)
			close(proceed)
			assert.Equal(t, http.StatusInternalServerError, receive(t, first, 5*time.Second, "the failed call's answer").Code)
			w := receive(t, second, 5*time.Second, "the queued call's answer")
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		})
	}

	// reuse is the follow-up both waiting-place cases end with: one waiting
	// place, so a place the ended wait kept would refuse this call at once
	reuse := func(t *testing.T, m *mcpSessions, release func()) {
		t.Helper()
		waitQueued(t, m, "keyA", 0) // the ended wait gave its place back
		m.admitWait = 5 * time.Second
		type admitted struct {
			release func()
			refusal *mcpRefusal
		}
		got := make(chan admitted, 1)
		go func() {
			r, refusal := m.admit(context.Background(), nil, "keyA")
			got <- admitted{r, refusal}
		}()
		waitQueued(t, m, "keyA", 1)
		select {
		case early := <-got:
			t.Fatalf("the next call did not get the waiting place: %+v", early.refusal)
		default:
		}
		release()
		next := receive(t, got, 5*time.Second, "the next waiter's admission")
		require.Nil(t, next.refusal, "the waiting place came back")
		next.release()
	}
	t.Run("the waiting place is reused after a wait runs out", func(t *testing.T) {
		m := newMCPSessions()
		m.callsPer, m.maxWaiting, m.admitWait = 1, 1, 20*time.Millisecond
		release, refusal := m.admit(context.Background(), nil, "keyA")
		require.Nil(t, refusal)
		_, refusal = m.admit(context.Background(), nil, "keyA")
		require.NotNil(t, refusal)
		assert.Contains(t, refusal.message, "this call waited")
		reuse(t, m, release)
	})
	t.Run("the waiting place is reused after a waiting call is cancelled", func(t *testing.T) {
		m := newMCPSessions()
		m.callsPer, m.maxWaiting, m.admitWait = 1, 1, 5*time.Second
		release, refusal := m.admit(context.Background(), nil, "keyA")
		require.Nil(t, refusal)
		ctx, cancel := context.WithCancel(context.Background())
		ended := make(chan *mcpRefusal, 1)
		go func() {
			_, r := m.admit(ctx, nil, "keyA")
			ended <- r
		}()
		waitQueued(t, m, "keyA", 1)
		cancel()
		r := receive(t, ended, 5*time.Second, "the cancelled wait's end")
		require.NotNil(t, r)
		assert.Contains(t, r.message, "the request ended while it waited")
		reuse(t, m, release)
	})
	t.Run("a waiting call is answered when the server shuts down", func(t *testing.T) {
		fx := mcpFixture(t)
		fx.Server.mcp.callsPer = 1
		fx.Server.mcp.admitWait = 5 * time.Second
		release, refusal := fx.Server.mcp.admit(context.Background(), nil, "keyB")
		require.Nil(t, refusal)
		defer release()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- fx.mcpDo(t, mcpCall{tier: "full", key: "keyB", body: rpcLine(t, 1, "tools/list", nil)})
		}()
		waitQueued(t, fx.Server.mcp, "keyB", 1)
		fx.Server.CloseStreams() // what every shutdown of the API calls first
		w := receive(t, done, time.Second, "the waiting call's answer after shutdown")
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), "shutting down")
		waitQueued(t, fx.Server.mcp, "keyB", 0)
	})
	t.Run("a slot granted to a call that already ended goes back", func(t *testing.T) {
		m := newMCPSessions()
		m.callsPer, m.admitWait = 1, 5*time.Second
		release, refusal := m.admit(context.Background(), nil, "keyA")
		require.Nil(t, refusal)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// the request ends at the very moment its slot arrives
		m.granted = cancel
		type admitted struct {
			release func()
			refusal *mcpRefusal
		}
		got := make(chan admitted, 1)
		go func() {
			r, refusal := m.admit(ctx, nil, "keyA")
			got <- admitted{r, refusal}
		}()
		waitQueued(t, m, "keyA", 1)
		release()
		late := receive(t, got, 5*time.Second, "the waiter's admission")
		if late.release != nil {
			late.release()
		}
		require.NotNil(t, late.refusal, "a call that ended must not keep the slot")
		assert.Contains(t, late.refusal.message, "the request ended while it waited")
		m.mu.Lock()
		held := len(m.gates["keyA"].slots)
		m.mu.Unlock()
		assert.Zero(t, held, "the slot went back")
	})
}

// TestMCPAdmissionWaitCountsAgainstTheCallDeadline: the body of a call is
// read by the call's own deadline at the latest, and a call that waited the
// whole admission window still has its body's time and some to run.
func TestMCPAdmissionWaitCountsAgainstTheCallDeadline(t *testing.T) {
	arrived := time.Now()
	deadline := arrived.Add(mcpCallTimeout)
	assert.Less(t, mcpAdmitWait+mcpBodyTimeout, mcpCallTimeout, "a call that waited the whole window still gets time to run")
	by, callBound := mcpBodyDeadline(arrived.Add(mcpAdmitWait), deadline)
	assert.False(t, callBound)
	assert.Equal(t, arrived.Add(mcpAdmitWait+mcpBodyTimeout), by)
	by, callBound = mcpBodyDeadline(deadline.Add(-time.Second), deadline)
	assert.True(t, callBound, "a body due past the call's deadline is due at it")
	assert.Equal(t, deadline, by)
}

// TestMCPQueuedPostPropagatesAdmissionDeadline: a call has one deadline,
// fixed when it arrives. It waits for a slot, then its body arrives late,
// and the inner /v2 handler the call reaches still runs under that first
// deadline: neither the wait nor the body's delay moved it later.
func TestMCPQueuedPostPropagatesAdmissionDeadline(t *testing.T) {
	const wait, bodyDelay = 100 * time.Millisecond, 300 * time.Millisecond
	fx := mcpFixture(t)
	outer := fx.Engine()
	fx.Server.mcp.callsPer = 1
	fx.Server.mcp.admitWait = 5 * time.Second
	// the inner engine records the deadline the call's /v2 request carries
	gin.SetMode(gin.TestMode)
	seen := make(chan time.Time, 1)
	inner := gin.New()
	inner.GET("/v2/spaces", func(c *gin.Context) {
		d, ok := c.Request.Context().Deadline()
		if !ok {
			d = time.Time{}
		}
		seen <- d
		c.JSON(http.StatusOK, map[string]any{"data": []any{}})
	})
	fx.Server.engine = inner

	hold, refusal := fx.Server.mcp.admit(context.Background(), nil, "keyB")
	require.Nil(t, refusal)
	granted := make(chan struct{}, 1)
	fx.Server.mcp.granted = func() {
		select {
		case granted <- struct{}{}:
		default:
		}
	}
	pr, pw := io.Pipe()
	defer pw.Close()
	req := httptest.NewRequest(http.MethodPost, "/mcp/full", pr)
	req.Host = localApiHost
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer keyB")
	done := make(chan *httptest.ResponseRecorder, 1)
	sent := time.Now()
	go func() {
		w := httptest.NewRecorder()
		outer.ServeHTTP(w, req)
		done <- w
	}()
	waitQueued(t, fx.Server.mcp, "keyB", 1)
	queued := time.Now() // the call arrived, and fixed its deadline, before it queued
	time.Sleep(wait)
	hold()
	receive(t, granted, 5*time.Second, "the queued call's slot")
	time.Sleep(bodyDelay)
	_, err := io.WriteString(pw, toolCall(t, 1, "list_spaces", map[string]any{"limit": 1}))
	require.NoError(t, err)
	require.NoError(t, pw.Close())

	w := receive(t, done, 5*time.Second, "the call's answer")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	deadline := receive(t, seen, time.Second, "the inner /v2 request")
	require.False(t, deadline.IsZero(), "the inner handler runs under the call's deadline")
	assert.False(t, deadline.Before(sent.Add(mcpCallTimeout)), "the call keeps its whole %s from its arrival", mcpCallTimeout)
	assert.False(t, deadline.After(queued.Add(mcpCallTimeout)),
		"the deadline moved %s past the one fixed at arrival: the wait (%s) or the body's delay (%s) was added to it",
		deadline.Sub(queued.Add(mcpCallTimeout)), wait, bodyDelay)
}

// TestInProcessTransportHonoursTheDeadline: a blocked inner handler does
// not hold the caller past its deadline, and the admission lease is
// released once — when the handler actually returns, not before.
func TestInProcessTransportHonoursTheDeadline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	unblock := make(chan struct{})
	engine := gin.New()
	engine.GET("/block", func(c *gin.Context) {
		<-unblock
		c.Status(http.StatusOK)
	})
	client := inProcessClient(func() (http.Handler, error) { return engine, nil })
	var releases atomic.Int32
	lease := NewCallLease(func() { releases.Add(1) })
	ctx, cancel := context.WithTimeout(WithCallLease(context.Background(), lease), 30*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, InProcessBaseURL+"/block", nil)
	require.NoError(t, err)

	_, err = client.Do(req)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	lease.Done() // the caller's own hold ends with its request
	assert.Zero(t, releases.Load(), "the inner handler still runs, so the slot is still held")
	close(unblock)
	require.Eventually(t, func() bool { return releases.Load() == 1 }, time.Second, 5*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, int32(1), releases.Load(), "released exactly once")

	t.Run("an already-ended context never reaches the engine", func(t *testing.T) {
		reached := false
		engine := gin.New()
		engine.GET("/x", func(c *gin.Context) { reached = true })
		client := inProcessClient(func() (http.Handler, error) { return engine, nil })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, InProcessBaseURL+"/x", nil)
		require.NoError(t, err)
		_, err = client.Do(req)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, reached)
	})
}

// TestMCPFullTableFailureIs500AndDerivedOnce: a derivation failure is a
// defect, answered 500, and not retried per request.
func TestMCPFullTableFailureIs500AndDerivedOnce(t *testing.T) {
	fx := mcpFixture(t)
	calls := 0
	fx.Server.fullTable = full.NewLazy(func() (*full.Table, error) {
		calls++
		return nil, errors.New("derive: broken input")
	}).Get
	for i := 0; i < 2; i++ {
		w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: rpcLine(t, 1, "tools/list", nil)})
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), "broken input")
	}
	assert.Equal(t, 1, calls)
}

// TestMCPCuratedStructuredContent: the curated tiers serve their machine
// shape as structuredContent too, always an object.
func TestMCPCuratedStructuredContent(t *testing.T) {
	fx := mcpFixture(t)
	registerGrantTestSpace(t, fx, spaceRefFullId, "Garden")
	w := fx.mcpDo(t, mcpCall{tier: "large", key: "keyA", body: rpcLine(t, 1, "initialize", nil)})
	sid := w.Header().Get(mcpSessionHeader)
	require.NotEmpty(t, sid)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"spaces", nil},
		{"find", map[string]any{"space": spaceRefFullId, "query": "plant"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			w := fx.mcpDo(t, mcpCall{tier: "large", key: "keyA", session: sid, body: toolCall(t, 2, tc.tool, tc.args)})
			result := rpcResult(t, w)
			structuredContent, ok := result["structuredContent"].(map[string]any)
			require.True(t, ok, "structuredContent is an object: %v", result)
			assert.NotEmpty(t, structuredContent)
		})
	}
}

// TestMCPFullToolsListIsTheTable: the HTTP tools/list is exactly the
// derived table's listing.
func TestMCPFullToolsListIsTheTable(t *testing.T) {
	fx := mcpFixture(t)
	w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: rpcLine(t, 1, "tools/list", nil)})
	require.Equal(t, http.StatusOK, w.Code)
	var resp struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	table, err := testFullTable(t)()
	require.NoError(t, err)
	want, err := table.ListJSON()
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(resp.Result))
}

// TestMCPProtocolHeaderAndSessionsOnEveryMethod: DELETE and GET check the
// protocol version too; a GET naming a session that is not live is told so
// before the 405; an idle session that was never swept is gone for DELETE.
func TestMCPProtocolHeaderAndSessionsOnEveryMethod(t *testing.T) {
	fx := mcpFixture(t)
	bad := map[string]string{mcpProtocolHeader: "1999-01-01"}
	w := fx.mcpDo(t, mcpCall{method: http.MethodDelete, tier: "small", key: "keyA", session: "x", headers: bad})
	assert.Equal(t, http.StatusBadRequest, w.Code)
	w = fx.mcpDo(t, mcpCall{method: http.MethodGet, tier: "small", key: "keyA", headers: bad})
	assert.Equal(t, http.StatusBadRequest, w.Code)

	w = fx.mcpDo(t, mcpCall{method: http.MethodGet, tier: "small", key: "keyA", session: strings.Repeat("0", 32)})
	assert.Equal(t, http.StatusNotFound, w.Code, "an unknown session is a 404 before the 405")

	w = fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: rpcLine(t, 1, "initialize", nil)})
	sid := w.Header().Get(mcpSessionHeader)
	require.NotEmpty(t, sid)
	w = fx.mcpDo(t, mcpCall{method: http.MethodGet, tier: "small", key: "keyA", session: sid})
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code, "a live session gets the 405")

	fx.Server.mcp.now = func() time.Time { return time.Now().Add(mcpSessionIdle + time.Minute) }
	defer func() { fx.Server.mcp.now = time.Now }()
	w = fx.mcpDo(t, mcpCall{method: http.MethodGet, tier: "small", key: "keyA", session: sid})
	assert.Equal(t, http.StatusNotFound, w.Code, "an expired session is a 404 for GET")
	w = fx.mcpDo(t, mcpCall{tier: "small", key: "keyA", body: rpcLine(t, 1, "initialize", nil)})
	sid2 := w.Header().Get(mcpSessionHeader)
	fx.Server.mcp.now = func() time.Time { return time.Now().Add(2 * (mcpSessionIdle + time.Minute)) }
	w = fx.mcpDo(t, mcpCall{method: http.MethodDelete, tier: "small", key: "keyA", session: sid2})
	assert.Equal(t, http.StatusNotFound, w.Code, "an idle session that was never swept is gone for DELETE")
}

// TestMCPFullRefusalNamesTheOpLookupAsATool: a bad op payload is refused by
// the real service with a typed reference to the op's schema, and the full
// tier renders that reference as the call to make — get_op_schema with its
// op — never as a route. This is the lookup an open op body relies on.
func TestMCPFullRefusalNamesTheOpLookupAsATool(t *testing.T) {
	fx := mcpFixture(t)
	registerGrantTestSpace(t, fx, spaceRefFullId, "Garden")
	fx.readerMock.EXPECT().ReadObject(mock.Anything, spaceRefFullId, "bafyreiobject").Return(apicore.ObjectRead{
		SbType: model.SmartBlockType_Page,
		Snapshot: &model.SmartBlockSnapshotBase{
			Details:     &types.Struct{Fields: map[string]*types.Value{"id": pbtypes.String("bafyreiobject"), "name": pbtypes.String("Doc")}},
			ObjectTypes: []string{"ot-page"},
			Blocks:      []*model.Block{{Id: "bafyreiobject", Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}}},
		},
		Heads: []string{"h"},
	}, nil).Maybe()
	w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: toolCall(t, 1, "patch_object", map[string]any{
		"space_id": spaceRefFullId, "object_id": "bafyreiobject", "dry_run": true,
		"ops": []any{map[string]any{"op": "insert_blocks", "markdown": "x", "no_such_member": 1}}})})
	result := rpcResult(t, w)
	require.Equal(t, true, result["isError"], "%v", result)
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	assert.Contains(t, text, "`get_op_schema` with op: insert_blocks")
	assert.NotRegexp(t, `(?:GET|POST|PATCH|PUT|DELETE) /v[0-9]+`, text)
}
