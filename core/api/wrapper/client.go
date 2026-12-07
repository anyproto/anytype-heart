package wrapper

// client.go — the wrapper's HTTP transport to the local /v2 server. This is
// the machinery §7.3 says the wrapper owns and the model never authors:
// bearer auth, Idempotency-Key on every mutation, bounded retries that
// resend the EXACT same body with the SAME key (so the server's C8 store
// replays instead of double-applying), and C6 error decoding into
// agent-readable text. If-Match is never sent by the task tools (advisory
// C7 mode — a sync-advanced etag would 409 on noise a small model cannot
// reason about); the CLI exposes it as an advanced flag for scripts.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

// DefaultBaseURL is the local API server's default address
// (config.JsonApiListenAddr's conventional port).
const DefaultBaseURL = "http://127.0.0.1:31009"

// clientMaxAttempts bounds the retry loop: 1 try + 2 retries.
const clientMaxAttempts = 3

// clientMaxRetryAfter bounds how long the client honors a server's
// Retry-After before a retry: a call with no deadline of its own waits at
// most this long, and a longer Retry-After ends the retries with the
// server's refusal, which says when to try again.
const clientMaxRetryAfter = time.Minute

// Client speaks HTTP to the local API server.
type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
	// Backoff returns the sleep before retry attempt n (1-based). Tests
	// zero it. A refusal's Retry-After, when longer, is slept instead.
	Backoff func(attempt int) time.Duration
}

// NewClient builds a client for the local server.
func NewClient(baseURL, apiKey string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL: strings.TrimSuffix(baseURL, "/"),
		APIKey:  apiKey,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
		// 1s, 2s; a refusal's Retry-After is slept instead when longer
		// (retryWait): the write limit sends 2 s, a loading space 5 s
		Backoff: func(attempt int) time.Duration { return time.Duration(attempt) * time.Second },
	}
}

// apiRequest is one call to the server.
type apiRequest struct {
	method string
	path   string // already escaped, e.g. /v2/spaces/space1/search
	query  url.Values
	body   any
	// idempotencyKey marks a mutation: it is attached as Idempotency-Key
	// and the request becomes retryable (same body, same key → C8 replay).
	idempotencyKey string
	// ifMatch, when set, adds the If-Match precondition (CLI advanced flag).
	ifMatch string
	// rawBody is a pre-encoded JSON body (the full table's executor builds
	// its own); it takes precedence over body.
	rawBody []byte
	// headers are extra request headers (the full table's header
	// arguments), set after the ones above so a caller cannot unset them.
	headers http.Header
	// readOnly marks a request that changes nothing although its method
	// could (a search or a validation sent as POST).
	readOnly bool
}

// writes reports whether the request can change anything: a mutating
// method, not marked read-only, and not a dry run (?dry_run=true, the one
// spelling the server takes as one).
func (r apiRequest) writes() bool {
	switch r.method {
	case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
	default:
		return false
	}
	return !r.readOnly && r.query.Get("dry_run") != "true"
}

// RawRequest is one call to the server as the full tool table makes it:
// everything already on the wire's terms. Body, when set, is sent as
// application/json. IdempotencyKey marks a mutation and makes the request
// retryable under the same key (C8 replay).
type RawRequest struct {
	Method         string
	Path           string // already escaped
	Query          url.Values
	Headers        http.Header
	Body           []byte
	IdempotencyKey string
	// ReadOnly marks a request that changes nothing although its method
	// could (the tool is read-only).
	ReadOnly bool
}

// DoRaw runs a RawRequest under the client's retry policy and returns the
// status and body, whatever the status: the caller renders refusals.
func (c *Client) DoRaw(ctx context.Context, r RawRequest) (int, []byte, error) {
	return c.do(ctx, apiRequest{
		method:         r.Method,
		path:           r.Path,
		query:          r.Query,
		rawBody:        r.Body,
		idempotencyKey: r.IdempotencyKey,
		headers:        r.Headers,
		readOnly:       r.ReadOnly,
	})
}

// A write whose answer was lost may have reached Anytype, whose handler
// runs on: its outcome is unknown, and repeating it blindly can apply it
// twice (a second object, space or message). A check made at once can miss
// it (a new space reaches the lists a moment after its create returns), so
// a check that does not settle it is the user's to decide, not a reason to
// call again. A caller's own key replays the result only while Anytype
// holds it: in memory, for the last 1,024 keys, until it restarts.
const (
	msgWriteUnconfirmed      = "Anytype did not confirm this write: it may have been applied, or may still finish. Wait a few seconds, then check (read the target, or list what it would have made). If the check does not settle it, stop and tell the user rather than calling again."
	msgWriteUnconfirmedKeyed = "Anytype did not confirm this write: it may have been applied, or may still finish. Repeat the identical call with the same idempotency_key %q while Anytype still holds its result; after Anytype restarts, check the reaction first."
	msgNoAnswer              = "Anytype did not answer in time. Call again."
)

// NoAnswerError is a request whose outcome Anytype did not confirm: the
// call ended first (its deadline, its caller's cancellation, the HTTP
// client's timeout), or a write may have reached a handler and no whole
// 2xx receipt settled it since (see do). Its text says what that means for
// the caller, so a tool that wraps it keeps what it knows (the objects it
// wrote before) and adds only this request's uncertainty, and makes no
// zero-effect claim about it.
type NoAnswerError struct {
	// Write is an unconfirmed write: it may have been applied, or may yet
	// be.
	Write bool
	// RetryKey is the idempotency key the caller chose, if it chose one:
	// the identical call under it replays the result while Anytype holds it.
	RetryKey string
	Err      error
}

func (e *NoAnswerError) Error() string {
	switch {
	case e.Write && e.RetryKey != "":
		return fmt.Sprintf(msgWriteUnconfirmedKeyed, e.RetryKey)
	case e.Write:
		return msgWriteUnconfirmed
	}
	return msgNoAnswer
}

func (e *NoAnswerError) Unwrap() error { return e.Err }

// unconfirmedWrite reports whether err is a write whose outcome is unknown.
func unconfirmedWrite(err error) bool {
	var na *NoAnswerError
	return errors.As(err, &na) && na.Write
}

// notDispatched marks a transport error raised before the request could
// reach any handler.
type notDispatched struct{ err error }

func (e notDispatched) Error() string { return e.err.Error() }
func (e notDispatched) Unwrap() error { return e.err }

// NotDispatched marks err, returned by a RoundTripper, as raised before the
// request reached a handler, so the client knows nothing ran.
func NotDispatched(err error) error { return notDispatched{err} }

// dialFailed reports whether connecting failed: a dial error, whatever its
// cause, including a deadline.
func dialFailed(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// timedOut reports whether an attempt ended on a timeout of its own.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ue *url.Error
	return errors.As(err, &ue) && ue.Timeout()
}

// ToolError is a server-reported C6 error surfaced by a tool: the text is
// the server's own agent-tuned message plus its path-addressed issues.
type ToolError struct {
	Status int
	Code   string
	// Message and Issues are the server's C6 envelope; Text is their
	// rendering (renderErrorText), rewritten in place by the tool-vocabulary
	// pass (deRest) so an executor's edits to it survive.
	Message string
	Text    string
	Issues  []v2model.Issue
}

func (e *ToolError) Error() string { return e.Text }

// do executes one request with the retry policy: transport errors and
// 429/502/503/504 retry (mutations resend the same key + body); every other
// status returns immediately. When the attempts are exhausted on a
// retryable STATUS, the last (status, body) is returned so the server's C6
// message still reaches the caller — swallowing it would drop the steering
// exactly when the agent needs it most.
//
// A write follows one rule, erring on the safe side: once an attempt may
// have reached a handler (it sent bytes, or nothing proves it did not), the
// write is unconfirmed, a *NoAnswerError, unless a later attempt brings
// back a whole 2xx receipt (the write's own, or its idempotent replay). A
// later refusal, a dial failure or the call ending does not settle it. A
// server failure (a 5xx but 503) may have applied part of it, and a 2xx
// whose receipt is cut off or does not decode was applied, so both are
// unconfirmed too. Only a refusal of the first send, with nothing sent
// before it, says the write was not applied. Some cases where nothing ran
// still read as unconfirmed (a resend after a write of zero bytes, a
// followed redirect): the price of never calling an applied write
// unapplied.
func (c *Client) do(ctx context.Context, r apiRequest) (int, []byte, error) {
	write := r.writes()
	var last attempt
	// reached: an attempt may have reached a handler, and nothing since has
	// settled what it did
	reached := false
	for i := 1; i <= clientMaxAttempts; i++ {
		if i > 1 {
			wait, ok := c.retryWait(ctx, i-1, last.retryAfter)
			if !ok {
				// the server asks for a longer wait than the call has
				// left: its last answer stands
				break
			}
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
				}
				timer.Stop()
			}
		}
		if ctx.Err() != nil {
			break // the call ended before this attempt went out
		}
		last = c.once(ctx, r)
		reached = reached || last.resent
		switch {
		case last.err != nil:
			reached = reached || !last.unsent
		case last.status >= 200 && last.status <= 299:
			if !write || last.whole {
				return last.status, last.body, nil
			}
			// applied, its receipt lost; a retry under the same key can
			// bring back the replay
			reached = true
		case last.status == http.StatusTooManyRequests ||
			last.status == http.StatusServiceUnavailable:
			// refused before anything ran: the admission gate, an account
			// or a space not ready
		case last.status == http.StatusBadGateway ||
			last.status == http.StatusGatewayTimeout:
			// a gateway answering for a server that may have run it
			reached = true
		case write && (reached || last.status >= 500):
			return 0, nil, &NoAnswerError{Write: true}
		default:
			return last.status, last.body, nil
		}
	}
	cause := ctx.Err()
	if cause == nil {
		cause = last.err
	}
	switch {
	case reached && write:
		return 0, nil, &NoAnswerError{Write: true, Err: cause}
	case reached && (ctx.Err() != nil || timedOut(last.err)):
		// a read the call's end cut short
		return 0, nil, &NoAnswerError{Err: cause}
	case last.status != 0:
		return last.status, last.body, nil
	case last.err != nil && (last.connecting || !isContextError(last.err)):
		// nothing was sent; a connection that could not be had keeps its
		// diagnosis, a deadline included
		return 0, nil, fmt.Errorf("call %s %s: %w", r.method, r.path, last.err)
	}
	// the call ended before any attempt went out
	return 0, nil, &NoAnswerError{Err: cause}
}

// retryWait is the sleep before retry attempt n: the backoff, or the
// server's Retry-After from the last answer when that is longer. After an
// answer that carried a Retry-After, a wait the call cannot see out (past
// its deadline, or a Retry-After past clientMaxRetryAfter) is not slept: ok
// is false, no retry follows, and that answer stands. Without one, the
// backoff is slept as it always was, and the call's end cuts it short.
func (c *Client) retryWait(ctx context.Context, n int, retryAfter time.Duration) (wait time.Duration, ok bool) {
	if c.Backoff != nil {
		wait = c.Backoff(n)
	}
	if retryAfter <= 0 {
		return wait, true
	}
	if retryAfter > clientMaxRetryAfter {
		return 0, false
	}
	wait = max(wait, retryAfter)
	if deadline, has := ctx.Deadline(); has && time.Until(deadline) <= wait {
		return 0, false
	}
	return wait, true
}

// parseRetryAfter reads a Retry-After header in whole seconds. The HTTP-date
// form, which this server never sends, and anything unreadable count as
// none.
func parseRetryAfter(header http.Header) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header.Get("Retry-After")))
	if err != nil || seconds <= 0 {
		return 0
	}
	if limit := int(clientMaxRetryAfter / time.Second); seconds > limit {
		// past what the client waits for, without overflowing a Duration
		return clientMaxRetryAfter + time.Second
	}
	return time.Duration(seconds) * time.Second
}

// maxResponseBytes bounds one response body.
const maxResponseBytes = 32 << 20

// attempt is what one try of a request came to.
type attempt struct {
	status int
	body   []byte
	err    error
	// whole: a 2xx body arrived complete and, if not empty, is JSON
	whole bool
	// unsent: the try provably failed before any byte of the request could
	// reach a handler
	unsent bool
	// connecting: it failed without ever having a connection
	connecting bool
	// resent: the transport sent the request twice by itself, so the first
	// send may have reached a handler
	resent bool
	// retryAfter is the answer's Retry-After, zero when it carries none
	retryAfter time.Duration
}

func (c *Client) once(ctx context.Context, r apiRequest) attempt {
	target := c.BaseURL + r.path
	if len(r.query) > 0 {
		target += "?" + r.query.Encode()
	}
	var reader io.Reader
	hasBody := r.rawBody != nil || r.body != nil
	switch {
	case r.rawBody != nil:
		reader = bytes.NewReader(r.rawBody)
	case r.body != nil:
		payload, err := json.Marshal(r.body)
		if err != nil {
			return attempt{err: fmt.Errorf("encode request body: %w", err), unsent: true}
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, target, reader)
	if err != nil {
		return attempt{err: fmt.Errorf("build request: %w", err), unsent: true}
	}
	for name, values := range r.headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if r.idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", r.idempotencyKey)
	}
	if r.ifMatch != "" {
		req.Header.Set("If-Match", r.ifMatch)
	}
	// Go's socket transport reports when it has a connection: an error
	// before the first one left no byte of the request on the wire, though
	// Go can return it bare, with no dial error to recognize it by. A dial
	// error after one (Go redialling by itself after a send on a reused
	// connection broke) proves nothing. Go also resends, by itself and
	// once, a request carrying an Idempotency-Key when a reused connection
	// breaks under it: the first send may have reached a handler, and only
	// the resend's answer arrives. Another transport marks its own refusals
	// before dispatch (NotDispatched).
	var connected atomic.Bool
	var sends atomic.Int32
	traced := c.socketTransport()
	if traced {
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn:      func(httptrace.GotConnInfo) { connected.Store(true) },
			WroteRequest: func(httptrace.WroteRequestInfo) { sends.Add(1) },
		}))
	}
	resp, err := c.HTTP.Do(req)
	resent := sends.Load() > 1
	if err != nil {
		connecting := dialFailed(err)
		if traced {
			connecting = !connected.Load()
		}
		return attempt{err: err, unsent: connecting || errors.As(err, new(notDispatched)), connecting: connecting, resent: resent}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	cut := err != nil || len(body) > maxResponseBytes
	if len(body) > maxResponseBytes {
		body = body[:maxResponseBytes]
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		if err != nil {
			// a success whose receipt was cut off on the way
			return attempt{err: fmt.Errorf("read response: %w", err), resent: resent}
		}
		return attempt{status: resp.StatusCode, body: body, whole: !cut && (len(body) == 0 || json.Valid(body)), resent: resent}
	case cut:
		// the status arrived and its explanation did not
		return attempt{status: resp.StatusCode, body: refusalWithoutBody(resp.StatusCode), resent: resent, retryAfter: parseRetryAfter(resp.Header)}
	}
	return attempt{status: resp.StatusCode, body: body, resent: resent, retryAfter: parseRetryAfter(resp.Header)}
}

// socketTransport reports whether the client sends over Go's own socket
// transport, which reports when it has a connection.
func (c *Client) socketTransport() bool {
	switch c.HTTP.Transport.(type) {
	case nil, *http.Transport:
		return true
	}
	return false
}

// refusalWithoutBody stands in for the C6 envelope of a refusal whose
// status arrived and whose body did not, so the refusal is still rendered
// as one.
func refusalWithoutBody(status int) []byte {
	var message string
	switch {
	case status == http.StatusTooManyRequests:
		message = "Anytype refused this call before running it: too many calls at once (its explanation did not arrive). Try again in a moment."
	case status == http.StatusServiceUnavailable:
		message = "Anytype was not ready for this call and did not run it (its explanation did not arrive). Try again in a moment."
	case status >= 500:
		message = fmt.Sprintf("Anytype failed this call (HTTP %d), and its explanation did not arrive.", status)
	default:
		message = fmt.Sprintf("Anytype refused this call (HTTP %d), and its explanation did not arrive.", status)
	}
	body, err := json.Marshal(v2model.Error{Status: status, Message: message})
	if err != nil { // unreachable: an int and a string always encode
		return []byte(message)
	}
	return body
}

// decode runs a request and unmarshals a 2xx response into out (nil out
// skips decoding); non-2xx becomes a *ToolError carrying the server's text.
func (c *Client) decode(ctx context.Context, r apiRequest, out any) error {
	status, body, err := c.do(ctx, r)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return decodeAPIError(status, body)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		if r.writes() {
			// applied, with a receipt that does not decode: unconfirmed
			return &NoAnswerError{Write: true, Err: err}
		}
		return fmt.Errorf("decode response of %s %s: %w", r.method, r.path, err)
	}
	return nil
}

// raw runs a request and returns the raw 2xx body (document reads).
func (c *Client) raw(ctx context.Context, r apiRequest) ([]byte, error) {
	status, body, err := c.do(ctx, r)
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, decodeAPIError(status, body)
	}
	return body, nil
}

// decodeAPIError turns a C6 error body into a ToolError; a non-JSON body
// degrades to the raw text.
func decodeAPIError(status int, body []byte) error {
	var v2 v2model.Error
	if err := json.Unmarshal(body, &v2); err != nil || v2.Message == "" {
		return &ToolError{Status: status, Text: fmt.Sprintf("server answered %d: %s", status, strings.TrimSpace(string(body)))}
	}
	return &ToolError{Status: status, Code: v2.Code, Message: v2.Message, Text: renderErrorText(v2.Message, v2.Issues), Issues: v2.Issues}
}

// RenderErrorText renders a C6 envelope as the one-string error the tool
// surface serves: the message, then one indented line per issue with its
// path, message and hint. Exported for the full table's executor, which
// renders the same envelope with its own vocabulary.
func RenderErrorText(message string, issues []v2model.Issue) string {
	return renderErrorText(message, issues)
}

// renderErrorText renders a C6 envelope as the one-string error the tool
// surface serves: the message, then one indented line per issue with its
// path, message and hint.
func renderErrorText(message string, issues []v2model.Issue) string {
	var b strings.Builder
	b.WriteString(message)
	for _, issue := range issues {
		b.WriteString("\n  ")
		if issue.Path != "" {
			b.WriteString(issue.Path)
			b.WriteString(": ")
		}
		b.WriteString(issue.Message)
		if issue.Hint != "" {
			b.WriteString(" (")
			b.WriteString(issue.Hint)
			b.WriteString(")")
		}
	}
	return b.String()
}

// isAmbiguous reports whether an error is the server's 400 ambiguous_input
// — the trigger of the §7.4 ambiguity retry.
func isAmbiguous(err error) bool {
	var te *ToolError
	return errors.As(err, &te) && te.Code == v2model.CodeAmbiguousInput
}

// spacePath escapes one path segment.
func seg(s string) string { return url.PathEscape(s) }
