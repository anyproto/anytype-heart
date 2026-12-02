package server

// mcp.go — the MCP delivery on the API server: POST /mcp/{tier} carries one
// JSON-RPC message per request (Streamable HTTP, JSON responses only), over
// the same origin policy, bearer authentication and key-scope gate as /v2
// (docs/superpowers/specs/2026-09-18-full-wrapper-in-heart-design.md §3).
//
// Every tool call runs on behalf of the caller: the session's client goes
// through the in-process transport with the bearer the /mcp request
// carried, so the inner /v2 call is authenticated, scoped and grant-gated
// exactly as a REST call with that key — the transport injects nothing.
//
// Sessions exist for the curated tiers, whose handles are state: initialize
// mints an id bound to the key and the tier, and every later message must
// carry it. The full tier is stateless and issues none.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/api/util"
	"github.com/anyproto/anytype-heart/core/api/wrapper"
	"github.com/anyproto/anytype-heart/core/api/wrapper/full"
)

const (
	mcpSessionHeader  = "Mcp-Session-Id"
	mcpProtocolHeader = "MCP-Protocol-Version"

	// mcpSessionIdle ends a curated-tier session nobody has used for this
	// long; the client re-initialises on the 404.
	mcpSessionIdle = 30 * time.Minute
	// mcpMaxSessions and mcpMaxSessionsPerKey cap admission; past them a
	// new initialize is refused with 429 until a session ends or expires.
	mcpMaxSessions       = 64
	mcpMaxSessionsPerKey = 8
	// mcpMaxQueue bounds the calls waiting on one session's serialized
	// runner; past it a call is refused with 429 instead of queueing.
	mcpMaxQueue = 8
	// mcpCallTimeout bounds one tool call end to end, from its arrival: the
	// wait for a slot and the body's arrival count against it.
	mcpCallTimeout = 60 * time.Second
	// mcpMaxCallsPerKey bounds the calls one key has in flight across all
	// tiers and sessions, taken before the body is read.
	mcpMaxCallsPerKey = 8
	// mcpAdmitWait bounds how long a call over mcpMaxCallsPerKey waits for
	// one of the key's slots before it is refused with 429. Clients fire
	// parallel read bursts (a read-back of every object they just made), and
	// refusing the ninth call at once failed calls a moment's wait would
	// have served.
	mcpAdmitWait = 30 * time.Second
	// mcpMaxWaitingPerKey bounds the calls one key may have waiting for a
	// slot; past it a call is refused at once, so a runaway client cannot
	// park an unbounded number of requests.
	mcpMaxWaitingPerKey = 64
)

// mcpProtocolVersions are the revisions the HTTP delivery answers, oldest
// first; the last is what an unknown request gets. Chosen for this
// delivery rather than reused from stdio: the profile below refuses
// batches, which 2025-03-26 allowed.
var mcpProtocolVersions = []string{"2025-06-18", "2025-11-25"}

// mcpSession is one curated-tier conversation: its MCP loop over a Runner
// whose client carries the key that opened it. A reserved session (server
// still nil) counts against the caps but resolves for nobody.
type mcpSession struct {
	id       string
	key      string
	tier     wrapper.Tier
	server   *wrapper.MCPServer
	lastUsed time.Time
	// slots bounds the calls queued on this session (mcpMaxQueue).
	slots chan struct{}
}

// mcpSessions is the session table and the per-key call gates.
type mcpSessions struct {
	mu        sync.Mutex
	byId      map[string]*mcpSession
	gates     map[string]*mcpKeyGate
	now       func() time.Time
	idle      time.Duration
	maxTotal  int
	maxPerKey int
	callsPer  int
	// admitWait and maxWaiting are mcpAdmitWait and mcpMaxWaitingPerKey,
	// fields so a test can shorten the wait
	admitWait  time.Duration
	maxWaiting int
	// granted, when set, runs as a call is granted a slot and before admit
	// rechecks that the call is still live: a test seam, nil in production
	granted func()
}

// mcpKeyGate is one key's call slots and the count of calls waiting for one.
type mcpKeyGate struct {
	slots   chan struct{}
	waiting int // guarded by mcpSessions.mu
}

func newMCPSessions() *mcpSessions {
	return &mcpSessions{byId: map[string]*mcpSession{}, gates: map[string]*mcpKeyGate{}, now: time.Now,
		idle: mcpSessionIdle, maxTotal: mcpMaxSessions, maxPerKey: mcpMaxSessionsPerKey, callsPer: mcpMaxCallsPerKey,
		admitWait: mcpAdmitWait, maxWaiting: mcpMaxWaitingPerKey}
}

var errMCPSessionCap = errors.New("too many MCP sessions")

// mcpRefusal is why admit turned a call away, and the HTTP status that says it.
type mcpRefusal struct {
	status  int
	message string
}

// admit takes one of the key's call slots before anything about the request
// is read; the returned release gives it back. A key at its limit queues:
// the call waits for a slot up to admitWait, and gives up early when its
// request ends (ctx) or the server closes (closing, nil for never). It is
// refused when the wait runs out, or at once when maxWaiting calls of the
// key are already waiting; the refusal says which.
//
// A slot granted to a call that ended, or on a server that closed, while it
// waited goes straight back: select picks among ready cases at random, so a
// slot and the end of the request can arrive together, and a call nobody
// will answer must not hold a slot the next waiter could use.
func (m *mcpSessions) admit(ctx context.Context, closing <-chan struct{}, key string) (func(), *mcpRefusal) {
	m.mu.Lock()
	gate, ok := m.gates[key]
	if !ok {
		gate = &mcpKeyGate{slots: make(chan struct{}, m.callsPer)}
		m.gates[key] = gate
	}
	m.mu.Unlock()
	release := func() { <-gate.slots }
	busy := fmt.Sprintf("too many MCP calls in flight for this key: at most %d run at once", m.callsPer)
	granted := func() (func(), *mcpRefusal) {
		if m.granted != nil {
			m.granted()
		}
		if refusal := mcpCallEnded(ctx, closing, busy); refusal != nil {
			release()
			return nil, refusal
		}
		return release, nil
	}
	select {
	case gate.slots <- struct{}{}:
		return granted()
	default:
	}
	m.mu.Lock()
	if gate.waiting >= m.maxWaiting {
		m.mu.Unlock()
		return nil, &mcpRefusal{http.StatusTooManyRequests,
			fmt.Sprintf("%s, and %d more are already waiting; retry once fewer calls are running", busy, m.maxWaiting)}
	}
	gate.waiting++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		gate.waiting--
		m.mu.Unlock()
	}()
	timer := time.NewTimer(m.admitWait)
	defer timer.Stop()
	select {
	case gate.slots <- struct{}{}:
		return granted()
	case <-timer.C:
		return nil, &mcpRefusal{http.StatusTooManyRequests,
			fmt.Sprintf("%s, and this call waited %s for one without getting it; retry once fewer calls are running", busy, m.admitWait)}
	case <-ctx.Done():
		return nil, mcpCallEnded(ctx, closing, busy)
	case <-closing:
		return nil, mcpCallEnded(ctx, closing, busy)
	}
}

// mcpCallEnded is the refusal for a call that can no longer be served: the
// server is closing, or the request ended. Nil while the call is live.
func mcpCallEnded(ctx context.Context, closing <-chan struct{}, busy string) *mcpRefusal {
	select {
	case <-closing:
		return &mcpRefusal{http.StatusServiceUnavailable, "the API server is shutting down; retry once it is back"}
	default:
	}
	if ctx.Err() != nil {
		return &mcpRefusal{http.StatusTooManyRequests, busy + ", and the request ended while it waited"}
	}
	return nil
}

// mcpClosing is the signal that this server is closing: every shutdown and
// rebind of the API calls CloseStreams on the server it replaces, before
// the HTTP server's own Shutdown, which neither cancels a request still
// waiting for a slot nor answers it.
func (srv *Server) mcpClosing() <-chan struct{} {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.streamsClosingLocked()
}

// reserve admits a new session for key on tier, or refuses at a cap,
// before anything is built for it. Expired sessions are swept first so a
// cap is counted over live ones. The caller fills the server in (ready) or
// gives the reservation back (release).
func (m *mcpSessions) reserve(key string, tier wrapper.Tier) (*mcpSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	perKey := 0
	for id, s := range m.byId {
		if now.Sub(s.lastUsed) > m.idle {
			delete(m.byId, id)
			continue
		}
		if s.key == key {
			perKey++
		}
	}
	if len(m.byId) >= m.maxTotal || perKey >= m.maxPerKey {
		return nil, errMCPSessionCap
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("mint session id: %w", err)
	}
	s := &mcpSession{id: hex.EncodeToString(b[:]), key: key, tier: tier, lastUsed: now, slots: make(chan struct{}, mcpMaxQueue)}
	m.byId[s.id] = s
	return s, nil
}

// ready makes a reserved session usable.
func (m *mcpSessions) ready(s *mcpSession, server *wrapper.MCPServer) {
	m.mu.Lock()
	s.server = server
	m.mu.Unlock()
}

// release gives a reservation back.
func (m *mcpSessions) release(s *mcpSession) {
	m.mu.Lock()
	delete(m.byId, s.id)
	m.mu.Unlock()
}

// live returns the session id names if key opened it on tier and it has
// not idled out. A foreign key, another tier, a reservation and an expired
// or unknown id are one answer: the caller learns nothing about sessions
// that are not its own. touch refreshes the idle clock.
func (m *mcpSessions) live(id, key string, tier wrapper.Tier, touch bool) (*mcpSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.byId[id]
	if !ok {
		return nil, false
	}
	now := m.now()
	if now.Sub(s.lastUsed) > m.idle {
		delete(m.byId, id)
		return nil, false
	}
	if s.key != key || s.tier != tier || s.server == nil {
		return nil, false
	}
	if touch {
		s.lastUsed = now
	}
	return s, true
}

// end removes a live session the key owns on the tier.
func (m *mcpSessions) end(id, key string, tier wrapper.Tier) bool {
	if _, ok := m.live(id, key, tier, false); !ok {
		return false
	}
	m.mu.Lock()
	delete(m.byId, id)
	m.mu.Unlock()
	return true
}

// registerMCPRoutes mounts the delivery under the shared gates.
func (srv *Server) registerMCPRoutes(router *gin.Engine, mw apicore.ClientCommands) {
	if srv.mcp == nil {
		srv.mcp = newMCPSessions()
	}
	group := router.Group("/mcp")
	group.Use(srv.ensureAuthenticated(mw))
	group.Use(ensureJsonApiScope())
	group.POST("/:tier", srv.handleMCPPost)
	group.DELETE("/:tier", srv.handleMCPDelete)
	group.GET("/:tier", srv.handleMCPGet)
}

// servedTier parses the route's tier; the CLI's ParseTier does not know
// the full tier, which only this delivery serves.
func servedTier(s string) (wrapper.Tier, bool) {
	switch wrapper.Tier(s) {
	case wrapper.TierSmall, wrapper.TierLarge, wrapper.TierFull:
		return wrapper.Tier(s), true
	}
	return "", false
}

// bearerOf returns the key the authenticated request carried.
func bearerOf(c *gin.Context) string {
	return strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
}

// inProcessClient builds the client a session's tools call /v2 through:
// the in-process transport, resolving the engine per request, with the
// caller's own key — never another.
func (srv *Server) inProcessClient(bearer string) *wrapper.Client {
	client := wrapper.NewClient(InProcessBaseURL, bearer)
	client.HTTP = &http.Client{Transport: NewInProcessTransport(srv.resolveEngine), Timeout: mcpCallTimeout}
	return client
}

// resolveEngine is the in-process transport's engine source.
func (srv *Server) resolveEngine() (http.Handler, error) {
	if srv.engine == nil {
		return nil, errors.New("api engine is not built")
	}
	return srv.engine, nil
}

// errNoFullTable is the composition gap: this server was built without the
// full table.
var errNoFullTable = errors.New("the full tool table is not available on this server")

// mcpServerFor builds the MCP loop for one tier over the caller's client.
func (srv *Server) mcpServerFor(tier wrapper.Tier, bearer string) (*wrapper.MCPServer, error) {
	client := srv.inProcessClient(bearer)
	var server *wrapper.MCPServer
	if tier == wrapper.TierFull {
		if srv.fullTable == nil {
			return nil, errNoFullTable
		}
		table, err := srv.fullTable()
		if err != nil {
			return nil, fmt.Errorf("full tool table: %w", err)
		}
		server = wrapper.NewMCPServerOver(full.NewExecutor(client, table), tier, InProcessBaseURL)
	} else {
		server = wrapper.NewMCPServer(wrapper.NewRunner(client, wrapper.NewMemoryStore()), tier)
	}
	server.SetProtocolVersions(mcpProtocolVersions...)
	return server, nil
}

// mcpRefuse answers an HTTP-level refusal in the shared error shape.
func mcpRefuse(c *gin.Context, status int, message string) {
	c.AbortWithStatusJSON(status, util.CodeToApiError(status, message))
}

// mcpPreamble checks what every method shares: the tier and the protocol
// version header. It answers the refusal itself and reports whether to go
// on.
func mcpPreamble(c *gin.Context) (wrapper.Tier, bool) {
	tier, ok := servedTier(c.Param("tier"))
	if !ok {
		mcpRefuse(c, http.StatusNotFound,
			fmt.Sprintf("unknown MCP tier %q — tiers: %s, %s, %s", c.Param("tier"), wrapper.TierSmall, wrapper.TierLarge, wrapper.TierFull))
		return "", false
	}
	if v := c.GetHeader(mcpProtocolHeader); v != "" && !supportedMCPVersion(v) {
		mcpRefuse(c, http.StatusBadRequest,
			fmt.Sprintf("unsupported %s %q — this server speaks %s", mcpProtocolHeader, v, strings.Join(mcpProtocolVersions, ", ")))
		return "", false
	}
	return tier, true
}

// errBodyTimeout is a request body that did not arrive in time.
var errBodyTimeout = errors.New("request body read timed out")

// readBodyBy reads at most limit bytes, and gives up at by. The read
// deadline is set on the connection where the server supports it; the
// timer is the backstop that ends the wait regardless.
func readBodyBy(c *gin.Context, limit int64, by time.Time) ([]byte, error) {
	if err := http.NewResponseController(c.Writer).SetReadDeadline(by); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, fmt.Errorf("set the read deadline: %w", err)
	}
	body := http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	type read struct {
		data []byte
		err  error
	}
	done := make(chan read, 1)
	go func() {
		data, err := io.ReadAll(body)
		done <- read{data, err}
	}()
	timer := time.NewTimer(time.Until(by))
	defer timer.Stop()
	select {
	case r := <-done:
		return r.data, r.err
	case <-timer.C:
		return nil, errBodyTimeout
	}
}

// mcpBodyTimeout bounds how long one message may take to arrive.
var mcpBodyTimeout = 10 * time.Second

// mcpBodyDeadline is when a call's body must have arrived: mcpBodyTimeout
// from now, but never past the call's own deadline, so a slow body cannot
// carry the call past it. callBound reports that the call's deadline is the
// nearer one.
func mcpBodyDeadline(now, call time.Time) (by time.Time, callBound bool) {
	by = now.Add(mcpBodyTimeout)
	if call.Before(by) {
		return call, true
	}
	return by, false
}

// handleMCPPost serves one message. The order is the admission contract:
// the key's call slot is taken before the body is read (a key at its limit
// waits for one, boundedly); the message is classified before anything is
// built for it; a session is reserved against the caps before its runner
// exists; and the slot is given back only when every handler the call
// started has returned.
//
// A call has one deadline, mcpCallTimeout from its arrival, fixed before it
// is admitted. The wait for a slot, the body's arrival and the run all
// count against it: the body read stops at it, and the handler runs under a
// context that carries it, so a call that queued and then sent its body
// slowly is answered by the same moment as one that did neither.
func (srv *Server) handleMCPPost(c *gin.Context) {
	deadline := time.Now().Add(mcpCallTimeout)
	tier, ok := mcpPreamble(c)
	if !ok {
		return
	}
	bearer := bearerOf(c)
	releaseKey, refusal := srv.mcp.admit(c.Request.Context(), srv.mcpClosing(), bearer)
	if refusal != nil {
		mcpRefuse(c, refusal.status, refusal.message)
		return
	}
	var releases []func()
	releases = append(releases, releaseKey)
	lease := NewCallLease(func() {
		for _, r := range releases {
			r()
		}
	})
	defer lease.Done()

	bodyBy, callBound := mcpBodyDeadline(time.Now(), deadline)
	body, err := readBodyBy(c, wrapper.MCPMaxMessageBytes, bodyBy)
	if err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			mcpRefuse(c, http.StatusRequestEntityTooLarge, fmt.Sprintf("one MCP message may be at most %d bytes", wrapper.MCPMaxMessageBytes))
		case errors.Is(err, errBodyTimeout) && callBound:
			mcpRefuse(c, http.StatusRequestTimeout,
				fmt.Sprintf("the message did not arrive within the call's %s limit, which counts the wait for a slot", mcpCallTimeout))
		case errors.Is(err, errBodyTimeout):
			mcpRefuse(c, http.StatusRequestTimeout, fmt.Sprintf("the message did not arrive within %s", mcpBodyTimeout))
		default:
			mcpRefuse(c, http.StatusBadRequest, "read request body: "+err.Error())
		}
		return
	}

	classified := wrapper.ClassifyMessage(body)
	switch classified.Kind {
	case wrapper.MessageInvalid:
		c.JSON(http.StatusBadRequest, classified.Response)
		return
	case wrapper.MessageNotification, wrapper.MessageResponse:
		// acknowledged, run nothing; a curated-tier notification that names
		// a session must still name a live one of the caller's
		if id := c.GetHeader(mcpSessionHeader); id != "" && tier != wrapper.TierFull {
			if _, ok := srv.mcp.live(id, bearer, tier, true); !ok {
				mcpRefuse(c, http.StatusNotFound, "unknown or expired MCP session — start a new one with initialize")
				return
			}
		}
		c.Status(http.StatusAccepted)
		return
	}

	var server *wrapper.MCPServer
	var session *mcpSession
	switch {
	case tier == wrapper.TierFull:
		// stateless: one loop per request, nothing kept
		server, err = srv.mcpServerFor(tier, bearer)
		if err != nil {
			mcpBuildFailed(c, err)
			return
		}
	case c.GetHeader(mcpSessionHeader) != "":
		session, ok = srv.mcp.live(c.GetHeader(mcpSessionHeader), bearer, tier, true)
		if !ok {
			mcpRefuse(c, http.StatusNotFound,
				"unknown or expired MCP session — start a new one with initialize and no "+mcpSessionHeader)
			return
		}
		server = session.server
	case classified.Method == "initialize":
		session, err = srv.mcp.reserve(bearer, tier)
		if err != nil {
			if errors.Is(err, errMCPSessionCap) {
				mcpRefuse(c, http.StatusTooManyRequests,
					"too many MCP sessions for this key or this server — end one (DELETE with its "+mcpSessionHeader+") or wait for one to expire")
				return
			}
			mcpRefuse(c, http.StatusInternalServerError, err.Error())
			return
		}
		server, err = srv.mcpServerFor(tier, bearer)
		if err != nil {
			srv.mcp.release(session)
			mcpBuildFailed(c, err)
			return
		}
		srv.mcp.ready(session, server)
	default:
		mcpRefuse(c, http.StatusBadRequest,
			mcpSessionHeader+" is required on the "+string(tier)+" tier after initialize — send initialize first and echo the id it returns")
		return
	}

	if session != nil {
		select {
		case session.slots <- struct{}{}:
			releases = append(releases, func() { <-session.slots })
		default:
			mcpRefuse(c, http.StatusTooManyRequests,
				fmt.Sprintf("too many calls queued on this MCP session (at most %d) — wait for one to finish", mcpMaxQueue))
			return
		}
	}
	ctx, cancel := context.WithDeadline(WithCallLease(c.Request.Context(), lease), deadline)
	defer cancel()
	handled := server.HandleMessage(ctx, body)
	if session != nil && handled.Kind == wrapper.MessageRequest && handled.Method == "initialize" {
		c.Header(mcpSessionHeader, session.id)
	}
	c.JSON(http.StatusOK, handled.Response)
}

// mcpBuildFailed answers a failure to build the tier's loop: a missing
// table is a composition gap (503), a derivation failure a defect (500).
func mcpBuildFailed(c *gin.Context, err error) {
	if errors.Is(err, errNoFullTable) {
		mcpRefuse(c, http.StatusServiceUnavailable, err.Error())
		return
	}
	mcpRefuse(c, http.StatusInternalServerError, err.Error())
}

// handleMCPGet: this delivery pushes nothing, so there is no stream to
// open — but a GET naming a session that is not live is told so first, the
// way every other method is.
func (srv *Server) handleMCPGet(c *gin.Context) {
	tier, ok := mcpPreamble(c)
	if !ok {
		return
	}
	if id := c.GetHeader(mcpSessionHeader); id != "" {
		if _, ok := srv.mcp.live(id, bearerOf(c), tier, false); !ok {
			mcpRefuse(c, http.StatusNotFound, "unknown or expired MCP session")
			return
		}
	}
	c.Header("Allow", "POST, DELETE")
	mcpRefuse(c, http.StatusMethodNotAllowed,
		"the MCP endpoint takes POST (one JSON-RPC message) and DELETE (end the session); it pushes nothing, so there is no GET stream")
}

// handleMCPDelete ends a curated-tier session.
func (srv *Server) handleMCPDelete(c *gin.Context) {
	tier, ok := mcpPreamble(c)
	if !ok {
		return
	}
	id := c.GetHeader(mcpSessionHeader)
	if tier == wrapper.TierFull || id == "" {
		mcpRefuse(c, http.StatusBadRequest,
			"DELETE ends a small or large tier session named by "+mcpSessionHeader+"; the full tier keeps none")
		return
	}
	if !srv.mcp.end(id, bearerOf(c), tier) {
		mcpRefuse(c, http.StatusNotFound, "unknown or expired MCP session")
		return
	}
	c.Status(http.StatusNoContent)
}

func supportedMCPVersion(v string) bool {
	for _, s := range mcpProtocolVersions {
		if s == v {
			return true
		}
	}
	return false
}
