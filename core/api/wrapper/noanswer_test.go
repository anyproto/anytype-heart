package wrapper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roundTrip is a RoundTripper made of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

// A request whose call ends unanswered is classified by where it failed: a
// write that may have reached a handler is an unknown outcome; a read, a
// dry run, or a request nothing delivered is not; and what the server or
// the network did say before the call ended (a 429 refusal, a failed
// connection) is returned as said.
func TestClientClassifiesAnUnansweredRequest(t *testing.T) {
	write := apiRequest{method: "POST", path: "/v2/spaces", body: map[string]any{"name": "Film Club"}, idempotencyKey: "k"}
	// held reaches a handler that has not answered when the caller ends the call
	held := func(t *testing.T, r apiRequest) (int, []byte, error) {
		entered := make(chan struct{}, clientMaxAttempts)
		c := NewClient("http://127.0.0.1:31009", "key")
		c.Backoff = func(int) time.Duration { return 0 }
		c.HTTP = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			entered <- struct{}{}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		ctx, end := context.WithCancel(context.Background())
		type result struct {
			status int
			body   []byte
			err    error
		}
		done := make(chan result, 1)
		go func() {
			status, body, err := c.do(ctx, r)
			done <- result{status, body, err}
		}()
		<-entered
		end()
		res := <-done
		return res.status, res.body, res.err
	}
	unanswered := func(t *testing.T, err error) *NoAnswerError {
		t.Helper()
		var na *NoAnswerError
		require.ErrorAs(t, err, &na)
		return na
	}

	t.Run("a write that reached a handler: its outcome is unknown", func(t *testing.T) {
		_, _, err := held(t, write)
		na := unanswered(t, err)
		assert.True(t, na.Write)
		assert.Equal(t, msgWriteUnconfirmed, err.Error())
		assert.ErrorIs(t, err, context.Canceled)
	})
	for _, tc := range []struct {
		name string
		r    apiRequest
	}{
		{"a read", apiRequest{method: "GET", path: "/v2/spaces"}},
		{"a search sent as POST", apiRequest{method: "POST", path: "/v2/spaces/s/search", readOnly: true}},
		{"a dry run", apiRequest{method: "POST", path: "/v2/spaces", idempotencyKey: "k", query: url.Values{"dry_run": {"true"}}}},
	} {
		t.Run(tc.name+" changed nothing", func(t *testing.T) {
			_, _, err := held(t, tc.r)
			assert.False(t, unanswered(t, err).Write)
			assert.Equal(t, msgNoAnswer, err.Error())
		})
	}
	t.Run("the HTTP client's own timeout on a write", func(t *testing.T) {
		c := NewClient("http://127.0.0.1:31009", "key")
		c.Backoff = func(int) time.Duration { return 0 }
		c.HTTP = &http.Client{Timeout: 10 * time.Millisecond, Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		_, _, err := c.do(context.Background(), write)
		assert.True(t, unanswered(t, err).Write)
	})
	t.Run("a gateway's 504 stands in for a server that may have run it", func(t *testing.T) {
		c := NewClient("http://127.0.0.1:31009", "key")
		answered := make(chan struct{}, 1)
		c.Backoff = func(int) time.Duration { return time.Hour }
		c.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			answered <- struct{}{}
			return reply(http.StatusGatewayTimeout, ""), nil
		})}
		ctx, end := context.WithCancel(context.Background())
		go func() { <-answered; end() }()
		_, _, err := c.do(ctx, write)
		assert.True(t, unanswered(t, err).Write)
	})

	// the call ends during the backoff after an answer that says nothing ran
	endsInBackoff := func(t *testing.T, transport roundTrip) (int, []byte, error) {
		c := NewClient("http://127.0.0.1:31009", "key")
		c.Backoff = func(int) time.Duration { return time.Hour }
		answered := make(chan struct{}, 1)
		c.HTTP = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			defer func() { answered <- struct{}{} }()
			return transport(req)
		})}
		ctx, end := context.WithCancel(context.Background())
		go func() { <-answered; end() }()
		return c.do(ctx, write)
	}
	t.Run("a 429 refusal is returned as the server said it", func(t *testing.T) {
		const refusal = `{"status":429,"code":"rate_limited","message":"too many writes"}`
		status, body, err := endsInBackoff(t, func(*http.Request) (*http.Response, error) {
			return reply(http.StatusTooManyRequests, refusal), nil
		})
		require.NoError(t, err)
		assert.Equal(t, http.StatusTooManyRequests, status)
		assert.Equal(t, refusal, string(body))
	})
	t.Run("a connection that never opened is a transport failure", func(t *testing.T) {
		_, _, err := endsInBackoff(t, func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		})
		var na *NoAnswerError
		assert.False(t, errors.As(err, &na), "nothing was sent: %v", err)
		assert.True(t, isTransportError(err))
	})
	t.Run("a refusal the transport marks as before any handler", func(t *testing.T) {
		c := NewClient("http://127.0.0.1:31009", "key")
		c.Backoff = func(int) time.Duration { return 0 }
		c.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return nil, NotDispatched(fmt.Errorf("in-process api: %w", context.DeadlineExceeded))
		})}
		_, _, err := c.do(context.Background(), write)
		assert.False(t, unanswered(t, err).Write)
	})
	t.Run("a call over before its first attempt sends nothing", func(t *testing.T) {
		c := NewClient("http://127.0.0.1:31009", "key")
		c.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			t.Error("a request went out after the call ended")
			return nil, errors.New("unreachable")
		})}
		ctx, end := context.WithCancel(context.Background())
		end()
		_, _, err := c.do(ctx, write)
		assert.False(t, unanswered(t, err).Write)
	})
}

// A curated tool that fails part-way keeps what it knows and adds only the
// unanswered request's uncertainty: the objects it wrote before, the ones
// it never attempted, and, for the one that got no answer, no claim that
// it was not written.
func TestCuratedToolsKeepWhatTheyKnowAroundAnUnansweredWrite(t *testing.T) {
	lost := &NoAnswerError{Write: true, Err: context.DeadlineExceeded}
	targets := []setTarget{{label: `"A"`}, {label: `"B"`}, {label: `"C"`}}
	assert.Equal(t,
		`wrote 1 of 3 ("A") — "B" got no answer; the objects are written one at a time and nothing rolls back, so "C" were not attempted: `+msgWriteUnconfirmed,
		setBatchError(lost, targets, 1).Error())
	assert.Equal(t, "the 2 deletes apply together or not at all: "+msgWriteUnconfirmed,
		deleteBatchError(lost, []string{"x", "y"}).Error())
	assert.Equal(t, "", residueNote(lost, nil), "a type create that got no answer may exist")
	assert.Equal(t, mintResidueNote(nil), residueNote(&NoAnswerError{Err: context.DeadlineExceeded}, nil),
		"a dry-run pre-flight that got no answer created nothing")
	assert.Contains(t, residueNote(lost, []string{"Stage"}), "Stage")

	// and a call that ended before it ran says it changed nothing
	runner := NewRunner(NewClient("http://127.0.0.1:1", "key"), NewMemoryStore())
	gone, end := context.WithCancel(context.Background())
	end()
	_, err := runner.Run(gone, "spaces", nil)
	assert.Equal(t, "run spaces: "+msgNoAnswer, err.Error())
}

// failingExecutor serves one tool and fails every call with err.
type failingExecutor struct{ err error }

func (e failingExecutor) Tools() []ToolListing {
	return []ToolListing{{Name: "create_space", InputSchema: json.RawMessage(`{"type":"object"}`)}}
}

func (e failingExecutor) Instructions() string { return "" }

func (e failingExecutor) Run(context.Context, string, map[string]any) (*Result, error) {
	return nil, e.err
}

// The MCP layer passes an unanswered request's text through, inside what
// the tool said around it, even when its cause is an HTTP timeout; a
// connection refused still asks the user to start the app.
func TestMCPPassesAnUnansweredRequestThrough(t *testing.T) {
	const apiAddress = "http://127.0.0.1:31009"
	timeout := &url.Error{Op: "Post", URL: apiAddress + "/v2/spaces", Err: errTimeout{}}
	refused := fmt.Errorf("call POST /v2/spaces: %w",
		&url.Error{Op: "Post", URL: apiAddress + "/v2/spaces", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}})
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"a write that got no answer, inside the tool's own text",
			fmt.Errorf(`wrote 1 of 2 ("A") — "B" got no answer: %w`, &NoAnswerError{Write: true, Err: timeout}),
			`wrote 1 of 2 ("A") — "B" got no answer: ` + msgWriteUnconfirmed},
		{"a read that got no answer", &NoAnswerError{Err: context.DeadlineExceeded}, msgNoAnswer},
		{"a connection refused", refused,
			"cannot reach the local Anytype API at " + apiAddress + " — ask the user to start the Anytype app; no change to the call will help (" + refused.Error() + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewMCPServerOver(failingExecutor{err: tc.err}, TierFull, apiAddress)
			handled := server.HandleMessage(context.Background(), []byte(call(t, 1, "create_space", nil)))
			raw, err := json.Marshal(handled.Response)
			require.NoError(t, err)
			var resp map[string]any
			require.NoError(t, json.Unmarshal(raw, &resp))
			text, isErr := callText(t, resp)
			assert.True(t, isErr)
			assert.Equal(t, tc.want, text)
		})
	}
}

// errTimeout is a network timeout, as the HTTP client's own reports one.
type errTimeout struct{}

func (errTimeout) Error() string   { return "Client.Timeout exceeded while awaiting headers" }
func (errTimeout) Timeout() bool   { return true }
func (errTimeout) Temporary() bool { return true }

// scripted answers each try of a request with the next step, the last one
// repeating.
func scripted(steps ...func() (*http.Response, error)) *Client {
	c := NewClient("http://127.0.0.1:31009", "key")
	c.Backoff = func(int) time.Duration { return 0 }
	tries := 0
	c.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		step := steps[min(tries, len(steps)-1)]
		tries++
		return step()
	})}
	return c
}

func answer(status int) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		return reply(status, fmt.Sprintf(`{"status":%d,"code":"later","message":"a later refusal"}`, status)), nil
	}
}

var (
	testWrite = apiRequest{method: "POST", path: "/v2/spaces", body: map[string]any{"name": "Film Club"}, idempotencyKey: "k"}
	testRead  = apiRequest{method: "GET", path: "/v2/spaces"}
)

// An attempt whose answer was lost leaves a write's outcome unknown. A later
// refusal or gateway error is about the later attempt, and the call going on
// does not settle it, so the write is never reported as refused. A read just
// returns what was said last.
func TestClientPreservesAnUnansweredWriteAcrossLaterRefusals(t *testing.T) {
	reset := func() (*http.Response, error) { return nil, errors.New("read: connection reset by peer") }
	for _, tc := range []struct {
		name  string
		steps []func() (*http.Response, error)
	}{
		{"a reset, then 429 and 503", []func() (*http.Response, error){reset, answer(http.StatusTooManyRequests), answer(http.StatusServiceUnavailable)}},
		{"three gateway 504s", []func() (*http.Response, error){answer(http.StatusGatewayTimeout)}},
	} {
		t.Run(tc.name+", with the call still live", func(t *testing.T) {
			_, _, err := scripted(tc.steps...).do(context.Background(), testWrite)
			var na *NoAnswerError
			require.ErrorAs(t, err, &na)
			assert.True(t, na.Write)
			assert.Equal(t, msgWriteUnconfirmed, err.Error())
		})
	}
	t.Run("a read returns what was said last", func(t *testing.T) {
		status, _, err := scripted(reset, answer(http.StatusTooManyRequests), answer(http.StatusServiceUnavailable)).do(context.Background(), testRead)
		require.NoError(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, status)
	})
}

// stalledBody never delivers its bytes.
type stalledBody struct{}

func (stalledBody) Read([]byte) (int, error) { return 0, context.DeadlineExceeded }
func (stalledBody) Close() error             { return nil }

// A refusal whose status arrived and whose explanation stalled is still a
// refusal, rendered with a fallback message; a success whose receipt
// stalled is a write that may have been applied.
func TestClientKeepsARefusalWhoseExplanationStalled(t *testing.T) {
	stalled := func(status int) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: stalledBody{}, Header: http.Header{}}, nil
		}
	}
	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusForbidden, "Anytype refused this call (HTTP 403), and its explanation did not arrive."},
		{http.StatusTooManyRequests, "Anytype refused this call before running it: too many calls at once (its explanation did not arrive). Try again in a moment."},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			status, body, err := scripted(stalled(tc.status)).do(context.Background(), testWrite)
			require.NoError(t, err)
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.want, decodeAPIError(status, body).Error())
		})
	}
	t.Run("a success whose receipt stalled", func(t *testing.T) {
		_, _, err := scripted(stalled(http.StatusCreated), answer(http.StatusTooManyRequests)).do(context.Background(), testWrite)
		assert.True(t, unconfirmedWrite(err), "%v", err)
	})
}

// A connection that could not be had is a connection failure, with its
// diagnosis, even when the call's deadline is what cut it short: nothing
// was sent, and "call again" would hide that Anytype is unreachable.
func TestClientKeepsAConnectionFailureThroughADeadline(t *testing.T) {
	renderer := &MCPServer{apiAddress: "http://127.0.0.1:31009"}
	check := func(t *testing.T, err error) {
		t.Helper()
		var na *NoAnswerError
		assert.False(t, errors.As(err, &na), "nothing was sent: %v", err)
		assert.Contains(t, renderer.errorText(err), "cannot reach the local Anytype API at http://127.0.0.1:31009")
	}
	t.Run("a dial cut short by the deadline", func(t *testing.T) {
		c := scripted(func() (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
		})
		_, _, err := c.do(context.Background(), testWrite)
		check(t, err)
	})
	t.Run("a socket transport still waiting for a connection when the call ends", func(t *testing.T) {
		c := NewClient("http://127.0.0.1:31009", "key")
		c.Backoff = func(int) time.Duration { return 0 }
		c.HTTP = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, _, err := c.do(ctx, testWrite)
		check(t, err)
	})
}

// An unanswered write inside a curated batch, its reply lost on the way back
// and its retries refused: the objects written before are named, the one
// that got no answer is not said to be unwritten, and the later refusals do
// not hide it.
func TestCuratedBatchKeepsAnUnansweredWrite(t *testing.T) {
	ctx := context.Background()
	const refused = `{"status":429,"code":"rate_limited","message":"too many writes"}`
	t.Run("set_properties", func(t *testing.T) {
		fx := newFixture(t)
		fx.seedSession("space1",
			Handle{N: 1, Id: "bafyo1", Name: "A"},
			Handle{N: 2, Id: "bafyo2", Name: "B"},
			Handle{N: 3, Id: "bafyo3", Name: "C"})
		fx.stub("GET /v2/spaces/space1/properties", 200, propertiesBody)
		fx.stub("GET /v2/spaces/space1/properties/status/options", 200,
			`{"data":[{"name":"Done"}],"total":1,"offset":0,"limit":50,"has_more":false}`)
		fx.stub("PATCH /v2/spaces/space1/objects/bafyo1", 200, propsChangedBody)
		fx.stub("PATCH /v2/spaces/space1/objects/bafyo2", stubCutReply, "")
		fx.stub("PATCH /v2/spaces/space1/objects/bafyo2", 429, refused)

		_, err := fx.Run(ctx, "set_properties", map[string]any{
			"object": "1,2,3", "set": map[string]any{"Status": "Done"},
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), `wrote 1 of 3 ("A") — "B" got no answer`)
		assert.Contains(t, err.Error(), `"C" were not attempted`)
		assert.Contains(t, err.Error(), msgWriteUnconfirmed)
		assert.NotContains(t, err.Error(), "was not written")
		assert.NotContains(t, err.Error(), "too many writes", "a later refusal must not stand for the lost write")
		sent := fx.sent("PATCH /v2/spaces/space1/objects/bafyo2")
		require.Len(t, sent, clientMaxAttempts)
		for _, req := range sent[1:] {
			assert.Equal(t, sent[0].Header.Get("Idempotency-Key"), req.Header.Get("Idempotency-Key"), "every retry repeats the key")
		}
		assert.Empty(t, fx.sent("PATCH /v2/spaces/space1/objects/bafyo3"))
	})
	t.Run("delete_block", func(t *testing.T) {
		fx := newFixture(t)
		fx.seedSession("space1", Handle{N: 1, Id: "bafyobj1"})
		fx.stub("PATCH /v2/spaces/space1/objects/bafyobj1", stubCutReply, "")
		fx.stub("PATCH /v2/spaces/space1/objects/bafyobj1", 429, refused)

		_, err := fx.Run(ctx, "delete_block", map[string]any{"object": "1", "block": "e0001,c81d0"})

		require.Error(t, err)
		assert.Equal(t, "the 2 deletes apply together or not at all: "+msgWriteUnconfirmed, err.Error())
	})
}

// Go's transport resends, by itself and once, a request that carries an
// Idempotency-Key when a reused connection breaks under it. Here B's PATCH
// reuses A's connection, is handled, and loses its reply; the resend is
// refused. The client must not take that refusal for the write's outcome.
func TestTransportResendDoesNotHideALostWrite(t *testing.T) {
	fx := newFixture(t)
	fx.seedSession("space1",
		Handle{N: 1, Id: "bafyo1", Name: "A"},
		Handle{N: 2, Id: "bafyo2", Name: "B"})
	fx.stub("GET /v2/spaces/space1/properties", 200, propertiesBody)
	fx.stub("GET /v2/spaces/space1/properties/status/options", 200,
		`{"data":[{"name":"Done"}],"total":1,"offset":0,"limit":50,"has_more":false}`)
	fx.stub("PATCH /v2/spaces/space1/objects/bafyo1", 200, propsChangedBody)
	fx.stub("PATCH /v2/spaces/space1/objects/bafyo2", stubDropReply, "")
	fx.stub("PATCH /v2/spaces/space1/objects/bafyo2", 429, `{"status":429,"code":"rate_limited","message":"too many writes"}`)

	_, err := fx.Run(context.Background(), "set_properties", map[string]any{
		"object": "1,2", "set": map[string]any{"Status": "Done"},
	})

	require.Error(t, err)
	require.Len(t, fx.sent("PATCH /v2/spaces/space1/objects/bafyo2"), clientMaxAttempts+1,
		"the transport resent the first attempt by itself")
	assert.Contains(t, err.Error(), `"B" got no answer`)
	assert.Contains(t, err.Error(), msgWriteUnconfirmed)
	assert.NotContains(t, err.Error(), "too many writes")
}

// The rule for a write: once an attempt may have reached a handler, the
// write is unconfirmed unless a later attempt brings back a whole 2xx
// receipt. No zero-effect claim ("deleted nothing", "nothing was created")
// is made from anything else.
func TestAWriteStaysUnconfirmedUntilAReceiptSettlesIt(t *testing.T) {
	ctx := context.Background()
	const patch = "PATCH /v2/spaces/space1/objects/bafyobj1"
	deleteTwo := func(t *testing.T, fx *fixture) error {
		fx.seedSession("space1", Handle{N: 1, Id: "bafyobj1"})
		_, err := fx.Run(ctx, "delete_block", map[string]any{"object": "1", "block": "e0001,c81d0"})
		require.Error(t, err)
		return err
	}

	t.Run("a lost reply, then a 403", func(t *testing.T) {
		fx := newFixture(t)
		fx.stub(patch, stubCutReply, "")
		fx.stub(patch, 403, `{"status":403,"code":"write_not_granted","message":"this key may only read in this space"}`)
		err := deleteTwo(t, fx)
		assert.Equal(t, "the 2 deletes apply together or not at all: "+msgWriteUnconfirmed, err.Error())
		assert.Len(t, fx.sent(patch), 2, "the refusal ends the retries")
	})
	t.Run("a 2xx receipt cut off halfway, the response ending with the connection", func(t *testing.T) {
		fx := newFixture(t)
		fx.stub(patch, stubTruncatedReceipt, "")
		err := deleteTwo(t, fx)
		assert.Equal(t, "the 2 deletes apply together or not at all: "+msgWriteUnconfirmed, err.Error())
	})
	t.Run("a 500 whose explanation is cut off, after create_type's pre-flight", func(t *testing.T) {
		fx := newFixture(t)
		fx.stub("GET /v2/spaces/space1/properties", 200, propertiesResponse())
		fx.stub("POST /v2/spaces/space1/types", 200, `{"key":"cookbook_entry","dry_run":true}`)
		fx.stub("POST /v2/spaces/space1/properties", stubCutFailure, "")
		_, err := fx.Run(ctx, "create_type", map[string]any{
			"space": "space1", "name": "Cookbook entry",
			"properties": "Rating: select(Low, High)",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), msgWriteUnconfirmed, "the server may have created the property before it failed")
		assert.NotContains(t, err.Error(), "nothing was created")
		assert.Len(t, fx.sent("POST /v2/spaces/space1/types"), 1, "the type itself was never sent")
	})
}

// A keyed write goes out on a reused connection, and the server closes it
// unanswered and stops listening: Go's transport redials by itself and is
// refused, and so are the client's own retries. The write was sent, so it
// is unconfirmed, not a connection failure.
func TestARedialRefusedAfterASendStaysUnconfirmed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan struct{})
	go func() {
		defer close(served)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		in := bufio.NewReader(conn)
		// a read first, so the write reuses the connection
		req, err := http.ReadRequest(in)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
		// the write arrives whole; the server stops listening and drops it
		if req, err = http.ReadRequest(in); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		_ = ln.Close()
	}()
	c := NewClient("http://"+ln.Addr().String(), "key")
	c.Backoff = func(int) time.Duration { return 0 }
	c.HTTP = &http.Client{Transport: &http.Transport{}}

	_, _, err = c.do(context.Background(), testRead)
	require.NoError(t, err)
	_, _, err = c.do(context.Background(), testWrite)
	assert.True(t, unconfirmedWrite(err), "%v", err)
	<-served
}

// A dial refused on the first attempt sent nothing: it stays a connection
// failure, with its diagnosis.
func TestADialRefusedOnTheFirstAttemptIsAConnectionFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	c := NewClient("http://"+addr, "key")
	c.Backoff = func(int) time.Duration { return 0 }
	c.HTTP = &http.Client{Transport: &http.Transport{}}

	_, _, err = c.do(context.Background(), testWrite)
	var na *NoAnswerError
	assert.False(t, errors.As(err, &na), "nothing was sent: %v", err)
	assert.Contains(t, (&MCPServer{apiAddress: "http://" + addr}).errorText(err), "cannot reach the local Anytype API")
}
