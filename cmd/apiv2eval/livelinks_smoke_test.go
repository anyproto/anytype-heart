//go:build livesmoke

package main

// A live end-to-end check of same-space object links (eval trap T1) against
// a real heart: the store-backed half the unit tests mock. A page written
// with the platform's two-parameter deep link into its own space must reach
// the store as an object link, so the indexer publishes the page's links and
// the target's backlinks; a cross-space link must not. The create receipt's
// link and the MCP full tier's text are checked on the same heart.
//
//	APIV2EVAL_HEART_BINARY=<prebuilt grpcserver> go test ./cmd/apiv2eval/ -tags livesmoke -run TestLiveSameSpaceLinks -v -timeout 10m

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/cmd/apiv2eval/heartboot"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

func TestLiveSameSpaceLinks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()

	heart, err := heartboot.Start(ctx, heartboot.Options{
		BinaryPath: os.Getenv("APIV2EVAL_HEART_BINARY"), AccountName: "livesmoke", AppName: "livesmoke",
	})
	require.NoError(t, err)
	defer heart.Stop()
	api := newAPIClient(heart.APIURL, heart.APIKey, nil)

	// two spaces, addressed by the short references the API serves
	home := liveReadySpace(ctx, t, api, "Home")
	other := liveReadySpace(ctx, t, api, "Other")
	create := func(space, name, markdown string) v2model.CreateResult {
		t.Helper()
		var out v2model.CreateResult
		_, err := api.call(ctx, http.MethodPost, "/v2/spaces/"+space+"/objects", nil,
			map[string]any{"type": "page", "name": name, "markdown": markdown}, &out)
		require.NoError(t, err)
		return out
	}
	deepLink := func(objectId, space string) string {
		return "anytype://object?objectId=" + objectId + "&spaceId=" + space
	}

	target := create(home, "Target", "target body")
	far := create(other, "Far", "far body")
	page := create(home, "Page", "see [Target]("+deepLink(target.Id, home)+")")
	cross := create(home, "Cross", "see [Far]("+deepLink(far.Id, other)+")")

	// the receipt's link opens the page: both ids full on a short route
	require.True(t, strings.HasPrefix(page.Link, "anytype://object?objectId="+page.Id+"&spaceId="), page.Link)
	fullHome := strings.TrimPrefix(page.Link, "anytype://object?objectId="+page.Id+"&spaceId=")
	assert.True(t, strings.HasSuffix(strings.Split(fullHome, ".")[0], home) && fullHome != home, "the full id of %q, got %q", home, fullHome)

	// the indexer publishes links and backlinks from what was stored: read
	// both spaces until every object is listed and the backlink has landed
	type linkRow struct {
		Id         string `json:"id"`
		Properties struct {
			Links     []string `json:"links"`
			Backlinks []string `json:"backlinks"`
		} `json:"properties"`
	}
	rowsOf := func(space string) map[string]linkRow {
		t.Helper()
		var list struct {
			Data []linkRow `json:"data"`
		}
		_, err := api.call(ctx, http.MethodGet, "/v2/spaces/"+space+"/objects",
			url.Values{"fields": {"links,backlinks"}, "limit": {"50"}}, nil, &list)
		require.NoError(t, err)
		out := map[string]linkRow{}
		for _, row := range list.Data {
			out[row.Id] = row
		}
		return out
	}
	var homeRows, otherRows map[string]linkRow
	deadline := time.Now().Add(30 * time.Second)
	for {
		homeRows, otherRows = rowsOf(home), rowsOf(other)
		_, hasPage := homeRows[page.Id]
		_, hasCross := homeRows[cross.Id]
		_, hasFar := otherRows[far.Id]
		landed := slices.Contains(homeRows[target.Id].Properties.Backlinks, page.Id)
		if (hasPage && hasCross && hasFar && landed) || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	for space, ids := range map[string][]string{home: {target.Id, page.Id, cross.Id}, other: {far.Id}} {
		rows := homeRows
		if space == other {
			rows = otherRows
		}
		for _, id := range ids {
			require.Contains(t, rows, id, "every object is listed before anything is judged")
		}
	}
	assert.Equal(t, []string{target.Id}, homeRows[page.Id].Properties.Links, "the page links its target")
	assert.Contains(t, homeRows[target.Id].Properties.Backlinks, page.Id, "the target backlinks the page")
	assert.NotContains(t, homeRows[cross.Id].Properties.Links, far.Id, "a cross-space link stays a URL and links nothing")
	assert.NotContains(t, otherRows[far.Id].Properties.Backlinks, cross.Id, "and the far object gains no backlink")

	// the MCP full tier's text spells the receipt's link as it opens
	call, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "create_object", "arguments": map[string]any{"space_id": home, "type": "page", "name": "Via MCP",
			"markdown": "see [Target](" + deepLink(target.Id, home) + ")"},
	}})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, heart.APIURL+"/mcp/full", bytes.NewReader(call))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+heart.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var reply struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &reply), string(raw))
	require.False(t, reply.Result.IsError, string(raw))
	require.NotEmpty(t, reply.Result.Content)
	text := reply.Result.Content[0].Text
	assert.Contains(t, text, "&spaceId="+fullHome)
	assert.NotContains(t, text, `\u0026`)
}

// liveReadySpace creates a space and waits until it reads.
func liveReadySpace(ctx context.Context, t *testing.T, api *apiClient, name string) string {
	t.Helper()
	spaceId, err := api.createSpace(ctx, name)
	require.NoError(t, err)
	deadline := time.Now().Add(spaceReadyTimeout)
	for {
		if _, err := api.call(ctx, http.MethodGet, "/v2/spaces/"+spaceId, nil, nil, nil); err == nil {
			return spaceId
		}
		require.False(t, time.Now().After(deadline), "space %q never became readable", name)
		time.Sleep(500 * time.Millisecond)
	}
}
