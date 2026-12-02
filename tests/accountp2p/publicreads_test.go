//go:build integration

package accountp2p_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core"
	"github.com/anyproto/anytype-heart/core/api/handler"
	apiservice "github.com/anyproto/anytype-heart/core/api/service"
	"github.com/anyproto/anytype-heart/core/files/fileobject"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/gateway"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func publicPayload(t *testing.T, name string) []byte {
	if name != "image" {
		return bytes.Repeat([]byte(name+"-sibling-only payload\n"), 1024)
	}
	var data bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 48, 32))
	for y := range 32 {
		for x := range 48 {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), A: 255})
		}
	}
	require.NoError(t, png.Encode(&data, img))
	return data.Bytes()
}

func uploadPublicReadFiles(t *testing.T, ctx context.Context, mw *core.Middleware, space, dir string) {
	for _, name := range []string{"file", "image", "api"} {
		path := filepath.Join(dir, name+".bin")
		kind := model.BlockContentFile_File
		if name == "image" {
			path = filepath.Join(dir, "fixture.png")
			kind = model.BlockContentFile_Image
		}
		require.NoError(t, os.WriteFile(path, publicPayload(t, name), 0600))
		file := mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: space, LocalPath: path, Type: kind})
		require.Equal(t, pb.RpcFileUploadResponseError_NULL, file.GetError().GetCode(), file.GetError().GetDescription())
		require.NoError(t, os.WriteFile(filepath.Join(dir, "id-"+name), []byte(file.ObjectId), 0600))
	}
}
func checkPublicReadFiles(t *testing.T, ctx context.Context, mw *core.Middleware, space, dir string) {
	gw := app.MustComponent[gateway.Gateway](mw.GetApp()).Addr()
	files := app.MustComponent[fileobject.Service](mw.GetApp())
	router := gin.New()
	router.GET("/v1/spaces/:space_id/files/:file_id", handler.DownloadFileHandler(apiservice.NewService(nil, files, "", "", nil)))
	for _, name := range []string{"file", "image", "api"} {
		id := string(awaitFile(t, ctx, dir, "id-"+name))
		open := mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: space, ObjectId: id})
		require.Equal(t, pb.RpcObjectOpenResponseError_NULL, open.GetError().GetCode())
		require.NoError(t, os.WriteFile(filepath.Join(dir, "public-read"), []byte(name), 0600))
		var resp *http.Response
		if name == "api" {
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/spaces/"+space+"/files/"+id, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			resp = rec.Result()
		} else {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+gw+"/"+name+"/"+id, nil)
			require.NoError(t, err)
			resp, err = http.DefaultClient.Do(req)
			require.NoError(t, err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.True(t, bytes.Equal(publicPayload(t, name), data), name)
		awaitFile(t, ctx, dir, "served-"+name)
		require.NoError(t, os.Remove(filepath.Join(dir, "public-read")))
	}
}
