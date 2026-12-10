package anymetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/valyala/fastjson"
)

type Service interface {
	// SendEvents posts one batch. An error that matches ErrPermanent
	// (errors.Is) means the endpoint refused the batch for good and sending it
	// again cannot succeed; any other error is transient and the batch can be
	// retried.
	SendEvents(events []EnvelopedEvent) error
}

// ErrPermanent marks a batch the endpoint refused with a status that a retry
// cannot fix (any non-2xx status other than 429 and 5xx).
var ErrPermanent = errors.New("telemetry batch rejected permanently")

// StatusError is a non-2xx answer from the telemetry endpoint. It carries
// only the status code and the wait the endpoint asked for, never the
// payload, so it is safe to log.
type StatusError struct {
	StatusCode int
	// RetryAfter is the wait a 429 or 503 answer asked for in its Retry-After
	// header, zero when it asked for none.
	RetryAfter time.Duration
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

// postTimeout bounds one POST of a batch. The receiving proxy waits up to 10 s
// for PostHog to accept a batch before it answers, so a shorter deadline
// would abandon batches the proxy was about to accept, and the retry would
// send them again.
const postTimeout = 15 * time.Second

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

// Envelope is the identity and version data serialized next to every event.
// It is captured when the event is queued, so an event keeps the values that
// were current then, even if the account or the app version changes before
// its batch is sent or retried.
type Envelope struct {
	AppVersion   string
	StartVersion string
	DeviceId     string
	Platform     string
	UserId       string
}

// EnvelopedEvent is an event paired with the data frozen when it was queued.
type EnvelopedEvent struct {
	Event    Event
	Envelope Envelope
	// InsertId is a random UUIDv4 generated when the event is queued and
	// serialized as the event's insert_id. Retries keep it, so the endpoint can
	// deduplicate an event that is sent again, even in a different batch. An
	// empty InsertId is not serialized.
	InsertId string
	// QueuedAt is when the event entered the queue. It is not serialized.
	QueuedAt time.Time
}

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

func (c *Client) SendEvents(events []EnvelopedEvent) error {
	if c.key == "" {
		return nil
	}
	if len(events) == 0 {
		return nil
	}
	arena := c.arenaPool.Get()

	reqJSON := arena.NewObject()
	reqJSON.Set("api_key", arena.NewString(c.key))

	jsonEvents := arena.NewArray()
	amIndex := 0
	for _, ev := range events {
		tryEvent := ev.Event.MarshalFastJson(arena)
		if tryEvent == nil {
			continue
		}
		ampEvent := *tryEvent
		ampEvent.Set("app_version", arena.NewString(ev.Envelope.AppVersion))
		ampEvent.Set("device_id", arena.NewString(ev.Envelope.DeviceId))
		ampEvent.Set("platform", arena.NewString(ev.Envelope.Platform))
		ampEvent.Set("start_version", arena.NewString(ev.Envelope.StartVersion))
		ampEvent.Set("user_id", arena.NewString(ev.Envelope.UserId))
		// Unix milliseconds need 64 bits: NewNumberInt would narrow them to
		// a 32-bit int on 32-bit targets (armeabi-v7a) and send 1970 dates.
		ampEvent.Set("time", arena.NewNumberString(strconv.FormatInt(ev.Event.GetTimestamp(), 10)))
		if ev.InsertId != "" {
			ampEvent.Set("insert_id", arena.NewString(ev.InsertId))
		}

		jsonEvents.SetArrayItem(amIndex, &ampEvent)
		amIndex++
	}

	if amIndex == 0 {
		return nil
	}

	reqJSON.Set("events", jsonEvents)

	evJSON := reqJSON.MarshalTo(nil)
	ctx, cancel := context.WithTimeout(context.Background(), postTimeout)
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
	statusErr := &StatusError{StatusCode: resp.StatusCode}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		statusErr.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return fmt.Errorf("post events: %w", statusErr)
}

// maxRetryAfter bounds the wait a Retry-After header can ask for, so an
// absurd value can't overflow a duration.
const maxRetryAfter = 7 * 24 * time.Hour

// parseRetryAfter reads a Retry-After header: delay seconds (digits only, as
// RFC 9110 defines them) or an HTTP date. It returns zero for a missing,
// malformed or past value, and maxRetryAfter for one beyond it, however long.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if isDigits(value) {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(maxRetryAfter/time.Second) {
			// all digits, so the only error is a value past uint64
			return maxRetryAfter
		}
		return time.Duration(seconds) * time.Second
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	wait := at.Sub(now)
	if wait <= 0 {
		return 0
	}
	if wait > maxRetryAfter {
		return maxRetryAfter
	}
	return wait
}

// drainAndClose reads what is left of a response body, up to maxDrainBytes,
// and closes it, so the connection can be reused. A close error is ignored:
// the status code has already decided the outcome.
func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrainBytes)) //nolint:errcheck // Draining is best effort.
	_ = body.Close()
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
