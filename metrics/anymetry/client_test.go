package anymetry

import (
	"io"
	"net/http"
	"net/http/httptest"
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
