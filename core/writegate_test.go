package core

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeGatedHandlers are the requests of the user that begin a change of a space with an
// entry check: the file of the handler, and the first thing the handler asks. The check
// comes before the handler reaches any service, so nothing of the request has begun.
var writeGatedHandlers = map[string]struct{ file, gate string }{
	"ObjectCreate":                {"create.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectAddDiscussion":         {"create.go", "mw.objectWriteGate(cctx, req.ObjectId)"},
	"ObjectCreateSet":             {"create.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectCreateBookmark":        {"create.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectCreateObjectType":      {"create.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectCreateRelation":        {"create.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectCreateRelationOption":  {"create.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectCreateFromUrl":         {"create.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"BlockLinkCreateWithObject":   {"block.go", "mw.linkedObjectWriteGate(cctx, req)"},
	"BlockListConvertToObjects":   {"block.go", "mw.objectWriteGate(cctx, req.ContextId)"},
	"BlockBookmarkFetch":          {"block.go", "mw.objectWriteGate(cctx, req.ContextId)"},
	"BlockBookmarkCreateAndFetch": {"block.go", "mw.objectWriteGate(cctx, req.ContextId)"},
	"BlockFileCreateAndUpload":    {"block.go", "mw.objectWriteGate(cctx, req.ContextId)"},
	"BlockUpload":                 {"block.go", "mw.objectWriteGate(cctx, req.ContextId)"},
	"ObjectListDelete":            {"block.go", "mw.objectWriteGate(cctx, req.ObjectIds...)"},
	"WorkspaceObjectListRemove":   {"workspace.go", "mw.objectWriteGate(cctx, req.ObjectIds...)"},
	"WorkspaceObjectListAdd":      {"workspace.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"WorkspaceObjectAdd":          {"workspace.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectDuplicate":             {"object.go", "mw.objectWriteGate(cctx, req.ContextId)"},
	"ObjectListDuplicate":         {"object.go", "mw.objectWriteGate(cctx, req.ObjectIds...)"},
	"ObjectBookmarkFetch":         {"object.go", "mw.objectWriteGate(cctx, req.ContextId)"},
	"TemplateCreateFromObject":    {"template.go", "mw.objectWriteGate(ctx, req.ContextId)"},
	"TemplateClone":               {"template.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"FileUpload":                  {"file.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"FileDrop":                    {"file.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"UnsplashDownload":            {"external.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectImportUseCase":         {"object.go", "mw.spaceWriteGate(cctx, req.SpaceId)"},
	"ObjectImportExperience":      {"object.go", "mw.spaceWriteGate(ctx, req.SpaceId)"},
	// the details of store-backed objects
	"ObjectSetDetails":             {"details.go", "mw.detailsWriteGate(cctx, detailKeys(details), req.ContextId)"},
	"ObjectListSetDetails":         {"details.go", "mw.detailsWriteGate(cctx, detailKeys(details), req.ObjectIds...)"},
	"ObjectSetInternalFlags":       {"details.go", "mw.detailsWriteGate(cctx, nil, req.ContextId)"},
	"ObjectListModifyDetailValues": {"details.go", "mw.detailsWriteGate(cctx, keys, req.ObjectIds...)"},
	"ObjectRelationAdd":            {"details.go", "mw.detailsWriteGate(cctx, relationKeys, req.ContextId)"},
}

// serviceReach is how a handler reaches the services that do its work.
var serviceReach = regexp.MustCompile(`mw\.doBlockService\(|mustService\[|getService\[|mw\.applicationService\.GetApp\(\)`)

func TestHandlers_WriteGate(t *testing.T) {
	sources := map[string]string{}
	for name, handler := range writeGatedHandlers {
		// given
		source, ok := sources[handler.file]
		if !ok {
			raw, err := os.ReadFile(handler.file)
			require.NoError(t, err)
			source = string(raw)
			sources[handler.file] = source
		}
		start := strings.Index(source, "func (mw *Middleware) "+name+"(")
		require.GreaterOrEqual(t, start, 0, name)
		body := source[start:]
		if end := strings.Index(body, "\n}\n"); end >= 0 {
			body = body[:end]
		}

		// when
		gate := strings.Index(body, "if err := "+handler.gate+"; err != nil {")
		reach := serviceReach.FindStringIndex(body)

		// then: the check is there, it returns, and it comes before the handler reaches a service
		require.GreaterOrEqual(t, gate, 0, "%s does not ask %s", name, handler.gate)
		assert.Regexp(t, `^[^\n]*\n\s*return response\(`, body[gate:], name)
		require.NotNil(t, reach, name)
		assert.Less(t, gate, reach[0], "%s reaches a service before it asks", name)
	}

	t.Run("no other handler asks", func(t *testing.T) {
		entries, err := os.ReadDir(".")
		require.NoError(t, err)
		asked := 0
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") || entry.Name() == "writegate.go" {
				continue
			}
			raw, err := os.ReadFile(entry.Name())
			require.NoError(t, err)
			asked += len(regexp.MustCompile(`mw\.(space|object|linkedObject|details)WriteGate\(`).FindAll(raw, -1))
		}
		assert.Equal(t, len(writeGatedHandlers), asked)
	})
}
