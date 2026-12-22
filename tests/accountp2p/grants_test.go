//go:build integration

package accountp2p_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	anyauth "github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authclient"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/gogo/protobuf/types"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/filehelper"
	"github.com/anyproto/anytype-heart/core/files/filestorage"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// withheld is what the first device of the account without a write grant made
// in the space the node never got.
type withheld struct{ Space, Object, File string }

// TestSyncGrantsEnforced: a network that requires write grants, and two
// accounts. The account with a grant syncs as ever. The other one, on two
// devices and with no LAN, offers the node nothing, keeps its devices in sync
// with each other over iroh, shows what waits for a grant, and pushes it all
// when the grant arrives.
func TestSyncGrantsEnforced(t *testing.T) {
	role, ok := isDevice()
	if !ok {
		fx := newFixtureWith(t, grantsNodeEnforced)
		serveCtx, stopServing := context.WithCancel(fx.ctx)
		defer stopServing()
		go fx.serveGrants(serveCtx, fx.grants)
		// the granted account starts alone; the others start when the node
		// has issued it its receipt
		devices := map[string]<-chan error{"granted": fx.start("granted")}
		fx.awaitFile("granted.writable", "granted", devices["granted"])
		devices["first"], devices["second"] = fx.start("first"), fx.start("second")
		fx.wait(devices)
		return
	}
	d := newDevice(t, role)
	switch role {
	case "granted":
		// the account holds its grant before it exists on a device: the node
		// grants the id the wallet gives it, so the first answer of the
		// coordinator already carries the grant, and nothing is refreshed
		d.afterWallet = func(accountId string) {
			d.ask(nodeRequest{Kind: "grant", Account: accountId}, nil)
		}
		acc := d.createAccount(false)
		d.stage("the account holds a write grant")
		// a start before the first receipt also reads as writable: that the
		// grant is this account's is told by the node, which issued it the
		// receipt, and by the receipt this device holds
		require.Eventually(t, func() bool {
			var issued bool
			d.ask(nodeRequest{Kind: "issued", Account: acc.Id}, &issued)
			return issued && d.holdsWriteGrant()
		}, stepTimeout, 200*time.Millisecond, "the granted account has no receipt with a write grant")
		d.awaitAccountWrites(true, true)
		d.put("granted.writable", true)

		object := d.createObject(acc.Space, "made with a write grant")
		file := d.uploadFile(acc.Space, "granted.txt", attachment)
		d.stage("the node takes the writes of the granted account")
		d.awaitBackedUp(acc.Space, file)
		require.Eventually(t, func() bool {
			return d.nodeHolds(acc.Space, object, file) == presence{Space: true, Object: true, File: true}
		}, stepTimeout, 500*time.Millisecond, "the node does not hold what the granted account made: %+v", d.nodeHolds(acc.Space, object, file))
		// the counters count: every kind of write this account made shows
		counts := d.nodeCounts(acc.Id)
		require.Positive(t, counts.SpacePush, "%+v", counts)
		require.Positive(t, counts.HeadUpdate+counts.TreeOffer, "%+v", counts)
		require.Positive(t, counts.BlockPush, "%+v", counts)
		require.Eventually(t, func() bool {
			return d.spaceSyncStatus(acc.Space) == pb.EventSpace_Synced && d.syncState(acc.Space, object).synced()
		}, stepTimeout, 200*time.Millisecond, "the space of the granted account is not in sync: %v, object %+v", d.spaceSyncStatus(acc.Space), d.syncState(acc.Space, object))
		// granted from the start: the account was never told otherwise
		d.statusMu.Lock()
		writes := d.accountWrites
		d.statusMu.Unlock()
		for _, event := range writes {
			require.Equal(t, &pb.EventAccountSyncGrantsUpdate{SyncWrite: true, FileWrite: true}, event)
		}
		d.stop()
	case "first":
		acc := d.createAccount(false)
		d.stage("the account holds no write grant")
		d.awaitAccountWrites(false, false)
		d.put("account.json", acc)
		d.await("second.ready", nil)

		// What the devices tried before they had the coordinator's first
		// answer is only logged: a start without a saved receipt writes as if
		// nothing were required. Nothing is opened from here to the
		// assertion: opening an object offers its tree to the node.
		baseline := d.settledCounts(acc.Id)
		t.Logf("attempts before the baseline: %+v", baseline)
		var made withheld
		made.Space = d.createSpace("made without a write grant")
		made.Object = d.createObject(made.Space, "waits for a write grant")
		made.File = d.uploadFile(made.Space, "withheld.txt", attachment)

		d.stage("what was made waits for a write grant")
		require.Eventually(t, func() bool {
			return d.syncState(made.Space, made.Object).waitsForGrant() &&
				d.spaceSyncStatus(made.Space) == pb.EventSpace_GrantRequired
		}, stepTimeout, 200*time.Millisecond, "object %+v, space %v", d.syncState(made.Space, made.Object), d.spaceSyncStatus(made.Space))
		// a head-sync round of the new space reaches the node, and still
		// nothing is offered
		rounds := d.nodeCounts(acc.Id).HeadSync[made.Space]
		d.syncHeads(made.Space)
		require.Eventually(t, func() bool {
			return d.nodeCounts(acc.Id).HeadSync[made.Space] > rounds
		}, stepTimeout, 200*time.Millisecond, "the forced head-sync round did not reach the node")
		// the tree syncs a round queues run after it returns
		quiet := d.settledCounts(acc.Id)
		require.Equal(t, baseline.writes(), quiet.writes(), "the account without a write grant offered the node a write")
		file := d.syncState(made.Space, made.File)
		require.True(t, file.found, "the file object is not in the store")
		require.NotEmpty(t, file.fileId)
		require.NotEmpty(t, d.fileCids(made.Space, file.fileId), "this device does not have the blocks of its own file")
		require.NotEmpty(t, d.objectHeads(made.Space, made.Object))
		// the upload waits: the file has a stored backup status, and it says so
		require.True(t, file.hasBackup, "the file has no backup status: %+v", file)
		require.Contains(t, []filesyncstatus.Status{filesyncstatus.Queued, filesyncstatus.Syncing}, file.backup, "the file does not wait for its upload: %+v", file)
		require.Equal(t, traces{}, d.nodeTraces(made.Space), "the node holds some of the space")
		d.put("withheld.json", made)

		d.await("second.loaded", nil)
		require.Positive(t, d.irohReads.get(), "the file was not read from this device over iroh")
		d.stage("the write grant arrives")
		d.ask(nodeRequest{Kind: "grant", Account: acc.Id}, nil)
		d.put("grant-b.done", true)
		d.refreshGrants()
		d.awaitAccountWrites(true, true)
		require.Eventually(t, func() bool {
			return d.nodeHolds(made.Space, made.Object, made.File) == presence{Space: true, Object: true, File: true}
		}, stepTimeout, 500*time.Millisecond, "the node did not get what waited for the grant: %+v", d.nodeHolds(made.Space, made.Object, made.File))
		require.Eventually(t, func() bool {
			return d.syncState(made.Space, made.Object).synced() &&
				d.syncState(made.Space, made.File).backedUp() &&
				d.leftGrantRequired(made.Space)
		}, stepTimeout, 200*time.Millisecond, "after the grant: object %+v, file %+v, space %v",
			d.syncState(made.Space, made.Object), d.syncState(made.Space, made.File), d.spaceSyncStatus(made.Space))
		d.put("first.done", true)
		d.await("second.done", nil)
		d.stop()
	case "second":
		var acc account
		d.await("account.json", &acc)
		// the node has none of the account: it comes from the first device
		d.recoverAccount(acc, false)
		d.stage("the account holds no write grant")
		d.awaitAccountWrites(false, false)
		d.put("second.ready", true)

		var made withheld
		d.await("withheld.json", &made)
		d.stage("load the space from the other device")
		d.awaitObject(made.Space, made.Object)
		d.downloadFile(made.Space, made.File, attachment)
		require.Equal(t, traces{}, d.nodeTraces(made.Space), "the node holds some of the space")
		// an object that only arrived from the other device waits for the
		// grant here too, and the space says so on this device. The grant is
		// asked for only after that: what follows is then a change this device
		// was told of, not a status left from the load of the space
		require.Eventually(t, func() bool {
			return d.syncState(made.Space, made.Object).waitsForGrant() &&
				d.spaceSyncStatus(made.Space) == pb.EventSpace_GrantRequired
		}, stepTimeout, 200*time.Millisecond, "object %+v, space %v", d.syncState(made.Space, made.Object), d.spaceSyncStatus(made.Space))
		d.put("second.loaded", true)

		d.await("grant-b.done", nil)
		d.stage("the write grant arrives")
		d.refreshGrants()
		d.awaitAccountWrites(true, true)
		// from GrantRequired, which was the last status seen, to one that is not refused
		require.Eventually(t, func() bool {
			status := d.spaceSyncStatus(made.Space)
			return d.syncState(made.Space, made.Object).synced() &&
				(status == pb.EventSpace_Syncing || status == pb.EventSpace_Synced)
		}, stepTimeout, 200*time.Millisecond, "after the grant: object %+v, space %v", d.syncState(made.Space, made.Object), d.spaceSyncStatus(made.Space))
		d.put("second.done", true)
		d.await("first.done", nil)
		d.stop()
	}
}

// TestSyncGrantsNotEnforced: the same node while the network requires no
// write grants. An account without a grant writes as ever and is told nothing.
func TestSyncGrantsNotEnforced(t *testing.T) {
	role, ok := isDevice()
	if !ok {
		fx := newFixtureWith(t, grantsNodeNotEnforced)
		serveCtx, stopServing := context.WithCancel(fx.ctx)
		defer stopServing()
		go fx.serveGrants(serveCtx, fx.grants)
		fx.wait(map[string]<-chan error{"first": fx.start("first")})
		return
	}
	d := newDevice(t, role)
	acc := d.createAccount(false)
	object := d.createObject(acc.Space, "made without a write grant")
	file := d.uploadFile(acc.Space, "not-required.txt", attachment)
	d.stage("the node takes the writes")
	d.awaitBackedUp(acc.Space, file)
	require.Eventually(t, func() bool {
		return d.nodeHolds(acc.Space, object, file) == presence{Space: true, Object: true, File: true}
	}, stepTimeout, 500*time.Millisecond, "the node does not hold what the account made: %+v", d.nodeHolds(acc.Space, object, file))
	require.Eventually(t, func() bool {
		return d.spaceSyncStatus(acc.Space) == pb.EventSpace_Synced && d.syncState(acc.Space, object).synced()
	}, stepTimeout, 200*time.Millisecond, "the space is not in sync: %v, object %+v", d.spaceSyncStatus(acc.Space), d.syncState(acc.Space, object))

	d.statusMu.Lock()
	writes, sawGrantRequired := d.accountWrites, d.sawGrantRequired
	d.statusMu.Unlock()
	require.NotEmpty(t, writes, "no account event about write grants")
	for _, event := range writes {
		require.Equal(t, &pb.EventAccountSyncGrantsUpdate{SyncWrite: true, FileWrite: true}, event)
	}
	require.False(t, sawGrantRequired, "a space showed that a write grant is required")
	d.stop()
}

// settledCounts returns the node's counters of the account once its write
// attempts stand still: two reads two seconds apart are equal.
func (d *device) settledCounts(accountId string) writeAttempts {
	d.t.Helper()
	var settled writeAttempts
	require.Eventually(d.t, func() bool {
		settled = d.nodeCounts(accountId)
		time.Sleep(2 * time.Second)
		return settled.writes() == d.nodeCounts(accountId).writes()
	}, stepTimeout, 100*time.Millisecond, "the write attempts of the account do not stand still")
	return settled
}

// awaitFile waits in the parent for a file of the device, which must still run.
func (fx *fixture) awaitFile(name, role string, done <-chan error) {
	fx.t.Helper()
	for {
		if _, err := os.Stat(filepath.Join(fx.dir, name)); err == nil {
			return
		}
		select {
		case err := <-done:
			if err == nil {
				fx.t.Fatalf("%s stopped before %s", role, name)
			}
			fx.fail(role, err)
		case <-fx.ctx.Done():
			fx.fail(role, fx.ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (d *device) lastAccountWrites() *pb.EventAccountSyncGrantsUpdate {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	if len(d.accountWrites) == 0 {
		return nil
	}
	return d.accountWrites[len(d.accountWrites)-1]
}

// awaitAccountWrites waits until the last account event about write grants
// says this, and the getter agrees.
func (d *device) awaitAccountWrites(sync, file bool) {
	d.t.Helper()
	want := &pb.EventAccountSyncGrantsUpdate{SyncWrite: sync, FileWrite: file}
	require.Eventually(d.t, func() bool {
		last := d.lastAccountWrites()
		return last != nil && *last == *want
	}, stepTimeout, 100*time.Millisecond, "the account event about write grants: got %v, want %v", d.lastAccountWrites(), want)
	got := d.mw.AccountSyncGrantsGet(d.ctx, &pb.RpcAccountSyncGrantsGetRequest{})
	require.Equal(d.t, pb.RpcAccountSyncGrantsGetResponseError_NULL, got.GetError().GetCode())
	require.Equal(d.t, [2]bool{sync, file}, [2]bool{got.SyncWrite, got.FileWrite})
}

// spaceSyncStatus is the status of the last sync status event of the space;
// -1 before any.
func (d *device) spaceSyncStatus(spaceId string) pb.EventSpaceStatus {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	if status := d.spaceStatus[spaceId]; status != nil {
		return status.Status
	}
	return -1
}

// objectSync is what the store says of the sync of an object. A relation
// that is not there reads as zero: Synced for the sync status, Unknown for
// the backup status (Synced is 4 there). The has fields tell a stored value
// from none.
type objectSync struct {
	status domain.ObjectSyncStatus
	err    domain.SyncError
	backup filesyncstatus.Status
	fileId string
	// found: the search succeeded and returned the object
	found                bool
	hasStatus, hasBackup bool
}

// synced: the store has the object with the sync status Synced.
func (o objectSync) synced() bool {
	return o.found && o.hasStatus && o.status == domain.ObjectSyncStatusSynced
}

// waitsForGrant: the store has the object as waiting for a write grant.
func (o objectSync) waitsForGrant() bool {
	return o.found && o.hasStatus && o.status == domain.ObjectSyncStatusError && o.err == domain.SyncErrorGrantRequired
}

// backedUp: the store has the file object with the backup status Synced.
func (o objectSync) backedUp() bool {
	return o.found && o.hasBackup && o.backup == filesyncstatus.Synced
}

// syncState reads the sync relations of the object from the store. It opens
// nothing: an open offers the tree to the node.
func (d *device) syncState(spaceId, objectId string) objectSync {
	d.t.Helper()
	resp := d.mw.ObjectSearch(d.ctx, &pb.RpcObjectSearchRequest{
		SpaceId: spaceId,
		Filters: []*model.BlockContentDataviewFilter{{
			RelationKey: bundle.RelationKeyId.String(),
			Condition:   model.BlockContentDataviewFilter_Equal,
			Value:       pbtypes.String(objectId),
		}},
		Keys: []string{bundle.RelationKeySyncStatus.String(), bundle.RelationKeySyncError.String(), bundle.RelationKeyFileBackupStatus.String(), bundle.RelationKeyFileId.String()},
	})
	if resp.GetError().GetCode() != pb.RpcObjectSearchResponseError_NULL || len(resp.GetRecords()) == 0 {
		return objectSync{}
	}
	record := resp.GetRecords()[0]
	number := func(key domain.RelationKey) (value int, present bool) {
		number, present := record.GetFields()[key.String()].GetKind().(*types.Value_NumberValue)
		if !present {
			return 0, false
		}
		return int(number.NumberValue), true
	}
	res := objectSync{found: true, fileId: record.GetFields()[bundle.RelationKeyFileId.String()].GetStringValue()}
	var status, syncErr, backup int
	status, res.hasStatus = number(bundle.RelationKeySyncStatus)
	syncErr, _ = number(bundle.RelationKeySyncError)
	backup, res.hasBackup = number(bundle.RelationKeyFileBackupStatus)
	res.status, res.err, res.backup = domain.ObjectSyncStatus(status), domain.SyncError(syncErr), filesyncstatus.Status(backup)
	return res
}

// holdsWriteGrant reports whether the receipt client of this device has the
// coordinator's answer and a receipt that grants sync and file writes.
func (d *device) holdsWriteGrant() bool {
	state := d.app().MustComponent(authclient.CName).(authclient.Client).State()
	if !state.Fetched || len(state.Receipt) == 0 {
		return false
	}
	receipt, err := anyauth.ParseReceipt(state.Receipt)
	if err != nil {
		return false
	}
	var sync, file bool
	for _, grant := range receipt.GetGrants() {
		sync = sync || slices.Contains(grant.GetPerms(), authproto.Permission_SyncWrite)
		file = file || slices.Contains(grant.GetPerms(), authproto.Permission_FileWrite)
	}
	return sync && file
}

// leftGrantRequired: a sync status event of the space was seen, and the last
// one does not say that a write grant is required.
func (d *device) leftGrantRequired(spaceId string) bool {
	status := d.spaceSyncStatus(spaceId)
	return status >= 0 && status != pb.EventSpace_GrantRequired
}

// objectHeads returns the heads this device has of the object, from the
// storage of the space; nil when it has none. It opens nothing.
func (d *device) objectHeads(spaceId, objectId string) []string {
	d.t.Helper()
	sp, err := app.MustComponent[space.Service](d.app()).Get(d.ctx, spaceId)
	if err != nil {
		return nil
	}
	entry, err := sp.Storage().HeadStorage().GetEntry(d.ctx, objectId)
	if err != nil {
		return nil
	}
	return entry.Heads
}

// fileCids returns every block of the file, walked from its root in the
// local store of this device; nil when a block is not here.
func (d *device) fileCids(spaceId, fileId string) []string {
	d.t.Helper()
	root, err := cid.Decode(fileId)
	if err != nil {
		return nil
	}
	dag := filehelper.NewDAGServiceWithSpaceID(spaceId, app.MustComponent[filestorage.FileStorage](d.app()).LocalDAGService())
	seen := map[string]bool{}
	var cids []string
	var walk func(c cid.Cid) bool
	walk = func(c cid.Cid) bool {
		if seen[c.String()] {
			return true
		}
		seen[c.String()] = true
		ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
		defer cancel()
		node, err := dag.Get(ctx, c)
		if err != nil {
			return false
		}
		cids = append(cids, c.String())
		for _, link := range node.Links() {
			if !walk(link.Cid) {
				return false
			}
		}
		return true
	}
	if !walk(root) {
		return nil
	}
	return cids
}

func (d *device) createSpace(name string) string {
	d.t.Helper()
	resp := d.mw.WorkspaceCreate(d.ctx, &pb.RpcWorkspaceCreateRequest{
		Details: &types.Struct{Fields: map[string]*types.Value{bundle.RelationKeyName.String(): pbtypes.String(name)}},
	})
	require.Equal(d.t, pb.RpcWorkspaceCreateResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
	return resp.SpaceId
}

// syncHeads runs a head-sync round of the space now.
func (d *device) syncHeads(spaceId string) {
	d.t.Helper()
	sp, err := app.MustComponent[space.Service](d.app()).Get(d.ctx, spaceId)
	require.NoError(d.t, err)
	require.NoError(d.t, sp.CommonSpace().SyncHeads(d.ctx))
}

// refreshGrants fetches the receipt now: nothing reconnects in a scenario,
// and the scheduled fetch is minutes away.
func (d *device) refreshGrants() {
	syncgrants.FromApp(d.app()).Refresh()
}
