package anymetry

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fastjson"
)

type testEvent struct {
	name      string
	timestamp int64 // 3 when zero
}

func (t testEvent) GetBackend() MetricsBackend {
	return 0
}

func (t testEvent) MarshalFastJson(arena *fastjson.Arena) JsonEvent {
	name := t.name
	if name == "" {
		name = "TestEvent"
	}
	event := arena.NewObject()
	event.Set("event_type", arena.NewString(name))
	return event
}

func (t testEvent) SetTimestamp() {}

func (t testEvent) GetTimestamp() int64 {
	if t.timestamp == 0 {
		return 3
	}
	return t.timestamp
}

var testEnvelope = Envelope{
	AppVersion:   "AppVersion",
	StartVersion: "StartVersion",
	DeviceId:     "DeviceId",
	Platform:     "Platform",
	UserId:       "UserId",
}

// request is one request the fake endpoint received.
type request struct {
	body            string
	contentType     string
	contentEncoding string
}

type fixture struct {
	*Client
	lock     sync.Mutex
	statuses []int
	requests []request
	// retryAfter, when set before the first request, is sent as the
	// Retry-After header of every answer
	retryAfter string
}

// newFixture starts a fake telemetry endpoint that answers the given statuses
// in order, then 200, and points a client built by New at it.
func newFixture(t *testing.T, statuses ...int) *fixture {
	fx := &fixture{statuses: statuses}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		assert.NoError(t, err)
		fx.lock.Lock()
		fx.requests = append(fx.requests, request{
			body:            string(body),
			contentType:     req.Header.Get("Content-Type"),
			contentEncoding: req.Header.Get("Content-Encoding"),
		})
		status := http.StatusOK
		if len(fx.statuses) > 0 {
			status = fx.statuses[0]
			fx.statuses = fx.statuses[1:]
		}
		fx.lock.Unlock()
		if fx.retryAfter != "" {
			rw.Header().Set("Retry-After", fx.retryAfter)
		}
		rw.WriteHeader(status)
		_, _ = rw.Write([]byte(`{"code":"answer"}`))
	}))
	t.Cleanup(server.Close)

	fx.Client = New(server.URL, "api_key").(*Client)
	return fx
}

func (fx *fixture) received() []request {
	fx.lock.Lock()
	defer fx.lock.Unlock()
	return append([]request(nil), fx.requests...)
}

func TestClient_SendEvents(t *testing.T) {
	t.Run("events without insert_id keep the pre-envelope wire format", func(t *testing.T) {
		// given
		fx := newFixture(t)
		events := []EnvelopedEvent{
			{Event: &testEvent{}, Envelope: testEnvelope},
			{Event: &testEvent{}, Envelope: testEnvelope},
		}
		// the bytes the pre-envelope client produced for the same input
		want := `{"api_key":"api_key","events":[` +
			`{"event_type":"TestEvent","app_version":"AppVersion","device_id":"DeviceId","platform":"Platform","start_version":"StartVersion","user_id":"UserId","time":3},` +
			`{"event_type":"TestEvent","app_version":"AppVersion","device_id":"DeviceId","platform":"Platform","start_version":"StartVersion","user_id":"UserId","time":3}]}`

		// when
		err := fx.SendEvents(events)

		// then
		require.NoError(t, err)
		requests := fx.received()
		require.Len(t, requests, 1)
		assert.Equal(t, want, requests[0].body)
	})

	t.Run("each event is serialised with its own envelope and insert_id", func(t *testing.T) {
		// given
		fx := newFixture(t)
		envelopeA := Envelope{AppVersion: "1.0.0", StartVersion: "1.0.0-start", DeviceId: "deviceA", Platform: "mac", UserId: "userA"}
		envelopeB := Envelope{AppVersion: "2.0.0", StartVersion: "2.0.0-start", DeviceId: "deviceB", Platform: "windows", UserId: "userB"}
		events := []EnvelopedEvent{
			{Event: &testEvent{name: "eventA"}, Envelope: envelopeA, InsertId: "7c1d2f04-3a6b-4e0f-9d1e-2b6f0a8c4e11"},
			{Event: &testEvent{name: "eventB"}, Envelope: envelopeB, InsertId: "0f9e8d7c-6b5a-4c3d-8e2f-1a0b9c8d7e6f"},
		}
		want := `{"api_key":"api_key","events":[` +
			`{"event_type":"eventA","app_version":"1.0.0","device_id":"deviceA","platform":"mac","start_version":"1.0.0-start","user_id":"userA","time":3,"insert_id":"7c1d2f04-3a6b-4e0f-9d1e-2b6f0a8c4e11"},` +
			`{"event_type":"eventB","app_version":"2.0.0","device_id":"deviceB","platform":"windows","start_version":"2.0.0-start","user_id":"userB","time":3,"insert_id":"0f9e8d7c-6b5a-4c3d-8e2f-1a0b9c8d7e6f"}]}`

		// when
		err := fx.SendEvents(events)

		// then
		require.NoError(t, err)
		requests := fx.received()
		require.Len(t, requests, 1)
		assert.Equal(t, want, requests[0].body)
	})

	t.Run("a timestamp above 2^31 milliseconds is serialised in full", func(t *testing.T) {
		// given
		fx := newFixture(t)
		const timestamp = int64(1796774400000) // 2026-12-09T00:00:00Z, far above 2^31
		want := "1796774400000"

		// when
		err := fx.SendEvents([]EnvelopedEvent{{Event: &testEvent{timestamp: timestamp}, Envelope: testEnvelope}})

		// then
		require.NoError(t, err)
		requests := fx.received()
		require.Len(t, requests, 1)
		parsed, err := fastjson.Parse(requests[0].body)
		require.NoError(t, err)
		assert.Equal(t, want, parsed.GetArray("events")[0].Get("time").String())
	})

	t.Run("request is plain JSON without Content-Encoding", func(t *testing.T) {
		// given
		fx := newFixture(t)
		type plainRequest struct {
			contentType     string
			contentEncoding string
			validJSON       bool
		}
		want := plainRequest{contentType: "application/json", contentEncoding: "", validJSON: true}

		// when
		err := fx.SendEvents([]EnvelopedEvent{{Event: &testEvent{}, Envelope: testEnvelope}})

		// then
		require.NoError(t, err)
		requests := fx.received()
		require.Len(t, requests, 1)
		got := plainRequest{
			contentType:     requests[0].contentType,
			contentEncoding: requests[0].contentEncoding,
			validJSON:       fastjson.Validate(requests[0].body) == nil,
		}
		assert.Equal(t, want, got)
	})
}

func TestClient_SendEventsStatus(t *testing.T) {
	type result struct {
		failed     bool
		permanent  bool
		statusCode int
	}
	for _, tc := range []struct {
		name   string
		status int
		want   result
	}{
		{name: "200 is delivered", status: http.StatusOK, want: result{}},
		{name: "204 is delivered", status: http.StatusNoContent, want: result{}},
		{name: "429 is retryable", status: http.StatusTooManyRequests, want: result{failed: true, statusCode: http.StatusTooManyRequests}},
		{name: "500 is retryable", status: http.StatusInternalServerError, want: result{failed: true, statusCode: http.StatusInternalServerError}},
		{name: "503 is retryable", status: http.StatusServiceUnavailable, want: result{failed: true, statusCode: http.StatusServiceUnavailable}},
		{name: "400 is permanent", status: http.StatusBadRequest, want: result{failed: true, permanent: true, statusCode: http.StatusBadRequest}},
		{name: "401 is permanent", status: http.StatusUnauthorized, want: result{failed: true, permanent: true, statusCode: http.StatusUnauthorized}},
		{name: "413 is permanent", status: http.StatusRequestEntityTooLarge, want: result{failed: true, permanent: true, statusCode: http.StatusRequestEntityTooLarge}},
		{name: "415 is permanent", status: http.StatusUnsupportedMediaType, want: result{failed: true, permanent: true, statusCode: http.StatusUnsupportedMediaType}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t, tc.status)

			// when
			err := fx.SendEvents([]EnvelopedEvent{{Event: &testEvent{}, Envelope: testEnvelope}})

			// then
			got := result{
				failed:    err != nil,
				permanent: errors.Is(err, ErrPermanent),
			}
			var statusErr *StatusError
			if errors.As(err, &statusErr) {
				got.statusCode = statusErr.StatusCode
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// trackingBody is a response body that records how much of it was read and
// whether it was closed.
type trackingBody struct {
	reader *strings.Reader
	closed bool
}

func (b *trackingBody) Read(p []byte) (int, error) {
	return b.reader.Read(p)
}

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestClient_SendEventsDrainsResponseBody(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			// given
			body := &trackingBody{reader: strings.NewReader(strings.Repeat("x", 4<<10))}
			client := New("http://telemetry.test", "api_key").(*Client)
			client.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: body, Header: http.Header{}, Request: req}, nil
			})}
			type drained struct {
				unread int
				closed bool
			}
			want := drained{unread: 0, closed: true}

			// when
			_ = client.SendEvents([]EnvelopedEvent{{Event: &testEvent{}, Envelope: testEnvelope}})

			// then
			assert.Equal(t, want, drained{unread: body.reader.Len(), closed: body.closed})
		})
	}
}

func TestClient_SendEventsTimeout(t *testing.T) {
	// given
	const proxyWait = 10 * time.Second // the proxy's wait for PostHog
	var deadline time.Time
	var hasDeadline bool
	client := New("http://telemetry.test", "api_key").(*Client)
	client.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deadline, hasDeadline = req.Context().Deadline()
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
	})}
	type timeout struct {
		hasDeadline     bool
		beyondProxyWait bool
	}
	want := timeout{hasDeadline: true, beyondProxyWait: true}

	// when
	start := time.Now()
	err := client.SendEvents([]EnvelopedEvent{{Event: &testEvent{}, Envelope: testEnvelope}})

	// then
	require.NoError(t, err)
	assert.Equal(t, want, timeout{hasDeadline: hasDeadline, beyondProxyWait: deadline.Sub(start) > proxyWait})
}

func TestClient_SendEventsRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   time.Duration
	}{
		{name: "429 carries the wait it asked for", status: http.StatusTooManyRequests, want: 2 * time.Minute},
		{name: "503 carries the wait it asked for", status: http.StatusServiceUnavailable, want: 2 * time.Minute},
		{name: "500 carries none", status: http.StatusInternalServerError, want: 0},
		{name: "400 carries none", status: http.StatusBadRequest, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t, tc.status)
			fx.retryAfter = "120"

			// when
			err := fx.SendEvents([]EnvelopedEvent{{Event: &testEvent{}, Envelope: testEnvelope}})

			// then
			var statusErr *StatusError
			require.ErrorAs(t, err, &statusErr)
			assert.Equal(t, tc.want, statusErr.RetryAfter)
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{value: "600", want: 10 * time.Minute},
		{value: " 30 ", want: 30 * time.Second},
		{value: now.Add(90 * time.Second).Format(http.TimeFormat), want: 90 * time.Second},
		{value: now.Add(-time.Minute).Format(http.TimeFormat), want: 0},
		{value: "99999999999999", want: maxRetryAfter},
		{value: "9223372036854775808", want: maxRetryAfter}, // past int64: still the cap, not none
		{value: "+86400", want: 0},                          // delay-seconds are digits only
		{value: "1e3", want: 0},
		{value: "0", want: 0},
		{value: "-5", want: 0},
		{value: "soon", want: 0},
		{value: "", want: 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			assert.Equal(t, tc.want, parseRetryAfter(tc.value, now))
		})
	}
}
