package html

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/import/common"
	"github.com/anyproto/anytype-heart/core/block/import/common/source"
	"github.com/anyproto/anytype-heart/core/block/import/common/test"
	"github.com/anyproto/anytype-heart/core/block/process"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestHTML_GetSnapshots(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		h := &HTML{}
		p := process.NewNoOp()
		sn, err := h.GetSnapshots(
			context.Background(),
			&pb.RpcObjectImportRequest{
				Params: &pb.RpcObjectImportRequestParamsOfHtmlParams{
					HtmlParams: &pb.RpcObjectImportRequestHtmlParams{Path: []string{filepath.Join("testdata", "test.html"), filepath.Join("testdata", "test")}},
				},
				Type: model.Import_Html,
				Mode: pb.RpcObjectImportRequest_IGNORE_ERRORS,
			},
			p,
		)

		assert.NotNil(t, sn)
		assert.Len(t, sn.Snapshots, 2)
		assert.Contains(t, sn.Snapshots[0].FileName, "test.html")
		assert.NotEmpty(t, sn.Snapshots[0].Snapshot.Data.Details.GetString("name"))
		assert.Equal(t, sn.Snapshots[0].Snapshot.Data.Details.GetString("name"), "test")

		assert.Contains(t, sn.Snapshots[1].FileName, rootCollectionName)
		assert.NotEmpty(t, sn.Snapshots[1].Snapshot.Data.ObjectTypes)
		assert.Equal(t, sn.Snapshots[1].Snapshot.Data.ObjectTypes[0], bundle.TypeKeyCollection.String())

		assert.NotEmpty(t, err)
		assert.True(t, errors.Is(err.GetResultError(model.Import_Html), common.ErrFileImportNoObjectsInDirectory))
	})
	t.Run("no object in archive", func(t *testing.T) {
		// given
		dir := t.TempDir()
		zipPath := filepath.Join(dir, "empty.zip")
		test.CreateEmptyZip(t, zipPath)
		html := HTML{}
		p := process.NewProgress(&pb.ModelProcessMessageOfImport{Import: &pb.ModelProcessImport{}})

		// when
		_, ce := html.GetSnapshots(context.Background(), &pb.RpcObjectImportRequest{
			Params: &pb.RpcObjectImportRequestParamsOfHtmlParams{
				HtmlParams: &pb.RpcObjectImportRequestHtmlParams{
					Path: []string{zipPath},
				},
			},
			Type: model.Import_Html,
			Mode: pb.RpcObjectImportRequest_IGNORE_ERRORS,
		}, p)

		// then
		assert.NotNil(t, ce)
		assert.True(t, errors.Is(ce.GetResultError(model.Import_Html), common.ErrFileImportNoObjectsInZipArchive))
	})
	t.Run("no object in dir", func(t *testing.T) {
		// given
		dir := t.TempDir()
		html := HTML{}
		p := process.NewProgress(&pb.ModelProcessMessageOfImport{Import: &pb.ModelProcessImport{}})

		// when
		_, ce := html.GetSnapshots(context.Background(), &pb.RpcObjectImportRequest{
			Params: &pb.RpcObjectImportRequestParamsOfHtmlParams{
				HtmlParams: &pb.RpcObjectImportRequestHtmlParams{
					Path: []string{dir},
				},
			},
			Type: model.Import_Html,
			Mode: pb.RpcObjectImportRequest_IGNORE_ERRORS,
		}, p)

		// then
		assert.NotNil(t, ce)
		assert.True(t, errors.Is(ce.GetResultError(model.Import_Html), common.ErrFileImportNoObjectsInDirectory))
	})
}

func TestHTMLSkipsAttachmentsOutsideSelectedDirectory(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "selected")
	require.NoError(t, os.Mkdir(root, 0700))
	outside := filepath.Join(parent, "outside.png")
	require.NoError(t, os.WriteFile(outside, []byte("synthetic file"), 0600))
	html := fmt.Sprintf(`<p><img src="%s" /></p><p><a href="%s">reference</a></p>`, filepath.ToSlash(outside), filepath.ToSlash(outside))
	selected := filepath.Join(root, "document.html")
	importer := &HTML{}
	blocks, err := importer.getBlocksForSnapshot(io.NopCloser(strings.NewReader(html)), source.NewFile(), selected)
	require.NoError(t, err)

	var images, links int
	for _, block := range blocks {
		if file := block.GetFile(); file != nil {
			images++
			require.Empty(t, file.GetName())
		}
		for _, mark := range block.GetText().GetMarks().GetMarks() {
			if mark.Type == model.BlockContentTextMark_Link {
				links++
				require.Equal(t, filepath.ToSlash(outside), mark.Param)
			}
		}
	}
	require.Equal(t, 1, images)
	require.Equal(t, 1, links)
}
