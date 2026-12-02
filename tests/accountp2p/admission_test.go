//go:build integration

package accountp2p_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/transport/iroh"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
)

// The owner and donor share a Space but use different account keys. Supply
// their valid relay tickets exclusively for this negative admission test.
func checkForeignAccount(t *testing.T, ctx context.Context, mw *core.Middleware, dir, from, to string) {
	t.Helper()
	a := mw.GetApp()
	id := app.MustComponent[accountservice.Service](a).Account().PeerId
	transport := app.MustComponent[*accountp2p.Transport](a)
	var relay string
	require.Eventually(t, func() bool { relay = transport.IntegrationHomeRelay(); return relay != "" }, 15*time.Second, 50*time.Millisecond)
	require.NoError(t, os.WriteFile(filepath.Join(dir, from+".device"), []byte(id), 0600))
	other := string(awaitFile(t, ctx, dir, to+".device"))
	ticket, err := iroh.TicketForPeer(other, relay, false)
	require.NoError(t, err)
	call, cancel := context.WithTimeout(peer.CtxWithExpectedPeerId(ctx, other), 5*time.Second)
	defer cancel()
	conn, err := transport.Dial(call, ticket)
	require.Error(t, err)
	require.NoError(t, call.Err(), "foreign handshake timed out before it could be rejected")
	require.Nil(t, conn)
	require.NoError(t, os.WriteFile(filepath.Join(dir, from+".denied"), nil, 0600))
	awaitFile(t, ctx, dir, to+".denied")
	require.Empty(t, app.MustComponent[*peerstore.AccountRoutes](a).All())
}
