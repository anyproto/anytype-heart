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
		d.put("second.with-node.done", true)

		d.stage("sync through the device")
		d.await("without-node.json", &withoutNode)
		d.awaitObject(acc.Space, withoutNode.Object)
		require.Eventually(t, func() bool {
			initiated, _ := d.headSyncWith(acc.PeerId)
			return initiated > 0
		}, stepTimeout, 200*time.Millisecond, "no head-sync round with the device after the node went away")
		d.downloadFile(acc.Space, withoutNode.File, bytes.ToUpper(attachment))
		d.put("second.done", true)
		d.stop()
	}
}

// listsOneIrohDevice reports whether the status lists exactly one device
// over iroh and no LAN peer.
func listsOneIrohDevice(status *pb.EventP2PStatusUpdate) bool {
	return status != nil && len(status.IrohPeerIds) == 1 && len(status.LocalDiscoveryPeerIds) == 0
}
