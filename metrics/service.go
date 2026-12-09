// Package metrics used to record technical metrics, e.g. app start
package metrics

import (
	"sync"
	"time"

	"github.com/anyproto/anytype-heart/metrics/anymetry"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

var (
	Service          = NewService()
	clientMetricsLog = logging.Logger("service-metrics")
	maxTimeout       = 30 * time.Second
	eventsLimit      = 1000 // throttle
)

// First constants must repeat syncstatus.SyncStatus constants for
// avoiding inconsistency with data stored in filestore
const (
	inhouse anymetry.MetricsBackend = iota
)

const inHouseEndpoint = "https://telemetry.anytype.io/2/httpapi"

type MetricsService interface {
	InitWithKeys(inHouseKey string)
	SetAppVersion(path string)
	SetStartVersion(v string)
	SetPlatform(p string)
	// SetIdentity sets the account and the device the process serves. Both
	// change under one lock, so no event captures one without the other.
	SetIdentity(userId, deviceId string)
	// ClearIdentity drops the account and the device at once.
	ClearIdentity()
	Send(ev anymetry.Event)
	// SendWithEnvelope queues ev with env as its envelope instead of the
	// process identity that Send captures. It is for events that belong to
	// one account, such as the daily window an account's own collector
	// sends, which must keep that account's identity whatever account the
	// process serves at that moment. Like Send, it never blocks.
	SendWithEnvelope(ev anymetry.Event, env anymetry.Envelope)
	SetEnabled(isEnabled bool)
	IsEnabled() bool

	Run()
	Close()
	anymetry.AppInfoProvider
}

type service struct {
	startOnce      *sync.Once
	lock           sync.RWMutex
	appVersion     string
	startVersion   string
	userId         string
	deviceId       string
	platform       string
	clients        [1]*client
	alreadyRunning bool
	isEnabled      bool
}

func (s *service) SetEnabled(isEnabled bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.isEnabled = isEnabled
}

func (s *service) IsEnabled() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.isEnabled
}

// envelopeLocked captures the envelope an event is sent with. It is called
// when the event enters the pipeline, so a later account switch or version
// change doesn't rewrite events that are already queued. The caller holds
// s.lock, which makes the five values one consistent snapshot.
func (s *service) envelopeLocked() anymetry.Envelope {
	return anymetry.Envelope{
		AppVersion:   s.appVersion,
		StartVersion: s.startVersion,
		DeviceId:     s.deviceId,
		Platform:     s.platform,
		UserId:       s.userId,
	}
}

func NewService() MetricsService {
	return &service{
		startOnce: &sync.Once{},
		clients: [1]*client{
			inhouse: {},
		},
	}
}

func (s *service) InitWithKeys(inHouseKey string) {
	s.startOnce.Do(func() {
		s.lock.Lock()
		defer s.lock.Unlock()
		s.clients[inhouse].telemetry = anymetry.New(inHouseEndpoint, inHouseKey)
	})
}

func (s *service) SetIdentity(userId, deviceId string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.userId = userId
	s.deviceId = deviceId
}

func (s *service) ClearIdentity() {
	s.SetIdentity("", "")
}

func (s *service) GetDeviceId() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.deviceId
}

func (s *service) SetPlatform(p string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.platform = p
}

func (s *service) GetPlatform() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.platform
}

func (s *service) GetUserId() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.userId
}

func (s *service) SetAppVersion(version string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.appVersion = version
}

func (s *service) GetAppVersion() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.appVersion
}

// SetStartVersion We historically had that field for the version of the service
func (s *service) SetStartVersion(version string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.startVersion = version
}

func (s *service) GetStartVersion() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.startVersion
}

func (s *service) Run() {
	s.lock.Lock()
	defer s.lock.Unlock()
	if !s.isEnabled {
		return
	}
	if s.alreadyRunning {
		return
	}
	s.alreadyRunning = true

	for _, c := range s.clients {
		c.start()
	}
}

func (s *service) Close() {
	s.lock.Lock()
	defer s.lock.Unlock()
	if !s.isEnabled {
		return
	}
	for _, c := range s.clients {
		c.Close()
	}
	s.alreadyRunning = false
}

func (s *service) Send(ev anymetry.Event) {
	s.lock.RLock()
	if !s.isEnabled {
		s.lock.RUnlock()
		return
	}
	if ev == nil {
		s.lock.RUnlock()
		return
	}
	backend := s.getBackend(ev.GetBackend())
	envelope := s.envelopeLocked()
	s.lock.RUnlock()

	backend.send(ev, envelope)
}

func (s *service) SendWithEnvelope(ev anymetry.Event, env anymetry.Envelope) {
	s.lock.RLock()
	if !s.isEnabled || ev == nil {
		s.lock.RUnlock()
		return
	}
	backend := s.getBackend(ev.GetBackend())
	s.lock.RUnlock()

	backend.send(ev, env)
}

func (s *service) getBackend(backend anymetry.MetricsBackend) *client {
	switch backend {
	case inhouse:
		return s.clients[inhouse]
	}
	return nil
}
