package anymetry

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/valyala/fastjson"
)

type Service interface {
	SendEvents(amplEvents []Event, info AppInfoProvider) error
}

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
	if err == nil {
		return resp.Body.Close()
	}

	return err
}
