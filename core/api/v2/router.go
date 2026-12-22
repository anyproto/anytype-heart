package apiv2

// router.go registers the /v2 route group (APIV2.md §8). It lives in the v2
// package, not in core/api/server, so that nothing under core/api/v2 can
// reach v1 code and nothing in v1 can reach v2's: the dependency points one
// way, server → v2. The shared middleware stack (auth, cache init, write
// rate limit, analytics) stays in server — one gin engine and one
// ensureAuthenticated serve both versions — and arrives here through
// RouteDeps. The key-scope gate also arrives through RouteDeps but is
// installed only on this group: it is a /v2-only refusal by design.

import (
	"fmt"

	"github.com/gin-gonic/gin"

	"github.com/anyproto/anytype-heart/core/api/pagination"
	v2handler "github.com/anyproto/anytype-heart/core/api/v2/handler"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	v2service "github.com/anyproto/anytype-heart/core/api/v2/service"
)

// C10 pagination bounds for /v2. The default page size is v2's own contract
// (C10: 25, against v1's 100); the rest match the shared bounds.
const (
	defaultPage     = 0
	defaultPageSize = 25
	minPageSize     = 1
	maxPageSize     = 1000
)

// RouteDeps carries what the /v2 group needs from the server: the constructed
// v2 service, the two capability flags, and the shared middleware the server
// owns. Passing the middleware as values (rather than importing server) is
// what keeps the dependency one-directional.
type RouteDeps struct {
	Service *v2service.Service
	// CreateDisabled skips create routes when no creator
	// dependency was provided (read-only construction, e.g. in tests).
	CreateDisabled bool
	// EditDisabled skips edit routes when no mutator dependency
	// was provided.
	EditDisabled bool
	// StreamDisabled skips the chat message stream when no chat
	// subscription dependency was provided.
	StreamDisabled bool
	// SearchStreamDisabled skips the search stream when no live search
	// dependency was provided.
	SearchStreamDisabled bool

	// Auth is the shared bearer-token middleware (the same one /v1 uses).
	Auth gin.HandlerFunc
	// KeyScope is the JSON-API key-scope gate — it decides on the key's KIND
	// (Limited/JsonAPI/Full), not on which spaces the key may touch — run
	// directly after Auth (it needs the session Auth resolves). It is
	// installed on /v2 only: keys minted without a scope carry Limited and
	// are grandfathered on /v1, while /v2 has no shipped clients to break.
	KeyScope gin.HandlerFunc
	// CacheInit is the shared lazy cache-initialization middleware.
	CacheInit gin.HandlerFunc
	// TechSpaceId is the account's tech space id, captured by the
	// space-grant gate so the tech space stays excluded under allSpaces
	// grants (the same id the v2 service holds for its ensureSpaceGranted
	// backstop — both sides consult util.SpaceGrantRefusal).
	TechSpaceId string
	// WriteGrantRequired reports whether a space takes no changes on this
	// device until the account has a write grant; the space-grant gate then
	// treats every key as read-only for it (authz.go). Nil: no space does.
	WriteGrantRequired func(spaceId string) bool
	// WriteRateLimit is the shared write-rate limiter.
	WriteRateLimit gin.HandlerFunc
	// AnalyticsEvent builds the analytics middleware for one event code.
	AnalyticsEvent func(code string) gin.HandlerFunc
	// WatchKey builds the key watch of the request's own API key, for the
	// spaces stream: the server owns the key cache and hears every grant
	// edit and revocation, and v2 must not reach back into it. A false
	// return means the key was refused and the response is written. With it
	// nil the spaces stream is not registered.
	WatchKey func(c *gin.Context) (v2service.KeyWatch, bool)
	// RefuseKey writes the refusal WatchKey writes — the authentication
	// middleware's own 401 — for a key the stream found revoked, expired or
	// unverifiable while it opened (err is one of the v2service.ErrKey…).
	RefuseKey func(c *gin.Context, err error)
}

// RegisterRoutes registers the /v2 route group (APIV2.md §8): same
// middleware stack and auth as /v1 plus the /v2-only key-scope gate, C10
// pagination defaults, and the C8 idempotency and C9 dry-run plumbing.
// Skipped when the v2 service has no dependencies (v1-only construction,
// e.g. in isolated tests).
func RegisterRoutes(router *gin.Engine, deps RouteDeps) {
	if deps.Service == nil {
		return
	}

	v2 := router.Group("/v2")
	v2.Use(pagination.New(pagination.Config{
		DefaultPage:     defaultPage,
		DefaultPageSize: defaultPageSize,
		MinPageSize:     minPageSize,
		MaxPageSize:     maxPageSize,
		// C6 is "error shape everywhere", and the published document
		// declares the C6 body for the shared query-validation 400 on all
		// 46 operations. This refusal is the first thing on the group, so
		// without its own envelope it was the one v2 400 the schema did not
		// describe — and the only refusal an agent could not parse.
		OnInvalidLimit: func(c *gin.Context, minPageSize, maxPageSize int) {
			v2handler.RespondError(c, v2model.ValidationFailed(
				fmt.Sprintf("limit must be between %d and %d", minPageSize, maxPageSize),
				v2model.Issue{
					Path:    "limit",
					Message: fmt.Sprintf("%q is outside the accepted range", c.Query(pagination.QueryParamLimit)),
					Hint:    fmt.Sprintf("omit it for the default of %d, or send a value in %d..%d", defaultPageSize, minPageSize, maxPageSize),
				}))
		},
	}))
	v2.Use(deps.CacheInit)
	v2.Use(deps.Auth)
	v2.Use(deps.KeyScope)
	// `?ids=` (C4) is parsed once, for every route: it picks the shape ids
	// are SERVED in, on both axes a response has — block ids in a document
	// and space ids anywhere a space is named (§8.36). It runs before
	// resolution so that an ambiguous reference's candidate list is spelled
	// the way this request asked for — idshape.go.
	v2.Use(ensureIdsShape())
	// `?keys=` (§4.2) is `?ids=`'s twin for KEY spellings: it picks the
	// vocabulary property and type keys are SERVED in — the minted api slug
	// (default) or the format's raw display names — on every AnyBlock body
	// this request is served. Accept always resolves both — keyshape.go.
	v2.Use(ensureKeysShape())
	// Short space references (§8.35) resolve BEFORE the grant gate: grants
	// are keyed by full space id, so a short reference has to become one
	// before anything compares it against the grant. Resolution itself can
	// only land inside the caller's visible (grant-intersected) spaces —
	// spaceref.go.
	v2.Use(resolveSpaceRef(deps.Service))
	// The space-grant gate runs directly after the key-scope gate: KeyScope
	// decides the key's KIND, ensureSpaceGrant decides which spaces and
	// which verbs the key's grant covers (authz.go). It must run before any
	// handler resolves a space — the service's ensureSpace admits the tech
	// space, this gate denies it unless explicitly granted.
	v2.Use(ensureSpaceGrant(deps.TechSpaceId, deps.WriteGrantRequired))
	v2.Use(ensureDryRun())
	v2.Use(ensureCreateMissingOptions())
	idempotencyMW := ensureIdempotency(newIdempotencyStore(idempotencyMaxEntries))

	// P1c introspection: the credential's self-description, derived from the
	// same ctx carriers the grant gate reads. Registered INSIDE the
	// authenticated group — its registry class is service-filtered, never
	// auth-exempt (the conformance walk fails an authenticated route
	// carrying that class), and the shared auth middleware is what keeps the
	// token Authorization-header-only.
	v2.GET("/auth/whoami",
		deps.AnalyticsEvent("V2Whoami"),
		v2handler.WhoamiHandler(deps.Service),
	)
	v2.POST("/validate",
		idempotencyMW,
		deps.AnalyticsEvent("V2Validate"),
		v2handler.ValidateHandler(deps.Service),
	)
	v2.GET("/spaces",
		deps.AnalyticsEvent("V2ListSpaces"),
		v2handler.ListSpacesHandler(deps.Service),
	)
	// The space read is a tech-space store query (no
	// WorkspaceOpen/ObjectShow); both mutations carry C8 — a retried space
	// create without idempotency duplicates an entire space.
	v2.GET("/spaces/:space_id",
		deps.AnalyticsEvent("V2GetSpace"),
		v2handler.GetSpaceHandler(deps.Service),
	)
	v2.POST("/spaces",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateSpace"),
		v2handler.CreateSpaceHandler(deps.Service),
	)
	v2.PATCH("/spaces/:space_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2UpdateSpace"),
		v2handler.UpdateSpaceHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/objects",
		deps.AnalyticsEvent("V2ListObjects"),
		v2handler.ListObjectsHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/objects/:object_id",
		deps.AnalyticsEvent("V2GetObject"),
		v2handler.GetObjectHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/members",
		deps.AnalyticsEvent("V2ListMembers"),
		v2handler.ListMembersHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/members/me",
		deps.AnalyticsEvent("V2GetMemberMe"),
		v2handler.GetMemberMeHandler(deps.Service),
	)
	// the app's sync status of the space and its storage quota: reads of
	// what heart already holds, never a wait on the backup node
	v2.GET("/spaces/:space_id/sync",
		deps.AnalyticsEvent("V2GetSyncStatus"),
		v2handler.GetSyncStatusHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/files/:file_id/content",
		deps.AnalyticsEvent("V2DownloadFile"),
		v2handler.DownloadFileHandler(deps.Service),
	)
	v2.HEAD("/spaces/:space_id/files/:file_id/content",
		v2handler.HeadFileHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/types",
		deps.AnalyticsEvent("V2ListTypes"),
		v2handler.ListTypesHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/types/:type",
		deps.AnalyticsEvent("V2GetType"),
		v2handler.GetTypeHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/templates",
		deps.AnalyticsEvent("V2ListTemplates"),
		v2handler.ListTemplatesHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/widgets",
		deps.AnalyticsEvent("V2ListWidgets"),
		v2handler.ListWidgetsHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/properties",
		deps.AnalyticsEvent("V2ListProperties"),
		v2handler.ListPropertiesHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/properties/:key/options",
		deps.AnalyticsEvent("V2ListPropertyOptions"),
		v2handler.ListPropertyOptionsHandler(deps.Service),
	)
	// Search is a READ (POST only because the request
	// needs a body): no idempotency middleware, no write rate limit, and the
	// group-level dry-run middleware's flag is ignored by the handlers.
	v2.POST("/search",
		deps.AnalyticsEvent("V2GlobalSearch"),
		v2handler.GlobalSearchObjectsHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/search",
		deps.AnalyticsEvent("V2Search"),
		v2handler.SearchObjectsHandler(deps.Service),
	)
	// the search stream is the same read, held open: no idempotency, no
	// write rate limit, dry_run ignored
	if !deps.SearchStreamDisabled {
		v2.POST("/spaces/:space_id/search/stream",
			deps.AnalyticsEvent("V2StreamSearch"),
			v2handler.SearchStreamHandler(deps.Service),
		)
	}
	// The spaces stream is GET /v2/spaces held open. It rides the live
	// search dependency (a subscription to the tech space's space views) and
	// needs the server's key watch. The static segment wins over
	// /spaces/:space_id for GET only, and only for the literal `stream`:
	// gin backtracks, so /spaces/stream/objects still reaches its :space_id
	// route, and no served space reference is spelled `stream`
	// (v2service.shortSpaceRefs keeps such a tail at its full id).
	if !deps.SearchStreamDisabled && deps.WatchKey != nil && deps.RefuseKey != nil {
		v2.GET("/spaces/stream",
			deps.AnalyticsEvent("V2StreamSpaces"),
			v2handler.SpacesStreamHandler(deps.Service, deps.WatchKey, deps.RefuseKey),
		)
	}
	v2.GET("/spaces/:space_id/queries/:query_id/objects",
		deps.AnalyticsEvent("V2GetQueryObjects"),
		v2handler.GetQueryObjectsHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/queries/:query_id/views",
		deps.AnalyticsEvent("V2GetQueryViews"),
		v2handler.GetQueryViewsHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/collections/:collection_id/objects",
		deps.AnalyticsEvent("V2GetCollectionObjects"),
		v2handler.GetCollectionObjectsHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/collections/:collection_id/views",
		deps.AnalyticsEvent("V2GetCollectionViews"),
		v2handler.GetCollectionViewsHandler(deps.Service),
	)
	v2.GET("/schemas",
		deps.AnalyticsEvent("V2ListSchemas"),
		v2handler.SchemaIndexHandler(deps.Service),
	)
	v2.GET("/schemas/:kind",
		deps.AnalyticsEvent("V2GetSchema"),
		v2handler.SchemaKindHandler(deps.Service),
	)
	v2.GET("/schemas/ops/:op",
		deps.AnalyticsEvent("V2GetOpSchema"),
		v2handler.SchemaOpHandler(deps.Service),
	)

	v2.GET("/spaces/:space_id/publications",
		deps.AnalyticsEvent("V2ListPublications"),
		v2handler.ListPublicationsHandler(deps.Service),
	)
	v2.DELETE("/spaces/:space_id/publications/:publication_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2RemovePublication"),
		v2handler.RemovePublicationHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/objects/:object_id/publish",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2PublishObject"),
		v2handler.PublishObjectHandler(deps.Service),
	)

	registerCreateRoutes(v2, deps, idempotencyMW)
	registerWidgetRoutes(v2, deps, idempotencyMW)
	registerEditRoutes(v2, deps, idempotencyMW)
	registerChatRoutes(v2, deps, idempotencyMW)
}

// registerChatRoutes registers the chat surface. Every mutation, including
// DELETE, runs behind the idempotency middleware:
// a double-sent chat message is user-visible damage, and a blindly retried
// delete 404s misleadingly. C7 etag/If-Match deliberately does not apply
// (order ids and last_state_id are the chat's native concurrency vocabulary).
func registerChatRoutes(v2 *gin.RouterGroup, deps RouteDeps, idempotencyMW gin.HandlerFunc) {
	v2.GET("/spaces/:space_id/chats",
		deps.AnalyticsEvent("V2ListChats"),
		v2handler.ListChatsHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/chats",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateChat"),
		v2handler.CreateChatHandler(deps.Service),
	)
	v2.GET("/spaces/:space_id/chats/:chat_id/messages",
		deps.AnalyticsEvent("V2GetChatMessages"),
		v2handler.GetChatMessagesHandler(deps.Service),
	)
	if !deps.StreamDisabled {
		v2.GET("/spaces/:space_id/chats/stream",
			deps.AnalyticsEvent("V2StreamSpaceChats"),
			v2handler.SpaceChatStreamHandler(deps.Service),
		)
		v2.GET("/spaces/:space_id/chats/:chat_id/messages/stream",
			deps.AnalyticsEvent("V2StreamChatMessages"),
			v2handler.ChatStreamHandler(deps.Service),
		)
	}
	v2.POST("/spaces/:space_id/chats/:chat_id/messages",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2AddChatMessage"),
		v2handler.AddChatMessageHandler(deps.Service),
	)
	v2.PATCH("/spaces/:space_id/chats/:chat_id/messages/:message_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2EditChatMessage"),
		v2handler.EditChatMessageHandler(deps.Service),
	)
	v2.DELETE("/spaces/:space_id/chats/:chat_id/messages/:message_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2DeleteChatMessage"),
		v2handler.DeleteChatMessageHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/chats/:chat_id/messages/:message_id/reactions",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2ToggleChatReaction"),
		v2handler.ToggleChatReactionHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/chats/:chat_id/read",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2ReadChat"),
		v2handler.ReadChatHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/chats/:chat_id/status",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2PublishChatStatus"),
		v2handler.PublishChatStatusHandler(deps.Service),
	)
	// An object's discussion is minted here and served through the chat
	// routes above by the returned id: it lives under the object because
	// that is the id a caller holds. C8 because a retried create must not
	// try to mint twice; the service answers the existing id either way.
	v2.POST("/spaces/:space_id/objects/:object_id/discussion",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateDiscussion"),
		v2handler.CreateDiscussionHandler(deps.Service),
	)
}

// registerEditRoutes registers the edit surface: PATCH alone — snapshots
// are for creates, edits are ops (§8.27),
// so there is no full-document replace route. Concurrency safety is the
// If-Match header (C7); Idempotency-Key additionally covers PATCH (C8,
// v0.3.5) because agents auto-retry on timeout and a blind PATCH retry
// duplicates inserted blocks or 404s a re-deleted one. Skipped when no
// mutator dependency was provided.
func registerEditRoutes(v2 *gin.RouterGroup, deps RouteDeps, idempotencyMW gin.HandlerFunc) {
	if deps.EditDisabled {
		return
	}
	v2.PATCH("/spaces/:space_id/objects/:object_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2PatchObject"),
		v2handler.PatchObjectHandler(deps.Service),
	)
	// Object deletion archives any user content the grant can write;
	// ?permanent=true deletes for good, gated by creator provenance in the
	// service. C8 idempotency because a blindly retried delete after an
	// already-archived answer must stay a clean replay, C9 dry-run is the
	// deletability probe.
	v2.DELETE("/spaces/:space_id/objects/:object_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2DeleteObject"),
		v2handler.DeleteObjectHandler(deps.Service),
	)
	// Restore is the archive's inverse, over the same reach.
	v2.POST("/spaces/:space_id/objects/:object_id/restore",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2RestoreObject"),
		v2handler.RestoreObjectHandler(deps.Service),
	)
}

// registerCreateRoutes registers the create surface. EVERY mutation — POST,
// PATCH and DELETE — runs behind the C8 idempotency middleware (C8 covers all
// mutations; a route-dependent exception would be an invisible contract);
// all mutations parse ?dry_run=true via the group-level dry-run middleware.
// Skipped when no creator dependency was provided (read-only construction).
func registerCreateRoutes(v2 *gin.RouterGroup, deps RouteDeps, idempotencyMW gin.HandlerFunc) {
	if deps.CreateDisabled {
		return
	}
	v2.POST("/spaces/:space_id/objects",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateObject"),
		v2handler.CreateObjectHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/templates",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateTemplate"),
		v2handler.CreateTemplateHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/types",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateType"),
		v2handler.CreateTypeHandler(deps.Service),
	)
	v2.PATCH("/spaces/:space_id/types/:type",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2UpdateType"),
		v2handler.UpdateTypeHandler(deps.Service),
	)
	v2.DELETE("/spaces/:space_id/types/:type",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2DeleteType"),
		v2handler.DeleteTypeHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/properties",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateProperty"),
		v2handler.CreatePropertyHandler(deps.Service),
	)
	v2.PATCH("/spaces/:space_id/properties/:key",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2UpdateProperty"),
		v2handler.UpdatePropertyHandler(deps.Service),
	)
	v2.DELETE("/spaces/:space_id/properties/:key",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2DeleteProperty"),
		v2handler.DeletePropertyHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/queries",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateQuery"),
		v2handler.CreateQueryHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/collections",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateCollection"),
		v2handler.CreateCollectionHandler(deps.Service),
	)
	v2.POST("/spaces/:space_id/files",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2UploadFile"),
		v2handler.UploadFileHandler(deps.Service),
	)
}

// registerWidgetRoutes registers the sidebar widget mutations
// (APIV2_WIDGETS.md): every one behind the C8 idempotency middleware and the
// write limiter, like every other mutation, and all of them parse
// ?dry_run=true. Skipped with the create surface: both need a writable
// server.
func registerWidgetRoutes(v2 *gin.RouterGroup, deps RouteDeps, idempotencyMW gin.HandlerFunc) {
	if deps.CreateDisabled {
		return
	}
	v2.POST("/spaces/:space_id/widgets",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2CreateWidget"),
		v2handler.CreateWidgetHandler(deps.Service),
	)
	v2.PATCH("/spaces/:space_id/widgets/:widget_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2UpdateWidget"),
		v2handler.UpdateWidgetHandler(deps.Service),
	)
	v2.DELETE("/spaces/:space_id/widgets/:widget_id",
		deps.WriteRateLimit,
		idempotencyMW,
		deps.AnalyticsEvent("V2DeleteWidget"),
		v2handler.DeleteWidgetHandler(deps.Service),
	)
}
