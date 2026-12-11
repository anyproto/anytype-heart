package metrics

import (
	"context"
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

// timestamped is the timestamp part of the test events.
type timestamped struct {
	time int64
}

func (b *timestamped) SetTimestamp() {
	b.time = time.Now().UnixMilli()
}

func (b *timestamped) GetTimestamp() int64 {
	return b.time
}

// eventObject is a test event's JSON: its type and empty properties.
func eventObject(arena *fastjson.Arena, eventType string) *fastjson.Value {
	event := arena.NewObject()
	event.Set("event_type", arena.NewString(eventType))
	event.Set("event_properties", arena.NewObject())
	return event
}

type namedEvent struct {
	timestamped
	name string
}

func (e *namedEvent) GetBackend() anymetry.MetricsBackend {
	return inhouse
}

func (e *namedEvent) MarshalFastJson(arena *fastjson.Arena) anymetry.JsonEvent {
	return eventObject(arena, e.name)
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
	// onRequest, when set before the first request, runs for request n
	// (counted from 0) before it is answered
	onRequest func(n int)
	// fallback, when set before the first request, answers the requests
	// after the queued statuses instead of 200
	fallback int
	// retryAfter, when set before the first request, is sent as the
	// Retry-After header of every non-2xx answer
	retryAfter string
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
		n := len(srv.batches)
		srv.batches = append(srv.batches, batch)
		srv.insertIds = append(srv.insertIds, insertIds)
		status := http.StatusOK
		if srv.fallback != 0 {
			status = srv.fallback
		}
		if len(srv.statuses) > 0 {
			status = srv.statuses[0]
			srv.statuses = srv.statuses[1:]
		}
		srv.lock.Unlock()
		if srv.onRequest != nil {
			srv.onRequest(n)
		}
		if srv.retryAfter != "" && (status < 200 || status > 299) {
			rw.Header().Set("Retry-After", srv.retryAfter)
		}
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

// setBatcher installs a run with the given queue and no worker, so the test
// drives the sending rounds itself.
func (c *client) setBatcher(batcher *mb.MB[anymetry.EnvelopedEvent]) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	close(done)
	c.lock.Lock()
	defer c.lock.Unlock()
	c.run = &run{ctx: ctx, cancel: cancel, batcher: batcher, done: done}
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
	c.setBatcher(mb.New[anymetry.EnvelopedEvent](0))
	return &fixture{
		service: s,
		client:  c,
		server:  server,
	}
}

// switchTo makes the service report the given identity and versions, as an
// account switch or an upgrade does.
func (fx *fixture) switchTo(envelope anymetry.Envelope) {
	fx.SetAppVersion(envelope.AppVersion)
	fx.SetStartVersion(envelope.StartVersion)
	fx.SetPlatform(envelope.Platform)
	fx.SetIdentity(envelope.UserId, envelope.DeviceId)
}

// flush runs one round of the batch worker: everything queued goes out as one batch.
func (fx *fixture) flush() error {
	batcher := fx.client.getBatcher()
	return fx.client.sendNextBatch(batcher, batcher.GetAll())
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

func TestService_RestartAfterFailedStart(t *testing.T) {
	// given: run 1's worker is in the middle of a POST when its start fails
	// and a new Run begins
	fx := newFixture(t, http.StatusServiceUnavailable)
	fx.switchTo(envelopeA)
	entered := make(chan struct{})
	release := make(chan struct{})
	fx.server.onRequest = func(n int) {
		if n == 0 {
			close(entered)
			<-release
		}
	}
	fx.Run()
	run1 := fx.client.currentRun()
	for i := 0; i < sendingQueueLimitMin; i++ {
		fx.Send(&namedEvent{name: "run 1"})
	}
	waitFor(t, entered, "run 1's worker to post its batch")
	fx.Close()
	fx.Run()
	run2 := fx.client.currentRun()
	t.Cleanup(func() {
		fx.Close()
		<-run2.done
	})
	want := []string{"run 2"}

	// when: run 1's POST fails after the restart, and its worker winds down
	close(release)
	waitFor(t, run1.done, "run 1's worker to exit")
	fx.Send(&namedEvent{name: "run 2"})

	// then: run 2's queue is open and holds only its own event
	var got []string
	for _, ev := range run2.batcher.GetAll() {
		got = append(got, ev.Event.(*namedEvent).name)
	}
	assert.Equal(t, want, got)
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestService_SendWithEnvelope(t *testing.T) {
	t.Run("the event keeps the given envelope, not the process identity", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.switchTo(envelopeA)
		want := [][]sentEvent{{
			{EventType: "own account", Properties: "{}", Envelope: envelopeB},
			{EventType: "process identity", Properties: "{}", Envelope: envelopeA},
		}}

		// when
		fx.SendWithEnvelope(&namedEvent{name: "own account"}, envelopeB)
		fx.Send(&namedEvent{name: "process identity"})
		err := fx.flush()

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.server.received())
		assert.Equal(t, envelopeA.UserId, fx.GetUserId(), "the process identity is unchanged")
	})

	t.Run("nothing is queued while telemetry is disabled", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.SetEnabled(false)

		// when
		fx.SendWithEnvelope(&namedEvent{name: "own account"}, envelopeB)

		// then
		assert.Equal(t, 0, fx.client.getBatcher().Len())
	})
}

func TestService_IdentityChangesAtOnce(t *testing.T) {
	// given: events captured while the identity is set and cleared over and
	// over, as account starts and stops do
	const flips = 20000
	s := NewService().(*service)
	stop := make(chan struct{})
	mixed := make(chan int, 1)
	go func() {
		n := 0
		defer func() { mixed <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			s.lock.RLock()
			envelope := s.envelopeLocked() // what Send captures
			s.lock.RUnlock()
			if (envelope.UserId == "") != (envelope.DeviceId == "") {
				n++
			}
		}
	}()
	want := 0

	// when
	for i := 0; i < flips; i++ {
		s.SetIdentity("userA", "deviceA")
		s.ClearIdentity()
	}
	close(stop)

	// then: no capture has one ID without the other
	assert.Equal(t, want, <-mixed)
}
