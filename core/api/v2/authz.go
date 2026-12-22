package apiv2

// authz.go is the /v2 space-grant enforcement: the per-route authorization
// registry (read/write classification plus the global-route classes) and
// the ensureSpaceGrant middleware that applies a key's grant to every
// request. The registry is deliberately an explicit table, not an inference
// from the HTTP method or the path shape: classification is an
// authorization decision, and the conformance test in core/api/server pins
// that every registered route appears here — a new route that skips
// classification fails CI instead of shipping as a silent hole.

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/anyproto/anytype-heart/core/api/util"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
)

// SpaceParam is the ONE route-param name under which a /v2 route may
// address a space. The gate reads exactly this name; a space-addressing
// route registered under any other param (`:workspace_id`, `:spaceId`)
// would present an empty space id here and fall into the global branch,
// where the natural-looking classes wave it through with no space check at
// all. The conformance walk therefore refuses unknown param names outright.
const SpaceParam = "space_id"

// RouteVerb classifies what a route DOES to data, not which HTTP method it
// uses: POST /v2/search and POST /v2/validate are reads that need a body;
// chat POST …/read is a write (it mutates the synced read watermark).
type RouteVerb string

const (
	RouteVerbRead  RouteVerb = "read"
	RouteVerbWrite RouteVerb = "write"
)

// GlobalRouteClass classifies a route that carries no :space_id param —
// the closed set of ways such a route may exist under a space-scoped grant.
type GlobalRouteClass string

const (
	// GlobalAuthExempt marks routes served OUTSIDE the authenticated /v2
	// group (public documents and pairing); the gate never runs on them. Listed so the
	// conformance walk stays a closed inventory — and the walk verifies the
	// precondition behaviorally: a route with this class must answer a
	// credential-less request, every other /v2 route must 401. A route
	// registered INSIDE the authenticated group (an authenticated
	// /v2/auth/* surface, say) can therefore never carry this class.
	GlobalAuthExempt GlobalRouteClass = "auth-exempt"
	// GlobalDataFreeAllow marks routes that touch no space data at all
	// (schema/validation surfaces) — any granted key passes.
	GlobalDataFreeAllow GlobalRouteClass = "data-free-allow"
	// GlobalServiceFiltered marks routes whose handlers pick their own
	// space set INSIDE the service (the fan-out surfaces). The gate lets
	// them through; the service intersects its space set with the ctx
	// grant (Service.ListSpaces, spaceRefs).
	GlobalServiceFiltered GlobalRouteClass = "service-filtered"
	// GlobalScopedDenied marks routes refused for a NARROWED key: POST
	// /v2/spaces — a key granted spaces A and B that can mint space C,
	// which it then owns, has escaped the boundary the user drew.
	//
	// An allSpaces grant is admitted, because that reasoning does not reach
	// it: allSpaces is dynamic by design — a space created later is already
	// covered — so minting one escapes nothing, and /v1 already honors the
	// same grant on the same route (server.ensureUngrantedKey). Refusing it
	// here would make the two APIs disagree about a byte-identical key.
	//
	// This branch answers the SPACE question only. A read-only allSpaces key
	// is still refused, by the verb gate below, which says write_not_granted
	// — the accurate reason. Testing IsUnrestricted here instead would refuse
	// it as "granted only some spaces", which is false.
	GlobalScopedDenied GlobalRouteClass = "scoped-denied"
)

// RouteAuthz is one route's authorization classification. Global is empty
// for space-scoped routes (those carry :space_id and are checked against
// the grant's space list).
type RouteAuthz struct {
	Verb   RouteVerb
	Global GlobalRouteClass
}

// routeKey builds the registry key for a route.
func routeKey(method, path string) string {
	return method + " " + path
}

// v2RouteAuthz classifies EVERY /v2 route. Kept in registration order of
// router.go so a diff of the two files reads side by side.
//
// The non-obvious verb calls, recorded:
//   - POST /v2/validate, both search POSTs and the search stream are READS:
//     POST only because the request needs a body; nothing is persisted.
//   - POST …/chats/:chat_id/read is a WRITE: it advances the synced read
//     watermark that every device sees.
//   - POST /v2/spaces is a write AND scoped-denied: even a readwrite grant
//     must not mint spaces outside its list.
//   - GET /v2/spaces/stream is GET /v2/spaces held open and takes its
//     class: it addresses no space, and the service picks the space set — by
//     the same function the list calls, re-run with the key's CURRENT grant
//     whenever it is edited.
//   - GET /v2/auth/whoami is a read, classified service-filtered by
//     reasoning, not by reflex: it is AUTHENTICATED (auth-exempt is
//     impossible inside the gated group — the conformance walk enforces
//     that behaviorally), it addresses no single space, and it discloses
//     nothing the holder cannot already enumerate — the grant echo IS the
//     enforcement boundary, and the space names in its body come from the
//     service's own grant-intersected ListSpaces path, the exact pattern
//     the service-filtered class names. data-free-allow would be wrong:
//     the body carries space data (names).
var v2RouteAuthz = map[string]RouteAuthz{
	// core group (router.go RegisterRoutes)
	routeKey(http.MethodGet, "/v2/auth/whoami"):                                         {Verb: RouteVerbRead, Global: GlobalServiceFiltered},
	routeKey(http.MethodPost, "/v2/validate"):                                           {Verb: RouteVerbRead, Global: GlobalDataFreeAllow},
	routeKey(http.MethodGet, "/v2/spaces"):                                              {Verb: RouteVerbRead, Global: GlobalServiceFiltered},
	routeKey(http.MethodGet, "/v2/spaces/stream"):                                       {Verb: RouteVerbRead, Global: GlobalServiceFiltered},
	routeKey(http.MethodGet, "/v2/spaces/:space_id"):                                    {Verb: RouteVerbRead},
	routeKey(http.MethodPost, "/v2/spaces"):                                             {Verb: RouteVerbWrite, Global: GlobalScopedDenied},
	routeKey(http.MethodPatch, "/v2/spaces/:space_id"):                                  {Verb: RouteVerbWrite},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/objects"):                            {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/objects/:object_id"):                 {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/members"):                            {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/members/me"):                         {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/sync"):                               {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/files/:file_id/content"):             {Verb: RouteVerbRead},
	routeKey(http.MethodHead, "/v2/spaces/:space_id/files/:file_id/content"):            {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/templates"):                          {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/widgets"):                            {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/types"):                              {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/types/:type"):                        {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/properties"):                         {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/properties/:key/options"):            {Verb: RouteVerbRead},
	routeKey(http.MethodPost, "/v2/search"):                                             {Verb: RouteVerbRead, Global: GlobalServiceFiltered},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/search"):                            {Verb: RouteVerbRead},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/search/stream"):                     {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/queries/:query_id/objects"):          {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/queries/:query_id/views"):            {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/collections/:collection_id/objects"): {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/collections/:collection_id/views"):   {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/schemas"):                                             {Verb: RouteVerbRead, Global: GlobalDataFreeAllow},
	routeKey(http.MethodGet, "/v2/schemas/:kind"):                                       {Verb: RouteVerbRead, Global: GlobalDataFreeAllow},
	routeKey(http.MethodGet, "/v2/schemas/ops/:op"):                                     {Verb: RouteVerbRead, Global: GlobalDataFreeAllow},
	// create surface (registerCreateRoutes)
	routeKey(http.MethodPost, "/v2/spaces/:space_id/objects"):           {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/templates"):         {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/types"):             {Verb: RouteVerbWrite},
	routeKey(http.MethodPatch, "/v2/spaces/:space_id/types/:type"):      {Verb: RouteVerbWrite},
	routeKey(http.MethodDelete, "/v2/spaces/:space_id/types/:type"):     {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/properties"):        {Verb: RouteVerbWrite},
	routeKey(http.MethodPatch, "/v2/spaces/:space_id/properties/:key"):  {Verb: RouteVerbWrite},
	routeKey(http.MethodDelete, "/v2/spaces/:space_id/properties/:key"): {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/queries"):           {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/collections"):       {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/files"):             {Verb: RouteVerbWrite},
	// widget surface (registerWidgetRoutes)
	routeKey(http.MethodPost, "/v2/spaces/:space_id/widgets"):              {Verb: RouteVerbWrite},
	routeKey(http.MethodPatch, "/v2/spaces/:space_id/widgets/:widget_id"):  {Verb: RouteVerbWrite},
	routeKey(http.MethodDelete, "/v2/spaces/:space_id/widgets/:widget_id"): {Verb: RouteVerbWrite},
	// edit surface (registerEditRoutes)
	routeKey(http.MethodPatch, "/v2/spaces/:space_id/objects/:object_id"):        {Verb: RouteVerbWrite},
	routeKey(http.MethodDelete, "/v2/spaces/:space_id/objects/:object_id"):       {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/objects/:object_id/restore"): {Verb: RouteVerbWrite},
	// chat surface (registerChatRoutes)
	routeKey(http.MethodGet, "/v2/spaces/:space_id/chats"):                                          {Verb: RouteVerbRead},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/chats"):                                         {Verb: RouteVerbWrite},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/chats/stream"):                                   {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/chats/:chat_id/messages"):                        {Verb: RouteVerbRead},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/chats/:chat_id/messages/stream"):                 {Verb: RouteVerbRead},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/chats/:chat_id/messages"):                       {Verb: RouteVerbWrite},
	routeKey(http.MethodPatch, "/v2/spaces/:space_id/chats/:chat_id/messages/:message_id"):          {Verb: RouteVerbWrite},
	routeKey(http.MethodDelete, "/v2/spaces/:space_id/chats/:chat_id/messages/:message_id"):         {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/chats/:chat_id/messages/:message_id/reactions"): {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/chats/:chat_id/read"):                           {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/chats/:chat_id/status"):                         {Verb: RouteVerbWrite},
	routeKey(http.MethodGet, "/v2/spaces/:space_id/publications"):                                   {Verb: RouteVerbRead},
	routeKey(http.MethodDelete, "/v2/spaces/:space_id/publications/:publication_id"):                {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/objects/:object_id/publish"):                    {Verb: RouteVerbWrite},
	routeKey(http.MethodPost, "/v2/spaces/:space_id/objects/:object_id/discussion"):                 {Verb: RouteVerbWrite},
	// pairing, registered outside the authenticated group by server.registerAuthRoutes
	routeKey(http.MethodPost, "/v2/auth/challenges"): {Verb: RouteVerbWrite, Global: GlobalAuthExempt},
	routeKey(http.MethodPost, "/v2/auth/api_keys"):   {Verb: RouteVerbWrite, Global: GlobalAuthExempt},
	// public documents, registered on the engine root (server
	// registerDocumentationRoutes) — the gate never sees them
	routeKey(http.MethodGet, "/v2/docs/openapi.yaml"): {Verb: RouteVerbRead, Global: GlobalAuthExempt},
	routeKey(http.MethodGet, "/v2/docs/openapi.json"): {Verb: RouteVerbRead, Global: GlobalAuthExempt},
}

// RouteAuthzTable returns a copy of the authorization registry for the
// conformance test in core/api/server (both directions: every registered
// route classified, every classified route registered).
func RouteAuthzTable() map[string]RouteAuthz {
	out := make(map[string]RouteAuthz, len(v2RouteAuthz))
	for key, authz := range v2RouteAuthz {
		out[key] = authz
	}
	return out
}

// neededPerms names the permission a route needs, for the RFC 6750 scope
// string and the 403 messages.
func neededPerms(verb RouteVerb) string {
	if verb == RouteVerbWrite {
		return util.GrantPermsReadWrite
	}
	return util.GrantPermsRead
}

// ensureSpaceGrant enforces the key's space grant on every /v2 request. It
// runs directly after the key-scope gate (deps.KeyScope) and BEFORE the
// service's ensureSpace — which deliberately admits the tech space as an
// ordinary space id, so the tech space is denied here unless explicitly
// granted, like any other space.
//
//   - Grant == nil → pass through: an unscoped/legacy key keeps today's
//     behavior. (An EMPTY grant space list is not "all spaces": AllowsSpace
//     denies everything then — "all" is only the explicit allSpaces flag —
//     see util.ApiGrant.)
//   - :space_id present → the grant must admit it (util.SpaceGrantRefusal:
//     listed, or covered by allSpaces — which never covers the tech space),
//     else 403 space_not_granted naming the grant.
//   - no :space_id → the route must appear in v2RouteAuthz with an explicit
//     global class; an UNREGISTERED route is refused, not allowed (fail
//     closed — the conformance test makes that a CI failure before it can
//     become a runtime 403).
//   - Perms == read on a write-classified route → 403 write_not_granted.
//     A route missing a verb classification counts as write (fail closed).
//
// The route middleware gives the clean 403; the service's
// ensureSpaceGranted consults the same shared check again as the backstop
// for a future route that forgets this middleware or resolves ids
// unusually. techSpaceId arrives at construction (RouteDeps) so the
// tech-space exclusion under allSpaces runs here, before anything admits
// the tech space as an ordinary id.
//
// Last, for a route that addresses a space: writeGrantRequired says whether
// the space takes no changes on this device until the account has a write
// grant (a member's space the coordinator refuses the account's writes to).
// For that space EVERY key is read-only for the length of the request,
// scoped, unscoped and legacy alike: a write-classified route is refused
// with 403 grant_required (the key's own read-only refusal, where it
// applies, comes first, being true whatever the space does), and a read
// route goes on with the downgrade on its context, where the service's
// write backstop reads it. Nothing is persisted, and while nothing is
// refused the function answers false for every space. A request that is let
// in is let in as a whole: its context says so to the handlers of the
// middleware it goes on to call (domain.CtxWithEntryDecided).
func ensureSpaceGrant(techSpaceId string, writeGrantRequired func(spaceId string) bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		grant := util.ApiGrantFromCtx(c.Request.Context())
		authz, classified := v2RouteAuthz[routeKey(c.Request.Method, c.FullPath())]
		spaceId := c.Param(SpaceParam)
		if grant != nil && !admitGrant(c, grant, routeClass{authz: authz, classified: classified}, techSpaceId) {
			return
		}
		if spaceId != "" {
			ctx := c.Request.Context()
			switch {
			case writeGrantRequired == nil || !writeGrantRequired(spaceId):
				ctx = domain.CtxWithEntryDecided(ctx, spaceId)
			case effectiveVerb(authz, classified) == RouteVerbWrite:
				c.Header(util.WwwAuthenticateHeader,
					util.BearerChallengeInsufficientScope(util.SpaceScope(spaceId, util.GrantPermsReadWrite)))
				respondV2Error(c, v2model.WriteGrantRequired(spaceId))
				return
			default:
				ctx = util.CtxWithWriteGrantRequired(ctx, spaceId)
			}
			c.Request = c.Request.WithContext(ctx)
		}
		c.Next()
	}
}

// routeClass is how the registry classifies the route of a request; classified is false
// for a route the registry does not have.
type routeClass struct {
	authz      RouteAuthz
	classified bool
}

// admitGrant applies a key's grant to the request; it answers the refusal
// itself and reports false when the grant does not admit the request.
func admitGrant(c *gin.Context, grant *util.ApiGrant, route routeClass, techSpaceId string) bool {
	authz, classified, spaceId := route.authz, route.classified, c.Param(SpaceParam)
	if spaceId == "" {
		if !classified || authz.Global == "" || (authz.Global == GlobalScopedDenied && !grant.AllSpaces) {
			c.Header(util.WwwAuthenticateHeader, util.BearerChallengeInsufficientScope(""))
			respondV2Error(c, v2model.SpaceNotGranted(globalRouteRefusal(c, classified, authz, grant)))
			return false
		}
	} else if refusal := util.SpaceGrantRefusal(grant, spaceId, techSpaceId); refusal != "" {
		needed := neededPerms(effectiveVerb(authz, classified))
		c.Header(util.WwwAuthenticateHeader,
			util.BearerChallengeInsufficientScope(util.SpaceScope(spaceId, needed)))
		respondV2Error(c, v2model.SpaceNotGranted(refusal))
		return false
	}

	if effectiveVerb(authz, classified) == RouteVerbWrite && !grant.CanWrite() {
		// A global write route (allowed through the branch above) has no
		// space to name: the challenge takes its empty-scope form rather
		// than rendering a malformed "space::readwrite".
		scope := ""
		if spaceId != "" {
			scope = util.SpaceScope(spaceId, util.GrantPermsReadWrite)
		}
		c.Header(util.WwwAuthenticateHeader, util.BearerChallengeInsufficientScope(scope))
		respondV2Error(c, v2model.WriteNotGranted(fmt.Sprintf(
			"%s %s is a write and the key's grant is read-only; granted: %s",
			c.Request.Method, c.FullPath(), grant.Describe())))
		return false
	}
	return true
}

// effectiveVerb treats an unclassified route as a write: for a read-only
// grant the unknown route is then refused, and a widening can only come
// from an explicit registry entry.
func effectiveVerb(authz RouteAuthz, classified bool) RouteVerb {
	if !classified {
		return RouteVerbWrite
	}
	return authz.Verb
}

// globalRouteRefusal words the 403 for a no-space route a scoped key cannot
// use — the deliberate deny (POST /v2/spaces) and the fail-closed default
// for a route the registry does not know.
func globalRouteRefusal(c *gin.Context, classified bool, authz RouteAuthz, grant *util.ApiGrant) string {
	route := c.Request.Method + " " + c.FullPath()
	if classified && authz.Global == GlobalScopedDenied {
		return fmt.Sprintf(
			"%s is not available to a key granted only some spaces: a key that can create spaces it then owns has escaped its grant; granted: %s",
			route, grant.Describe())
	}
	return fmt.Sprintf("%s addresses no single space and is not classified for space-scoped keys — refused fail-closed", route)
}
