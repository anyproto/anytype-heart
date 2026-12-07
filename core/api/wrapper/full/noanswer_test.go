package full

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/api/wrapper"
)

// heldTransport reaches a handler that has not answered when the call ends.
type heldTransport struct{ entered chan *http.Request }

func (h heldTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.entered <- r
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// A full-tier call that ends unanswered is classified on the request the
// executor assembled: a write is checked before it is repeated, unless the
// caller keyed it itself, when the identical call under that key replays
// its result while Anytype holds it; a read-only tool and a dry run,
// however the caller spelled it, changed nothing.
func TestAnUnansweredCallIsClassifiedOnTheAssembledRequest(t *testing.T) {
	run := func(t *testing.T, tool string, args map[string]any) (string, *http.Request) {
		held := heldTransport{entered: make(chan *http.Request, 1)}
		client := wrapper.NewClient("http://127.0.0.1:31009", "caller-key")
		client.Backoff = nil
		client.HTTP = &http.Client{Transport: held}
		ex := NewExecutor(client, deriveReal(t))
		ctx, end := context.WithCancel(context.Background())
		failed := make(chan error, 1)
		go func() {
			_, err := ex.Run(ctx, tool, args)
			failed <- err
		}()
		sent := <-held.entered
		end()
		err := <-failed
		var na *wrapper.NoAnswerError
		require.ErrorAs(t, err, &na)
		return err.Error(), sent
	}
	const checkFirst = "Wait a few seconds, then check"
	const callAgain = "Anytype did not answer in time. Call again."
	reaction := map[string]any{"space_id": "s", "chat_id": "c", "message_id": "m", "emoji": "👍"}

	t.Run("a write is checked before it is repeated", func(t *testing.T) {
		text, _ := run(t, "create_space", map[string]any{"name": "Film Club"})
		assert.Contains(t, text, checkFirst)
	})
	t.Run("a toggle the caller keyed is repeated under its key", func(t *testing.T) {
		args := map[string]any{"idempotency_key": "retry-1"}
		for k, v := range reaction {
			args[k] = v
		}
		text, _ := run(t, "toggle_chat_reaction", args)
		assert.Contains(t, text, `Repeat the identical call with the same idempotency_key "retry-1" while Anytype still holds its result; after Anytype restarts, check the reaction first.`)
		assert.NotContains(t, text, "at most once", "the replay store is in memory and bounded: nothing promises at most once")
	})
	t.Run("a toggle without a key of its own is checked first", func(t *testing.T) {
		text, _ := run(t, "toggle_chat_reaction", reaction)
		assert.Contains(t, text, checkFirst)
	})
	for _, dryRun := range []any{true, "true"} {
		t.Run("a dry run changed nothing", func(t *testing.T) {
			text, sent := run(t, "create_space", map[string]any{"name": "Film Club", "dry_run": dryRun})
			require.Equal(t, "true", sent.URL.Query().Get("dry_run"))
			assert.Equal(t, callAgain, text)
		})
	}
	t.Run("a read-only tool sent as POST changed nothing", func(t *testing.T) {
		text, sent := run(t, "search_space", map[string]any{"space_id": "s", "query": "film"})
		require.Equal(t, http.MethodPost, sent.Method)
		assert.Equal(t, callAgain, text)
	})
}
