package anymetry

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fastjson"
)

type testEvent struct{}

func (t testEvent) GetBackend() MetricsBackend {
	return 0
}

func (t testEvent) MarshalFastJson(arena *fastjson.Arena) JsonEvent {
	event := arena.NewObject()
	event.Set("event_type", arena.NewString("TestEvent"))
	return event
}

func (t testEvent) SetTimestamp() {}

func (t testEvent) GetTimestamp() int64 {
	return 3
}

type testAppInfoProvider struct {
}

func (t testAppInfoProvider) GetAppVersion() string {
	return "AppVersion"
}

func (t testAppInfoProvider) GetStartVersion() string {
	return "StartVersion"
}

func (t testAppInfoProvider) GetDeviceId() string {
	return "DeviceId"
}

func (t testAppInfoProvider) GetPlatform() string {
	return "Platform"
}

func (t testAppInfoProvider) GetUserId() string {
	return "UserId"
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
	t.Run("wire format", func(t *testing.T) {
		// given
		fx := newFixture(t)
		want := `{"api_key":"api_key","events":[` +
			`{"event_type":"TestEvent","app_version":"AppVersion","device_id":"DeviceId","platform":"Platform","start_version":"StartVersion","user_id":"UserId","time":3},` +
			`{"event_type":"TestEvent","app_version":"AppVersion","device_id":"DeviceId","platform":"Platform","start_version":"StartVersion","user_id":"UserId","time":3}]}`

		// when
		err := fx.SendEvents([]Event{&testEvent{}, &testEvent{}}, &testAppInfoProvider{})

		// then
		require.NoError(t, err)
		requests := fx.received()
		require.Len(t, requests, 1)
		assert.Equal(t, want, requests[0].body)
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
		err := fx.SendEvents([]Event{&testEvent{}}, &testAppInfoProvider{})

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
			err := fx.SendEvents([]Event{&testEvent{}}, &testAppInfoProvider{})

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
			_ = client.SendEvents([]Event{&testEvent{}}, &testAppInfoProvider{})

			// then
			assert.Equal(t, want, drained{unread: body.reader.Len(), closed: body.closed})
		})
	}
}
