package v2service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// TestV2ObjectDeepLinkMember: object creates and object reads serve `link`,
// the app deep link anytype://object?objectId=<id>&spaceId=<id>, with both
// ids FULL on every ids shape (APIV2.md §1.4). It is the link a caller hands
// a person; a short space reference means nothing outside this API. The
// route has already resolved the space, so the service holds the full id.
func TestV2ObjectDeepLinkMember(t *testing.T) {
	ctx := context.Background()
	const (
		created = "anytype://object?objectId=newObj&spaceId=" + realSpaceEval
		read    = "anytype://object?objectId=obj1&spaceId=" + realSpaceEval
	)
	inEval := func(t *testing.T) *v2Fixture {
		fx := newV2Fixture(t)
		fx.registerSpaceView(t, realSpaceEval, "Eval", "")
		return fx
	}

	t.Run("create_object serves it, from the shortcut and the document form", func(t *testing.T) {
		for _, body := range []string{
			`{"type":"page","name":"Doc","markdown":"body"}`,
			`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"body"}]}`,
		} {
			// given
			fx := inEval(t)
			fx.expectCreateIn(realSpaceEval, "newObj")

			// when
			result, err := fx.CreateObject(ctx, realSpaceEval, []byte(body), false, true)

			// then
			require.NoError(t, err, body)
			assert.Equal(t, created, result.Link, body)
		}
	})

	t.Run("query and template creates serve it too", func(t *testing.T) {
		const want = "anytype://object?objectId=newObj&spaceId=" + testSpaceId
		for name, create := range map[string]func(fx *v2Fixture) (*v2model.CreateResult, error){
			"query": func(fx *v2Fixture) (*v2model.CreateResult, error) {
				return fx.CreateQuery(ctx, testSpaceId, v2model.CreateQueryRequest{Name: "Open chores", Type: "chore"}, false, true)
			},
			"template": func(fx *v2Fixture) (*v2model.CreateResult, error) {
				return fx.CreateTemplate(ctx, testSpaceId, []byte(`{"formatVersion":"2.0","template_for":"task","properties":{"name":"Weekly"}}`), false, true)
			},
		} {
			// given
			fx := newV2Fixture(t)
			fx.addSelectProperty(t)
			fx.addTaskType(t)
			fx.addBuiltInTask(t)
			fx.expectCreate("newObj")
			fx.expectEtagRead("newObj")

			// when
			result, err := create(fx)

			// then
			require.NoError(t, err, name)
			assert.Equal(t, want, result.Link, name)
		}
	})

	t.Run("a dry run creates nothing, so its receipt has no link member at all", func(t *testing.T) {
		for name, create := range map[string]func(fx *v2Fixture) (*v2model.CreateResult, error){
			"object": func(fx *v2Fixture) (*v2model.CreateResult, error) {
				return fx.CreateObject(ctx, testSpaceId, []byte(`{"type":"page","name":"Doc","markdown":"body"}`), true, true)
			},
			"collection": func(fx *v2Fixture) (*v2model.CreateResult, error) {
				return fx.CreateCollection(ctx, testSpaceId, v2model.CreateCollectionRequest{Name: "Shelf"}, true)
			},
			"query": func(fx *v2Fixture) (*v2model.CreateResult, error) {
				return fx.CreateQuery(ctx, testSpaceId, v2model.CreateQueryRequest{Name: "Open chores", Type: "chore"}, true, true)
			},
			"template": func(fx *v2Fixture) (*v2model.CreateResult, error) {
				return fx.CreateTemplate(ctx, testSpaceId, []byte(`{"formatVersion":"2.0","template_for":"task","properties":{"name":"Weekly"}}`), true, true)
			},
		} {
			// given: no creator expectation, so a real create fails the test
			fx := newV2Fixture(t)
			fx.addSelectProperty(t)
			fx.addTaskType(t)
			fx.addBuiltInTask(t)

			// when
			result, err := create(fx)

			// then: the receipt as the handler writes it
			require.NoError(t, err, name)
			require.True(t, result.DryRun, name)
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			assert.NotContains(t, decodeBody(t, raw), "link", name)
		}
	})

	t.Run("a collection create, which shares the document path, serves it too", func(t *testing.T) {
		// given
		fx := inEval(t)
		fx.objectStore.AddObjects(t, realSpaceEval, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("member1"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_basic)),
		}})
		fx.expectCreateIn(realSpaceEval, "newObj")

		// when
		result, err := fx.CreateCollection(ctx, realSpaceEval, v2model.CreateCollectionRequest{Name: "Shelf", Items: []string{"member1"}}, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, created, result.Link)
	})

	t.Run("get_object serves it on every JSON shape, compact by default, and full under ids full", func(t *testing.T) {
		// given
		fx := inEval(t)
		shapes := []ObjectQuery{{}, {Outline: true}, {Include: "properties"}, {Include: "blocks"}, {Block: "p1"}, {Ids: V2IdsFull}}
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "obj1").Return(pageRead(model.SmartBlockType_Page, ""), nil).Times(len(shapes))

		for _, q := range shapes {
			// when
			body, _, err := fx.GetObject(ctx, realSpaceEval, "obj1", q)

			// then
			require.NoError(t, err, "shape %+v", q)
			assert.Equal(t, read, decodeBody(t, body)["link"], "shape %+v", q)
		}
	})

	t.Run("get_object in markdown serves it too", func(t *testing.T) {
		// given
		fx := inEval(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "obj1").Return(pageRead(model.SmartBlockType_Page, ""), nil)
		fx.mwMock.EXPECT().ObjectExport(mock.Anything, mock.Anything).Return(&pb.RpcObjectExportResponse{Result: "# Doc"})

		// when
		body, _, err := fx.GetObject(ctx, realSpaceEval, "obj1", ObjectQuery{Format: "md"})

		// then
		require.NoError(t, err)
		assert.Equal(t, read, decodeBody(t, body)["link"])
	})

	t.Run("the read orders it after the identity and before discussion", func(t *testing.T) {
		// given
		fx := inEval(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "obj1").Return(pageRead(model.SmartBlockType_Page, testDiscussionId), nil)

		// when
		body, _, err := fx.GetObject(ctx, realSpaceEval, "obj1", ObjectQuery{})

		// then: REST encodes it like any JSON string; the MCP full tier shows
		// the model its ampersand as itself (wrapper/full modelText)
		require.NoError(t, err)
		assert.Equal(t, read, decodeBody(t, body)["link"])
		text := string(body)
		typeAt, linkAt, discussionAt := strings.Index(text, `"type":`), strings.Index(text, `"link":`), strings.Index(text, `"discussion":`)
		assert.True(t, typeAt < linkAt && linkAt < discussionAt, "type, link, discussion: %s", text)
	})

	t.Run("get_type serves the type's schema without it", func(t *testing.T) {
		// given
		fx := inEval(t)
		fx.objectStore.AddObjects(t, realSpaceEval, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("type-task"),
			bundle.RelationKeyName:           domain.String("Task"),
			bundle.RelationKeyUniqueKey:      domain.String("ot-task"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
		}})
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "type-task").Return(testObjectRead(), nil)

		// when
		body, _, err := fx.GetType(ctx, realSpaceEval, "task", ObjectQuery{})

		// then
		require.NoError(t, err)
		assert.NotContains(t, decodeBody(t, body), "link")
	})

	t.Run("an untouched read validates, and creates a copy whose receipt names the copy", func(t *testing.T) {
		// given: a plain page read, every shape the read serves by default
		fx := inEval(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "obj1").Return(pageRead(model.SmartBlockType_Page, testDiscussionId), nil).Twice()
		captured := fx.expectCreateIn(realSpaceEval, "newObj")
		for _, q := range []ObjectQuery{{}, {Ids: V2IdsFull}} {
			body, _, err := fx.GetObject(ctx, realSpaceEval, "obj1", q)
			require.NoError(t, err)
			require.Contains(t, decodeBody(t, body), "link")

			// when / then: validate ignores the read's own members
			assert.Empty(t, fx.ValidateDocument(body).Issues, "shape %+v", q)
			if q.Ids != V2IdsFull {
				continue
			}
			// and the same untouched body creates
			result, err := fx.CreateObject(ctx, realSpaceEval, body, false, true)
			require.NoError(t, err)
			assert.Equal(t, created, result.Link, "the receipt links the copy, not the source")
			require.NotNil(t, *captured)
			assert.NotContains(t, pbtypesKeys((*captured).GetDetails()), "link")
		}
	})

	t.Run("a shortcut body that carries link stays a shortcut", func(t *testing.T) {
		// given: the member would otherwise send the body to the document parser
		fx := inEval(t)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")

		// when
		result, err := fx.CreateObject(ctx, realSpaceEval, []byte(`{"type":"page","name":"Doc","markdown":"Hello","link":"`+read+`"}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, created, result.Link)
		marksOfSnapshotText(t, *captured, "Hello") // the markdown landed as a block
	})

	t.Run("a copy keeps the source's block ids and structure", func(t *testing.T) {
		// given: a nested page read in the export shape
		fx := inEval(t)
		source := pageRead(model.SmartBlockType_Page, "")
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "obj1").Return(source, nil)
		body, _, err := fx.GetObject(ctx, realSpaceEval, "obj1", ObjectQuery{Ids: V2IdsFull})
		require.NoError(t, err)
		captured := fx.expectCreateIn(realSpaceEval, "newObj")

		// when
		_, err = fx.CreateObject(ctx, realSpaceEval, body, false, true)

		// then: every content block keeps its id and its children
		require.NoError(t, err)
		children := func(blocks []*model.Block) map[string][]string {
			out := map[string][]string{}
			for _, b := range blocks {
				if b.GetSmartblock() == nil {
					out[b.Id] = b.ChildrenIds
				}
			}
			return out
		}
		assert.Equal(t, children(source.Snapshot.Blocks), children((*captured).Blocks))
	})

	t.Run("validate reports a duplicate member that dropping a read member would have hidden", func(t *testing.T) {
		// when
		resp := inEval(t).ValidateDocument([]byte(`{"formatVersion":"2.0","type":"page","blocks":42,"blocks":[],"link":"x"}`))

		// then
		var paths []string
		for _, issue := range resp.Issues {
			paths = append(paths, issue.Path)
		}
		assert.Contains(t, paths, "/blocks", "%+v", resp.Issues)
	})

	t.Run("a whole read carrying warnings validates", func(t *testing.T) {
		// given: a page whose legacy root width the read warns about
		fx := inEval(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, realSpaceEval, "obj1").
			Return(editRead(t, `{"id":"obj1","type":"page","formatVersion":"2.0","root":{"fields":{"width":1e-18}}}`), nil)
		body, _, err := fx.GetObject(ctx, realSpaceEval, "obj1", ObjectQuery{})
		require.NoError(t, err)
		require.Contains(t, decodeBody(t, body), "warnings")

		// when / then
		assert.Empty(t, fx.ValidateDocument(body).Issues)
	})

	t.Run("the validation schema declares the members validate ignores", func(t *testing.T) {
		var served map[string]any
		require.NoError(t, json.Unmarshal(apiV2KindSchema(apiV2ValidateKind), &served))
		props := served["properties"].(map[string]any)
		for _, member := range []string{"link", "discussion", "warnings"} {
			declared, ok := props[member].(map[string]any)
			require.True(t, ok, member)
			assert.Equal(t, true, declared["x-output-only"], member)
		}
	})

	t.Run("the served schemas say a two-parameter link into this space is stored as an object link", func(t *testing.T) {
		for name, schema := range map[string][]byte{"object": apiV2KindSchema("object"), "validate": apiV2KindSchema(apiV2ValidateKind)} {
			var decoded any
			require.NoError(t, json.Unmarshal(schema, &decoded))
			text, err := json.Marshal(decoded)
			require.NoError(t, err)
			assert.NotContains(t, unescapeJSONText(string(text)), codecTwoParameterLink, name)
			assert.Contains(t, unescapeJSONText(string(text)), apiTwoParameterLink, name)
		}
	})

	t.Run("a read body writes back: the create path strips the member", func(t *testing.T) {
		// given
		body := []byte(`{"formatVersion":"2.0","type":"page","link":"` + read + `","etag":"e"}`)

		// when
		normalized, err := normalizeCreateBody(body)

		// then
		require.NoError(t, err)
		assert.JSONEq(t, `{"formatVersion":"2.0","type":"page"}`, string(normalized))
	})

	t.Run("the served document schema declares it output-only", func(t *testing.T) {
		// given
		var served map[string]any
		require.NoError(t, json.Unmarshal(apiV2DocumentSchema(), &served))

		// then
		member, ok := served["properties"].(map[string]any)["link"].(map[string]any)
		require.True(t, ok, "the served schema must declare the member a read carries")
		assert.Equal(t, true, member["x-output-only"])
		assert.Equal(t, "string", member["type"])
	})
}

// pbtypesKeys lists a details struct's keys.
func pbtypesKeys(details *types.Struct) []string {
	var keys []string
	for k := range details.GetFields() {
		keys = append(keys, k)
	}
	return keys
}

// unescapeJSONText spells a JSON text's HTML-safety escapes as characters,
// so a test can look for prose with angle brackets in it.
func unescapeJSONText(text string) string {
	return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(text)
}
