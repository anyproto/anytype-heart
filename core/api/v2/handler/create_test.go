package v2handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/gogo/protobuf/types"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// withDryRunFlag mimics the server's ensureDryRun middleware for handler
// tests: it parses ?dry_run into the context flag the handlers read.
func withDryRunFlag() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(v2DryRunContextKey, c.Query("dry_run") == "true")
		c.Next()
	}
}

// addLiveTaskType gives the fixture's space the Task type: a built-in type is
// usable only where the space has it, and nothing installs one on first use.
func addLiveTaskType(t *testing.T, fx *v2HandlerFixture) {
	t.Helper()
	fx.store.AddObjects(t, "space1", []objectstore.TestObject{{
		bundle.RelationKeyId:                domain.String("type-task"),
		bundle.RelationKeyUniqueKey:         domain.String("ot-task"),
		bundle.RelationKeyApiObjectKey:      domain.String("task"),
		bundle.RelationKeyName:              domain.String("Task"),
		bundle.RelationKeyResolvedLayout:    domain.Int64(int64(model.ObjectType_objectType)),
		bundle.RelationKeyRecommendedLayout: domain.Int64(int64(model.ObjectType_todo)),
	}})
}

func TestCreateObjectHandler(t *testing.T) {
	t.Run("a created object responds 201 with id and etag", func(t *testing.T) {
		// given
		fx := newV2HandlerFixture(t)
		addLiveTaskType(t, fx)
		fx.router.POST("/v2/spaces/:space_id/objects", withDryRunFlag(), CreateObjectHandler(fx.svc))
		fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, "space1", mock.Anything, mock.Anything).
			Return(apicore.CreateOutcome{Id: "newObj"}, nil)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, "space1", "newObj").
			Return(apicore.ObjectRead{Heads: []string{"h"}}, nil)

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/objects",
			strings.NewReader(`{"type":"task","name":"Buy milk"}`))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then
		require.Equal(t, http.StatusCreated, w.Code)
		var got v2model.CreateResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, "newObj", got.Id)
		assert.NotEmpty(t, got.Etag)
		assert.NotEmpty(t, w.Header().Get("ETag"))
	})

	t.Run("the receipt carries the link, in the REST encoding every receipt has", func(t *testing.T) {
		// given
		fx := newV2HandlerFixture(t)
		addLiveTaskType(t, fx)
		fx.router.POST("/v2/spaces/:space_id/objects", withDryRunFlag(), CreateObjectHandler(fx.svc))
		fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, "space1", mock.Anything, mock.Anything).
			Return(apicore.CreateOutcome{Id: "newObj"}, nil)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, "space1", "newObj").
			Return(apicore.ObjectRead{Heads: []string{"h"}}, nil)

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/objects",
			strings.NewReader(`{"type":"task","name":"Buy milk"}`))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then: REST bytes are what c.JSON writes for every receipt; the MCP
		// full tier is where a model sees the ampersand as itself
		require.Equal(t, http.StatusCreated, w.Code)
		var got v2model.CreateResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, "anytype://object?objectId=newObj&spaceId=space1", got.Link)
		assert.Contains(t, w.Body.String(), `objectId=newObj\u0026spaceId=space1`)
	})

	t.Run("dry_run responds 200 and commits nothing", func(t *testing.T) {
		// given: no creator expectations — a create call would fail the test
		fx := newV2HandlerFixture(t)
		addLiveTaskType(t, fx)
		fx.router.POST("/v2/spaces/:space_id/objects", withDryRunFlag(), CreateObjectHandler(fx.svc))

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/objects?dry_run=true",
			strings.NewReader(`{"type":"task","name":"Buy milk"}`))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then
		require.Equal(t, http.StatusOK, w.Code)
		var got v2model.CreateResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.True(t, got.DryRun)
		assert.Empty(t, got.Id)
	})

	t.Run("validation failures respond with the C6 envelope", func(t *testing.T) {
		// given
		fx := newV2HandlerFixture(t)
		addLiveTaskType(t, fx)
		fx.router.POST("/v2/spaces/:space_id/objects", withDryRunFlag(), CreateObjectHandler(fx.svc))

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/objects",
			strings.NewReader(`{"formatVersion":"2.0","blocks":[{"type":"wat"}]}`))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then
		require.Equal(t, http.StatusBadRequest, w.Code)
		var got v2model.Error
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, v2model.CodeValidationFailed, got.Code)
		require.NotEmpty(t, got.Issues)
	})
}

func TestCreatePropertyHandler(t *testing.T) {
	t.Run("malformed body is a 400", func(t *testing.T) {
		// given
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/properties", withDryRunFlag(), CreatePropertyHandler(fx.svc))

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/properties", strings.NewReader(`{"name":`))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("dry run reports the would-be property", func(t *testing.T) {
		// given
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/properties", withDryRunFlag(), CreatePropertyHandler(fx.svc))

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/properties?dry_run=true",
			strings.NewReader(`{"key":"vibe","name":"Vibe","format":"select"}`))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then
		require.Equal(t, http.StatusOK, w.Code)
		var got v2model.CreateResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.True(t, got.DryRun)
		require.NotNil(t, got.Created)
		require.Len(t, got.Created.Properties, 1)
	})
}

// TestPhase2StrictBinding pins M6 (surface review): the five typed Phase-2
// bodies bind strictly — a typo'd or unknown field 400s with the field
// named instead of silently dropping agent intent (the reproduced failing
// input: "option" for "options" created a property with no options and no
// signal, while GET /v2/schemas promised additionalProperties:false), the
// error speaks C6 (issues array, not gin text), and the previously
// unbounded bodies are capped. No service mocks carry expectations, so a
// reverted strict bind that reaches the service fails the test twice over.
func TestPhase2StrictBinding(t *testing.T) {
	decode := func(t *testing.T, w *httptest.ResponseRecorder) v2model.Error {
		t.Helper()
		var got v2model.Error
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		return got
	}

	post := func(t *testing.T, fx *v2HandlerFixture, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)
		return w
	}

	t.Run("a typo'd options field on POST properties is a 400 naming it", func(t *testing.T) {
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/properties", withDryRunFlag(), CreatePropertyHandler(fx.svc))

		w := post(t, fx, "/v2/spaces/space1/properties",
			`{"name":"Priority","format":"select","option":[{"name":"High"}],"bogus":123}`)

		require.Equal(t, http.StatusBadRequest, w.Code)
		got := decode(t, w)
		assert.Equal(t, v2model.CodeValidationFailed, got.Code)
		require.NotEmpty(t, got.Issues, "bind failures must speak C6 — the gin text had no issues array")
		assert.Equal(t, "/option", got.Issues[0].Path, "the unknown field must be named")
	})

	t.Run("an unknown member name is one escaped pointer token", func(t *testing.T) {
		// given: a member name holding "/" and "~", the two characters a
		// JSON Pointer must escape
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/properties", withDryRunFlag(), CreatePropertyHandler(fx.svc))

		// when
		w := post(t, fx, "/v2/spaces/space1/properties", `{"name":"Priority","format":"text","a/b~c":1}`)

		// then
		require.Equal(t, http.StatusBadRequest, w.Code)
		got := decode(t, w)
		require.NotEmpty(t, got.Issues)
		assert.Equal(t, "/a~1b~0c", got.Issues[0].Path)
	})

	t.Run("an unknown field on PATCH properties is a 400", func(t *testing.T) {
		fx := newV2HandlerFixture(t)
		fx.router.PATCH("/v2/spaces/:space_id/properties/:key", withDryRunFlag(), UpdatePropertyHandler(fx.svc))

		req := httptest.NewRequest(http.MethodPatch, "/v2/spaces/space1/properties/priority",
			strings.NewReader(`{"nmae":"Priority"}`))
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		got := decode(t, w)
		require.NotEmpty(t, got.Issues)
		assert.Equal(t, "/nmae", got.Issues[0].Path)
	})

	t.Run("an unknown field on POST queries is a 400", func(t *testing.T) {
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/queries", withDryRunFlag(), CreateQueryHandler(fx.svc))

		w := post(t, fx, "/v2/spaces/space1/queries", `{"name":"Open","type":"task","filtre":"done = false"}`)

		require.Equal(t, http.StatusBadRequest, w.Code)
		got := decode(t, w)
		require.NotEmpty(t, got.Issues)
		assert.Equal(t, "/filtre", got.Issues[0].Path)
	})

	t.Run("an unknown field on POST collections is a 400", func(t *testing.T) {
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/collections", withDryRunFlag(), CreateCollectionHandler(fx.svc))

		w := post(t, fx, "/v2/spaces/space1/collections", `{"name":"List","item":["obj1"]}`)

		require.Equal(t, http.StatusBadRequest, w.Code)
		got := decode(t, w)
		require.NotEmpty(t, got.Issues)
		assert.Equal(t, "/item", got.Issues[0].Path)
	})

	t.Run("an unknown field on the JSON upload body is a 400", func(t *testing.T) {
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/files", withDryRunFlag(), UploadFileHandler(fx.svc))

		w := post(t, fx, "/v2/spaces/space1/files", `{"uri":"https://example.org/a.pdf"}`)

		require.Equal(t, http.StatusBadRequest, w.Code)
		got := decode(t, w)
		require.NotEmpty(t, got.Issues)
		assert.Equal(t, "/uri", got.Issues[0].Path)
	})

	t.Run("an oversized property body is a 413 even without an Idempotency-Key", func(t *testing.T) {
		// before M6 the body cap only engaged when the idempotency
		// middleware saw a key — a keyless request was read unbounded
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/properties", withDryRunFlag(), CreatePropertyHandler(fx.svc))

		body := `{"name":"` + strings.Repeat("x", maxV2StructuredBodySize) + `","format":"text"}`
		w := post(t, fx, "/v2/spaces/space1/properties", body)

		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		assert.Equal(t, v2model.CodeRequestTooLarge, decode(t, w).Code)
	})

	t.Run("an oversized JSON upload body is a 413", func(t *testing.T) {
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/files", withDryRunFlag(), UploadFileHandler(fx.svc))

		body := `{"url":"https://example.org/` + strings.Repeat("x", maxV2StructuredBodySize) + `"}`
		w := post(t, fx, "/v2/spaces/space1/files", body)

		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	})
}

func TestUploadFileHandler(t *testing.T) {
	t.Run("json body without url is a 400", func(t *testing.T) {
		// given
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/files", withDryRunFlag(), UploadFileHandler(fx.svc))

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/files", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("the body's name reaches the service", func(t *testing.T) {
		// APIV2-027 lived on ONE line here: the handler decoded `name` and
		// then passed only req.Url on. Every other test for this route sits
		// below that boundary, so re-introducing the bug leaves them green.
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/files", withDryRunFlag(), UploadFileHandler(fx.svc))
		fx.mwMock.EXPECT().FileUpload(mock.Anything, mock.MatchedBy(func(req *pb.RpcFileUploadRequest) bool {
			return req.Url == "https://example.org/a.pdf" &&
				domain.NewDetailsFromProto(req.Details).GetString(bundle.RelationKeyName) == "Q3 report"
		})).Return(&pb.RpcFileUploadResponse{
			ObjectId: "file1",
			Details: &types.Struct{Fields: map[string]*types.Value{
				bundle.RelationKeyName.String(): pbtypes.String("Q3 report"),
			}},
			Error: &pb.RpcFileUploadResponseError{Code: pb.RpcFileUploadResponseError_NULL},
		})

		// when
		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/files",
			strings.NewReader(`{"url":"https://example.org/a.pdf","name":"Q3 report"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		// then
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		var got v2model.FileUploadResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, "Q3 report", got.Name)
	})

	t.Run("a name past the advertised bound is a 400 naming the field", func(t *testing.T) {
		// no FileUpload expectation — reaching the RPC fails the test
		fx := newV2HandlerFixture(t)
		fx.router.POST("/v2/spaces/:space_id/files", withDryRunFlag(), UploadFileHandler(fx.svc))

		req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/files",
			strings.NewReader(`{"url":"https://example.org/a.pdf","name":"`+strings.Repeat("x", 4097)+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var got v2model.Error
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NotEmpty(t, got.Issues)
		assert.Equal(t, "/name", got.Issues[0].Path)
	})
}

func TestSchemaV2Handlers(t *testing.T) {
	t.Run("index and kind round-trip", func(t *testing.T) {
		// given
		fx := newV2HandlerFixture(t)
		fx.router.GET("/v2/schemas", SchemaIndexHandler(fx.svc))
		fx.router.GET("/v2/schemas/:kind", SchemaKindHandler(fx.svc))

		// when: index
		w := httptest.NewRecorder()
		fx.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v2/schemas", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var index v2model.SchemaIndex
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &index))
		require.NotEmpty(t, index.Kinds)

		// when: first kind
		w = httptest.NewRecorder()
		fx.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, index.Kinds[0].Url, nil))
		require.Equal(t, http.StatusOK, w.Code)

		// when: unknown kind
		w = httptest.NewRecorder()
		fx.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v2/schemas/wat", nil))
		require.Equal(t, http.StatusNotFound, w.Code)
	})
}

// contextCancelGuard: the create handlers must pass the request context
// through so client disconnects propagate to the middleware calls.
func TestCreateObjectV2HandlerContext(t *testing.T) {
	fx := newV2HandlerFixture(t)
	fx.router.POST("/v2/spaces/:space_id/objects", withDryRunFlag(), CreateObjectHandler(fx.svc))
	var gotCtx context.Context
	fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, "space1", mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, spaceId string, snapshot *model.SmartBlockSnapshotBase, templateId string) (apicore.CreateOutcome, error) {
			gotCtx = ctx
			return apicore.CreateOutcome{Id: "obj"}, nil
		})
	fx.readerMock.EXPECT().ReadObject(mock.Anything, "space1", "obj").
		Return(apicore.ObjectRead{Heads: []string{"h"}}, nil)

	req := httptest.NewRequest(http.MethodPost, "/v2/spaces/space1/objects", strings.NewReader(`{"type":"page"}`))
	w := httptest.NewRecorder()
	fx.router.ServeHTTP(w, req)

	require.Equal(t, http.StatusCreated, w.Code)
	require.NotNil(t, gotCtx)
}
