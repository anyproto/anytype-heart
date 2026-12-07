package wrapper

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The client sleeps the longer of its backoff and the server's Retry-After
// before a retry, and does not retry when that wait outlasts the call: the
// server's refusal then stands, and a write that may have reached a handler
// stays unconfirmed. Run in synctest bubbles: the waits are on a fake clock.
func TestClientHonorsRetryAfter(t *testing.T) {
	write := apiRequest{method: http.MethodPost, path: "/v2/spaces", body: map[string]any{"name": "Film Club"}, idempotencyKey: "k"}

	// answer is one scripted reply: a status, and a Retry-After in seconds
	// when above zero
	type answer struct {
		status     int
		retryAfter int
	}
	// run sends write through a client whose server answers in turn, and
	// returns the result with the times the attempts went out, from the
	// call's start
	run := func(t *testing.T, ctx context.Context, backoff time.Duration, answers ...answer) (int, []time.Duration, error) {
		start := time.Now()
		var sent []time.Duration
		c := NewClient("http://127.0.0.1:31009", "key")
		c.Backoff = func(n int) time.Duration { return time.Duration(n) * backoff }
		c.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			a := answers[len(sent)]
			sent = append(sent, time.Since(start))
			resp := reply(a.status, `{"status":`+strconv.Itoa(a.status)+`,"code":"c","message":"m"}`)
			if a.retryAfter > 0 {
				resp.Header.Set("Retry-After", strconv.Itoa(a.retryAfter))
			}
			return resp, nil
		})}
		status, _, err := c.do(ctx, write)
		return status, sent, err
	}

	for _, tc := range []struct {
		name       string
		backoff    time.Duration
		answers    []answer
		wantStatus int
		wantSent   []time.Duration
	}{
		{name: "a 429's Retry-After of 2 s outlasts the 1 s backoff",
			backoff: time.Second, answers: []answer{{429, 2}, {201, 0}},
			wantStatus: http.StatusCreated, wantSent: []time.Duration{0, 2 * time.Second}},
		{name: "a backoff longer than the Retry-After is slept instead",
			backoff: 3 * time.Second, answers: []answer{{429, 2}, {201, 0}},
			wantStatus: http.StatusCreated, wantSent: []time.Duration{0, 3 * time.Second}},
		{name: "a loading space's 503 is waited out too",
			backoff: time.Second, answers: []answer{{503, 5}, {201, 0}},
			wantStatus: http.StatusCreated, wantSent: []time.Duration{0, 5 * time.Second}},
		{name: "each retry takes its own answer's Retry-After",
			backoff: time.Second, answers: []answer{{429, 2}, {429, 5}, {201, 0}},
			wantStatus: http.StatusCreated, wantSent: []time.Duration{0, 2 * time.Second, 7 * time.Second}},
		{name: "a refusal with no Retry-After keeps the backoff",
			backoff: time.Second, answers: []answer{{429, 0}, {201, 0}},
			wantStatus: http.StatusCreated, wantSent: []time.Duration{0, time.Second}},
		{name: "a Retry-After past what the client waits for ends the retries",
			backoff: time.Second, answers: []answer{{429, 3600}},
			wantStatus: http.StatusTooManyRequests, wantSent: []time.Duration{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				status, sent, err := run(t, context.Background(), tc.backoff, tc.answers...)

				require.NoError(t, err)
				assert.Equal(t, tc.wantStatus, status)
				assert.Equal(t, tc.wantSent, sent)
			})
		})
	}

	t.Run("a Retry-After past the call's deadline returns the refusal at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			start := time.Now()

			status, sent, err := run(t, ctx, time.Second, answer{429, 2})

			require.NoError(t, err, "a refusal of the first send says the write was not applied")
			assert.Equal(t, http.StatusTooManyRequests, status)
			assert.Equal(t, []time.Duration{0}, sent, "no retry the call could not see out")
			assert.Zero(t, time.Since(start), "no wait for a retry that will not come")
		})
	})

	t.Run("a write that may have reached a handler stays unconfirmed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// given: a gateway answered for a server that may have run the
			// write, and the retry is refused with a wait the call cannot
			// see out
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()

			_, sent, err := run(t, ctx, 0, answer{http.StatusBadGateway, 0}, answer{429, 2})

			var na *NoAnswerError
			require.ErrorAs(t, err, &na)
			assert.True(t, na.Write)
			assert.Equal(t, msgWriteUnconfirmed, err.Error())
			assert.Len(t, sent, 2)
		})
	})
}
