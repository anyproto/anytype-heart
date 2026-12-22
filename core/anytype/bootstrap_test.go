package anytype

import (
	"reflect"
	"slices"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/anyproto/any-sync/auth/authclient/mock_authclient"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/quicdemotion"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/device"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/net/transportpenalty"
	"github.com/anyproto/anytype-heart/space/coordinatorclient"
	"github.com/anyproto/anytype-heart/space/spacecore/nodeclient"
)

// registeredNames returns the component list Bootstrap produces. Bootstrap
// only registers (Init and Run happen in app.Start), so the wiring can be
// inspected without starting anything.
func registeredNames() []string {
	a := new(app.App)
	Bootstrap(a)
	return a.ComponentNames()
}

func TestBootstrap_QuicDemotionWiring(t *testing.T) {
	t.Run("enabled by default: quicdemotion is registered before its users", func(t *testing.T) {
		// given
		t.Setenv(transportpenalty.DisableEnv, "")

		// when
		names := registeredNames()

		// then
		demotion := slices.Index(names, quicdemotion.CName)
		penalties := slices.Index(names, transportpenalty.CName)
		peers := slices.Index(names, peerservice.CName)
		network := slices.Index(names, device.CName)
		require.NotEqual(t, -1, demotion, "quicdemotion not registered: auto-demotion is silently off")
		require.NotEqual(t, -1, penalties, "transportpenalty not registered: verdicts are never persisted")
		require.NotEqual(t, -1, peers)
		require.NotEqual(t, -1, network)
		// peerservice picks quicdemotion up in its own Init
		assert.Less(t, demotion, peers, "quicdemotion must be registered before peerservice")
		// transportpenalty seeds quicdemotion in Init. Seed before
		// quicdemotion's own Init panics on a nil map, and app.MustComponent
		// resolves by type regardless of order, so only the order guards it.
		assert.Less(t, demotion, penalties, "quicdemotion must be registered before transportpenalty")
		// transportpenalty hooks into networkState and, closing first
		// (reverse order), guards the hook before the monitor's last recoveries
		assert.Less(t, network, penalties, "networkState must be registered before transportpenalty")
	})
	t.Run("kill switch: ANYTYPE_QUIC_AUTO_DEMOTION=0 leaves quicdemotion out", func(t *testing.T) {
		// given
		t.Setenv(transportpenalty.DisableEnv, "0")

		// when
		names := registeredNames()

		// then
		assert.NotContains(t, names, quicdemotion.CName)
		// the persistence component stays registered and disables itself
		assert.Contains(t, names, transportpenalty.CName)
	})
	t.Run("any other value keeps auto-demotion on", func(t *testing.T) {
		// given
		t.Setenv(transportpenalty.DisableEnv, "1")

		// when
		names := registeredNames()

		// then
		assert.Contains(t, names, quicdemotion.CName)
	})
}

func TestBootstrap_SyncGrantsWiring(t *testing.T) {
	// when
	names := registeredNames()

	// then
	coord := slices.Index(names, coordinatorclient.CName)
	store := slices.Index(names, authclient.CNameStore)
	client := slices.Index(names, authclient.CName)
	grants := slices.Index(names, syncgrants.CName)
	common := slices.Index(names, commonspace.CName)
	for _, i := range []int{coord, store, client, grants, common} {
		require.NotEqual(t, -1, i)
	}
	assert.Less(t, coord, store)
	assert.Less(t, store, client, "the client loads the store in its Run")
	assert.Less(t, client, grants, "syncgrants closes before the client")
	assert.Less(t, grants, common)
	// the push gate asks the receipt client, and the spaces take the gate when they are built
	gate := slices.Index(names, syncdeps.CNamePushGate)
	require.NotEqual(t, -1, gate)
	assert.Less(t, client, gate)
	assert.Less(t, gate, common)
	// every ACL record goes through heart's node client, which asks syncgrants
	boot := new(app.App)
	Bootstrap(boot)
	node := boot.Component(nodeclient.CName)
	require.NotNil(t, node)
	assert.Equal(t, "github.com/anyproto/anytype-heart/space/spacecore/nodeclient", reflect.TypeOf(node).Elem().PkgPath())
	// the receipt client takes these in its Init, next to the account service the caller registers
	for _, dep := range []string{nodeconf.CName, pool.CName, secureservice.CName} {
		i := slices.Index(names, dep)
		require.NotEqual(t, -1, i, dep)
		assert.Less(t, i, client, dep)
	}
}

// TestBootstrap_PushGate runs the gate Bootstrap registers, over a receipt client and a
// network configuration of the test: a tree node is offered no write of a refused space,
// every other peer everything, and nothing changes while the space is writable.
func TestBootstrap_PushGate(t *testing.T) {
	const (
		spaceId  = "space1"
		treeNode = "treeNode"
		device   = "ownDevice"
	)
	newGate := func(t *testing.T, writable bool) syncdeps.PushGate {
		boot := new(app.App)
		Bootstrap(boot)
		gate, ok := boot.Component(syncdeps.CNamePushGate).(syncdeps.PushGate)
		require.True(t, ok)
		ctrl := gomock.NewController(t)
		client := mock_authclient.NewMockClient(ctrl)
		client.EXPECT().Name().Return(authclient.CName).AnyTimes()
		client.EXPECT().CanWrite(authproto.Permission_SyncWrite, spaceId).Return(writable).AnyTimes()
		conf := mock_nodeconf.NewMockService(ctrl)
		conf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
		conf.EXPECT().NodeTypes(treeNode).Return([]nodeconf.NodeType{nodeconf.NodeTypeTree}).AnyTimes()
		conf.EXPECT().NodeTypes(device).Return(nil).AnyTimes()
		a := new(app.App)
		a.Register(client).Register(conf)
		require.NoError(t, gate.Init(a))
		return gate
	}
	for _, tc := range []struct {
		name               string
		writable           bool
		wantNode, wantPeer bool
	}{
		{"not enforced: everything is offered to everyone", true, true, true},
		{"refused: nothing is offered to the tree node, everything to an own device", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			gate := newGate(t, tc.writable)

			// when
			node, peer := gate.AllowPush(treeNode, spaceId), gate.AllowPush(device, spaceId)

			// then
			assert.Equal(t, tc.wantNode, node)
			assert.Equal(t, tc.wantPeer, peer)
		})
	}
}
