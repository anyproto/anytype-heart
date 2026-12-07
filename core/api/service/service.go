package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
)

var log = logging.Logger("api-internal-service")

type Service struct {
	mw                apicore.ClientCommands
	fileObjectService apicore.FileObjectService
	apiBaseUrl        string
	techSpaceId       string

	crossSpaceSubService apicore.CrossSpaceSubscriptionService
	componentCtxCancel   context.CancelFunc

	cache         *cacheManager
	subscriptions *subscriptions

	// subIdSuffix makes this service's cross-space subscription ids its own.
	// A server being replaced and its replacement never share an id, so the
	// old server's cleanup, even one that finishes late, can neither remove
	// nor replace a subscription of the new server.
	subIdSuffix string
	// subMu makes cache initialization and the cleanup of Stop exclusive:
	// the cleanup runs after an initialization in flight and removes what it
	// subscribed.
	subMu sync.Mutex
	// stopRequested is set by Stop before it waits for anything. An
	// initialization checks it before every subscription, so one that Stop
	// stopped waiting for starts nothing more once its current subscribe
	// returns.
	stopRequested atomic.Bool
	stopOnce      sync.Once
}

// stopWait bounds how long Stop waits for a cache initialization in flight.
// An initialization can block on other components (a cross-space subscribe
// searches every space), and Stop runs on every shutdown and rebind of the
// API: past this wait, the cleanup finishes in the background once the
// initialization ends. A variable so a test can shorten it.
var stopWait = 3 * time.Second

func NewService(mw apicore.ClientCommands, fileObjectService apicore.FileObjectService, apiBaseUrl string, techspaceId string, crossSpaceSubService apicore.CrossSpaceSubscriptionService) *Service {
	_, cancel := context.WithCancel(context.Background())
	var suffix [8]byte
	_, _ = rand.Read(suffix[:]) // crypto/rand.Read never fails
	s := &Service{
		subIdSuffix:          hex.EncodeToString(suffix[:]),
		mw:                   mw,
		fileObjectService:    fileObjectService,
		apiBaseUrl:           apiBaseUrl,
		techSpaceId:          techspaceId,
		crossSpaceSubService: crossSpaceSubService,
		componentCtxCancel:   cancel,
		cache:                newCacheManager(),
		subscriptions:        newSubscriptions(),
	}

	return s
}
