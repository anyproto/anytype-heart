package apiv2

// middleware.go holds the API v2 plumbing that lives at the HTTP layer:
// the C8 idempotency store/middleware, C9 dry-run handling, and the C6
// error responder.

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/anyproto/anytype-heart/core/api/util"
	v2handler "github.com/anyproto/anytype-heart/core/api/v2/handler"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

const (
	// IdempotencyKeyHeader is the C8 request header.
	IdempotencyKeyHeader = "Idempotency-Key"
	// idempotencyMaxEntries bounds the in-process store (LRU eviction);
	// persistence across restart is not required for v2.0 (§8).
	idempotencyMaxEntries = 1024
	// idempotencyMaxBody caps stored replay bodies; larger responses are
	// not replayable and simply re-execute.
	idempotencyMaxBody = 1 << 20 // 1 MiB
	// MaxRequestBody bounds the request body the idempotency middleware
	// buffers before the handler runs (C3). Without it, io.ReadAll here is
	// unbounded and bypasses the per-handler size caps (e.g. /v2/validate),
	// so a keyed POST with a huge body could OOM the process. Sized to match
	// the largest handler cap (validate = 10 MiB).
	MaxRequestBody = 10 << 20 // 10 MiB

	// idempotencyPrefixBytes bounds what a streamed upload contributes to its
	// idempotency identity. Large enough that a multipart prefix carries the
	// boundary, part headers, filename and the file's opening bytes; small
	// enough that a keyed upload no longer buffers whole files in RAM.
	idempotencyPrefixBytes = 64 << 10 // 64 KiB
)

// storedResult is a replayable response.
type storedResult struct {
	bodyHash    string
	status      int
	contentType string
	headers     http.Header
	body        []byte
}

// maxIdempotencyKeyLen bounds an Idempotency-Key. The store is keyed on the
// key string and holds idempotencyMaxEntries of them, so an unbounded key is
// an unbounded allocation per entry. The wrapper applies the same bound
// before it sends (core/api/wrapper.ValidIdempotencyKey).
const maxIdempotencyKeyLen = 255

// validIdempotencyKey reports whether key is 1..255 visible ASCII
// characters (0x21–0x7E).
func validIdempotencyKey(key string) bool {
	if key == "" || len(key) > maxIdempotencyKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// idempotencyStore is the in-process C8 store: (credential, space,
// Idempotency-Key) →
// (body-hash, stored result), bounded LRU.
type idempotencyStore struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   *list.List               // front = most recent
	pending map[string]chan struct{} // in-flight reservations (M4)
	max     int
}

type idempotencyEntry struct {
	key    string
	result storedResult
}

func newIdempotencyStore(maxEntries int) *idempotencyStore {
	return &idempotencyStore{
		entries: map[string]*list.Element{},
		order:   list.New(),
		pending: map[string]chan struct{}{},
		max:     maxEntries,
	}
}

func idempotencyStoreKey(spaceId, key string) string {
	return spaceId + "\x00" + key
}

// idempotencyScope isolates a caller's retries from every other credential.
// Authentication installs ApiKeyInfo before the v2 route middleware runs.
// The empty fallback keeps the middleware usable by isolated unit routers.
func idempotencyScope(c *gin.Context) string {
	spaceId := c.Param("space_id")
	if info, ok := util.ApiKeyInfoFromCtx(c.Request.Context()); ok {
		return info.Id + "\x00" + spaceId
	}
	return spaceId
}

// begin claims (space, key) for execution or returns a completed result to
// replay (M4). It blocks while another request with the same key is in-flight,
// then re-checks — so concurrent retries never double-execute. When it returns
// owner=true the caller MUST call finish exactly once (use defer, so a handler
// panic still releases the reservation).
func (s *idempotencyStore) begin(spaceId, key string) (result storedResult, replay bool, owner bool) {
	storeKey := idempotencyStoreKey(spaceId, key)
	for {
		s.mu.Lock()
		if el, ok := s.entries[storeKey]; ok {
			s.order.MoveToFront(el)
			res := el.Value.(*idempotencyEntry).result
			s.mu.Unlock()
			return res, true, false
		}
		if ch, ok := s.pending[storeKey]; ok {
			s.mu.Unlock()
			<-ch // wait for the in-flight owner, then re-check
			continue
		}
		s.pending[storeKey] = make(chan struct{})
		s.mu.Unlock()
		return storedResult{}, false, true
	}
}

// finish releases the reservation taken by begin, storing result for replay
// when it is non-nil (only successful responses are cached; a nil result lets
// a subsequent retry re-execute).
func (s *idempotencyStore) finish(spaceId, key string, result *storedResult) {
	storeKey := idempotencyStoreKey(spaceId, key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if result != nil {
		s.putLocked(storeKey, *result)
	}
	if ch, ok := s.pending[storeKey]; ok {
		close(ch)
		delete(s.pending, storeKey)
	}
}

// putLocked stores a result under storeKey, evicting the least recent entry
// beyond the bound. The caller holds s.mu.
func (s *idempotencyStore) putLocked(storeKey string, result storedResult) {
	if el, ok := s.entries[storeKey]; ok {
		el.Value.(*idempotencyEntry).result = result
		s.order.MoveToFront(el)
		return
	}
	s.entries[storeKey] = s.order.PushFront(&idempotencyEntry{key: storeKey, result: result})
	for s.order.Len() > s.max {
		last := s.order.Back()
		s.order.Remove(last)
		delete(s.entries, last.Value.(*idempotencyEntry).key)
	}
}

// get returns the stored result for (space, key), refreshing recency.
func (s *idempotencyStore) get(spaceId, key string) (storedResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.entries[idempotencyStoreKey(spaceId, key)]
	if !ok {
		return storedResult{}, false
	}
	s.order.MoveToFront(el)
	return el.Value.(*idempotencyEntry).result, true
}

// put stores a result for (space, key) directly (used in tests; the request
// path goes through begin/finish).
func (s *idempotencyStore) put(spaceId, key string, result storedResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(idempotencyStoreKey(spaceId, key), result)
}

// bodyRecorder captures the response for replay while streaming it through.
type bodyRecorder struct {
	gin.ResponseWriter
	buf      bytes.Buffer
	overflow bool
}

func (r *bodyRecorder) Write(p []byte) (int, error) {
	if r.buf.Len()+len(p) > idempotencyMaxBody {
		r.overflow = true
	} else {
		r.buf.Write(p)
	}
	return r.ResponseWriter.Write(p)
}

// isStreamedUpload reports whether the body is a file being streamed rather
// than a JSON document. Only multipart qualifies: every other v2 body is a
// bounded JSON payload whose exact bytes are the request identity.
func isStreamedUpload(r *http.Request) bool {
	return strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/")
}

// ensureIdempotency implements C8 on mutation routes (POST, PATCH, and
// every registered v2 DELETE: chat message, type, and property deletes
// alike, so C8 reads "every v2
// mutation" with no per-route exceptions): replay with the same key and
// body returns the stored result; the same key with a different body → 409
// idempotency_conflict. Requests without the header pass through. PATCH is
// where a blind agent retry does the most damage — a retried successful
// insert_blocks duplicates blocks, a retried delete_block 404s misleadingly —
// so the middleware covers it like POST.
//
// The gate is a METHOD classifier, not a route list, so PUT stays in the
// set even though v2 registers no PUT route since the full-document
// replace was removed (§8.27): a future mutation method must be covered by
// construction, never by remembering to widen this switch.
func ensureIdempotency(store *idempotencyStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.GetHeader(IdempotencyKeyHeader)
		switch c.Request.Method {
		case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
		default:
			c.Next()
			return
		}
		if key == "" {
			c.Next()
			return
		}
		if !validIdempotencyKey(key) {
			respondV2Error(c, v2model.ValidationFailed("the Idempotency-Key header is not a usable key",
				v2model.Issue{Path: IdempotencyKeyHeader, Message: fmt.Sprintf("a key is 1 to %d visible ASCII characters; this one is %d bytes", maxIdempotencyKeyLen, len(key)),
					Hint: "send a short random token, such as a UUID, and reuse it only when retrying the same request"}))
			return
		}

		// A streamed upload's body IS the file, so buffering it to hash was
		// both a memory cost and — worse — a 10 MiB ceiling that appeared
		// only when the caller sent the header C8 tells every mutation to
		// send (surface review M4). The disciplined agent was the one that
		// could not upload a large file, and the 413 named the body, never
		// the header, so it steered towards shrinking the file.
		//
		// For those requests the identity is a BOUNDED PREFIX plus the
		// declared length rather than the whole body: for multipart that
		// prefix covers the boundary, the part headers, the filename and the
		// file's opening bytes, so two genuinely different uploads still
		// differ in it and still earn their 409. Two uploads identical in
		// both length and first 64 KiB replay instead of conflicting — a
		// narrower guarantee than the exact-body hash, recorded in §8.15 and
		// bounded to this content type.
		var body []byte
		streamed := isStreamedUpload(c.Request)
		if streamed {
			prefix, err := io.ReadAll(io.LimitReader(c.Request.Body, idempotencyPrefixBytes))
			if err != nil {
				respondV2Error(c, v2model.ValidationFailed("read request body: "+err.Error()))
				return
			}
			// the unread remainder keeps streaming to the handler
			c.Request.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(prefix), c.Request.Body), c.Request.Body}
			body = prefix
		} else {
			read, err := io.ReadAll(io.LimitReader(c.Request.Body, MaxRequestBody+1))
			if err != nil {
				respondV2Error(c, v2model.ValidationFailed("read request body: "+err.Error()))
				return
			}
			if len(read) > MaxRequestBody {
				respondV2Error(c, v2model.RequestTooLarge(fmt.Sprintf("request body exceeds the %d-byte limit", MaxRequestBody)))
				return
			}
			c.Request.Body = io.NopCloser(bytes.NewReader(read))
			body = read
		}
		// The hash identifies the whole request, not just its body:
		//   - method and path, because PATCH carries the target object in the
		//     PATH — two byte-identical edits to different objects under one
		//     reused key would otherwise replay the first object's success
		//     with its etag, silently leaving the second object unedited
		//     (no error an agent could repair from);
		//   - the query string, because a ?dry_run=true request and its later
		//     real twin share a body but must never replay for each other
		//     (C8/C9).
		hasher := sha256.New()
		for _, part := range []string{c.Request.Method, c.Request.URL.Path, c.Request.URL.RawQuery} {
			hasher.Write([]byte(part))
			hasher.Write([]byte{0})
		}
		if streamed {
			// the declared length joins the prefix, so the same opening bytes
			// with a different total are still a different request
			hasher.Write([]byte(strconv.FormatInt(c.Request.ContentLength, 10)))
			hasher.Write([]byte{0})
		}
		hasher.Write(body)
		bodyHash := hex.EncodeToString(hasher.Sum(nil))
		scope := idempotencyScope(c)

		stored, replay, owner := store.begin(scope, key)
		if replay {
			if stored.bodyHash != bodyHash {
				respondV2Error(c, v2model.NewError(http.StatusConflict, v2model.CodeIdempotencyConflict,
					"Idempotency-Key was already used with a different request body — use a fresh key per distinct request"))
				return
			}
			for name, values := range stored.headers {
				c.Writer.Header()[name] = append([]string(nil), values...)
			}
			c.Header("Idempotency-Replayed", "true")
			c.Data(stored.status, stored.contentType, stored.body)
			c.Abort()
			return
		}
		_ = owner // begin returns owner==true here; finish is deferred below

		// Release the reservation on the way out — via defer so a handler panic
		// (recovered upstream by gin.Recovery) still frees waiters (M4). result
		// stays nil unless the handler succeeded, so a failed/ panicked request
		// is not cached and a retry re-executes.
		var result *storedResult
		defer func() { store.finish(scope, key, result) }()

		recorder := &bodyRecorder{ResponseWriter: c.Writer}
		c.Writer = recorder
		c.Next()

		// only successful results replay; failures may be retried fresh
		status := recorder.Status()
		if status >= 200 && status < 300 && !recorder.overflow {
			result = &storedResult{
				bodyHash:    bodyHash,
				status:      status,
				contentType: recorder.Header().Get("Content-Type"),
				headers:     replayableHeaders(recorder.Header()),
				body:        append([]byte(nil), recorder.buf.Bytes()...),
			}
		}
	}
}

// replayableHeaders is what a stored result keeps of its response headers:
// all of them but the ones about the request that was served rather than
// its result. Those are the write rate limit's pacing headers and
// Retry-After, which the server's limiter sets on every write: a replay is
// a request of its own, and carries the values the limiter gave it, not the
// first request's.
func replayableHeaders(header http.Header) http.Header {
	kept := header.Clone()
	for name := range kept {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "ratelimit-") || strings.HasPrefix(lower, "x-rate-limit-") || lower == "retry-after" {
			delete(kept, name)
		}
	}
	return kept
}

// dryRunKey is the context key ensureDryRun sets.
const dryRunKey = "dry_run"

// ensureDryRun parses the C9 ?dry_run=true flag into the request context.
func ensureDryRun() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Query("dry_run") {
		case "", "false":
			c.Set(dryRunKey, false)
		case "true":
			c.Set(dryRunKey, true)
		default:
			respondV2Error(c, v2model.ValidationFailed("invalid dry_run value",
				v2model.Issue{Path: "dry_run", Message: "allowed values: true, false"}))
			return
		}
		c.Next()
	}
}

// createMissingOptionsKey is the context key ensureCreateMissingOptions sets.
const createMissingOptionsKey = "create_missing_options"

// ensureCreateMissingOptions parses ?create_missing_options=true — the explicit consent a
// write needs before an unmatched select value MINTS an option.
//
// It defaults OFF and fails loud. A select value that names no existing
// option is far more often a typo, a hallucinated label or a stale name than
// a deliberate new option, and minting one silently is unreversible in
// practice: the option joins the property's vocabulary for every object and
// every member of the space, and nothing in the response says a write did
// more than it was asked to. The same reasoning is why Airtable's `typecast`
// and monday's `create_labels_if_missing` both default off.
//
// Group-wide like dry_run, and for the same reason: one parse, one closed
// value set, one refusal — a mutation route added tomorrow inherits the gate
// rather than having to remember it.
func ensureCreateMissingOptions() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Query("create_missing_options") {
		case "", "false":
			c.Set(createMissingOptionsKey, false)
		case "true":
			c.Set(createMissingOptionsKey, true)
		default:
			respondV2Error(c, v2model.ValidationFailed("invalid create_missing_options value",
				v2model.Issue{Path: "create_missing_options", Message: "allowed values: true, false"}))
			return
		}
		c.Next()
	}
}

// respondV2Error writes a C6 error envelope and aborts the request.
func respondV2Error(c *gin.Context, err error) {
	v2handler.RespondError(c, err)
}
