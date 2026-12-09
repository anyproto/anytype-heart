package p2pstats

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fastjson"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
)

// day1 is a moment in the middle of a UTC day.
var day1 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// testRelays is the number of relays in the packaged list of the fixture.
const testRelays = 2

const testVersion = "desktop:0.50.0/middle:v0.45.0"

// testAppVersion is the app version as the process reports it: with the
// any-sync part, which is no part of what a window is collected with.
const testAppVersion = testVersion + "/any-sync:v0.13.11"

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakeTimers stands in for time.AfterFunc: a test fires a timer when it
// wants the deadline to pass.
type fakeTimers struct {
	mu     sync.Mutex
	timers []*fakeTimer
}

type fakeTimer struct {
	after   time.Duration
	f       func()
	stopped bool
}

func (t *fakeTimers) afterFunc(d time.Duration, f func()) func() {
	timer := &fakeTimer{after: d, f: f}
	t.mu.Lock()
	t.timers = append(t.timers, timer)
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		timer.stopped = true
		t.mu.Unlock()
	}
}

// fire runs the i-th timer that was set, also one that was stopped since: a
// timer that fires as it is stopped runs its function all the same.
func (t *fakeTimers) fire(i int) {
	t.mu.Lock()
	f := t.timers[i].f
	t.mu.Unlock()
	f()
}

func (t *fakeTimers) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.timers)
}

type fakeSender struct {
	mu        sync.Mutex
	enabled   bool
	version   string
	sent      []anymetry.Event
	envelopes []anymetry.Envelope
}

func (s *fakeSender) IsEnabled() bool         { return s.enabled }
func (s *fakeSender) GetAppVersion() string   { return s.version }
func (s *fakeSender) GetStartVersion() string { return "0.50.0" }
func (s *fakeSender) GetPlatform() string     { return "desktop" }
func (s *fakeSender) SendWithEnvelope(ev anymetry.Event, env anymetry.Envelope) {
	s.mu.Lock()
	s.sent = append(s.sent, ev)
	s.envelopes = append(s.envelopes, env)
	s.mu.Unlock()
}

func (s *fakeSender) events() []anymetry.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]anymetry.Event(nil), s.sent...)
}

func (s *fakeSender) sentEnvelopes() []anymetry.Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]anymetry.Envelope(nil), s.envelopes...)
}

// memStore keeps the stored document as its bytes, as the database does.
type memStore struct {
	mu      sync.Mutex
	data    []byte
	saves   int
	deletes int
	// beforeSave runs at the start of every Save, without the lock
	beforeSave func()
}

func (m *memStore) Load(context.Context) (*Window, bool, error) {
	m.mu.Lock()
	data := m.data
	m.mu.Unlock()
	if data == nil {
		return nil, false, nil
	}
	w, err := decodeWindow(data)
	if err != nil {
		return nil, true, err
	}
	return w, true, nil
}

func (m *memStore) Save(_ context.Context, w *Window) error {
	if m.beforeSave != nil {
		m.beforeSave()
	}
	data, err := encodeWindow(w)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.data = data
	m.saves++
	m.mu.Unlock()
	return nil
}

func (m *memStore) Delete(context.Context) error {
	m.mu.Lock()
	m.data = nil
	m.deletes++
	m.mu.Unlock()
	return nil
}

func (m *memStore) bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.data...)
}

func (m *memStore) stored(t *testing.T) *Window {
	t.Helper()
	w, found, err := m.Load(context.Background())
	require.NoError(t, err)
	require.True(t, found, "no window is stored")
	return w
}

type fixture struct {
	*Service
	clock  *fakeClock
	timers *fakeTimers
	sender *fakeSender
	store  *memStore
}

type fixtureOption func(fx *fixture)

func onMobile(fx *fixture)       { fx.mobile = true }
func withoutConsent(fx *fixture) { fx.sender.enabled = false }

func withStored(t *testing.T, w Window) fixtureOption {
	return func(fx *fixture) {
		data, err := encodeWindow(&w)
		require.NoError(t, err)
		fx.store.data = data
	}
}

// newFixture returns a collector that is running, with no writer goroutine:
// a test runs the checks itself, so nothing happens that it did not ask for.
func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	t.Helper()
	fx := &fixture{
		clock:  &fakeClock{now: day1},
		timers: &fakeTimers{},
		sender: &fakeSender{enabled: true, version: testAppVersion},
		store:  &memStore{},
	}
	fx.Service = &Service{
		Collector: newCollector(fx.clock.Now, fx.timers.afterFunc, false, testRelays),
		sender:    fx.sender,
		store:     fx.store,
		kickCh:    make(chan struct{}, 1),
		manual:    true,
	}
	for _, opt := range opts {
		opt(fx)
	}
	require.NoError(t, fx.Run(context.Background()))
	return fx
}

// counters is a copy of the open window's counters.
func (fx *fixture) counters() Counters {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.foldHotLocked()
	return fx.win.Counters
}

// sessionsOf is the count of sessions per outcome name, over every network.
func sessionsOf(c Counters) map[string]uint32 { return c.SessionOutcomes() }

// wire is the event as the backend gets it: the properties by key.
func wire(t *testing.T, ev anymetry.Event) map[string]*fastjson.Value {
	t.Helper()
	arena := &fastjson.Arena{}
	raw := (*fastjson.Value)(ev.MarshalFastJson(arena)).MarshalTo(nil)
	parsed, err := fastjson.ParseBytes(raw)
	require.NoError(t, err)
	require.Equal(t, eventType, string(parsed.GetStringBytes("event_type")))
	out := map[string]*fastjson.Value{}
	parsed.GetObject("event_properties").Visit(func(key []byte, v *fastjson.Value) {
		out[string(key)] = v
	})
	return out
}
