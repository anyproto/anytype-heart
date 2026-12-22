package server

// write_grant_lock_test.go pins what the API does for a shared space that is
// read-only for the account until it has a write grant: every key is
// read-only for that space for the length of a request, on /v2 through the
// space-grant gate and on /v1 through its write routes.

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

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/api/util"
	apiv2 "github.com/anyproto/anytype-heart/core/api/v2"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// writeLocks are the spaces that take no changes on this device, and the spaces of the
// objects a route may name by id; asked has the questions about spaces, lookedUp the ids
// whose space was looked up. The account is refused something while a space is locked,
// or when refused says so (a refusal that locks none of the spaces at hand).
type writeLocks struct {
	locked   map[string]bool
	objects  map[string]string
	refused  bool
	asked    []string
	lookedUp []string
}

func (l *writeLocks) WritesRefused() bool {
	return l.refused || len(l.locked) > 0
}

func (l *writeLocks) WriteGrantRequired(spaceId string) bool {
	l.asked = append(l.asked, spaceId)
	return l.locked[spaceId]
}

func (l *writeLocks) ObjectWriteGrantRequired(objectId string) (string, bool) {
	l.lookedUp = append(l.lookedUp, objectId)
	spaceId, ok := l.objects[objectId]
	return spaceId, ok && l.locked[spaceId]
}

const (
	grantRequiredMessage = "write grant required: this shared space is read-only for your account until it has a write grant"
	grantRequiredScope   = `Bearer error="insufficient_scope", scope="space:spaceA:readwrite"`
)

// grantRequiredV1Body is the 403 of /v1 for a write into a locked space: /v1's error shape,
// with the issue that names the space.
func grantRequiredV1Body(spaceId string) string {
	return `{"object":"error","status":403,"code":"grant_required","message":"` + grantRequiredMessage + `","issues":[{"path":"space_id",` +
		`"message":"space \"` + spaceId + `\" is shared with your account, which has no write grant: every API key is read-only for it meanwhile",` +
		`"hint":"reads of the space keep working; send the same write again once the account has a write grant"}]}`
}

// lockKeys are the keys a locked space is read-only for: every kind that may write.
func lockKeys(fx *fixture) []string {
	fx.KeyToToken = map[string]ApiSessionEntry{
		"legacyKey": {Token: "tok", AppName: "legacy", Scope: model.AccountAuth_JsonAPI},
		"allKey":    {Token: "tok", AppName: "all", Scope: model.AccountAuth_JsonAPI, Grant: &util.ApiGrant{AllSpaces: true, Perms: util.GrantPermsReadWrite}},
		"spaceKey":  {Token: "tok", AppName: "one", Scope: model.AccountAuth_JsonAPI, Grant: &util.ApiGrant{Spaces: []string{"spaceA"}, Perms: util.GrantPermsReadWrite}},
		"readKey":   {Token: "tok", AppName: "read", Scope: model.AccountAuth_JsonAPI, Grant: &util.ApiGrant{Spaces: []string{"spaceA"}, Perms: util.GrantPermsRead}},
	}
	return []string{"legacyKey", "allKey", "spaceKey"}
}

func probePath(path string) string {
	path = strings.ReplaceAll(path, ":space_id", "spaceA")
	return substituteRouteParams(path)
}

func TestV2WriteGrantLock(t *testing.T) {
	t.Run("every write route into a locked space answers 403 grant_required, for every key that may write", func(t *testing.T) {
		// given
		fx := newV2ServerFixtureWithLocks(t, &writeLocks{locked: map[string]bool{"spaceA": true}})
		registerGrantTestSpace(t, fx, "spaceA", "Shared")

		for _, key := range lockKeys(fx) {
			writes := 0
			for route, authz := range apiv2.RouteAuthzTable() {
				method, path, _ := strings.Cut(route, " ")
				if authz.Verb != apiv2.RouteVerbWrite || authz.Global != "" || !strings.Contains(path, ":space_id") {
					continue
				}
				writes++

				// when
				w := serveWithKey(fx, method, probePath(path), key)

				// then: the reason, in these words, and the challenge of a key that is read-only
				require.Equal(t, http.StatusForbidden, w.Code, "%s with %s", route, key)
				var body struct {
					Code    string `json:"code"`
					Message string `json:"message"`
					Issues  []struct {
						Path    string `json:"path"`
						Message string `json:"message"`
						Hint    string `json:"hint"`
					} `json:"issues"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), route)
				require.Equal(t, "grant_required", body.Code, route)
				require.Equal(t, grantRequiredMessage, body.Message, route)
				require.Len(t, body.Issues, 1, route)
				require.Equal(t, "space_id", body.Issues[0].Path, route)
				require.Equal(t, `space "spaceA" is shared with your account, which has no write grant: every API key is read-only for it meanwhile`, body.Issues[0].Message, route)
				require.Equal(t, "reads of the space keep working; send the same write again once the account has a write grant", body.Issues[0].Hint, route)
				require.Equal(t, grantRequiredScope, w.Header().Get(util.WwwAuthenticateHeader), route)
			}
			require.GreaterOrEqual(t, writes, 20, "the walk must cover the mutation surface")
		}
	})

	t.Run("a key that is read-only by its grant keeps its own reason", func(t *testing.T) {
		// given
		fx := newV2ServerFixtureWithLocks(t, &writeLocks{locked: map[string]bool{"spaceA": true}})
		registerGrantTestSpace(t, fx, "spaceA", "Shared")
		lockKeys(fx)

		// when
		w := serveWithKey(fx, "POST", "/v2/spaces/spaceA/objects", "readKey")

		// then
		require.Equal(t, http.StatusForbidden, w.Code)
		require.Contains(t, w.Body.String(), `"write_not_granted"`)
	})

	t.Run("reads of a locked space are served", func(t *testing.T) {
		// given
		fx := newV2ServerFixtureWithLocks(t, &writeLocks{locked: map[string]bool{"spaceA": true}})
		registerGrantTestSpace(t, fx, "spaceA", "Shared")
		fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()

		for _, key := range lockKeys(fx) {
			for _, probe := range []struct{ method, path string }{
				{"GET", "/v2/spaces/spaceA"},
				{"GET", "/v2/spaces/spaceA/types"},
				{"POST", "/v2/spaces/spaceA/search"},
				{"POST", "/v2/search"},
				{"GET", "/v2/spaces"},
			} {
				// when / then
				w := serveWithKey(fx, probe.method, probe.path, key)
				require.Equal(t, http.StatusOK, w.Code, "%s %s with %s: %s", probe.method, probe.path, key, w.Body.String())
			}
		}
	})

	t.Run("the space lists write_grant_required", func(t *testing.T) {
		// given: one locked space and one that is not
		fx := newV2ServerFixtureWithLocks(t, &writeLocks{locked: map[string]bool{"spaceA": true}})
		registerGrantTestSpace(t, fx, "spaceA", "Shared")
		registerGrantTestSpace(t, fx, "spaceB", "Own")
		fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()

		for _, key := range lockKeys(fx) {
			for spaceId, want := range map[string]bool{"spaceA": true, "spaceB": false} {
				if key == "spaceKey" && spaceId != "spaceA" {
					continue // not granted to this key
				}
				// when
				w := serveWithKey(fx, "GET", "/v2/spaces/"+spaceId, key)

				// then: true for the locked space; a space that is not locked reads as before
				require.Equal(t, http.StatusOK, w.Code, "%s with %s: %s", spaceId, key, w.Body.String())
				var body map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				if want {
					require.Equal(t, true, body["write_grant_required"], "%s with %s", spaceId, key)
				} else {
					require.NotContains(t, body, "write_grant_required", "%s with %s", spaceId, key)
				}
			}
		}
	})

	t.Run("a route that addresses no space asks about none", func(t *testing.T) {
		// given
		locks := &writeLocks{locked: map[string]bool{"": true, "spaceA": true}}
		fx := newV2ServerFixtureWithLocks(t, locks)
		lockKeys(fx)
		fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()

		// when
		w := serveWithKey(fx, "GET", "/v2/schemas", "legacyKey")

		// then
		require.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, locks.asked)
	})
}

// A space that is not locked (nothing is refused, a receipt that ended, the owner's space,
// a one-to-one space: the space service answers false for all of them) is served as
// before, and a request that was let in is let in as a whole.
func TestV2WriteGrantLock_OneDecisionForARequest(t *testing.T) {
	// given: a space with a select property, and a lock that arrives after the option of
	// the request was created
	locks := &writeLocks{locked: map[string]bool{}}
	fx := newV2ServerFixtureWithLocks(t, locks)
	fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()
	fx.KeyToToken = map[string]ApiSessionEntry{"keyB": {Token: "tokB", AppName: "host B", Scope: model.AccountAuth_JsonAPI}}
	registerGrantTestSpace(t, fx, spaceRefFullId, "Garden")
	fx.objectStore.AddObjects(t, spaceRefFullId, []objectstore.TestObject{{
		bundle.RelationKeyId:             domain.String("rel-stage"),
		bundle.RelationKeyUniqueKey:      domain.String("rel-stage"),
		bundle.RelationKeyRelationKey:    domain.String("stage"),
		bundle.RelationKeyName:           domain.String("Stage"),
		bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
		bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
	}})
	fx.creatorMock.EXPECT().TypeIdByKey(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ string, key domain.TypeKey) (string, error) {
			return "drv-ot-" + string(key), nil
		}).Maybe()
	fx.creatorMock.EXPECT().RelationIdByKey(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ string, key domain.RelationKey) (string, error) {
			return "drv-rel-" + string(key), nil
		}).Maybe()
	fx.readerMock.EXPECT().ReadObject(mock.Anything, spaceRefFullId, mock.Anything).Return(apicore.ObjectRead{Heads: []string{"h"}}, nil).Maybe()
	var decided []bool
	fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, req *pb.RpcObjectCreateRelationOptionRequest) *pb.RpcObjectCreateRelationOptionResponse {
			// what the handlers of the middleware read before they ask (core/writegate.go)
			decided = append(decided, domain.EntryDecided(ctx, req.SpaceId))
			locks.locked[spaceRefFullId] = true
			return &pb.RpcObjectCreateRelationOptionResponse{ObjectId: "opt-urgent", Error: &pb.RpcObjectCreateRelationOptionResponseError{}}
		}).Once()
	fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, spaceRefFullId, mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, spaceId string, _ *model.SmartBlockSnapshotBase, _ string) (apicore.CreateOutcome, error) {
			decided = append(decided, domain.EntryDecided(ctx, spaceId))
			return apicore.CreateOutcome{Id: "bafyreinew"}, nil
		}).Once()
	path := "/v2/spaces/" + spaceRefFullId + "/objects"

	// when: a document with an option the property does not hold yet
	first := serveWithKeyBody(fx, http.MethodPost, path+"?create_missing_options=true", "keyB", `{"type":"page","name":"Home","properties":{"stage":"Urgent"}}`)

	// then: the space was asked about once, at the route, and both steps were let in
	require.Equal(t, http.StatusCreated, first.Code, first.Body.String())
	assert.Equal(t, []string{spaceRefFullId}, locks.asked)
	assert.Equal(t, []bool{true, true}, decided)

	// when: the next request
	second := serveWithKeyBody(fx, http.MethodPost, path, "keyB", `{"type":"page","name":"Next"}`)

	// then: refused at the route; nothing of it reached the middleware (the mocks took
	// their one call each)
	require.Equal(t, http.StatusForbidden, second.Code, second.Body.String())
	assert.Contains(t, second.Body.String(), `"grant_required"`)
}

func TestV1WriteGrantLock(t *testing.T) {
	// the routes of /v1 that take a body and change nothing
	v1Reads := map[string]bool{"POST /v1/spaces/:space_id/search": true}

	t.Run("every write route into a locked space answers 403 grant_required, in the error shape of /v1", func(t *testing.T) {
		// given: a legacy key, the only kind /v1 serves besides an unrestricted grant
		fx := newFixtureWithLocks(t, &writeLocks{locked: map[string]bool{"spaceA": true}})
		lockKeys(fx)

		writes := 0
		for _, route := range fx.Engine().Routes() {
			if !strings.HasPrefix(route.Path, "/v1/") || !strings.Contains(route.Path, ":space_id") ||
				route.Method == http.MethodGet || route.Method == http.MethodHead || v1Reads[route.Method+" "+route.Path] {
				continue
			}
			writes++
			for _, key := range []string{"legacyKey", "allKey"} {
				// when
				w := serveWithKey(fx, route.Method, probePath(route.Path), key)

				// then
				require.Equal(t, http.StatusForbidden, w.Code, "%s %s with %s", route.Method, route.Path, key)
				require.JSONEq(t, grantRequiredV1Body("spaceA"), w.Body.String(), route.Path)
				require.Equal(t, grantRequiredScope, w.Header().Get(util.WwwAuthenticateHeader), route.Path)
			}
		}
		require.GreaterOrEqual(t, writes, 20, "the walk must cover the write routes of /v1")
	})

	t.Run("a read of a locked space, and a write into another space, reach their handlers", func(t *testing.T) {
		// given
		locks := &writeLocks{locked: map[string]bool{"spaceA": true}}
		fx := newFixtureWithLocks(t, locks)
		lockKeys(fx)
		fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()
		fx.mwMock.On("ObjectSearch", mock.Anything, mock.Anything).Return(&pb.RpcObjectSearchResponse{
			Error: &pb.RpcObjectSearchResponseError{Code: pb.RpcObjectSearchResponseError_NULL},
		}, nil).Maybe()
		fx.mwMock.On("ObjectListDelete", mock.Anything, mock.Anything).Return(&pb.RpcObjectListDeleteResponse{Error: &pb.RpcObjectListDeleteResponseError{}}).Maybe()
		fx.mwMock.On("ObjectSetIsArchived", mock.Anything, mock.Anything).Return(&pb.RpcObjectSetIsArchivedResponse{Error: &pb.RpcObjectSetIsArchivedResponseError{}}).Maybe()
		fx.mwMock.On("ObjectShow", mock.Anything, mock.Anything).Return(&pb.RpcObjectShowResponse{
			Error: &pb.RpcObjectShowResponseError{Code: pb.RpcObjectShowResponseError_NOT_FOUND},
		}).Maybe()

		// when
		read := serveWithKey(fx, "GET", "/v1/spaces/spaceA/objects", "legacyKey")
		write := serveWithKey(fx, "DELETE", "/v1/spaces/spaceB/objects/object1", "legacyKey")

		// then: neither is refused for the grant, and the read asked about no space
		assert.NotEqual(t, http.StatusForbidden, read.Code, read.Body.String())
		assert.NotContains(t, write.Body.String(), "grant_required")
		assert.Equal(t, []string{"spaceB"}, locks.asked)
	})
}

// A write of /v1 that is let in is let in as a whole: its context says so to the handlers
// of the middleware, for the space of its route and for the space each target of the
// route is in, and for no other.
func TestV1WriteGrantLock_LetInAsAWhole(t *testing.T) {
	letIn := func(fx *fixture) (decided func(spaceId string) bool) {
		var ctx context.Context
		gate := fx.ensureSpaceTakesWrites(func(c *gin.Context) { ctx = c.Request.Context() })
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/spaces/spaceB/chats/chatD/messages", nil)
		c.Params = gin.Params{{Key: "space_id", Value: "spaceB"}, {Key: "chat_id", Value: "chatD"}}
		gate(c)
		return func(spaceId string) bool { return ctx != nil && domain.EntryDecided(ctx, spaceId) }
	}

	t.Run("the account is refused somewhere: the space of the route and the space of the target, and no other", func(t *testing.T) {
		// given: the route names space B and a chat that is in space D
		locks := &writeLocks{refused: true, locked: map[string]bool{}, objects: map[string]string{"chatD": "spaceD"}}
		fx := newFixtureWithLocks(t, locks)

		// when
		decided := letIn(fx)

		// then
		assert.True(t, decided("spaceB"))
		assert.True(t, decided("spaceD"), "the space of the target was asked about and is not marked")
		assert.False(t, decided("spaceA"))
		assert.Equal(t, []string{"chatD"}, locks.lookedUp)
	})

	t.Run("the account is refused nothing: let in wherever the targets are, and no id is looked up", func(t *testing.T) {
		// given
		locks := &writeLocks{locked: map[string]bool{}, objects: map[string]string{"chatD": "spaceD"}}
		fx := newFixtureWithLocks(t, locks)

		// when
		decided := letIn(fx)

		// then
		assert.True(t, decided("spaceB"))
		assert.True(t, decided("spaceD"))
		assert.Empty(t, locks.lookedUp)
		assert.Empty(t, locks.asked)
	})

	t.Run("a server without the port of the locks: the space of the route", func(t *testing.T) {
		// given
		fx := newFixtureWithLocks(t, nil)

		// when
		decided := letIn(fx)

		// then
		assert.True(t, decided("spaceB"))
		assert.False(t, decided("spaceD"))
	})
}

// /v1 finds the target of several writes by its id alone: a route that names a writable
// space and a target in a locked one is refused for the locked one.
func TestV1WriteGrantLock_TargetInAnotherSpace(t *testing.T) {
	// given: space A takes changes, space B is locked; a list and a file are in B
	locks := &writeLocks{
		locked:  map[string]bool{"spaceB": true},
		objects: map[string]string{"listB": "spaceB", "fileB": "spaceB", "listA": "spaceA"},
	}
	fx := newFixtureWithLocks(t, locks)
	lockKeys(fx)
	fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()

	for name, probe := range map[string]struct{ method, path, body string }{
		"objects added to a list of the locked space":     {"POST", "/v1/spaces/spaceA/lists/listB/objects", `{"objects":["object1"]}`},
		"an object removed from a list of the locked one": {"DELETE", "/v1/spaces/spaceA/lists/listB/objects/object1", ``},
		"a file of the locked space put into the bin":     {"DELETE", "/v1/spaces/spaceA/files/fileB", ``},
	} {
		// when: the middleware takes no call (the mock has no expectation)
		w := serveWithKeyBody(fx, probe.method, probe.path, "legacyKey", probe.body)

		// then: refused for the space the target is in
		require.Equal(t, http.StatusForbidden, w.Code, name)
		require.JSONEq(t, grantRequiredV1Body("spaceB"), w.Body.String(), name)
		require.Equal(t, `Bearer error="insufficient_scope", scope="space:spaceB:readwrite"`, w.Header().Get(util.WwwAuthenticateHeader), name)
	}

	t.Run("a target of a space that takes changes: the mutation is made once, as a request that was let in", func(t *testing.T) {
		// given
		var calls int
		var decided bool
		fx.mwMock.On("ObjectCollectionAdd", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			calls++
			decided = domain.EntryDecided(args.Get(0).(context.Context), "spaceA")
		}).Return(&pb.RpcObjectCollectionAddResponse{Error: &pb.RpcObjectCollectionAddResponseError{}}).Once()

		// when
		w := serveWithKeyBody(fx, "POST", "/v1/spaces/spaceA/lists/listA/objects", "legacyKey", `{"objects":["object1"]}`)

		// then
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, 1, calls)
		assert.True(t, decided)
	})
}

// A chat message through either version of the API reaches the middleware as a request
// that was let in: the chat does not ask again (chats.service.chatObjectWrite), so a
// refusal that arrives while the chat is opened does not stop it.
func TestWriteGrantLock_ChatMessageIsLetInAsAWhole(t *testing.T) {
	for version, path := range map[string]string{
		"v1": "/v1/spaces/spaceA/chats/chat1/messages",
		"v2": "/v2/spaces/spaceA/chats/chat1/messages",
	} {
		t.Run(version, func(t *testing.T) {
			// given: the space takes changes when the request comes in
			locks := &writeLocks{locked: map[string]bool{}}
			fx := newV2ServerFixtureWithLocks(t, locks)
			registerGrantTestSpace(t, fx, "spaceA", "Shared")
			fx.objectStore.AddObjects(t, "spaceA", []objectstore.TestObject{{
				bundle.RelationKeyId:             domain.String("chat1"),
				bundle.RelationKeyName:           domain.String("Chat"),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_chatDerived)),
			}})
			lockKeys(fx)
			fx.eventMock.On("Broadcast", mock.Anything).Return(nil).Maybe()
			var decided []bool
			fx.mwMock.On("ChatAddMessage", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
				// the refusal arrives after the route, before the chat is opened
				locks.locked["spaceA"] = true
				decided = append(decided, domain.EntryDecided(args.Get(0).(context.Context), "spaceA"))
			}).Return(&pb.RpcChatAddMessageResponse{MessageId: "msg1", Error: &pb.RpcChatAddMessageResponseError{}}).Maybe()

			// when
			w := serveWithKeyBody(fx, "POST", path, "legacyKey", `{"text":"hello"}`)

			// then: the message reached the middleware once, marked as let in
			require.Equal(t, []bool{true}, decided, "%d %s", w.Code, w.Body.String())
		})
	}
}
