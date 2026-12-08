package spacecore

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/accountp2p"
)

// leaseCall is one call to the registry of the asks of own devices.
type leaseCall struct {
	peerId   string
	spaceIds []string
	withdraw bool
}

// fakeLeasePool is the peer manager provider as the stream handler sees it.
type fakeLeasePool struct {
	calls []leaseCall
}

func (f *fakeLeasePool) UnaryPeerPool() pool.Pool  { return nil }
func (f *fakeLeasePool) StreamPeerPool() pool.Pool { return nil }
func (f *fakeLeasePool) RecordDeviceAsk(peerId string, spaceIds []string) {
	f.calls = append(f.calls, leaseCall{peerId: peerId, spaceIds: spaceIds})
}
func (f *fakeLeasePool) WithdrawDeviceAsk(peerId string, spaceIds []string) {
	f.calls = append(f.calls, leaseCall{peerId: peerId, spaceIds: spaceIds, withdraw: true})
}

// tagPool records the tags a subscription message puts on its stream or
// takes off it.
type tagPool struct {
	streampool.StreamPool
	added   [][]string
	removed [][]string
}

func (p *tagPool) AddTagsCtx(_ context.Context, tags ...string) error {
	p.added = append(p.added, tags)
	return nil
}

func (p *tagPool) RemoveTagsCtx(_ context.Context, tags ...string) error {
	p.removed = append(p.removed, tags)
	return nil
}

// liveDevices is the connector's live set: connections over iroh only.
type liveDevices map[string]bool

func (l liveDevices) ConnectedDevices() []peer.Peer { return nil }
func (l liveDevices) ConnectedDevice(peerId string) (peer.Peer, bool) {
	return nil, l[peerId]
}

type streamOpenerFixture struct {
	*streamOpener
	leases *fakeLeasePool
	tags   *tagPool
}

func newStreamOpenerFixture(t *testing.T, onDisk []string) *streamOpenerFixture {
	s, _, _ := newAccountPeersService(t, nil, onDisk)
	leases := &fakeLeasePool{}
	s.poolManager = leases
	s.devices = liveDevices{"device": true}
	tags := &tagPool{}
	return &streamOpenerFixture{
		streamOpener: &streamOpener{spaceCore: s, streamPool: tags},
		leases:       leases,
		tags:         tags,
	}
}

func subscriptionMessage(t *testing.T, action spacesyncproto.SpaceSubscriptionAction, spaceIds ...string) *objectmessages.HeadUpdate {
	payload, err := (&spacesyncproto.SpaceSubscription{SpaceIds: spaceIds, Action: action}).MarshalVT()
	require.NoError(t, err)
	return &objectmessages.HeadUpdate{Bytes: payload}
}

func irohCtx() context.Context {
	return peer.CtxWithPeerAddr(context.Background(), accountp2p.IrohPrefix+"ticket")
}

func TestSubscriptionOfAnOwnDeviceIsALease(t *testing.T) {
	const subscribe, unsubscribe = spacesyncproto.SpaceSubscriptionAction_Subscribe, spacesyncproto.SpaceSubscriptionAction_Unsubscribe

	t.Run("an ask is recorded for the spaces this device holds, open or not, and tags nothing", func(t *testing.T) {
		// given: s1 and s2 are on disk; no space is open
		fx := newStreamOpenerFixture(t, []string{"s1", "s2"})
		want := []leaseCall{{peerId: "device", spaceIds: []string{"s1", "s2"}}}

		// when
		err := fx.HandleMessage(irohCtx(), "device", subscriptionMessage(t, subscribe, "s1", "notHeld", "s2"))

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.leases.calls)
		assert.Empty(t, fx.tags.added, "leases are the only push path to a device over iroh")
	})
	t.Run("a withdrawal is applied whatever this device holds or has open", func(t *testing.T) {
		// given: the space was closed, or removed, since the ask
		fx := newStreamOpenerFixture(t, nil)
		want := []leaseCall{{peerId: "device", spaceIds: []string{"s1"}, withdraw: true}}

		// when
		err := fx.HandleMessage(irohCtx(), "device", subscriptionMessage(t, unsubscribe, "s1"))

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.leases.calls)
		assert.Empty(t, fx.tags.removed)
	})
	t.Run("a message on a stream this device opened to the device counts too", func(t *testing.T) {
		// given: the stream's context does not name the transport; the
		// connector holds the device's iroh connection
		fx := newStreamOpenerFixture(t, []string{"s1"})
		want := []leaseCall{{peerId: "device", spaceIds: []string{"s1"}}}

		// when
		err := fx.HandleMessage(context.Background(), "device", subscriptionMessage(t, subscribe, "s1"))

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.leases.calls)
	})
	t.Run("malformed ids are dropped and an oversized message is cut", func(t *testing.T) {
		// given: more ids than one message may carry, all on disk, behind
		// ids that are no space ids
		const cap = 64
		var onDisk, asked []string
		for i := 0; i < 10*cap; i++ {
			onDisk = append(onDisk, fmt.Sprintf("space%d", i))
		}
		asked = append(asked, "", "not/a/space", "has space")
		asked = append(asked, onDisk...)
		fx := newStreamOpenerFixture(t, onDisk)

		// when
		err := fx.HandleMessage(irohCtx(), "device", subscriptionMessage(t, subscribe, asked...))

		// then: the cap counts what was sent, not what was valid
		require.NoError(t, err)
		require.Len(t, fx.leases.calls, 1)
		assert.Equal(t, onDisk[:cap-3], fx.leases.calls[0].spaceIds)
	})
	t.Run("a message without one valid id records nothing", func(t *testing.T) {
		// given
		fx := newStreamOpenerFixture(t, []string{"s1"})

		// when
		err := fx.HandleMessage(irohCtx(), "device", subscriptionMessage(t, subscribe, "a/b", ""))

		// then
		require.NoError(t, err)
		assert.Empty(t, fx.leases.calls)
	})
}

func lanCtx() context.Context {
	return peer.CtxWithPeerAddr(context.Background(), "yamux://192.168.1.2:4000")
}

func TestSubscriptionOfALANPeerTagsItsStream(t *testing.T) {
	const subscribe, unsubscribe = spacesyncproto.SpaceSubscriptionAction_Subscribe, spacesyncproto.SpaceSubscriptionAction_Unsubscribe

	t.Run("a subscription tags every valid space id, loaded here or not", func(t *testing.T) {
		// given: a LAN peer; no space is loaded on this device
		fx := newStreamOpenerFixture(t, nil)
		want := [][]string{{"s1", "s2"}}

		// when
		err := fx.HandleMessage(lanCtx(), "lan", subscriptionMessage(t, subscribe, "s1", "not/a/space", "", "s2"))

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.tags.added)
		assert.Empty(t, fx.leases.calls, "a LAN peer's subscription is no lease")
	})
	t.Run("an unsubscribe takes every named tag off", func(t *testing.T) {
		// given
		fx := newStreamOpenerFixture(t, []string{"s1"})
		want := [][]string{{"s1", "s2"}}

		// when
		err := fx.HandleMessage(lanCtx(), "lan", subscriptionMessage(t, unsubscribe, "s1", "s2"))

		// then
		require.NoError(t, err)
		assert.Equal(t, want, fx.tags.removed)
	})
	t.Run("an unsubscribe is applied to every id it names, however many", func(t *testing.T) {
		// given: more ids than one subscription may add, subscribed over
		// several messages
		ids := make([]string, maxSubscriptionSpaces+10)
		for i := range ids {
			ids[i] = fmt.Sprintf("space%d", i)
		}
		fx := newStreamOpenerFixture(t, nil)

		// when: one message takes them all off
		err := fx.HandleMessage(lanCtx(), "lan", subscriptionMessage(t, unsubscribe, ids...))

		// then: no tag is left behind by a cut-off list
		require.NoError(t, err)
		require.Len(t, fx.tags.removed, 1)
		assert.Equal(t, ids, fx.tags.removed[0])
	})
	t.Run("more ids than one message may tag are cut", func(t *testing.T) {
		// given
		ids := make([]string, maxSubscriptionSpaces+10)
		for i := range ids {
			ids[i] = fmt.Sprintf("space%d", i)
		}
		fx := newStreamOpenerFixture(t, nil)

		// when
		err := fx.HandleMessage(lanCtx(), "lan", subscriptionMessage(t, subscribe, ids...))

		// then
		require.NoError(t, err)
		require.Len(t, fx.tags.added, 1)
		assert.Len(t, fx.tags.added[0], maxSubscriptionSpaces)
	})
	t.Run("the LAN subscription of a device that is also connected over iroh is no lease", func(t *testing.T) {
		// given: during a handover the device has a LAN stream and is still
		// in the connector's live set
		fx := newStreamOpenerFixture(t, []string{"s1"})
		want := [][]string{{"s1"}}

		// when: the message arrives on the LAN stream
		err := fx.HandleMessage(lanCtx(), "device", subscriptionMessage(t, subscribe, "s1"))

		// then: the transport of the stream decides
		require.NoError(t, err)
		assert.Equal(t, want, fx.tags.added)
		assert.Empty(t, fx.leases.calls)
	})
}

func TestOversizedSubscriptionMessageIsNotDecoded(t *testing.T) {
	// given: a payload over the ceiling. It is no valid message: decoding it
	// would fail too, with another error
	fx := newStreamOpenerFixture(t, nil)
	payload := make([]byte, maxSubscriptionPayload+1)
	for i := range payload {
		payload[i] = 0xff
	}

	// when
	err := fx.HandleMessage(irohCtx(), "device", &objectmessages.HeadUpdate{Bytes: payload})

	// then: refused on its size
	require.ErrorContains(t, err, "at most")
	assert.Empty(t, fx.leases.calls)
	assert.Empty(t, fx.tags.added)
}

func TestMessageForASpaceThatIsNotLoadedIsDropped(t *testing.T) {
	// given: a stream shared by every space of the peer
	fx := newStreamOpenerFixture(t, nil)
	fx.spaceCore.spaceCache = ocache.New(func(context.Context, string) (ocache.Object, error) {
		return nil, errors.New("never loaded by a pick")
	})
	t.Cleanup(func() { _ = fx.spaceCore.spaceCache.Close() })

	for name, spaceId := range map[string]string{
		"a space closed since the peer learned of it": "bafyreifhyhdwrhwc23yi52w42osr4erqhiu2domqd3vwnngdee23kulpre.3aop5yrnf383q",
		"an id that is no space id":                   "../not/a/space",
	} {
		t.Run(name, func(t *testing.T) {
			// when
			err := fx.HandleMessage(irohCtx(), "device", &objectmessages.HeadUpdate{Meta: objectmessages.ObjectMeta{SpaceId: spaceId}})

			// then: no error, which would end the stream for every space
			require.NoError(t, err)
		})
	}
}
