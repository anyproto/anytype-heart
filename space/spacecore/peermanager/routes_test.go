package peermanager

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

const (
	routesNode   = "node"
	routesDevice = "device"
)

type routesFixture struct {
	*deviceFixture
	grants *syncgrantstest.Fixture
	device *testPeer
}

// newRoutesFixture serves the node of deviceSpace and has one own device connected, with
// the real syncgrants service on the provider. The account can write unless refused is set.
func newRoutesFixture(t *testing.T, refused bool) *routesFixture {
	f := &routesFixture{deviceFixture: newDeviceFixture(t), grants: syncgrantstest.New(t)}
	f.cm.p.grants = f.grants.Service
	f.cm.headSync = newCountingHeadSync()
	if refused {
		f.refuseAccount()
	}
	// subscribed before the loop starts: the first pass of syncgrants reaches the provider
	f.cm.p.subscribeGrants()
	f.grants.Start(t)
	// the node first: a device that connects while a writable node is served gets no
	// watcher of its own
	f.cm.setNodePeer(newTestPeer(routesNode))
	f.device = f.connect(routesDevice)
	f.cm.fetchDevicePeers()
	f.settle()
	return f
}

func (f *routesFixture) refuseAccount() {
	f.grants.SetWritable(authproto.Permission_SyncWrite, "", false)
}

func (f *routesFixture) allowAccount() {
	f.grants.SetWritable(authproto.Permission_SyncWrite, "", true)
}

// settle forgets what was sent and asked for so far.
func (f *routesFixture) settle() {
	f.streams.reset()
	select {
	case <-f.cm.leaseAskWake:
	default:
	}
}

// woken reports whether the ask loop was told to plan now, and takes the wake.
func (f *routesFixture) woken() bool {
	select {
	case <-f.cm.leaseAskWake:
		return true
	default:
		return false
	}
}

func TestRoutesAndTheAccountGrant(t *testing.T) {
	t.Run("account writable: a served node keeps the devices out", func(t *testing.T) {
		for name, enforced := range map[string]bool{"not enforced": false, "enforced with a grant": true} {
			t.Run(name, func(t *testing.T) {
				// given
				f := newRoutesFixture(t, false)
				if enforced {
					// a pass of an account that holds the grant
					f.grants.Fire(t)
				}
				want := []string{routesNode}

				// when
				got := f.served(t)
				f.cm.leaseAskStep()

				// then: no device in the round, and none asked for head updates
				assert.Equal(t, want, got)
				assert.Empty(t, f.streams.sentMsgs())
			})
		}
	})
	t.Run("account not writable: the device of the round is served next to the node", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		want := []string{routesNode, routesDevice}

		// when: the list the tree loader asks
		got := f.served(t)

		// then
		assert.Equal(t, want, got)
	})
	t.Run("account not writable: the devices are asked for head updates while the node is served", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		want := []sentTo{{msg: f.cm.keepAliveMessage, ids: []string{routesDevice}}}

		// when
		f.cm.leaseAskStep()

		// then
		assert.Equal(t, want, f.streams.sentMsgs())
	})
	t.Run("the grant arrives: one withdrawal goes out and the device leaves the round", func(t *testing.T) {
		// given: the devices were asked
		f := newRoutesFixture(t, true)
		f.cm.leaseAskStep()
		f.settle()
		want := []sentTo{{msg: f.cm.unsubscribeMessage, ids: []string{routesDevice}}}

		// when
		f.allowAccount()
		f.grants.Fire(t)

		// then: the ask loop is told to plan now, and plans one withdrawal
		require.True(t, f.woken())
		f.cm.leaseAskStep()
		f.cm.leaseAskStep()
		assert.Equal(t, want, f.streams.sentMsgs())
		assert.Equal(t, []string{routesNode}, f.served(t))
	})
	t.Run("the grant ends: the ask goes out without waiting for the refresh tick", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, false)
		want := []sentTo{{msg: f.cm.keepAliveMessage, ids: []string{routesDevice}}}

		// when
		f.refuseAccount()
		f.grants.Fire(t)

		// then
		require.True(t, f.woken())
		f.cm.leaseAskStep()
		assert.Equal(t, want, f.streams.sentMsgs())
		assert.Equal(t, []string{routesNode, routesDevice}, f.served(t))
	})
	t.Run("the grant ends: the device gets its watcher, so that its close is noticed", func(t *testing.T) {
		// given: a device that connected while a writable node was served has none
		f := newRoutesFixture(t, false)
		f.refuseAccount()
		f.grants.Fire(t)
		select {
		case <-f.cm.rebuildResponsiblePeers:
		default:
		}

		// when: the device of the round closes
		require.NoError(t, f.device.Close())

		// then: a fetch is signalled, as for every served peer that closes
		f.waitFetchSignal(t)
	})
	t.Run("account writable: the close of a device next to the node is nobody's business", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, false)

		// when
		require.NoError(t, f.device.Close())

		// then: no watcher, no fetch
		select {
		case <-f.cm.rebuildResponsiblePeers:
			require.Fail(t, "a fetch was signalled for a device that takes no part")
		case <-time.After(50 * time.Millisecond):
		}
	})
	t.Run("the first pass of an account without the grant re-plans the spaces that are open by then", func(t *testing.T) {
		// given: the node and the device are connected before the provider hears of
		// the grants; the flag starts writable
		f := &routesFixture{deviceFixture: newDeviceFixture(t), grants: syncgrantstest.New(t)}
		f.cm.p.grants = f.grants.Service
		f.cm.headSync = newCountingHeadSync()
		f.refuseAccount()
		f.cm.setNodePeer(newTestPeer(routesNode))
		f.device = f.connect(routesDevice)
		f.cm.fetchDevicePeers()
		f.settle()
		require.Equal(t, []string{routesNode}, f.served(t))
		want := []sentTo{{msg: f.cm.keepAliveMessage, ids: []string{routesDevice}}}

		// when
		f.cm.p.subscribeGrants()
		f.grants.Start(t)

		// then: the device is in the round and watched, and the ask is planned now
		assert.Equal(t, []string{routesNode, routesDevice}, f.served(t))
		f.cm.Lock()
		_, watched := f.cm.watchingPeers[routesDevice]
		f.cm.Unlock()
		assert.True(t, watched)
		require.True(t, f.woken())
		f.cm.leaseAskStep()
		assert.Equal(t, want, f.streams.sentMsgs())
	})
	t.Run("a space that closed is not re-planned", func(t *testing.T) {
		// given: closed, and still in the list the pass works from
		f := newRoutesFixture(t, false)
		f.cm.ctxCancel()

		// when
		f.refuseAccount()
		f.grants.Fire(t)

		// then
		assert.False(t, f.woken())
		assert.True(t, f.cm.p.nodeReadOnly.Load())
	})
	t.Run("a refusal for one space leaves routing alone", func(t *testing.T) {
		// given: routing follows the account (one flag), not the space
		f := newRoutesFixture(t, false)
		f.grants.SetWritable(authproto.Permission_SyncWrite, deviceSpace, false)

		// when
		f.grants.Fire(t)
		f.cm.leaseAskStep()

		// then: no device in the round, nobody asked
		assert.Equal(t, []string{routesNode}, f.served(t))
		assert.Empty(t, f.streams.sentMsgs())
	})
	t.Run("a pass that leaves the account state alone replans nothing", func(t *testing.T) {
		for name, refused := range map[string]bool{"writable": false, "not writable": true} {
			t.Run(name, func(t *testing.T) {
				// given
				f := newRoutesFixture(t, refused)
				f.cm.leaseAskStep()
				f.settle()

				// when
				f.grants.Fire(t)

				// then: the ask loop is not woken
				assert.False(t, f.woken())
				assert.Empty(t, f.streams.sentMsgs())
			})
		}
	})
	t.Run("file writes alone do not change routing", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, false)
		f.grants.SetWritable(authproto.Permission_FileWrite, "", false)

		// when
		f.grants.Fire(t)

		// then
		assert.False(t, f.woken())
		assert.Equal(t, []string{routesNode}, f.served(t))
	})
	t.Run("the routes are in place before the later stages of the pass run", func(t *testing.T) {
		// given: a subscriber of the next stage, which may send to the peers
		f := newRoutesFixture(t, false)
		var seen []bool
		cancel := f.grants.Service.Subscribe(syncgrants.StageStatus, func(syncgrants.Change) {
			seen = append(seen, f.cm.p.nodeReadOnly.Load())
		})
		defer cancel()

		// when
		f.refuseAccount()
		f.grants.Fire(t)

		// then
		assert.Equal(t, []bool{true}, seen)
	})
	t.Run("a provider built without grants is writable", func(t *testing.T) {
		// given: the literal fixtures of the other tests
		f := newDeviceFixture(t)
		f.connect(routesDevice)
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer(routesNode))
		f.streams.reset()

		// when
		f.cm.p.subscribeGrants()
		f.cm.leaseAskStep()

		// then
		assert.Equal(t, []string{routesNode}, f.served(t))
		assert.Empty(t, f.streams.sentMsgs())
	})
	t.Run("a manager without a provider is writable", func(t *testing.T) {
		// given
		n := &clientPeerManager{nodePeer: newTestPeer(routesNode)}

		// when / then
		assert.True(t, n.nodeWritableLocked())
	})
	t.Run("without a served node there is nothing to write to, whatever the account", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, false)
		f.cm.setNodePeer(nil)

		// when
		f.cm.Lock()
		writable := f.cm.nodeWritableLocked()
		f.cm.Unlock()

		// then
		assert.False(t, writable)
	})
	t.Run("a closed provider hears of no pass", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, false)
		require.NoError(t, f.cm.p.Close(t.Context()))
		f.settle()

		// when
		f.refuseAccount()
		f.grants.Fire(t)

		// then
		assert.False(t, f.woken())
		assert.False(t, f.cm.p.nodeReadOnly.Load())
	})
}

// TestBroadcastBesideAReadOnlyNode: the device of the round that takes part next to a
// node which takes no writes of the account gets its head updates over the stream that
// is open to it, never through the workers every Space shares for its nodes and LAN
// peers: a device that does not answer the handshake of its stream would hold them.
func TestBroadcastBesideAReadOnlyNode(t *testing.T) {
	t.Run("the node is sent to through the shared workers, the device of the round over its own stream", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		msg := headUpdateOf(deviceSpace)
		want := []sentTo{
			{msg: msg, ids: []string{routesNode}},
			{msg: msg, ids: []string{routesDevice}},
		}

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then: one send through the workers, and it does not name the device
		assert.Equal(t, want, f.streams.sentMsgs())
		assert.Equal(t, 1, f.streams.workerSends())
	})
	t.Run("a device that asked for head updates and is the device of the round gets the update once", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		f.cm.p.RecordDeviceAsk(routesDevice, []string{deviceSpace})
		msg := headUpdateOf(deviceSpace)

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then
		var toDevice int
		for _, sent := range f.streams.sentMsgs() {
			if slices.Contains(sent.ids, routesDevice) {
				toDevice++
			}
		}
		assert.Equal(t, 1, toDevice)
	})
	t.Run("a device whose stream does not open leaves the shared workers alone, edit after edit", func(t *testing.T) {
		// given: the opening of the stream to the device does not return before its
		// context ends
		f := newRoutesFixture(t, true)
		f.streams.mu.Lock()
		delete(f.streams.open, routesDevice)
		f.streams.mu.Unlock()
		started := make(chan struct{}, 8)
		f.cm.p.openStream = func(ctx context.Context, _ streampool.StreamPool, _ peer.Peer) (<-chan struct{}, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		msg := headUpdateOf(deviceSpace)
		want := []sentTo{
			{msg: msg, ids: []string{routesNode}}, {msg: msg, ids: []string{routesNode}},
			{msg: msg, ids: []string{routesNode}}, {msg: msg, ids: []string{routesNode}},
		}

		// when: as many edits as there are shared workers
		for range 4 {
			require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))
		}

		// then: every send through the workers was to the node alone, and one opening
		// runs for the device
		assert.Equal(t, want, f.streams.sentMsgs())
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			require.Fail(t, "no stream was opened to the device")
		}
		// the provider's close ends and joins the openings: none can start after it
		require.NoError(t, f.cm.p.Close(t.Context()))
		assert.Empty(t, started, "a second opening was started for the same device")
	})
	// sends counts how often the peer was sent to, and how often through the workers
	sends := func(f *routesFixture, id string) (total int) {
		for _, sent := range f.streams.sentMsgs() {
			if slices.Contains(sent.ids, id) {
				total++
			}
		}
		return total
	}
	between := func(f *routesFixture, change func()) {
		f.streams.mu.Lock()
		f.streams.beforeTarget = change
		f.streams.mu.Unlock()
	}
	t.Run("not enforced: a node that closes before the workers get to the message: the device is sent to once, as ever", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, false)
		msg := headUpdateOf(deviceSpace)
		between(f, func() { f.cm.setNodePeer(nil) })
		want := []sentTo{{msg: msg, ids: []string{routesDevice}}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then: the ordinary broadcast of a device without a node, and nothing else
		assert.Equal(t, want, f.streams.sentMsgs())
	})
	t.Run("a read-only node that closes before the workers get to the message: the device is sent to once", func(t *testing.T) {
		// given: the device was chosen for the send of its own
		f := newRoutesFixture(t, true)
		msg := headUpdateOf(deviceSpace)
		between(f, func() { f.cm.setNodePeer(nil) })

		// when
		_ = f.cm.BroadcastMessage(t.Context(), msg)

		// then
		assert.Equal(t, 1, sends(f, routesDevice))
	})
	t.Run("the grant returns before the workers get to the message: the device is sent to once, on its own", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		msg := headUpdateOf(deviceSpace)
		between(f, func() {
			f.allowAccount()
			f.grants.Fire(t)
		})
		want := []sentTo{
			{msg: msg, ids: []string{routesNode}},
			{msg: msg, ids: []string{routesDevice}},
		}

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then
		assert.Equal(t, want, f.streams.sentMsgs())
	})
	t.Run("the grant ends before the workers get to the message: the device is not sent to through them", func(t *testing.T) {
		// given: no device was chosen for a send of its own
		f := newRoutesFixture(t, false)
		msg := headUpdateOf(deviceSpace)
		between(f, func() {
			f.refuseAccount()
			f.grants.Fire(t)
		})
		want := []sentTo{{msg: msg, ids: []string{routesNode}}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then: this message does not reach the device; its next diff does
		assert.Equal(t, want, f.streams.sentMsgs())
	})
	t.Run("the grant ends before the workers get to the message, and the device asked for head updates: it gets this one as one that asked", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, false)
		f.cm.p.RecordDeviceAsk(routesDevice, []string{deviceSpace})
		msg := headUpdateOf(deviceSpace)
		between(f, func() {
			f.refuseAccount()
			f.grants.Fire(t)
		})

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then: once, and not through the workers
		assert.Equal(t, 1, sends(f, routesDevice))
		assert.Equal(t, []string{routesNode}, f.streams.sentMsgs()[0].ids)
	})
	t.Run("two devices that asked, and the round moves on before the push to those that asked: each is sent to once", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		f.connect("device2")
		f.cm.fetchDevicePeers()
		f.cm.p.RecordDeviceAsk(routesDevice, []string{deviceSpace})
		f.cm.p.RecordDeviceAsk("device2", []string{deviceSpace})
		f.settle()
		msg := headUpdateOf(deviceSpace)
		between(f, func() {
			// a head-sync round begins: the next device is the device of the round
			f.cm.Lock()
			f.cm.deviceRound++
			f.cm.Unlock()
		})

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then
		assert.Equal(t, 1, sends(f, routesDevice))
		assert.Equal(t, 1, sends(f, "device2"))
		assert.Equal(t, 1, f.streams.workerSends())
	})
	t.Run("the account and the space refused, the node a tree node: a head update goes to the device once and not to the node", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		f.cm.p.nodeConf = f.conf
		f.conf.EXPECT().NodeTypes(gomock.Any()).DoAndReturn(func(peerId string) []nodeconf.NodeType {
			if peerId == routesNode {
				return []nodeconf.NodeType{nodeconf.NodeTypeTree}
			}
			return nil
		}).AnyTimes()
		f.grants.SetWritable(authproto.Permission_SyncWrite, deviceSpace, false)
		f.grants.Fire(t)
		f.settle()
		msg := headUpdateOf(deviceSpace)

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then
		assert.Equal(t, 1, sends(f, routesDevice))
		assert.Zero(t, sends(f, routesNode))
	})
	t.Run("the liveness of the node is read once for the list and for which device is beside it", func(t *testing.T) {
		// given: a node whose connection is asked about, and a device beside it
		f := newRoutesFixture(t, true)
		node := &countingPeer{testPeer: newTestPeer(routesNode)}
		f.cm.setNodePeer(node)
		node.asked.Store(0)

		// when
		peers, beside, err := f.cm.responsibleSplit(t.Context(), false)

		// then: once for the served list, once for the node itself
		require.NoError(t, err)
		require.NotNil(t, beside)
		assert.Equal(t, []string{routesNode, routesDevice}, peerIds(peers))
		assert.Equal(t, int64(2), node.asked.Load())
	})
	t.Run("a manager without a provider serves its node, and no device beside it", func(t *testing.T) {
		// given
		node := newTestPeer(routesNode)
		n := &clientPeerManager{nodePeer: node, responsiblePeers: []peer.Peer{node}, devicePeers: []peer.Peer{newTestPeer(routesDevice)}}

		// when
		peers, beside, err := n.responsibleSplit(t.Context(), false)

		// then
		require.NoError(t, err)
		assert.Nil(t, beside)
		assert.Equal(t, []string{routesNode}, peerIds(peers))
	})
	t.Run("the flag that changes after the first look is read again under the manager's lock", func(t *testing.T) {
		// given: the grant returns while the decision holds the manager's lock, past its
		// first look at the flag: at the moment it asks the node whether it is alive
		f := newRoutesFixture(t, true)
		node := &hookedPeer{testPeer: newTestPeer(routesNode)}
		f.cm.setNodePeer(node)
		node.onAsked = func() {
			if !f.cm.TryLock() {
				// under the lock of the decision: the grant returns
				f.cm.p.nodeReadOnly.Store(false)
				return
			}
			f.cm.Unlock()
		}

		// when
		device := f.cm.directDevice()

		// then
		assert.False(t, f.cm.p.nodeReadOnly.Load(), "the flag did not change under the lock")
		assert.Nil(t, device)
	})
	t.Run("the grant returns: the device is no longer sent to", func(t *testing.T) {
		// given
		f := newRoutesFixture(t, true)
		f.allowAccount()
		f.grants.Fire(t)
		f.settle()
		msg := headUpdateOf(deviceSpace)
		want := []sentTo{{msg: msg, ids: []string{routesNode}}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then
		assert.Equal(t, want, f.streams.sentMsgs())
	})
	t.Run("no node served: the device of the round is broadcast to as before", func(t *testing.T) {
		// given: the routing of a device without a node, which this leaves alone
		f := newRoutesFixture(t, true)
		f.cm.setNodePeer(nil)
		f.settle()
		msg := headUpdateOf(deviceSpace)
		want := []sentTo{{msg: msg, ids: []string{routesDevice}}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(t.Context(), msg))

		// then
		assert.Equal(t, want, f.streams.sentMsgs())
		assert.Equal(t, 1, f.streams.workerSends())
	})
}

// countingPeer counts how often it is asked whether it is closed.
type countingPeer struct {
	*testPeer
	asked atomic.Int64
}

func (c *countingPeer) IsClosed() bool {
	c.asked.Add(1)
	return c.testPeer.IsClosed()
}

// hookedPeer runs a hook whenever it is asked whether it is closed.
type hookedPeer struct {
	*testPeer
	onAsked func()
}

func (h *hookedPeer) IsClosed() bool {
	if h.onAsked != nil {
		h.onAsked()
	}
	return h.testPeer.IsClosed()
}

func TestProviderCloseAndStreamOpenings(t *testing.T) {
	t.Run("the close ends the provider's context under the lock an opening is admitted under", func(t *testing.T) {
		// given: the end of the context tells whether the lock of the admissions is held
		f := newDeviceFixture(t)
		cancel := f.cm.p.ctxCancel
		var ended, unlocked atomic.Int64
		f.cm.p.ctxCancel = func() {
			ended.Add(1)
			if f.cm.p.mu.TryLock() {
				// an admission could be between its look at the context and its count
				unlocked.Add(1)
				f.cm.p.mu.Unlock()
			}
			cancel()
		}

		// when
		require.NoError(t, f.cm.p.Close(context.Background()))

		// then
		assert.Equal(t, int64(1), ended.Load())
		assert.Zero(t, unlocked.Load())
		require.Error(t, f.cm.p.ctx.Err())
	})
	t.Run("the close waits for an opening that is slow to return after the context ended", func(t *testing.T) {
		// given: an opening that sees the end of its context and returns only later
		f := newDeviceFixture(t)
		device := f.connect(routesDevice)
		f.streams.mu.Lock()
		delete(f.streams.open, routesDevice)
		f.streams.mu.Unlock()
		started := make(chan struct{})
		var returned atomic.Bool
		f.cm.p.openStream = func(ctx context.Context, _ streampool.StreamPool, _ peer.Peer) (<-chan struct{}, error) {
			close(started)
			<-ctx.Done()
			time.Sleep(100 * time.Millisecond)
			returned.Store(true)
			return nil, ctx.Err()
		}
		f.cm.p.openDeviceStream(f.streams, device, f.cm.keepAliveMessage)
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			require.Fail(t, "the opening did not start")
		}

		// when
		require.NoError(t, f.cm.p.Close(context.Background()))

		// then
		assert.True(t, returned.Load(), "the close returned before the opening did")
	})
	t.Run("no opening starts after the close", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		device := f.connect(routesDevice)
		f.streams.mu.Lock()
		delete(f.streams.open, routesDevice)
		f.streams.mu.Unlock()
		started := make(chan struct{}, 1)
		f.cm.p.openStream = func(context.Context, streampool.StreamPool, peer.Peer) (<-chan struct{}, error) {
			started <- struct{}{}
			return nil, context.Canceled
		}
		require.NoError(t, f.cm.p.Close(context.Background()))

		// when
		f.cm.p.openDeviceStream(f.streams, device, f.cm.keepAliveMessage)
		f.cm.p.streamWg.Wait()

		// then
		assert.Empty(t, started)
	})
}
