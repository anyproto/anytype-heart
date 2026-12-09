package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/cheggaaa/mb/v3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fastjson"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

var (
	envelopeA = anymetry.Envelope{
		AppVersion:   "0.50.0",
		StartVersion: "0.50.0-start",
		DeviceId:     "deviceA",
		Platform:     "mac",
		UserId:       "userA",
	}
	envelopeB = anymetry.Envelope{
		AppVersion:   "0.51.0",
		StartVersion: "0.51.0-start",
		DeviceId:     "deviceB",
		Platform:     "windows",
		UserId:       "userB",
	}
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
	Envelope   anymetry.Envelope
}

// telemetryServer is a fake telemetry endpoint. It answers the queued statuses
// in order, then 200, and records every batch it receives. Insert ids are
// random, so they are kept apart from the events.
type telemetryServer struct {
	*httptest.Server
	lock      sync.Mutex
	statuses  []int
	batches   [][]sentEvent
	insertIds [][]string
}

func newTelemetryServer(t *testing.T, statuses ...int) *telemetryServer {
	srv := &telemetryServer{statuses: statuses}
	srv.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		assert.NoError(t, err)
		parsed, err := fastjson.ParseBytes(body)
		assert.NoError(t, err)
		var (
			batch     []sentEvent
			insertIds []string
		)
		if parsed != nil {
			for _, ev := range parsed.GetArray("events") {
				insertIds = append(insertIds, string(ev.GetStringBytes("insert_id")))
				batch = append(batch, sentEvent{
					EventType:  string(ev.GetStringBytes("event_type")),
					Properties: ev.Get("event_properties").String(),
					Envelope: anymetry.Envelope{
						AppVersion:   string(ev.GetStringBytes("app_version")),
						StartVersion: string(ev.GetStringBytes("start_version")),
						DeviceId:     string(ev.GetStringBytes("device_id")),
						Platform:     string(ev.GetStringBytes("platform")),
						UserId:       string(ev.GetStringBytes("user_id")),
					},
				})
			}
		}

		srv.lock.Lock()
		srv.batches = append(srv.batches, batch)
		srv.insertIds = append(srv.insertIds, insertIds)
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

// receivedInsertIds returns the insert_id of every event, one entry per request.
func (s *telemetryServer) receivedInsertIds() [][]string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return append([][]string(nil), s.insertIds...)
}

// fakeClock is the clock of the pending events in tests.
type fakeClock struct {
	lock sync.Mutex
	now  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.now = c.now.Add(d)
}

type fixture struct {
	*service
	client *client
	server *telemetryServer
	clock  *fakeClock
}

// newFixture builds an enabled metrics service whose client posts to a fake
// endpoint answering the given statuses. No worker goroutines run: the test
// drives aggregation, sending rounds and the pending timeout itself.
func newFixture(t *testing.T, statuses ...int) *fixture {
	server := newTelemetryServer(t, statuses...)
	clock := &fakeClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	s := NewService().(*service)
	s.SetEnabled(true)
	c := s.clients[inhouse]
	c.telemetry = anymetry.New(server.URL, "api_key")
	c.setBatcher(mb.New[anymetry.EnvelopedEvent](0))
	c.pending.now = clock.Now
	return &fixture{
		service: s,
		client:  c,
		server:  server,
		clock:   clock,
	}
}

// switchTo makes the service report the given identity and versions, as an
// account switch or an upgrade does.
func (fx *fixture) switchTo(envelope anymetry.Envelope) {
	fx.SetAppVersion(envelope.AppVersion)
	fx.SetStartVersion(envelope.StartVersion)
	fx.SetDeviceId(envelope.DeviceId)
	fx.SetPlatform(envelope.Platform)
	fx.SetUserId(envelope.UserId)
}

// flush runs one round of the batch worker: everything queued goes out as one batch.
func (fx *fixture) flush() error {
	batcher := fx.client.getBatcher()
	return fx.client.sendNextBatch(batcher, batcher.GetAll())
}

// recordSampled hands every waiting sampled event to the aggregator, as the
// aggregation loop does, then records the aggregates into the batch, as its
// ticker does.
func (fx *fixture) recordSampled() {
	for {
		select {
		case ev := <-fx.client.aggregatableChan:
			fx.client.aggregate(ev)
		default:
			fx.client.recordAggregatedData()
			return
		}
	}
}

func TestService_EnvelopeFrozenAtEnqueue(t *testing.T) {
	t.Run("event queued before an identity switch keeps its envelope across a failed send and a retry", func(t *testing.T) {
		// given
		fx := newFixture(t, http.StatusServiceUnavailable)
		fx.switchTo(envelopeA)
		fx.Send(&namedEvent{name: "queued under A"})
		fx.switchTo(envelopeB)
		queuedUnderA := sentEvent{EventType: "queued under A", Properties: "{}", Envelope: envelopeA}
		queuedUnderB := sentEvent{EventType: "queued under B", Properties: "{}", Envelope: envelopeB}
		want := [][]sentEvent{
			{queuedUnderA},               // the failed send
			{queuedUnderA, queuedUnderB}, // the retry, with an event queued after the switch
		}

		// when
		errFailed := fx.flush()
		fx.Send(&namedEvent{name: "queued under B"})
		errRetry := fx.flush()

		// then
		require.Error(t, errFailed)
		require.NoError(t, errRetry)
		assert.Equal(t, want, fx.server.received())
	})

	t.Run("sampled events captured under different envelopes are never merged", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.switchTo(envelopeA)
		fx.SendSampled(&ChangeEvent{ChangeName: "blockCreate", SbType: "Page", Count: 1})
		fx.SendSampled(&ChangeEvent{ChangeName: "blockCreate", SbType: "Page", Count: 1})
		fx.switchTo(envelopeB)
		fx.SendSampled(&ChangeEvent{ChangeName: "blockCreate", SbType: "Page", Count: 1})
		want := []sentEvent{
			{EventType: "ChangeEvent", Properties: `{"changeName":"blockCreate","sbType":"Page","count":2}`, Envelope: envelopeA},
			{EventType: "ChangeEvent", Properties: `{"changeName":"blockCreate","sbType":"Page","count":1}`, Envelope: envelopeB},
		}

		// when
		fx.recordSampled()
		err := fx.flush()

		// then
		require.NoError(t, err)
		batches := fx.server.received()
		require.Len(t, batches, 1)
		assert.ElementsMatch(t, want, batches[0])
	})
}

func TestService_InsertId(t *testing.T) {
	t.Run("a requeued event keeps its insert_id and two events get different ones", func(t *testing.T) {
		// given
		fx := newFixture(t, http.StatusServiceUnavailable)
		fx.switchTo(envelopeA)
		fx.Send(&namedEvent{name: "first"})
		fx.Send(&namedEvent{name: "second"})

		// when
		errFailed := fx.flush()
		errRetry := fx.flush()

		// then
		require.Error(t, errFailed)
		require.NoError(t, errRetry)
		ids := fx.server.receivedInsertIds()
		require.Len(t, ids, 2)
		require.Len(t, ids[0], 2)
		assert.Equal(t, ids[0], ids[1], "the retry must resend the insert ids of the failed send")
		assert.NotEqual(t, ids[0][0], ids[0][1], "two events must not share an insert id")
		for _, id := range ids[0] {
			parsed, err := uuid.Parse(id)
			require.NoError(t, err)
			assert.Equal(t, uuid.Version(4), parsed.Version())
		}
	})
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
