package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/cheggaaa/mb/v3"
	"github.com/stretchr/testify/assert"
	"github.com/valyala/fastjson"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

type namedEvent struct {
	baseInfo
	name string
}

func (e *namedEvent) GetBackend() anymetry.MetricsBackend {
	return inhouse
}

func (e *namedEvent) MarshalFastJson(arena *fastjson.Arena) anymetry.JsonEvent {
	event, _ := setupProperties(arena, e.name)
	return event
}

// sentEvent is one event as the telemetry endpoint received it.
type sentEvent struct {
	EventType  string
	Properties string
}

// telemetryServer is a fake telemetry endpoint. It answers the queued statuses
// in order, then 200, and records every batch it receives.
type telemetryServer struct {
	*httptest.Server
	lock     sync.Mutex
	statuses []int
	batches  [][]sentEvent
}

func newTelemetryServer(t *testing.T, statuses ...int) *telemetryServer {
	srv := &telemetryServer{statuses: statuses}
	srv.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		assert.NoError(t, err)
		parsed, err := fastjson.ParseBytes(body)
		assert.NoError(t, err)
		var batch []sentEvent
		if parsed != nil {
			for _, ev := range parsed.GetArray("events") {
				batch = append(batch, sentEvent{
					EventType:  string(ev.GetStringBytes("event_type")),
					Properties: ev.Get("event_properties").String(),
				})
			}
		}

		srv.lock.Lock()
		srv.batches = append(srv.batches, batch)
		status := http.StatusOK
		if len(srv.statuses) > 0 {
			status = srv.statuses[0]
			srv.statuses = srv.statuses[1:]
		}
		srv.lock.Unlock()
		rw.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// received returns every batch the endpoint got, one entry per request.
func (s *telemetryServer) received() [][]sentEvent {
	s.lock.Lock()
	defer s.lock.Unlock()
	return append([][]sentEvent(nil), s.batches...)
}

type fixture struct {
	*service
	client *client
	server *telemetryServer
}

// newFixture builds an enabled metrics service whose client posts to a fake
// endpoint answering the given statuses. No worker goroutines run: the test
// drives sending rounds itself.
func newFixture(t *testing.T, statuses ...int) *fixture {
	server := newTelemetryServer(t, statuses...)
	s := NewService().(*service)
	s.SetEnabled(true)
	c := s.clients[inhouse]
	c.telemetry = anymetry.New(server.URL, "api_key")
	c.setBatcher(mb.New[anymetry.Event](0))
	return &fixture{
		service: s,
		client:  c,
		server:  server,
	}
}

// flush runs one round of the batch worker: everything queued goes out as one batch.
func (fx *fixture) flush() error {
	batcher := fx.client.getBatcher()
	return fx.client.sendNextBatch(fx.service, batcher, batcher.GetAll())
}

func TestService_IsEnabled(t *testing.T) {
	// given
	s := NewService()
	want := []bool{false, true, false}

	// when
	got := []bool{s.IsEnabled()}
	s.SetEnabled(true)
	got = append(got, s.IsEnabled())
	s.SetEnabled(false)
	got = append(got, s.IsEnabled())

	// then
	assert.Equal(t, want, got)
}
