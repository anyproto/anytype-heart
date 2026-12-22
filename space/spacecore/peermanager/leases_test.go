package peermanager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeviceLeases(t *testing.T) {
	newLeases := func() (*deviceLeases, *time.Time) {
		clock := time.Unix(60_000_000, 0)
		l := newDeviceLeases(DeviceLeaseExpiry)
		l.now = func() time.Time { return clock }
		return l, &clock
	}

	t.Run("an ask is honoured, then expires without renewal", func(t *testing.T) {
		// given
		l, clock := newLeases()
		l.add("device", []string{"s1"})

		// when / then: alive up to the expiry, gone after it
		assert.Equal(t, []string{"device"}, l.subscribers("s1"))
		*clock = clock.Add(DeviceLeaseExpiry)
		assert.Equal(t, []string{"device"}, l.subscribers("s1"))
		*clock = clock.Add(time.Second)
		assert.Empty(t, l.subscribers("s1"))
		assert.Zero(t, l.size(), "an expired ask is dropped when it is read")
	})
	t.Run("a renewal extends it", func(t *testing.T) {
		// given
		l, clock := newLeases()
		l.add("device", []string{"s1"})

		// when: asked again one refresh before the expiry
		*clock = clock.Add(DeviceLeaseExpiry - DeviceLeaseRefresh)
		l.add("device", []string{"s1"})
		*clock = clock.Add(DeviceLeaseExpiry)

		// then: it counts from the renewal
		assert.Equal(t, []string{"device"}, l.subscribers("s1"))
	})
	t.Run("a withdrawal ends it at once, for the spaces named", func(t *testing.T) {
		// given
		l, _ := newLeases()
		l.add("device", []string{"s1", "s2"})
		l.add("other", []string{"s1"})

		// when
		l.remove("device", []string{"s1", "never-asked"})

		// then
		assert.Equal(t, []string{"other"}, l.subscribers("s1"))
		assert.Equal(t, []string{"device"}, l.subscribers("s2"))
	})
	t.Run("asks nobody reads are swept", func(t *testing.T) {
		// given
		l, clock := newLeases()
		l.add("device", []string{"s1", "s2"})

		// when
		*clock = clock.Add(DeviceLeaseExpiry + time.Second)
		l.add("fresh", []string{"s2"})
		l.sweep()

		// then
		assert.Equal(t, 1, l.size())
		assert.Equal(t, []string{"fresh"}, l.subscribers("s2"))
	})
	t.Run("the expiry is three refreshes", func(t *testing.T) {
		// the contract between versions: see the constants
		assert.Equal(t, 30*time.Second, DeviceLeaseRefresh)
		assert.Equal(t, 3*DeviceLeaseRefresh, DeviceLeaseExpiry)
	})
}

func TestValidLeaseSpaceIds(t *testing.T) {
	wellFormed := "bafyreifhyhdwrhwc23yi52w42osr4erqhiu2domqd3vwnngdee23kulpre.3aop5yrnf383q"

	t.Run("only well-formed space ids are kept", func(t *testing.T) {
		// given
		ids := []string{wellFormed, "", "space/tag", "with space", strings.Repeat("a", 200), "ok.1"}
		want := []string{wellFormed, "ok.1"}

		// when
		got := ValidLeaseSpaceIds(ids)

		// then
		assert.Equal(t, want, got)
	})
	t.Run("an oversized message is cut at the cap", func(t *testing.T) {
		// given
		ids := make([]string, 10*maxLeaseSpaceIds)
		for i := range ids {
			ids[i] = wellFormed
		}

		// when
		got := ValidLeaseSpaceIds(ids)

		// then
		assert.Len(t, got, maxLeaseSpaceIds)
	})
}

func TestPushToLeaseholders(t *testing.T) {
	headUpdate := &spacesyncproto.ObjectSyncMessage{SpaceId: deviceSpace}

	t.Run("with a node, a head update is pushed to each device that asked", func(t *testing.T) {
		// given: two devices asked, one did not
		f := newDeviceFixture(t)
		f.connect("asked")
		f.connect("asked-too")
		f.connect("silent")
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		f.cm.p.RecordDeviceAsk("asked", []string{deviceSpace})
		f.cm.p.RecordDeviceAsk("asked-too", []string{deviceSpace})
		f.streams.reset()
		// the responsible peers, then each device on its own
		want := [][]string{{"node"}, {"asked"}, {"asked-too"}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(context.Background(), headUpdate))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("only live, connected, non-LAN devices that are not served already get the push", func(t *testing.T) {
		// given: no node, so "round" is the device of the round
		f := newDeviceFixture(t)
		f.connect("round")
		f.cm.fetchDevicePeers()
		// asked, and connected over iroh
		f.connect("asked")
		// asked, and its connection closed since
		f.connect("closed").Close()
		// asked, and reachable over the LAN, where the stream's subscription
		// does the job
		f.connect("on-lan")
		f.store.UpdateLocalPeer("on-lan", []string{deviceSpace})
		for _, id := range []string{"round", "asked", "closed", "on-lan", "never-connected"} {
			f.cm.p.RecordDeviceAsk(id, []string{deviceSpace})
		}
		// asked for another space only
		f.connect("other-space")
		f.cm.p.RecordDeviceAsk("other-space", []string{"otherSpaceId"})
		f.streams.reset()
		want := [][]string{{"round"}, {"asked"}}

		// when
		require.NoError(t, f.cm.BroadcastMessage(context.Background(), headUpdate))

		// then
		assert.Equal(t, want, f.streams.sent)
	})
	t.Run("a lost withdrawal stops the pushes once the ask expired", func(t *testing.T) {
		// given: the device asked; its node came back and the withdrawal
		// never arrived
		f := newDeviceFixture(t)
		f.connect("asked")
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		f.cm.p.RecordDeviceAsk("asked", []string{deviceSpace})

		// when / then: pushed until the expiry
		f.clock = f.clock.Add(DeviceLeaseExpiry)
		f.streams.reset()
		require.NoError(t, f.cm.BroadcastMessage(context.Background(), headUpdate))
		assert.Equal(t, [][]string{{"node"}, {"asked"}}, f.streams.sent)

		// and not after it
		f.clock = f.clock.Add(time.Second)
		f.streams.reset()
		require.NoError(t, f.cm.BroadcastMessage(context.Background(), headUpdate))
		assert.Equal(t, [][]string{{"node"}}, f.streams.sent)
	})
	t.Run("a withdrawal that arrives stops them at once", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("asked")
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		f.cm.p.RecordDeviceAsk("asked", []string{deviceSpace})
		f.cm.p.WithdrawDeviceAsk("asked", []string{deviceSpace})
		f.streams.reset()

		// when
		require.NoError(t, f.cm.BroadcastMessage(context.Background(), headUpdate))

		// then
		assert.Equal(t, [][]string{{"node"}}, f.streams.sent)
	})
}

// nextSend waits for the next message the ask loop sends.
func nextSend(t *testing.T, sends <-chan sentTo) sentTo {
	t.Helper()
	select {
	case s := <-sends:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("the ask loop sent nothing")
		return sentTo{}
	}
}

func TestLeaseAskLoop(t *testing.T) {
	t.Run("asks while no node is served, withdraws once when it is back, asks again when it is gone", func(t *testing.T) {
		// given: one device connected, no node
		f := newDeviceFixture(t)
		f.connect("device")
		sends := make(chan sentTo, 16)
		f.streams.notify = sends
		tick := make(chan time.Time)
		ask := sentTo{msg: f.cm.keepAliveMessage, ids: []string{"device"}}
		withdrawal := sentTo{msg: f.cm.unsubscribeMessage, ids: []string{"device"}}

		// when / then: the loop asks as it starts
		go f.cm.leaseAskLoop(tick)
		assert.Equal(t, ask, nextSend(t, sends))

		// the refresh asks again
		tick <- f.clock
		assert.Equal(t, ask, nextSend(t, sends))

		// the node comes back: one withdrawal, without waiting for a tick
		node := newTestPeer("node")
		f.cm.setNodePeer(node)
		assert.Equal(t, withdrawal, nextSend(t, sends))

		// a refresh with the node up sends nothing, and a later lookup that
		// confirms the node does not withdraw again: what comes next is the
		// ask after the node is gone
		tick <- f.clock
		f.cm.setNodePeer(node)
		tick <- f.clock
		f.cm.setNodePeer(nil)
		assert.Equal(t, ask, nextSend(t, sends))
	})
	t.Run("a device that connects is asked at once", func(t *testing.T) {
		// given: no node and no device yet, so the first rounds send nothing
		f := newDeviceFixture(t)
		sends := make(chan sentTo, 16)
		f.streams.notify = sends
		tick := make(chan time.Time)
		go f.cm.leaseAskLoop(tick)
		tick <- f.clock
		want := sentTo{msg: f.cm.keepAliveMessage, ids: []string{"device"}}

		// when: no tick follows
		device := f.connect("device")
		f.cm.p.DeviceConnected(device)

		// then
		assert.Equal(t, want, nextSend(t, sends))
	})
	t.Run("a device reachable over the LAN, or not holding the space, is not asked", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.connect("on-lan")
		f.store.UpdateLocalPeer("on-lan", []string{deviceSpace})
		other := newTestPeer("other-space")
		f.streams.setOpen("other-space")
		f.devices.live["other-space"] = other
		f.store.UpdateDevicePeer("other-space", []string{"otherSpaceId"})
		want := []sentTo{{msg: f.cm.keepAliveMessage, ids: []string{"device"}}}

		// when
		f.cm.leaseAskStep()

		// then
		assert.Equal(t, want, f.streams.sentMsgs())
	})
	t.Run("nothing is withdrawn when nothing was asked", func(t *testing.T) {
		// given: the node was up from the start
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.setNodePeer(newTestPeer("node"))

		// when
		f.cm.leaseAskStep()
		f.cm.leaseAskStep()

		// then
		assert.Empty(t, f.streams.sentMsgs())
	})
}

// Lease messages go to devices over iroh, which may be slow or stalled. They
// must not use the workers every Space shares for its nodes and LAN peers,
// and a stream they open is every Space's, not one manager's.
func TestLeaseSendsStayOffTheSharedWorkers(t *testing.T) {
	headUpdate := &spacesyncproto.ObjectSyncMessage{SpaceId: deviceSpace}
	// noStream connects a device that has no sync stream open yet.
	noStream := func(f *deviceFixture, id string) *testPeer {
		p := f.connect(id)
		f.streams.mu.Lock()
		delete(f.streams.open, id)
		f.streams.mu.Unlock()
		return p
	}

	t.Run("asks and pushes are written to the open stream, never queued on the shared workers", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		f.cm.setNodePeer(newTestPeer("node"))
		f.cm.p.RecordDeviceAsk("device", []string{deviceSpace})

		// when: a push, a withdrawal, and an ask
		f.cm.pushToLeaseholders(headUpdate, nil)
		f.cm.leaseAsked = true
		f.cm.leaseAskStep()
		f.cm.setNodePeer(nil)
		f.cm.leaseAskStep()

		// then
		assert.Len(t, f.streams.sentMsgs(), 3)
		assert.Zero(t, f.streams.workerSends())
	})
	t.Run("a device that does not answer the stream's handshake holds no worker and gets one opening", func(t *testing.T) {
		// given: the opening of the stream to the device does not return
		// before its context ends
		f := newDeviceFixture(t)
		noStream(f, "stalled")
		started := make(chan struct{}, 8)
		f.cm.p.openStream = func(ctx context.Context, _ streampool.StreamPool, _ peer.Peer) (<-chan struct{}, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		done := make(chan struct{})

		// when: many asks go out while it hangs
		go func() {
			defer close(done)
			for i := 0; i < 10; i++ {
				f.cm.leaseAskStep()
			}
		}()

		// then: the asks return at once, one opening runs, no worker is used
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("an ask waits for the stream to open")
		}
		<-started
		assert.Empty(t, started, "a second opening was started for the same device")
		assert.Zero(t, f.streams.workerSends())
	})
	t.Run("an opening that gets no answer is given up at its deadline", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.cm.p.leaseStreamOpenTimeout = 10 * time.Millisecond
		noStream(f, "stalled")
		cancelled := make(chan struct{})
		f.cm.p.openStream = func(ctx context.Context, _ streampool.StreamPool, _ peer.Peer) (<-chan struct{}, error) {
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}

		// when
		f.cm.leaseAskStep()

		// then
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("the opening was never given up")
		}
	})
	t.Run("the message is sent once the stream is open, and the stream outlives the manager that opened it", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		noStream(f, "device")
		sends := make(chan sentTo, 4)
		f.streams.notify = sends
		streamCtx := make(chan context.Context, 1)
		f.cm.p.openStream = func(ctx context.Context, _ streampool.StreamPool, p peer.Peer) (<-chan struct{}, error) {
			f.streams.setOpen(p.Id())
			streamCtx <- ctx
			return make(chan struct{}), nil
		}
		want := sentTo{msg: f.cm.keepAliveMessage, ids: []string{"device"}}

		// when
		f.cm.leaseAskStep()

		// then
		assert.Equal(t, want, nextSend(t, sends))
		ctx := <-streamCtx
		// the Space is closed, or its pull attempt is over
		f.cm.ctxCancel()
		assert.NoError(t, ctx.Err(), "the shared stream ended with one Space's manager")
	})
	t.Run("the goroutine of a stream ends with the stream, on a connection that stays", func(t *testing.T) {
		// given: a stream was opened to a device, and is reset while the
		// device stays connected
		f := newDeviceFixture(t)
		noStream(f, "device")
		sends := make(chan sentTo, 4)
		f.streams.notify = sends
		streamOver := make(chan struct{})
		released := make(chan struct{})
		f.cm.p.openStream = func(ctx context.Context, _ streampool.StreamPool, p peer.Peer) (<-chan struct{}, error) {
			f.streams.setOpen(p.Id())
			// the stream's context is released when its goroutine is done
			context.AfterFunc(ctx, func() { close(released) })
			return streamOver, nil
		}
		f.cm.leaseAskStep()
		nextSend(t, sends)

		// when
		close(streamOver)

		// then: nothing waits for the connection to close
		select {
		case <-released:
		case <-time.After(5 * time.Second):
			t.Fatal("the stream's goroutine waits for the device to disconnect")
		}
	})
	t.Run("closing the provider ends and joins the openings", func(t *testing.T) {
		// given: an opening that hangs
		f := newDeviceFixture(t)
		noStream(f, "stalled")
		started := make(chan struct{}, 1)
		f.cm.p.openStream = func(ctx context.Context, _ streampool.StreamPool, _ peer.Peer) (<-chan struct{}, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		f.cm.leaseAskStep()
		<-started
		closed := make(chan struct{})

		// when
		go func() {
			defer close(closed)
			_ = f.cm.p.Close(context.Background())
		}()

		// then
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the provider's close waits for an opening that never ends")
		}
	})
}

func TestKeepAliveLeavesDevicesToTheLeasePath(t *testing.T) {
	t.Run("with only a device served, nothing is queued on the shared workers", func(t *testing.T) {
		// given: no node and no LAN peer; the device of the round is served
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()

		// when
		f.cm.KeepAlive(context.Background())

		// then
		assert.Zero(t, f.streams.workerSends())
		assert.Empty(t, f.streams.sentMsgs())
	})
	t.Run("next to a LAN peer, the device is left out", func(t *testing.T) {
		// given
		f := newDeviceFixture(t)
		f.connect("device")
		f.cm.fetchDevicePeers()
		f.cm.setLocalPeers([]peer.Peer{newTestPeer("lan")})
		want := [][]string{{"lan"}}

		// when
		f.cm.KeepAlive(context.Background())

		// then
		assert.Equal(t, want, f.streams.sent)
	})
}
