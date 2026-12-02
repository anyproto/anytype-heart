package server

import (
	"context"
	"testing"

	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// TestMCPFullObjectReadServesAFullIdLink walks the registered engine from
// the full tier: a get_object that names its space by the SHORT reference,
// on the default compact ids, still serves a link with the FULL space id —
// the route resolved it before the service built the link, and no ids shape
// re-spells it. The text a model reads carries the link as it opens.
func TestMCPFullObjectReadServesAFullIdLink(t *testing.T) {
	const want = "anytype://object?objectId=bafyreiobject&spaceId=" + spaceRefFullId
	read := apicore.ObjectRead{
		SbType: model.SmartBlockType_Page,
		Snapshot: &model.SmartBlockSnapshotBase{
			Details:     &types.Struct{Fields: map[string]*types.Value{"id": pbtypes.String("bafyreiobject"), "name": pbtypes.String("Doc")}},
			ObjectTypes: []string{"ot-page"},
			Blocks:      []*model.Block{{Id: "bafyreiobject", Content: &model.BlockContentOfSmartblock{Smartblock: &model.BlockContentSmartblock{}}}},
		},
		Heads: []string{"h"},
	}

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"the document read", map[string]any{}},
		{"the markdown read", map[string]any{"format": "md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := mcpFixture(t)
			registerGrantTestSpace(t, fx, spaceRefFullId, "Garden")
			fx.readerMock.EXPECT().ReadObject(mock.Anything, spaceRefFullId, "bafyreiobject").Return(read, nil)
			fx.mwMock.EXPECT().ObjectExport(mock.Anything, mock.Anything).Return(&pb.RpcObjectExportResponse{Result: "# Doc"}).Maybe()
			args := map[string]any{"space_id": spaceRefShort, "object_id": "bafyreiobject"}
			for k, v := range tc.args {
				args[k] = v
			}

			// when
			w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: toolCall(t, 1, "get_object", args)})

			// then
			result := rpcResult(t, w)
			require.NotEqual(t, true, result["isError"], "%v", result)
			structured, ok := result["structuredContent"].(map[string]any)
			require.True(t, ok, "%v", result)
			assert.Equal(t, want, structured["link"])
			text := result["content"].([]any)[0].(map[string]any)["text"].(string)
			assert.Contains(t, text, `"link":"`+want+`"`, "the text channel spells the link as it opens")
		})
	}
}

// TestMCPFullCreateServesAFullIdLinkAndAnObjectLink is the same walk for a
// create: create_object names its space by the SHORT reference and links a
// page in that space with the short reference too. The route resolves the
// space, the body's link into it is stored as an Object mark, and the
// receipt's text carries the full-id link with its ampersand as itself.
func TestMCPFullCreateServesAFullIdLinkAndAnObjectLink(t *testing.T) {
	// given
	fx := mcpFixture(t)
	registerGrantTestSpace(t, fx, spaceRefFullId, "Garden")
	fx.creatorMock.EXPECT().TypeIdByKey(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ string, key domain.TypeKey) (string, error) {
			return "drv-ot-" + string(key), nil
		}).Maybe()
	fx.creatorMock.EXPECT().RelationIdByKey(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ string, key domain.RelationKey) (string, error) {
			return "drv-rel-" + string(key), nil
		}).Maybe()
	var stored *model.SmartBlockSnapshotBase
	fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, spaceRefFullId, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ string, snapshot *model.SmartBlockSnapshotBase, _ string) (apicore.CreateOutcome, error) {
			stored = snapshot
			return apicore.CreateOutcome{Id: "bafyreinew"}, nil
		})
	fx.readerMock.EXPECT().ReadObject(mock.Anything, spaceRefFullId, "bafyreinew").Return(apicore.ObjectRead{Heads: []string{"h"}}, nil)
	const want = "anytype://object?objectId=bafyreinew&spaceId=" + spaceRefFullId

	// when
	w := fx.mcpDo(t, mcpCall{tier: "full", key: "keyA", body: toolCall(t, 1, "create_object", map[string]any{
		"space_id": spaceRefShort, "type": "page", "name": "Home",
		"markdown": "see [Target](anytype://object?objectId=bafyreitarget&spaceId=" + spaceRefShort + ")",
	})})

	// then
	result := rpcResult(t, w)
	require.NotEqual(t, true, result["isError"], "%v", result)
	assert.Equal(t, want, result["structuredContent"].(map[string]any)["link"])
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	assert.Contains(t, text, `"link":"`+want+`"`, "the text channel spells the link as it opens")
	require.NotNil(t, stored)
	var marks []*model.BlockContentTextMark
	for _, block := range stored.Blocks {
		if block.GetText().GetText() == "see Target" {
			marks = block.GetText().GetMarks().GetMarks()
		}
	}
	require.Len(t, marks, 1)
	assert.Equal(t, model.BlockContentTextMark_Object, marks[0].Type)
	assert.Equal(t, "bafyreitarget", marks[0].Param)
}
