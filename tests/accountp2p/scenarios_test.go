//go:build integration

package accountp2p_test

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/pb"
)

var attachment = bytes.Repeat([]byte("An encrypted attachment shared by two account devices.\n"), 24000)

type sharedObjects struct{ Object, File string }

// TestAccountP2PWarmSync: two devices of one account, no node reachable at
// any time. The second device gets the account over the LAN, as on develop.
// Then both leave the LAN, and everything after that goes over iroh: head
// sync in both directions, a file that is not backed up, the P2P status and
// the runtime toggle.
func TestAccountP2PWarmSync(t *testing.T) {
	role, ok := isDevice()
	if !ok {
		fx := newFixture(t, false)
		fx.wait(map[string]<-chan error{"first": fx.start("first"), "second": fx.start("second")})
		return
	}
	d := newDevice(t, role)
	var acc account
	var afterLAN, fromSecond sharedObjects
	switch role {
	case "first":
		acc = d.createAccount(true)
		beforeLAN := d.createObject(acc.Space, "made on the LAN")
		d.put("account.json", acc)
		d.put("before-lan.json", sharedObjects{Object: beforeLAN})
		var second account
		d.await("second.json", &second)

		d.leaveLAN(second.PeerId)
		d.stage("create after leaving the LAN")
		afterLAN.Object = d.createObject(acc.Space, "made with no node and no LAN")
		afterLAN.File = d.uploadFile(acc.Space, "attachment.txt", attachment)
		d.put("after-lan.json", afterLAN)

		d.stage("receive from the second device")
		d.await("from-second.json", &fromSecond)
		d.awaitObject(acc.Space, fromSecond.Object)
		require.Positive(t, d.irohReads.get(), "the attachment was not read from this device over iroh")
		d.put("first.done", true)

		// The handover, staged by the second device: this one comes back to
		// the LAN without looking for the other, so only the second device
		// replaces its iroh connection, and leaves again when it is told to.
		d.await("handover.announce", nil)
		d.stage("back on the LAN, to be found")
		require.True(t, d.lan.announce())
		d.put("handover.announced", true)
		d.await("handover.leave", nil)
		d.leaveLAN(second.PeerId)
		d.put("handover.left", true)
		d.await("second.done", nil)
		d.stop()
	case "second":
		d.await("account.json", &acc)
		d.recoverAccount(acc, true)
		// The account arrived. Over which transport is not asserted: a
		// restoring device also dials out over iroh with the ticket from the
		// account record, and that dial can win against the LAN bridge's
		// poll. What must hold is where it ends: once the LAN found the
		// first device, it is a LAN peer here, and no iroh connection to it
		// exists next to the LAN one.
		_, overIroh := d.devices().ConnectedDevice(acc.PeerId)
		t.Logf("the account arrived; first device is a LAN peer: %v, connected over iroh: %v",
			slices.Contains(d.peerStore().AllLocalPeers(), acc.PeerId), overIroh)
		require.Eventually(t, func() bool {
			_, overIroh := d.devices().ConnectedDevice(acc.PeerId)
			return slices.Contains(d.peerStore().AllLocalPeers(), acc.PeerId) && !overIroh
		}, stepTimeout, 50*time.Millisecond, "the first device did not end up as a LAN peer without an iroh connection")
		var beforeLAN sharedObjects
		d.await("before-lan.json", &beforeLAN)
		d.awaitObject(acc.Space, beforeLAN.Object)
		d.put("second.json", account{PeerId: d.peerId()})

		d.leaveLAN(acc.PeerId)
		d.stage("P2P status over iroh")
		require.Eventually(t, func() bool {
			status := d.p2pStatus(acc.Space)
			return status != nil && status.Status == pb.EventP2PStatus_Connected &&
				len(status.LocalDiscoveryPeerIds) == 0 && len(status.IrohPeerIds) == 1 && status.IrohPeerIds[0] == acc.PeerId &&
				status.DevicesCounter == 1
		}, stepTimeout, 100*time.Millisecond, "last status: %v", d.p2pStatus(acc.Space))

		d.stage("head sync over iroh")
		d.await("after-lan.json", &afterLAN)
		d.awaitObject(acc.Space, afterLAN.Object)
		require.Eventually(t, func() bool {
			initiated, _ := d.headSyncWith(acc.PeerId)
			return initiated > 0
		}, stepTimeout, 200*time.Millisecond, "no head-sync round with the device was counted")

		d.stage("file that is not backed up")
		d.downloadFile(acc.Space, afterLAN.File, attachment)

		d.stage("the other direction")
		fromSecond.Object = d.createObject(acc.Space, "made on the second device")
		d.put("from-second.json", fromSecond)
		d.await("first.done", nil)

		// The handover in both directions, staged so that each step is this
		// device's own: over iroh first, then the LAN replaces that
		// connection, then that LAN connection closes and iroh comes back.
		d.stage("LAN takes over from iroh")
		require.Eventually(t, func() bool { return d.connectedOverIroh(acc.PeerId) }, stepTimeout, 200*time.Millisecond, "not over iroh before the handover")
		before := d.stats()
		d.put("handover.announce", true)
		d.await("handover.announced", nil)
		d.lan.discover()
		require.Eventually(t, func() bool {
			_, overIroh := d.devices().ConnectedDevice(acc.PeerId)
			return slices.Contains(d.peerStore().AllLocalPeers(), acc.PeerId) && !overIroh
		}, stepTimeout, 50*time.Millisecond, "the LAN did not take over from iroh")
		require.Equal(t, before.LANTakeovers+1, d.stats().LANTakeovers, "one LAN connection replaced one iroh connection")
		require.Equal(t, before.LANToIrohMs.Total(), d.stats().LANToIrohMs.Total(), "nothing went from the LAN to iroh yet")

		d.stage("iroh takes over from the LAN")
		d.put("handover.leave", true)
		d.leaveLAN(acc.PeerId)
		d.await("handover.left", nil)
		require.Eventually(t, func() bool {
			return d.stats().LANToIrohMs.Total() == before.LANToIrohMs.Total()+1
		}, stepTimeout, 100*time.Millisecond, "the handover from the LAN to iroh was not timed once: %v", d.stats().LANToIrohMs)
		require.Equal(t, before.LANTakeovers+1, d.stats().LANTakeovers, "leaving the LAN is no takeover")

		d.stage("toggle off")
		d.setGlobalP2P(false)
		require.False(t, d.devices().Enabled())
		require.Eventually(t, func() bool { return len(d.devices().ConnectedDevices()) == 0 }, stepTimeout, 100*time.Millisecond)
		d.stage("toggle on")
		d.setGlobalP2P(true)
		require.True(t, d.devices().Enabled())
		require.Eventually(t, func() bool { return d.connectedOverIroh(acc.PeerId) }, stepTimeout, 200*time.Millisecond, "no reconnect after the toggle")
		d.put("second.done", true)
		d.stop()
	}
}

// TestAccountP2PForeignAccount: two accounts on one network. Each knows the
// other's ticket, which the account record would never give it, and dials it.
// Both dials are refused, and neither device ends up with a connection.
func TestAccountP2PForeignAccount(t *testing.T) {
	role, ok := isDevice()
	if !ok {
		fx := newFixture(t, false)
		fx.wait(map[string]<-chan error{"first": fx.start("first"), "second": fx.start("second")})
		return
	}
	d := newDevice(t, role)
	other := map[string]string{"first": "second", "second": "first"}[role]
	d.createAccount(false)
	transport := app.MustComponent[*accountp2p.Transport](d.app())
	d.stage("own ticket")
	var ticket string
	require.Eventually(t, func() bool { ticket = transport.IntegrationTicket(); return ticket != "" }, stepTimeout, 50*time.Millisecond)
	d.put(role+".ticket.json", account{Id: ticket, PeerId: d.peerId()})
	var foreign account
	d.await(other+".ticket.json", &foreign)

	d.stage("dial the foreign account")
	ctx, cancel := context.WithTimeout(peer.CtxWithExpectedPeerId(d.ctx, foreign.PeerId), 10*time.Second)
	defer cancel()
	conn, err := transport.Dial(ctx, foreign.Id)
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "the handshake timed out before it could be refused")
	require.Nil(t, conn)
	d.put(role+".refused", true)
	d.await(other+".refused", nil)
	require.Empty(t, d.devices().ConnectedDevices())
	require.Empty(t, d.peerStore().AllDevicePeers())
	// What is counted is the side that was dialed: its handshake filter saw
	// another account. The dial of this test goes to the transport directly,
	// not through the connector, so no dial attempt is counted anywhere.
	stats := d.stats()
	require.Equal(t, uint32(1), stats.Handshake[p2pobs.HandshakeOtherAccount], "handshake verdicts: %v", stats.Handshake)
	require.Zero(t, stats.Handshake[p2pobs.HandshakePass])
	require.Zero(t, stats.InboundLive)
	require.Equal(t, [p2pobs.NumDialOutcomes]uint32{}, stats.Dials)
	d.stop()
}

// TestAccountP2PNodeFirst checks the routing priority through the real
// routing code, with a live node: while the node is up the devices are
// connected over iroh and take no part, in head sync or in file reads. Once
// the node is gone they do. It needs the node fixture (see README.md).
func TestAccountP2PNodeFirst(t *testing.T) {
	role, ok := isDevice()
	if !ok {
		fx := newFixture(t, true)
		serveCtx, stopServing := context.WithCancel(fx.ctx)
		defer stopServing()
		go fx.serve(serveCtx)
		fx.wait(map[string]<-chan error{"first": fx.start("first"), "second": fx.start("second")})
		return
	}
	d := newDevice(t, role)
	var acc account
	var withNode, withoutNode sharedObjects
	switch role {
	case "first":
		acc = d.createAccount(false)
		d.put("account.json", acc)
		var second account
		d.await("second.json", &second)
		d.stage("connected over iroh while the node is up")
		require.Eventually(t, func() bool { return d.connectedOverIroh(second.PeerId) }, stepTimeout, 200*time.Millisecond)

		withNode.Object = d.createObject(acc.Space, "made with the node up")
		withNode.File = d.uploadFile(acc.Space, "backed-up.txt", attachment)
		d.awaitBackedUp(acc.Space, withNode.File)
		d.put("with-node.json", withNode)
		d.await("second.with-node.done", nil)
		initiated, received := d.headSyncWith(second.PeerId)
		require.Zero(t, initiated, "head sync ran against a device while the node was up")
		require.Zero(t, received, "a device head-synced with us while its node was up")
		require.Zero(t, d.irohReads.get(), "a backed-up file was read from a device while the node was up")

		d.stage("node offline")
		d.put("stop-node", true)
		d.await("node-offline", nil)
		withoutNode.Object = d.createObject(acc.Space, "made with the node gone")
		withoutNode.File = d.uploadFile(acc.Space, "not-backed-up.txt", bytes.ToUpper(attachment))
		d.put("without-node.json", withoutNode)
		d.await("second.done", nil)
		require.Positive(t, d.irohReads.get(), "the file that is not backed up was not read from this device")
		d.stop()
	case "second":
		d.await("account.json", &acc)
		d.recoverAccount(acc, false)
		d.put("second.json", account{PeerId: d.peerId()})
		d.stage("connected over iroh while the node is up")
		require.Eventually(t, func() bool { return d.connectedOverIroh(acc.PeerId) }, stepTimeout, 200*time.Millisecond)
		// The session of this start had no LAN and nothing live before it:
		// its one outcome is the iroh connection.
		require.Eventually(t, func() bool {
			stats := d.stats()
			return len(stats.SessionOutcomes()) > 0
		}, stepTimeout, 100*time.Millisecond, "the session got no outcome")
		sessions := d.stats()
		require.Equal(t, map[string]uint32{"iroh": 1}, sessions.SessionOutcomes())
		require.Equal(t, uint64(1), sessions.FirstConnMs.Total())

		d.stage("sync through the node")
		d.await("with-node.json", &withNode)
		d.awaitObject(acc.Space, withNode.Object)
		// the read order follows the status this device has received
		d.awaitBackedUp(acc.Space, withNode.File)
		d.downloadFile(acc.Space, withNode.File, attachment)
		// a few head-sync periods with both the node and the device connected
		select {
		case <-d.ctx.Done():
			t.Fatal(d.ctx.Err())
		case <-time.After(50 * time.Second):
		}
		initiated, received := d.headSyncWith(acc.PeerId)
		require.Zero(t, initiated, "head sync ran against a device while the node was up")
		require.Zero(t, received, "a device head-synced with us while its node was up")
		// the status is about connections, not about routing: the device is
		// listed while the node is up
		require.True(t, listsOneIrohDevice(d.p2pStatus(acc.Space)), "status: %v", d.p2pStatus(acc.Space))

		// The statistics of this device, read as they are counted. While the
		// node is up every block came from it, and the time of every opened
		// Space is the node's: with the clock in the test's hand, a span of
		// 100 s is 100 s per Space, and not a second of it is a device's.
		const span = 100 * time.Second
		withNodeUp := d.stats()
		reads := withNodeUp.FileResults()
		require.Positive(t, reads["node"], "block reads: %v", reads)
		require.Zero(t, reads["device_not_backed_up"]+reads["device_after_node_unreachable_backed_up"]+reads["device_after_node_unreachable_unknown"], "block reads: %v", reads)
		require.Equal(t, [2][p2pobs.NumHeadSyncResults]uint32{}, withNodeUp.HeadSync, "no head-sync round with a device while the node is up")
		clock := d.controlStatsClock()
		var gained [p2pobs.NumCoverage]time.Duration
		require.Eventually(t, func() bool {
			gained = d.coverageOver(clock, span)
			return gained[p2pobs.CoverageNode] > 0 && gained[p2pobs.CoverageNode]%span == 0 &&
				gained[p2pobs.CoverageLAN]+gained[p2pobs.CoverageDevice]+gained[p2pobs.CoverageNone]+gained[p2pobs.CoverageUnknown] == 0
		}, stepTimeout, 200*time.Millisecond, "with the node up, the time of the Spaces was not all the node's: %v", gained)
		d.put("second.with-node.done", true)

		d.stage("sync through the device")
		d.await("without-node.json", &withoutNode)
		d.awaitObject(acc.Space, withoutNode.Object)
		require.Eventually(t, func() bool {
			initiated, _ := d.headSyncWith(acc.PeerId)
			return initiated > 0
		}, stepTimeout, 200*time.Millisecond, "no head-sync round with the device after the node went away")
		d.downloadFile(acc.Space, withoutNode.File, bytes.ToUpper(attachment))
		// With the node gone the device took over: the file that is not
		// backed up was read from it, head sync ran against it, and the time
		// of the Spaces it holds is counted as a device's, none as the
		// node's.
		withoutNodeUp := d.stats()
		reads = withoutNodeUp.FileResults()
		require.Positive(t, reads["device_not_backed_up"], "block reads: %v", reads)
		rounds := withoutNodeUp.HeadSync[0]
		require.Positive(t, rounds[p2pobs.HeadSyncEqual]+rounds[p2pobs.HeadSyncDiffer], "head-sync rounds with the device: %v", withoutNodeUp.HeadSync)
		require.Equal(t, [p2pobs.NumHeadSyncResults]uint32{}, withoutNodeUp.HeadSync[1], "a device is picked only while no node is served")
		require.Eventually(t, func() bool {
			gained = d.coverageOver(clock, span)
			return gained[p2pobs.CoverageDevice] > 0 && gained[p2pobs.CoverageDevice]%span == 0 && gained[p2pobs.CoverageNode] == 0
		}, stepTimeout, 200*time.Millisecond, "with the node gone, no Space was counted as covered by the device: %v", gained)
		d.put("second.done", true)
		d.stop()
	}
}

// listsOneIrohDevice reports whether the status lists exactly one device
// over iroh and no LAN peer.
func listsOneIrohDevice(status *pb.EventP2PStatusUpdate) bool {
	return status != nil && len(status.IrohPeerIds) == 1 && len(status.LocalDiscoveryPeerIds) == 0
}
