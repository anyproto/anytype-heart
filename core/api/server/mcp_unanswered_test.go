package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/api/wrapper"
	"github.com/anyproto/anytype-heart/core/api/wrapper/full"
)

// A full-tier call that outlives its deadline, over the in-process client
// mcpServerFor builds. The handler is held past the deadline, so the reply
// comes while nothing has been written; released, the handler finishes the
// write after the call gave up. That is why the model must read that the
// write may still finish (it used to get a bare "context deadline
// exceeded", which invites a blind retry and a second space); a read keeps
// a plain timeout.
func TestFullTierCallThatOutlivesItsDeadline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	table, err := testFullTable(t)()
	require.NoError(t, err)
	const deadline = 100 * time.Millisecond

	// held runs one tool call against a handler that waits for release
	held := func(t *testing.T, method, tool string, args map[string]any, check func(text string, writes func() int32, release func())) {
		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			hold := make(chan struct{})
			var writes atomic.Int32
			engine := gin.New()
			engine.Handle(method, "/v2/spaces", func(c *gin.Context) {
				entered <- struct{}{}
				<-hold
				if method == http.MethodPost {
					writes.Add(1)
				}
				c.JSON(http.StatusOK, gin.H{"id": "fc0001", "name": "Film Club"})
			})
			client := wrapper.NewClient(InProcessBaseURL, "k")
			client.HTTP = &http.Client{Transport: NewInProcessTransport(func() (http.Handler, error) { return engine, nil }), Timeout: deadline}
			server := wrapper.NewMCPServerOver(full.NewExecutor(client, table), wrapper.TierFull, InProcessBaseURL)
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			params, err := json.Marshal(map[string]any{"name": tool, "arguments": args})
			require.NoError(t, err)
			handled := server.HandleMessage(ctx, []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":%s}`, params)))
			require.Len(t, entered, 1, "the handler was reached once: the call did not retry after its deadline")
			raw, err := json.Marshal(handled.Response)
			require.NoError(t, err)
			var resp struct {
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
					IsError bool `json:"isError"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(raw, &resp), "%s", raw)
			require.True(t, resp.Result.IsError, "%s", raw)
			require.Len(t, resp.Result.Content, 1)
			check(resp.Result.Content[0].Text, writes.Load, func() {
				close(hold)
				synctest.Wait()
			})
		})
	}

	t.Run("a write may still finish: wait, then check before calling again", func(t *testing.T) {
		held(t, http.MethodPost, "create_space", map[string]any{"name": "Film Club"}, func(text string, writes func() int32, release func()) {
			assert.Contains(t, text, "Anytype did not confirm this write: it may have been applied, or may still finish.")
			assert.Contains(t, text, "Wait a few seconds, then check")
			assert.Contains(t, text, "If the check does not settle it, stop and tell the user rather than calling again.")
			assert.NotContains(t, text, "context deadline exceeded")
			assert.Zero(t, writes(), "the reply came while the handler still held the write")
			release()
			assert.Equal(t, int32(1), writes(), "the handler finished the write after the call gave up")
		})
	})
	t.Run("a read keeps a plain timeout", func(t *testing.T) {
		held(t, http.MethodGet, "list_spaces", nil, func(text string, _ func() int32, release func()) {
			assert.Equal(t, "Anytype did not answer in time. Call again.", text)
			release()
		})
	})
}
