package api

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"

	"github.com/anyproto/anytype-heart/core/anytype/account"
	"github.com/anyproto/anytype-heart/core/anytype/config"
	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/api/keyusage"
	"github.com/anyproto/anytype-heart/core/api/server"
	"github.com/anyproto/anytype-heart/core/block/cache"
	"github.com/anyproto/anytype-heart/core/block/chats/chatrepository"
	"github.com/anyproto/anytype-heart/core/block/chats/chatsubscription"
	"github.com/anyproto/anytype-heart/core/block/object/idresolver"
	"github.com/anyproto/anytype-heart/core/block/object/objectcreator"
	"github.com/anyproto/anytype-heart/core/block/template"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/files/fileobject"
	"github.com/anyproto/anytype-heart/core/files/filesync"
	"github.com/anyproto/anytype-heart/core/publish"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncstatus/spacesyncstatus"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/logging"
	"github.com/anyproto/anytype-heart/space"
)

const (
	CName           = "api"
	readTimeout     = 5 * time.Second
	shutdownTimeout = time.Millisecond
	// keyUsageFlushInterval is how often the last use of the API keys used
	// since the previous save is written into their key files. Closing the
	// app saves too, so the interval bounds only what a crash loses.
	keyUsageFlushInterval = 10 * time.Minute
)

// closingFlushBudget bounds how long the closing signal waits for the save of
// the keys' last use. The signal arrives before app.Close and its watchdog
// start, so a stuck disk must not hold it; Close saves again under the
// watchdog. A variable so a test can shorten it.
var closingFlushBudget = 2 * time.Second

var (
	log = logging.Logger("api-service")

	mwSrv apicore.ClientCommands

	// The generated documents, one per API version. They are data only:
	// `make openapi` writes just openapi.{json,yaml} (--outputTypes json,yaml),
	// no docs.go — nothing in this binary ever read swag's global registry, and
	// the bytes below are what the /docs routes actually serve.
	//go:embed docs/v1/openapi.yaml
	openapiV1YAML []byte

	//go:embed docs/v1/openapi.json
	openapiV1JSON []byte

	//go:embed docs/v2/openapi.yaml
	openapiV2YAML []byte

	//go:embed docs/v2/openapi.json
	openapiV2JSON []byte
)

type Service interface {
	app.ComponentRunnable
	// ReassignAddress rebinds the JSON API to listenAddr, returning the bind
	// outcome directly to the caller. A failed bind is reported through the
	// returned status (Success == false), not through err: err is reserved
	// for failures that kept the rebind from being attempted at all (e.g.
	// shutting down the previous listener).
	ReassignAddress(ctx context.Context, listenAddr string) (*pb.EventAccountJsonApiStatus, error)
	RevokeToken(token string)
	// KeyUsed records a use of the API key with this app hash, for a use
	// that does not pass the JSON API's own middleware (a gRPC session
	// minted from the key).
	KeyUsed(appHash string)
	// KeyLastUsed returns the key's last use seen since this account started,
	// in unix seconds, or 0. The time saved in the key file can be older:
	// show the newer of the two.
	KeyLastUsed(appHash string) int64
}

type apiService struct {
	mw                   apicore.ClientCommands
	accountService       apicore.AccountService
	eventService         apicore.EventService
	crossSpaceSubService apicore.CrossSpaceSubscriptionService
	chatSubService       apicore.ChatSubscriptionService
	objectSearch         apicore.ObjectSearchService
	fileObjectService    apicore.FileObjectService
	objectReader         apicore.ObjectReader
	objectCreator        apicore.ObjectCreator
	objectMutator        apicore.ObjectMutator
	objectProvenance     apicore.ObjectProvenance
	widgets              apicore.Widgets
	spaceLoads           apicore.SpaceLoads
	writeLocks           apicore.SpaceWriteLocks
	publisher            apicore.WebPublisher
	syncStatus           apicore.SyncStatus
	objectStore          objectstore.ObjectStore
	keyUsage             *keyusage.Tracker

	listenAddr string

	srv      *server.Server
	httpSrv  *http.Server
	listener net.Listener

	lock sync.Mutex
}

func New() Service {
	return &apiService{mw: mwSrv}
}

func (s *apiService) Name() (name string) {
	return CName
}

// Init initializes the API service.
//
//	@title							Anytype API
//	@version						2025-11-08
//	@description					This API enables seamless interaction with Anytype's resources - spaces, objects, properties, types, templates, and beyond.
//	@termsOfService					https://anytype.io/terms_of_use
//	@contact.name					Anytype Support
//	@contact.url					https://anytype.io/contact
//	@contact.email					support@anytype.io
//	@license.name					Any Source Available License 1.0
//	@license.url					https://github.com/anyproto/anytype-api/blob/main/LICENSE.md
//	@host							http://127.0.0.1:31009
//	@securitydefinitions.bearerauth	BearerAuth
//	@externalDocs.description		OpenAPI
//	@externalDocs.url				https://swagger.io/resources/open-api/
func (s *apiService) Init(a *app.App) error {
	s.listenAddr = a.MustComponent(config.CName).(*config.Config).JsonApiListenAddr
	s.accountService = a.MustComponent(account.CName).(account.Service)
	s.eventService = a.MustComponent(event.CName).(apicore.EventService)
	s.keyUsage = keyusage.New(a.MustComponent(wallet.CName).(wallet.Wallet))
	s.crossSpaceSubService = a.MustComponent(crossspacesub.CName).(apicore.CrossSpaceSubscriptionService)
	// The adapters below (chatSubAdapter, objectRead/Create/Mutate) stay in
	// package api on purpose, even though the object adapters serve /v2 only:
	// package api is this tree's composition root — the only package that
	// touches *app.App and the heart-internal services (block/cache,
	// objectcreator, space, chatsubscription, fileobject). What they produce
	// are implementations of the apicore ports, and apicore is shared by both
	// API versions, so an adapter is a shared-side artifact by construction.
	// Keeping them here is also what keeps core/api/v2 free of heart-internal
	// imports: v2 is HTTP plus logic over ports, which is what makes it
	// testable against mock_apicore.
	chatSubscriptions := a.MustComponent(chatsubscription.CName).(chatsubscription.Service)
	subscriptions := app.MustComponent[subscription.Service](a)
	s.chatSubService = &chatSubAdapter{
		svc:        chatSubscriptions,
		spaceChats: newSpaceChatHubs(chatSubscriptions, subscriptions, app.MustComponent[chatrepository.Service](a)),
	}
	s.objectSearch = newObjectSearchAdapter(subscriptions)
	s.fileObjectService = a.MustComponent(fileobject.CName).(apicore.FileObjectService)
	s.objectReader = newObjectReadAdapter(app.MustComponent[cache.ObjectGetterComponent](a), app.MustComponent[space.Service](a))
	s.publisher = app.MustComponent[publish.Service](a)
	s.objectStore = app.MustComponent[objectstore.ObjectStore](a)
	s.objectCreator = newObjectCreateAdapter(app.MustComponent[objectcreator.Service](a), app.MustComponent[space.Service](a),
		app.MustComponent[template.Service](a), s.objectStore)
	s.objectMutator = newObjectMutateAdapter(app.MustComponent[cache.ObjectGetterComponent](a))
	s.objectProvenance = newObjectProvenanceAdapter(app.MustComponent[space.Service](a), a.MustComponent(account.CName).(account.Service))
	s.widgets = newWidgetAdapter(app.MustComponent[cache.ObjectGetterComponent](a), app.MustComponent[space.Service](a))
	s.spaceLoads = newSpaceLoadsAdapter(app.MustComponent[space.Service](a))
	s.writeLocks = newWriteLocksAdapter(app.MustComponent[space.Service](a), app.MustComponent[idresolver.Resolver](a), syncgrants.FromApp(a))
	s.syncStatus = newSyncStatusAdapter(app.MustComponent[spacesyncstatus.Updater](a), app.MustComponent[filesync.FileSync](a),
		app.MustComponent[spacesyncstatus.NetworkConfig](a))
	return nil
}

func (s *apiService) Run(ctx context.Context) error {
	// A failed bind must not fail the app's component lifecycle: the JSON
	// API is an optional side feature of account select/create. The bind
	// outcome (success or failure) is reported to clients via the
	// accountJsonApiStatus event published from startServer, not via this
	// return value.
	s.startServer(s.listenAddr)
	// after startServer: building the server can panic, and a recovered
	// panic must not leave this account's timer running
	if s.keyUsage != nil {
		s.keyUsage.Start(keyUsageFlushInterval)
	}
	return nil
}

// StateChange saves the API keys' last use as soon as the app starts
// closing, before the slower components close. It waits at most
// closingFlushBudget; Close saves again whatever is still pending, including
// requests that arrive after this.
func (s *apiService) StateChange(state int) {
	if domain.CompState(state) != domain.CompStateAppClosingInitiated || s.keyUsage == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.keyUsage.Flush()
	}()
	select {
	case <-done:
	case <-time.After(closingFlushBudget):
		log.Warn("saving api key last use is slow; Close saves again")
	}
}

func (s *apiService) KeyUsed(appHash string) {
	if s.keyUsage != nil {
		s.keyUsage.Touch(appHash)
	}
}

func (s *apiService) KeyLastUsed(appHash string) int64 {
	if s.keyUsage == nil {
		return 0
	}
	return s.keyUsage.LastUsed(appHash)
}

// The accountId probe below is structural — if account.Service ever renamed
// AccountID, the probe would still compile, silently return "" and degrade
// every current-user placeholder to a warning. This assertion turns that
// rename into a compile error instead.
var _ interface{ AccountID() string } = (account.Service)(nil)

// accountId returns the caller's account identity for API v2's stored-view
// placeholder substitution (`_filter_template_2_` → participant id). The
// apicore.AccountService port only exposes GetInfo, so the richer concrete
// account component is probed for its AccountID; a foreign implementation
// degrades to "" (the placeholder then warns instead of resolving).
func (s *apiService) accountId() string {
	if withId, ok := s.accountService.(interface{ AccountID() string }); ok {
		return withId.AccountID()
	}
	return ""
}

func (s *apiService) Close(ctx context.Context) error {
	// shutdownLocked also stops the server's caches
	err := s.shutdownHTTP(ctx)
	// After the server is down a new request can no longer record a use, so
	// this is the last save of the run. A request still finishing its
	// authentication in the few milliseconds of shutdown can record after it;
	// that time is lost, which is accepted for a value only shown in the UI.
	if s.keyUsage != nil {
		s.keyUsage.Close()
	}
	if err != nil {
		return fmt.Errorf("shut down api server: %w", err)
	}
	return nil
}

// startServer attempts one bind of the JSON API to listenAddr and reports
// the outcome as a status value — a failed bind is a value (Success ==
// false), never a Go error, so every caller (the component lifecycle and
// ReassignAddress) reads it off one place. Returns nil only when the server
// is disabled (listenAddr == ""), in which case nothing is published.
func (s *apiService) startServer(listenAddr string) *pb.EventAccountJsonApiStatus {
	s.lock.Lock()
	defer s.lock.Unlock()

	status := s.bindLocked(listenAddr)
	if status != nil {
		s.publishStatus(status)
	}
	return status
}

// bindLocked does the actual (re)bind and returns the outcome without
// publishing it. Must be called with s.lock held. listenAddr is taken as a
// parameter and written to s.listenAddr here, so there is exactly one,
// synchronized writer regardless of caller.
func (s *apiService) bindLocked(listenAddr string) *pb.EventAccountJsonApiStatus {
	s.listenAddr = listenAddr
	if listenAddr == "" {
		log.Info("API server disabled (no listen address)")
		return nil
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Errorf("API server failed to start on %s: %v", listenAddr, err)
		return &pb.EventAccountJsonApiStatus{Success: false, ListenAddr: listenAddr, Error: err.Error()}
	}

	// server.NewServer panics if the account's tech space can't be
	// resolved. Until ownership of ln is handed to the Serve goroutine
	// below, this keeps the listener from leaking past that panic (or any
	// early return added here later).
	closeListener := true
	defer func() {
		if closeListener {
			_ = ln.Close()
		}
	}()

	s.srv = server.NewServer(
		s.mw,
		s.accountService,
		s.eventService,
		s.crossSpaceSubService,
		s.chatSubService,
		s.fileObjectService,
		server.V2Deps{Publisher: s.publisher, Reader: s.objectReader, Creator: s.objectCreator, Mutator: s.objectMutator, Provenance: s.objectProvenance, Widgets: s.widgets, ChatSub: s.chatSubService, ObjectSearch: s.objectSearch, SpaceLoads: s.spaceLoads, WriteLocks: s.writeLocks, SyncStatus: s.syncStatus, Store: s.objectStore, FullTable: FullTable, AccountId: s.accountId()},
		listenAddr,
		server.OpenApiDocs{
			V1YAML: openapiV1YAML,
			V1JSON: openapiV1JSON,
			V2YAML: openapiV2YAML,
			V2JSON: openapiV2JSON,
		},
	)
	// before Serve below: the server reads the hook without a lock
	if s.keyUsage != nil {
		s.srv.SetKeyUseHook(s.keyUsage.Touch)
	}

	// httpSrv is captured by the goroutine below instead of read back off
	// s.httpSrv: bindLocked returns (and the caller releases s.lock) before
	// this goroutine is guaranteed to have run Serve, and a later, properly
	// serialized ReassignAddress can then overwrite s.httpSrv before it
	// does. A live field read would hand ln — the listener THIS call just
	// bound — to that newer server, silently keeping this call's address
	// reachable (routed through the wrong handler) even after its own
	// listener was supposedly replaced.
	httpSrv := &http.Server{
		Handler:           s.srv.Engine(),
		ReadHeaderTimeout: readTimeout,
	}
	s.httpSrv = httpSrv
	s.listener = ln

	status := &pb.EventAccountJsonApiStatus{Success: true, ListenAddr: ln.Addr().String()}
	log.Infof("Starting API server on %s", status.ListenAddr)

	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("API server error: %v", err)
		}
	}()

	closeListener = false
	return status
}

// publishStatus broadcasts the outcome of one bind attempt as an
// account-level event (spaceId ""), same type ReassignAddress hands back to
// its own caller.
//
// Dispatched on its own goroutine, unconditionally: every caller of
// startServer/ReassignAddress runs this while holding s.lock, and
// AccountSelect/AccountCreate/AccountChangeJsonApiAddr additionally hold
// application.Service's own lock for their whole duration (see
// core/application). eventService.Broadcast delivers synchronously to the
// client callback on the mobile/library sender (unlike the queued gRPC
// sender), so a client that reacts to this event by calling back into this
// service — retrying AccountChangeJsonApiAddr, or calling AccountStop —
// would deadlock on either lock if this ran inline. Detaching it here is
// what makes that safe regardless of which lock any current or future
// caller holds.
func (s *apiService) publishStatus(status *pb.EventAccountJsonApiStatus) {
	go s.eventService.Broadcast(event.NewEventSingleMessage("", &pb.EventMessageValueOfAccountJsonApiStatus{
		AccountJsonApiStatus: status,
	}))
}

// shutdownLocked closes whatever is currently bound, if anything. Must be
// called with s.lock held. The listener is closed explicitly rather than
// left to httpSrv.Shutdown alone: Shutdown only closes listeners Serve has
// already registered with the server, and the Serve goroutine bindLocked
// starts may not have run yet by the time this is called — without this,
// that still-unregistered listener would keep accepting connections
// indefinitely. The open spaces streams of the server being closed are
// ended first (Server.CloseStreams), and its caches' subscriptions are
// removed last (Server.Stop), so every shutdown and every rebind cleans up
// the old server.
func (s *apiService) shutdownLocked(ctx context.Context) error {
	httpSrv := s.httpSrv
	listener := s.listener
	srv := s.srv
	s.httpSrv = nil
	s.listener = nil
	s.srv = nil

	if httpSrv != nil {
		shutdownHTTPServer(ctx, httpSrv, listener, srv)
	}
	// The replaced server's v1 caches hold cross-space subscriptions. They
	// are removed here, after the HTTP shutdown (no new request reaches the
	// old server) and before the caller binds a new server. Stop waits a
	// bounded time for a cache initialization a request on the old server
	// still runs; past that the cleanup finishes in the background. That is
	// safe because the subscription ids are unique to each server: a late
	// cleanup of the old one cannot touch the new one's subscriptions.
	if srv != nil {
		srv.Stop()
	}
	return nil
}

// shutdownHTTPServer ends the streams of srv and shuts down its HTTP server
// and listener. Called by shutdownLocked, under s.lock.
func shutdownHTTPServer(ctx context.Context, httpSrv *http.Server, listener net.Listener, srv *server.Server) {
	// Shutdown does not interrupt an active connection, and its deadline
	// here is a millisecond: an open spaces stream would outlive the server
	// it was accepted by. RevokeToken reaches only the server bound NEXT
	// (it reads s.srv under this same lock), so such a stream would never
	// hear its key revoked. The streams of the server being replaced are
	// told to end first — a revoke either reaches them or arrives after.
	if srv != nil {
		srv.CloseStreams()
	}

	shutdownCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()

	// Shutdown waits for every connection to go idle, and the grace here is
	// a millisecond: a request still in flight, or a stream held open,
	// outlasts it. Returning that as an error left the caller with the old
	// listener closed and the new address never bound. What the grace did
	// not drain is cut instead — the server is being replaced either way.
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		if closeErr := httpSrv.Close(); closeErr != nil {
			log.Warnf("close previous http server after %v: %v", err, closeErr)
		}
	}
	if listener != nil {
		_ = listener.Close()
	}
}

func (s *apiService) shutdownHTTP(ctx context.Context) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.shutdownLocked(ctx)
}

// ReassignAddress shuts down whatever is currently bound and binds
// listenAddr, as one operation under s.lock: two overlapping
// ReassignAddress calls (the caller, AccountChangeJsonApiAddr, only takes a
// read lock at the application layer — nothing prevents two from racing)
// must not interleave their shutdown/bind steps, or the loser's server can
// overwrite the winner's still-live s.httpSrv/s.listener, orphaning the
// winner's listener with nothing left able to track or close it.
func (s *apiService) ReassignAddress(ctx context.Context, listenAddr string) (*pb.EventAccountJsonApiStatus, error) {
	s.lock.Lock()
	defer s.lock.Unlock()

	if err := s.shutdownLocked(ctx); err != nil {
		return nil, fmt.Errorf("shutdown server: %w", err)
	}

	status := s.bindLocked(listenAddr)
	if status != nil {
		s.publishStatus(status)
	}
	return status, nil
}

// RevokeToken removes a cached API session token from the server's in-memory cache.
func (s *apiService) RevokeToken(token string) {
	s.lock.Lock()
	srv := s.srv
	s.lock.Unlock()
	if srv != nil {
		srv.RevokeToken(token)
	}
}

func SetMiddlewareParams(mw apicore.ClientCommands) {
	mwSrv = mw
}
