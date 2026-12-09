package metrics

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/cheggaaa/mb/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fastjson"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
	"github.com/anyproto/anytype-heart/metrics/anymetry/mock_anymetry"
)

type testEvent struct {
	timestamped
}

func (t *testEvent) GetBackend() anymetry.MetricsBackend {
	return inhouse
}

func (t *testEvent) MarshalFastJson(arena *fastjson.Arena) anymetry.JsonEvent {
	return eventObject(arena, "TestEvent")
}

func TestClient_SendEvents(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	telemetry := &mock_anymetry.MockService{}
	mutex := sync.Mutex{}
	var events []anymetry.EnvelopedEvent
	telemetry.On("SendEvents", mock.Anything).
		Return(nil).
		Run(func(args mock.Arguments) {
			mutex.Lock()
			events = args.Get(0).([]anymetry.EnvelopedEvent)
			mutex.Unlock()
		})

	c := &client{
		ctx:       ctx,
		cancel:    cancel,
		batcher:   mb.New[anymetry.EnvelopedEvent](0),
		telemetry: telemetry,
	}

	sendingQueueLimitMin = 2
	go c.startSendingBatchMessages()

	c.send(&testEvent{}, envelopeA)
	time.Sleep(100 * time.Millisecond)

	require.Equal(t, 1, c.batcher.Len())
	telemetry.AssertNotCalled(t, "SendEvents", mock.Anything)

	c.send(&testEvent{}, envelopeA)
	time.Sleep(100 * time.Millisecond)

	mutex.Lock()
	require.Equal(t, 0, c.batcher.Len())
	require.Equal(t, 2, len(events))
	mutex.Unlock()

	require.True(t, events[0].Event.GetTimestamp() > 0)
	telemetry.AssertCalled(t, "SendEvents", mock.Anything)
}

func TestClient_SendNextBatchStatus(t *testing.T) {
	type outcome struct {
		firstSendErr string // "", "retryable" or "permanent"
		queuedAfter  int    // events left in the batcher after the first send
		batches      [][]sentEvent
	}
	errorKind := func(err error) string {
		switch {
		case err == nil:
			return ""
		case errors.Is(err, anymetry.ErrPermanent):
			return "permanent"
		default:
			return "retryable"
		}
	}
	event := sentEvent{EventType: "TestEvent", Properties: "{}", Envelope: envelopeA}

	for _, tc := range []struct {
		name   string
		status int
		want   outcome
	}{
		{
			name:   "200 is delivered",
			status: http.StatusOK,
			want:   outcome{batches: [][]sentEvent{{event}}},
		},
		{
			name:   "202 is delivered",
			status: http.StatusAccepted,
			want:   outcome{batches: [][]sentEvent{{event}}},
		},
		{
			name:   "429 is requeued and retried",
			status: http.StatusTooManyRequests,
			want:   outcome{firstSendErr: "retryable", queuedAfter: 1, batches: [][]sentEvent{{event}, {event}}},
		},
		{
			name:   "503 is requeued and retried",
			status: http.StatusServiceUnavailable,
			want:   outcome{firstSendErr: "retryable", queuedAfter: 1, batches: [][]sentEvent{{event}, {event}}},
		},
		{
			name:   "400 is dropped and not retried",
			status: http.StatusBadRequest,
			want:   outcome{firstSendErr: "permanent", batches: [][]sentEvent{{event}}},
		},
		{
			name:   "413 is dropped and not retried",
			status: http.StatusRequestEntityTooLarge,
			want:   outcome{firstSendErr: "permanent", batches: [][]sentEvent{{event}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t, tc.status)
			fx.switchTo(envelopeA)
			fx.Send(&namedEvent{name: "TestEvent"})

			// when
			firstErr := fx.flush()
			queuedAfter := fx.client.getBatcher().Len()
			retryErr := fx.flush()

			// then
			require.NoError(t, retryErr)
			got := outcome{
				firstSendErr: errorKind(firstErr),
				queuedAfter:  queuedAfter,
				batches:      fx.server.received(),
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClient_RequeueWhatFits(t *testing.T) {
	// given: the worker took a full queue's worth as a batch, and one event
	// arrived during the POST, which then failed transiently
	fx := newFixture(t, http.StatusServiceUnavailable)
	fx.client.setBatcher(mb.New[anymetry.EnvelopedEvent](3))
	fx.switchTo(envelopeA)
	fx.Send(&namedEvent{name: "first"})
	fx.Send(&namedEvent{name: "second"})
	fx.Send(&namedEvent{name: "third"})
	batcher := fx.client.getBatcher()
	batch := batcher.GetAll()
	fx.Send(&namedEvent{name: "arrived during the POST"})
	want := []string{"arrived during the POST", "first", "second"}

	// when
	err := fx.client.sendNextBatch(batcher, batch)

	// then
	require.Error(t, err)
	var got []string
	for _, ev := range batcher.GetAll() {
		got = append(got, ev.Event.(*namedEvent).name)
	}
	assert.Equal(t, want, got)
}
