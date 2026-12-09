package anymetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/valyala/fastjson"
)

type Service interface {
	// SendEvents posts one batch. An error that matches ErrPermanent
	// (errors.Is) means the endpoint refused the batch for good and sending it
	// again cannot succeed; any other error is transient and the batch can be
	// retried.
	SendEvents(amplEvents []Event, info AppInfoProvider) error
}

// ErrPermanent marks a batch the endpoint refused with a status that a retry
// cannot fix (any non-2xx status other than 429 and 5xx).
var ErrPermanent = errors.New("telemetry batch rejected permanently")

// StatusError is a non-2xx answer from the telemetry endpoint. It carries
// only the status code, never the payload, so it is safe to log.
type StatusError struct {
	StatusCode int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("telemetry endpoint answered status %d", e.StatusCode)
}

// Retryable reports whether sending the same batch again can succeed: 429 and
// 5xx are transient, every other status is not.
func (e *StatusError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= http.StatusInternalServerError
}

// Is makes errors.Is(err, ErrPermanent) hold for the statuses a retry cannot fix.
func (e *StatusError) Is(target error) bool {
	return target == ErrPermanent && !e.Retryable()
}

// maxDrainBytes bounds how much of a response body is read before it is
// closed. Telemetry answers are tiny; a larger body is cut off.
const maxDrainBytes = 64 << 10

type Client struct {
	Service
	eventEndpoint string
	key           string
	client        *http.Client
	arenaPool     *fastjson.ArenaPool
}

type AppInfoProvider interface {
	GetAppVersion() string
	GetStartVersion() string
	GetDeviceId() string
	GetPlatform() string
	GetUserId() string
}

type Event interface {
	GetBackend() MetricsBackend
	MarshalFastJson(arena *fastjson.Arena) JsonEvent
	SetTimestamp()
	GetTimestamp() int64
}

type MetricsBackend int
type JsonEvent *fastjson.Value

// New client with API key. It always sends plain JSON: the endpoint rejects
// any Content-Encoding other than identity.
func New(eventEndpoint string, key string) Service {
	return &Client{
		eventEndpoint: eventEndpoint,
		key:           key,
		client:        &http.Client{},
		arenaPool:     &fastjson.ArenaPool{},
	}
}

func (c *Client) SendEvents(amplEvents []Event, info AppInfoProvider) error {
	if c.key == "" {
		return nil
	}
	if len(amplEvents) == 0 {
		return nil
	}
	arena := c.arenaPool.Get()
	appVersion := arena.NewString(info.GetAppVersion())
	deviceId := arena.NewString(info.GetDeviceId())
	platform := arena.NewString(info.GetPlatform())
	startVersion := arena.NewString(info.GetStartVersion())
	userId := arena.NewString(info.GetUserId())

	reqJSON := arena.NewObject()
	reqJSON.Set("api_key", arena.NewString(c.key))

	events := arena.NewArray()
	amIndex := 0
	for _, ev := range amplEvents {
		tryEvent := ev.MarshalFastJson(arena)
		if tryEvent == nil {
			continue
		}
		ampEvent := *tryEvent
		ampEvent.Set("app_version", appVersion)
		ampEvent.Set("device_id", deviceId)
		ampEvent.Set("platform", platform)
		ampEvent.Set("start_version", startVersion)
		ampEvent.Set("user_id", userId)
		ampEvent.Set("time", arena.NewNumberInt(int(ev.GetTimestamp())))

		events.SetArrayItem(amIndex, &ampEvent)
		amIndex++
	}

	if amIndex == 0 {
		return nil
	}

	reqJSON.Set("events", events)

	evJSON := reqJSON.MarshalTo(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer func() {
		cancel()
		// flush arena
		arena.Reset()
		c.arenaPool.Put(arena)
	}()

	req, err := http.NewRequestWithContext(ctx, "POST", c.eventEndpoint, bytes.NewReader(evJSON))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("post events: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("post events: %w", &StatusError{StatusCode: resp.StatusCode})
}

// drainAndClose reads what is left of a response body, up to maxDrainBytes,
// and closes it, so the connection can be reused. A close error is ignored:
// the status code has already decided the outcome.
func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrainBytes))
	_ = body.Close()
}
