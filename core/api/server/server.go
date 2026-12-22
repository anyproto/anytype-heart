package server

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/api/service"
	"github.com/anyproto/anytype-heart/core/api/util"
	v2service "github.com/anyproto/anytype-heart/core/api/v2/service"
	"github.com/anyproto/anytype-heart/core/api/wrapper/full"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// ApiSessionEntry is written once at session mint and evicted only by the
// per-request expiry check and RevokeToken. A surface that edits a live
// key's scope or grant in place must also evict that key's entry, or the
// edit takes effect only after a process restart — LinkLocalUpdateApp does
// exactly that (via RevokeToken), and that coupling is what makes an
// in-place grant NARROWING take effect on the very next request instead of
// silently serving the cached wider grant.
type ApiSessionEntry struct {
	Token   string `json:"token"`
	AppName string `json:"appName"`
	// Scope is the app link's scope, cached so the /v2-only scope gate
	// (ensureJsonApiScope: only JsonAPI and Full may use /v2) can decide
	// every request without a second key lookup.
	Scope model.AccountAuthLocalApiScope `json:"scope"`
	// ExpireAt is the app link's expiry unix timestamp (0 = never); checked
	// per request so a key that expires while cached stops working.
	ExpireAt int64 `json:"expire_at"`
	// Grant is the key's space grant; nil means an unscoped/legacy key.
	// Enforcement keys off the grant, never off the key string format:
	// ensureSpaceGrant constrains /v2 requests to it, and a granted key is
	// refused on /v1 (its grant cannot be honored there).
	Grant *util.ApiGrant `json:"grant,omitempty"`
	// KeyId is the app link's hash (the id ListApps shows) and CreatedAt its
	// creation unix timestamp — cached for whoami and the legacy-key log
	// line; neither is an authorization input.
	KeyId     string `json:"key_id,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
}

// Server wraps the HTTP server and service logic.
type Server struct {
	engine    *gin.Engine
	service   *service.Service
	v2Service *v2service.Service
	// v2CreateDisabled skips the Phase-2 create routes when no creator
	// dependency was provided (read-only construction, e.g. in tests).
	v2CreateDisabled bool
	// v2EditDisabled skips the Phase-3 edit routes when no mutator
	// dependency was provided.
	v2EditDisabled bool
	// v2StreamDisabled skips the chat message stream when no chat
	// subscription dependency was provided.
	v2StreamDisabled bool
	// v2SearchStreamDisabled skips the search stream when no live search
	// dependency was provided.
	v2SearchStreamDisabled bool
	chatSubSvc             apicore.ChatSubscriptionService
	// writeLocks is V2Deps.WriteLocks; nil when no space is ever locked
	writeLocks apicore.SpaceWriteLocks
	// techSpaceId feeds the /v2 space-grant gate (RouteDeps.TechSpaceId) so
	// the tech space stays excluded under allSpaces grants — the same id the
	// v2 service holds for its ensureSpaceGranted backstop.
	techSpaceId string
	// fullTable is V2Deps.FullTable; mcp holds the /mcp/{tier} sessions.
	fullTable func() (*full.Table, error)
	mcp       *mcpSessions
	// docs holds both generated OpenAPI documents. NewRouter still takes v1's
	// bytes as parameters (its signature is what the route-conformance tests
	// call), so only the v2 pair is read from here.
	docs OpenApiDocs

	mu         sync.Mutex
	KeyToToken map[string]ApiSessionEntry // appKey -> token
	// legacyKeyLogSeen records when each legacy key's usage was last logged,
	// keyed by the key id (app hash). The log line exists to tell US whether
	// anyone still presents legacy keys before a sunset is ever contemplated
	// — once per key per process start, re-armed hourly, is enough signal
	// and cannot flood the log on an agent's request loop.
	legacyKeyLogSeen map[string]time.Time
	// evictGen counts cache evictions (RevokeToken sweeps and the
	// per-request expiry delete). ensureAuthenticated snapshots it before a
	// session mint and caches the minted entry only if no eviction happened
	// in between: a RevokeToken racing a mint can only sweep entries that
	// EXIST, so without the check a grant edit landing mid-mint would be
	// swept past and the mint would then cache the pre-edit grant — with
	// nothing left to evict it, ever (cached entries are re-validated only
	// against ExpireAt).
	evictGen uint64
	// watchers holds the key watches of the open spaces streams, by the
	// session token each stream's request authenticated with. RevokeToken
	// signals the watchers of the token it sweeps (keywatch.go).
	watchers map[string]map[*keyWatch]struct{}
	// streamsClosing is closed by CloseStreams; every key watch exposes it.
	streamsClosing chan struct{}
	// now is the wall clock key expiry is checked against; nil means
	// time.Now. Tests set it.
	now func() time.Time
	// keyUsed is told the key id (app hash) of every authenticated request,
	// so the key's last use can be shown (core/api/keyusage). nil records
	// nothing. Set once by SetKeyUseHook before the server serves.
	keyUsed func(keyId string)

	initOnce sync.Once
}

// SetKeyUseHook installs fn to be called with the key id (app hash) of every
// authenticated request. It must be called before the server starts serving:
// the field is read without a lock.
func (srv *Server) SetKeyUseHook(fn func(keyId string)) {
	srv.keyUsed = fn
}

// V2Deps carries the API v2 dependencies (APIV2.md §8: live smartblock
// reads + objectstore-backed lists/resolvers, plus the Phase-2 create path
// and the Phase-3 edit path). With Reader or Store nil, the /v2 route group
// is not registered — v1 keeps working standalone. With Creator nil, only
// the read surface registers; with Mutator nil, the edit routes are skipped.
type V2Deps struct {
	Publisher apicore.WebPublisher
	Reader    apicore.ObjectReader
	Creator   apicore.ObjectCreator
	Mutator   apicore.ObjectMutator
	// Provenance is the DELETE enforcement read (creator provenance from
	// validated change storage). With it nil the object DELETE route still
	// registers but refuses every delete — fail closed, not fail open.
	Provenance apicore.ObjectProvenance
	// Widgets is the sidebar-widget port. With it nil the widget routes
	// still register and refuse every call (fail closed).
	Widgets apicore.Widgets
	// ChatSub backs the chat message stream. With it nil the stream route
	// is not registered at all — there is no useful degraded form of a
	// subscription, unlike Provenance's fail-closed refusal.
	ChatSub apicore.ChatSubscriptionService
	// ObjectSearch backs the search stream. With it nil the stream route is
	// not registered, as with ChatSub.
	ObjectSearch apicore.ObjectSearchService
	// SpaceLoads bounds the wait for a space that is still loading
	// (APIV2_SPACE_STREAM.md §3.4). With it nil nothing is bounded: a write
	// or a live read into a loading space waits as long as its own call does.
	SpaceLoads apicore.SpaceLoads
	// WriteLocks tells which spaces take no changes on this device until the
	// account has a write grant: for those every key is read-only, on /v2
	// (the space-grant gate) and on the write routes of /v1 alike. With it
	// nil no space is treated so.
	WriteLocks apicore.SpaceWriteLocks
	// SyncStatus backs the space sync status read and the storage report
	// on file uploads. With it nil the sync route answers 501 and an upload
	// reports no storage.
	SyncStatus apicore.SyncStatus
	Store      objectstore.ObjectStore
	// FullTable supplies the full tool table the /mcp/full route serves
	// (derived once per process by the composition root). With it nil the
	// route still registers and refuses full-tier calls (fail closed).
	FullTable func() (*full.Table, error)
	// AccountId is the caller's account identity, used by Phase 4's
	// stored-view placeholder substitution (`_filter_template_2_` → the
	// caller's participant id). Empty degrades the placeholder to a warning.
	AccountId string
}

// OpenApiDocs carries the generated OpenAPI documents, one pair per API
// version (core/api/docs/v1, core/api/docs/v2). They are served verbatim; see
// registerDocumentationRoutes for the paths.
type OpenApiDocs struct {
	V1YAML []byte
	V1JSON []byte
	V2YAML []byte
	V2JSON []byte
}

// NewServer constructs a new Server with the default config and sets up the routes.
func NewServer(mw apicore.ClientCommands, accountService apicore.AccountService, eventService apicore.EventService, crossSpaceSubService apicore.CrossSpaceSubscriptionService, chatSubSvc apicore.ChatSubscriptionService, fileObjectService apicore.FileObjectService, v2Deps V2Deps, apiListenAddr string, docs OpenApiDocs) *Server {
	techSpaceId, err := getTechSpaceId(accountService)
	if err != nil {
		panic(err)
	}

	apiBaseUrl := buildApiBaseUrl(apiListenAddr)
	s := &Server{
		service:     service.NewService(mw, fileObjectService, apiBaseUrl, techSpaceId, crossSpaceSubService),
		chatSubSvc:  chatSubSvc,
		techSpaceId: techSpaceId,
		docs:        docs,
		fullTable:   v2Deps.FullTable,
		mcp:         newMCPSessions(),
		writeLocks:  v2Deps.WriteLocks,
	}
	if v2Deps.Reader != nil && v2Deps.Store != nil {
		s.v2Service = v2service.NewService(mw, v2Deps.Reader, v2Deps.Creator, v2Deps.Mutator, v2Deps.Provenance, v2Deps.Widgets, v2Deps.ChatSub, v2Deps.ObjectSearch, v2Deps.SpaceLoads, v2Deps.SyncStatus, fileObjectService, v2Deps.Publisher, v2Deps.Store, techSpaceId, v2Deps.AccountId)
		s.v2CreateDisabled = v2Deps.Creator == nil
		s.v2EditDisabled = v2Deps.Mutator == nil
		s.v2StreamDisabled = v2Deps.ChatSub == nil
		s.v2SearchStreamDisabled = v2Deps.ObjectSearch == nil
	}
	s.engine = s.NewRouter(mw, eventService, docs.V1YAML, docs.V1JSON)
	s.KeyToToken = make(map[string]ApiSessionEntry)
	s.legacyKeyLogSeen = make(map[string]time.Time)

	return s
}

// legacyKeyLogInterval re-arms the per-key legacy-usage log line: the first
// request after process start logs, later requests stay silent for an hour.
const legacyKeyLogInterval = time.Hour

// shouldLogLegacyKeyUse reports whether this legacy-key request is the one
// that logs, and arms the limiter. Keyed by key id so two legacy keys each
// get their own line.
func (srv *Server) shouldLogLegacyKeyUse(keyId string, now time.Time) bool {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if last, seen := srv.legacyKeyLogSeen[keyId]; seen && now.Sub(last) < legacyKeyLogInterval {
		return false
	}
	srv.legacyKeyLogSeen[keyId] = now
	return true
}

// getTechSpaceId retrieves the tech space ID from the account service.
func getTechSpaceId(accountService apicore.AccountService) (techSpaceId string, err error) {
	accountInfo, err := accountService.GetInfo(context.Background())
	if err != nil {
		return "", err
	}
	return accountInfo.TechSpaceId, nil
}

// buildApiBaseUrl turns the API listen address into a fully-qualified base URL
// (e.g. "127.0.0.1:31009" -> "http://127.0.0.1:31009"). Wildcard hosts are
// rewritten to 127.0.0.1 so the URL is dialable from clients.
func buildApiBaseUrl(listenAddr string) string {
	addr := listenAddr
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	} else if strings.HasPrefix(addr, "0.0.0.0:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	}
	return "http://" + addr
}

// Stop the service to clean up caches and subscriptions
func (srv *Server) Stop() {
	srv.service.Stop()
}

// RevokeToken removes EVERY cached API key entry carrying the given session
// token — one session token can back several cached keys, and revocation
// must not leave any of them usable (H4: revocation must be complete).
//
// The generation bump is unconditional, matching no entry included: that is
// precisely the racing case, where the entry this revocation targets is
// still mid-mint and does not exist yet — the bump is what stops the mint
// from caching it afterwards.
//
// An open spaces stream that authenticated with this token is told its key
// changed; it re-reads the key to learn whether it was edited or revoked.
func (srv *Server) RevokeToken(token string) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.evictGen++
	for key, entry := range srv.KeyToToken {
		if entry.Token == token {
			delete(srv.KeyToToken, key)
		}
	}
	// in the same critical section as the sweep: a watch registers under
	// this mutex too, so it either sees the bumped generation or is signaled
	srv.signalWatchersLocked(token)
}

// Engine returns the underlying gin.Engine.
func (srv *Server) Engine() *gin.Engine {
	return srv.engine
}
