//go:build integration

package accountp2p_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/gogo/protobuf/types"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/relayserver"

	"github.com/anyproto/anytype-heart/core"
	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/files/filestorage"
	"github.com/anyproto/anytype-heart/core/syncstatus/filesyncstatus"
	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/net/p2pstats"
	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	libcore "github.com/anyproto/anytype-heart/pkg/lib/core"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// Every device is a separate Heart process with its own repository: the test
// binary runs itself again with a role. The processes talk through files in
// the shared directory, and the parent only runs the relay, the pkarr store
// and, where a scenario needs one, a node: the standalone sync node, or the
// in-process node that checks write grants (grantsnode_test.go).

const (
	roleEnv = "HEART_TEST_ACCOUNT_DEVICE_ROLE"
	dirEnv  = "HEART_TEST_ACCOUNT_DEVICE_DIR"

	scenarioTimeout = 6 * time.Minute
	stepTimeout     = 90 * time.Second
)

// fixture is what the parent process runs for one scenario.
type fixture struct {
	t   *testing.T
	dir string
	ctx context.Context
	// stopNode stops the sync node; nil in a scenario without one
	stopNode func()
	// grants is the in-process node that checks write grants; nil in a
	// scenario without it
	grants *grantsNode
}

// nodeMode is the node the devices of a scenario find in network.yml.
type nodeMode int

const (
	// noNode names one node at an address nothing listens on, so every
	// device is without a node throughout
	noNode nodeMode = iota
	// standaloneNode is the node fixture (node_test.go)
	standaloneNode
	// grantsNodeEnforced and grantsNodeNotEnforced are the in-process node
	// that checks write grants, refusing writes without one or only counting
	grantsNodeEnforced
	grantsNodeNotEnforced
)

// newFixture starts the relay and the pkarr store and writes network.yml. With
// liveNode the network is the node fixture's; otherwise no device has a node.
func newFixture(t *testing.T, liveNode bool) *fixture {
	t.Helper()
	if liveNode {
		return newFixtureWith(t, standaloneNode)
	}
	return newFixtureWith(t, noNode)
}

func newFixtureWith(t *testing.T, mode nodeMode) *fixture {
	t.Helper()
	dir := t.TempDir()
	relay := httptest.NewUnstartedServer(relayserver.New())
	relay.StartTLS()
	t.Cleanup(relay.Close)
	var mu sync.Mutex
	packets := map[string][]byte{}
	discovery := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err != nil {
				http.Error(w, "invalid record", http.StatusBadRequest)
				return
			}
			packets[r.URL.Path] = data
		case http.MethodGet:
			data, ok := packets[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(discovery.Close)
	// both test servers use the same certificate
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cert.der"), relay.Certificate().Raw, 0600))

	fx := &fixture{t: t, dir: dir}
	global := fmt.Sprintf("\np2p:\n  global:\n    enabled: true\n    relayUrls: [%s]\n    pkarrRelayUrls: [%s]\n", relay.URL, discovery.URL)
	var network string
	switch mode {
	case standaloneNode:
		var live []byte
		live, fx.stopNode = startNode(t, dir)
		network = string(live) + global
		require.NoError(t, os.WriteFile(filepath.Join(dir, "live-node"), nil, 0600))
	case grantsNodeEnforced, grantsNodeNotEnforced:
		fx.grants = startGrantsNode(t, mode == grantsNodeEnforced)
		network = fx.grants.network + global
		// an account is created on the network at once, as with the node fixture
		require.NoError(t, os.WriteFile(filepath.Join(dir, "live-node"), nil, 0600))
	default:
		_, key, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		network = fmt.Sprintf("id: offline-test\nnetworkId: %s\nnodes:\n  - peerId: %s\n    types: [tree, consensus, file, coordinator]\n    addresses: [yamux://127.0.0.1:1]\n", key.Network(), key.PeerId()) + global
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "network.yml"), []byte(network), 0600))
	var cancel context.CancelFunc
	fx.ctx, cancel = context.WithTimeout(context.Background(), scenarioTimeout)
	t.Cleanup(cancel)
	return fx
}

// start runs one device process of the scenario.
func (fx *fixture) start(role string) <-chan error {
	fx.t.Helper()
	out, err := os.Create(filepath.Join(fx.dir, role+".log"))
	require.NoError(fx.t, err)
	_, key, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(fx.t, err)
	cmd := exec.CommandContext(fx.ctx, os.Args[0], "-test.run=^"+fx.t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(),
		roleEnv+"="+role, dirEnv+"="+fx.dir,
		"GODEBUG=x509usefallbackroots=1",
		// nothing but the fixture is reachable
		"ANYTYPE_PUSH_PEERID="+key.PeerId(), "ANYTYPE_PUSH_ADDRESS=127.0.0.1:1",
		"ANYTYPE_PUBLISH_PEERID="+key.PeerId(), "ANYTYPE_PUBLISH_ADDRESS=127.0.0.1:1",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=localhost,127.0.0.1,::1")
	cmd.Stdout, cmd.Stderr = out, out
	require.NoError(fx.t, cmd.Start())
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = out.Close()
		done <- err
	}()
	return done
}

// wait waits for the device processes; a device that fails ends the scenario
// with the stage it was in and the telling lines of its log. Whichever device
// stops first is the one reported: the other one then only waits for it, and
// would fail much later, under a stage that says nothing.
func (fx *fixture) wait(devices map[string]<-chan error) {
	fx.t.Helper()
	type stopped struct {
		role string
		err  error
	}
	results := make(chan stopped, len(devices))
	for role, done := range devices {
		go func() {
			select {
			case err := <-done:
				results <- stopped{role, err}
			case <-fx.ctx.Done():
				results <- stopped{role, fx.ctx.Err()}
			}
		}()
	}
	for range devices {
		if result := <-results; result.err != nil {
			fx.fail(result.role, result.err)
		}
	}
}

func (fx *fixture) fail(role string, err error) {
	fx.t.Helper()
	stage, _ := os.ReadFile(filepath.Join(fx.dir, role+".stage"))
	data, _ := os.ReadFile(filepath.Join(fx.dir, role+".log"))
	var diagnostics []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "_test.go:") || strings.Contains(line, "Error:") || strings.Contains(line, "Messages:") || strings.Contains(line, "panic:") || strings.Contains(line, `"msg":"can't run service"`) {
			diagnostics = append(diagnostics, line)
		}
	}
	fx.t.Fatalf("%s stopped during %q (%v)\n%s", role, string(stage), err, strings.Join(diagnostics, "\n"))
}

// serve answers the requests the devices make of the parent: stopping the
// node. It returns when ctx ends.
func (fx *fixture) serve(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
		if fx.stopNode == nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(fx.dir, "stop-node")); err == nil {
			fx.stopNode()
			fx.stopNode = nil
			_ = os.WriteFile(filepath.Join(fx.dir, "node-offline"), nil, 0600)
		}
	}
}

// device is one Heart process: a middleware with its own repository.
type device struct {
	t    *testing.T
	ctx  context.Context
	dir  string
	role string
	repo string
	mw   *core.Middleware
	lan  *testLAN

	// irohReads counts the block reads this device served over iroh
	irohReads *counter

	statusMu sync.Mutex
	status   map[string]*pb.EventP2PStatusUpdate
	// accountWrites are the account events about write grants, in order;
	// spaceStatus is the last sync status event of each space
	accountWrites []*pb.EventAccountSyncGrantsUpdate
	spaceStatus   map[string]*pb.EventSpaceSyncStatusUpdate
	// sawGrantRequired: some space status event said a write grant is required
	sawGrantRequired bool
	// afterWallet runs in createAccount between the wallet and the account,
	// with the id the account will have
	afterWallet func(accountId string)
	// asked numbers the requests to the parent (grantsnode_test.go)
	asked int
}

type counter struct {
	mu sync.Mutex
	n  int
}

func (c *counter) add() {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

func (c *counter) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// isDevice reports whether this process is a device of the scenario, not the
// parent.
func isDevice() (role string, ok bool) {
	role = os.Getenv(roleEnv)
	return role, role != ""
}

func newDevice(t *testing.T, role string) *device {
	t.Helper()
	d := &device{t: t, role: role, dir: os.Getenv(dirEnv), status: map[string]*pb.EventP2PStatusUpdate{}, spaceStatus: map[string]*pb.EventSpaceSyncStatusUpdate{}, irohReads: &counter{}}
	d.repo = filepath.Join(d.dir, role)
	require.NoError(t, os.MkdirAll(d.repo, 0700))

	der, err := os.ReadFile(filepath.Join(d.dir, "cert.der"))
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	x509.SetFallbackRoots(roots)

	filestorage.ObserveIntegrationBlockRead(func(ctx context.Context) error {
		if strings.HasPrefix(peer.CtxPeerAddr(ctx), accountp2p.IrohPrefix) {
			d.irohReads.add()
		}
		return nil
	})
	d.lan = &testLAN{dir: d.dir, role: role}
	localdiscovery.SetNotifierProvider(d.lan)
	// the P2P statistics count on every device, and send nothing anywhere
	p2pstats.CollectForIntegration()

	var cancel context.CancelFunc
	d.ctx, cancel = context.WithTimeout(context.Background(), scenarioTimeout-10*time.Second)
	t.Cleanup(cancel)
	d.mw = core.New()
	d.mw.SetEventSender(event.NewCallbackSender(func(ev *pb.Event) {
		for _, msg := range ev.Messages {
			d.statusMu.Lock()
			if status := msg.GetP2PStatusUpdate(); status != nil {
				d.status[status.SpaceId] = status
			}
			if writes := msg.GetAccountSyncGrantsUpdate(); writes != nil {
				d.accountWrites = append(d.accountWrites, writes)
			}
			if status := msg.GetSpaceSyncStatusUpdate(); status != nil {
				d.spaceStatus[status.Id] = status
				d.sawGrantRequired = d.sawGrantRequired || status.Status == pb.EventSpace_GrantRequired
			}
			d.statusMu.Unlock()
		}
	}))
	init := d.mw.InitialSetParameters(d.ctx, &pb.RpcInitialSetParametersRequest{Platform: "integration-test", Version: "1.0.0"})
	require.Equal(t, pb.RpcInitialSetParametersResponseError_NULL, init.GetError().GetCode())
	metrics.Service.InitWithKeys(metrics.DefaultInHouseKey)
	return d
}

func (d *device) stage(name string) {
	d.t.Helper()
	d.t.Log("stage: " + name)
	require.NoError(d.t, os.WriteFile(filepath.Join(d.dir, d.role+".stage"), []byte(name), 0600))
}

func (d *device) network() string { return filepath.Join(d.dir, "network.yml") }

// put publishes a value for the other processes.
func (d *device) put(name string, value any) {
	d.t.Helper()
	data, err := json.Marshal(value)
	require.NoError(d.t, err)
	tmp := filepath.Join(d.dir, name+".tmp")
	require.NoError(d.t, os.WriteFile(tmp, data, 0600))
	require.NoError(d.t, os.Rename(tmp, filepath.Join(d.dir, name)))
}

// await waits for a value another process published.
func (d *device) await(name string, value any) {
	d.t.Helper()
	for {
		data, err := os.ReadFile(filepath.Join(d.dir, name))
		if err == nil {
			if value != nil {
				require.NoError(d.t, json.Unmarshal(data, value))
			}
			return
		}
		require.ErrorIs(d.t, err, os.ErrNotExist)
		select {
		case <-d.ctx.Done():
			d.t.Fatalf("waiting for %s: %v", name, d.ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

type account struct{ Mnemonic, Id, Space, PeerId string }

// createAccount creates a new account on the scenario's network. lan turns
// the test LAN bridge on.
func (d *device) createAccount(lan bool) account {
	d.t.Helper()
	d.stage("WalletCreate")
	w := d.mw.WalletCreate(d.ctx, &pb.RpcWalletCreateRequest{RootPath: d.repo})
	require.Equal(d.t, pb.RpcWalletCreateResponseError_NULL, w.GetError().GetCode(), w.GetError().GetDescription())
	var derivedId string
	if d.afterWallet != nil {
		keys, err := libcore.WalletAccountAt(w.Mnemonic, 0)
		require.NoError(d.t, err)
		derivedId = keys.Identity.GetPublic().Account()
		d.afterWallet(derivedId)
	}
	d.stage("AccountCreate")
	create := &pb.RpcAccountCreateRequest{
		Name: d.role, StorePath: d.repo, DisableLocalNetworkSync: !lan,
		NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: d.network(),
	}
	_, statErr := os.Stat(filepath.Join(d.dir, "live-node"))
	live := statErr == nil
	if !live {
		// no node will ever answer: the account is made local-only and then
		// moved to the scenario's network
		create.NetworkMode, create.NetworkCustomConfigFilePath = pb.RpcAccount_LocalOnly, ""
	}
	a := d.mw.AccountCreate(d.ctx, create)
	require.Equal(d.t, pb.RpcAccountCreateResponseError_NULL, a.GetError().GetCode(), a.GetError().GetDescription())
	if !live {
		d.stage("ChangeNetworkConfigAndRestart")
		resp := d.mw.AccountChangeNetworkConfigAndRestart(d.ctx, &pb.RpcAccountChangeNetworkConfigAndRestartRequest{
			NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: d.network(),
		})
		require.Equal(d.t, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
	}
	if d.afterWallet != nil {
		require.Equal(d.t, derivedId, a.Account.Id, "the account id derived from the wallet is not the account's")
	}
	return account{Mnemonic: w.Mnemonic, Id: a.Account.Id, Space: a.Account.Info.AccountSpaceId, PeerId: d.peerId()}
}

// recoverAccount opens an existing account on a device that has none of it.
func (d *device) recoverAccount(acc account, lan bool) {
	d.t.Helper()
	d.stage("WalletRecover")
	w := d.mw.WalletRecover(d.ctx, &pb.RpcWalletRecoverRequest{RootPath: d.repo, Mnemonic: acc.Mnemonic})
	require.Equal(d.t, pb.RpcWalletRecoverResponseError_NULL, w.GetError().GetCode(), w.GetError().GetDescription())
	d.stage("AccountSelect")
	a := d.mw.AccountSelect(d.ctx, &pb.RpcAccountSelectRequest{
		Id: acc.Id, RootPath: d.repo, DisableLocalNetworkSync: !lan,
		NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: d.network(),
	})
	require.Equal(d.t, pb.RpcAccountSelectResponseError_NULL, a.GetError().GetCode(), a.GetError().GetDescription())
	require.Equal(d.t, acc.Id, a.Account.Id)
}

func (d *device) stop() {
	d.t.Helper()
	d.stage("AccountStop")
	resp := d.mw.AccountStop(d.ctx, &pb.RpcAccountStopRequest{})
	require.Equal(d.t, pb.RpcAccountStopResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
}

func (d *device) app() *app.App { return d.mw.GetApp() }

func (d *device) peerId() string {
	return app.MustComponent[accountservice.Service](d.app()).Account().PeerId
}

func (d *device) devices() *accountp2p.Service {
	return app.MustComponent[*accountp2p.Service](d.app())
}

func (d *device) peerStore() peerstore.PeerStore {
	return app.MustComponent[peerstore.PeerStore](d.app())
}

// stats is what this device's P2P statistics have counted in the open
// window, exact: nothing is rounded before a window is sent.
func (d *device) stats() p2pstats.Counters {
	return app.MustComponent[*p2pstats.Service](d.app()).Counters()
}

// statsClock is the clock of a device's P2P statistics once a test took it
// over: time passes only when the test says so, so what is measured in time
// can be compared exactly.
type statsClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *statsClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *statsClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// controlStatsClock replaces the clock of the device's P2P statistics. It
// starts at noon of the current UTC day, so the window of the day stays
// open whatever the test adds.
func (d *device) controlStatsClock() *statsClock {
	now := time.Now().UTC()
	clock := &statsClock{now: time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC)}
	app.MustComponent[*p2pstats.Service](d.app()).UseClock(clock.Now)
	return clock
}

// coverageOver lets span pass on the statistics clock and returns what each
// route gained in it, summed over the opened Spaces.
func (d *device) coverageOver(clock *statsClock, span time.Duration) (gained [p2pobs.NumCoverage]time.Duration) {
	before := d.stats().CoverageNs
	clock.advance(span)
	after := d.stats().CoverageNs
	for route := range gained {
		gained[route] = time.Duration(after[route] - before[route])
	}
	return gained
}

func (d *device) headSync() []accountp2p.HeadSyncStat {
	return app.MustComponent[*accountp2p.HeadSyncStats](d.app()).ProvideStat().([]accountp2p.HeadSyncStat)
}

// headSyncWith sums the head-sync rounds of this device with a peer, over
// every space.
func (d *device) headSyncWith(peerId string) (initiated, received int64) {
	for _, row := range d.headSync() {
		if row.PeerId == peerId {
			initiated += row.InitiatedRounds
			received += row.ReceivedRounds
		}
	}
	return initiated, received
}

func (d *device) p2pStatus(spaceId string) *pb.EventP2PStatusUpdate {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	return d.status[spaceId]
}

// connectedOverIroh reports whether the device holds an iroh connection to
// the peer and knows no LAN peer.
func (d *device) connectedOverIroh(peerId string) bool {
	_, ok := d.devices().ConnectedDevice(peerId)
	return ok && len(d.peerStore().AllLocalPeers()) == 0
}

// leaveLAN takes the device off the test LAN: the bridge stops, the LAN peer
// leaves the peer store and its connection closes. The other device does the
// same, and an exchange still in flight can put the peer back once, so this
// is repeated until the devices are connected over iroh.
func (d *device) leaveLAN(peerId string) {
	d.t.Helper()
	d.stage("leave the LAN")
	d.lan.Remove()
	connections := d.app().MustComponent(pool.CName).(pool.Pool)
	require.Eventually(d.t, func() bool {
		if d.connectedOverIroh(peerId) {
			return true
		}
		d.peerStore().RemoveLocalPeer(peerId)
		ctx, cancel := context.WithTimeout(d.ctx, time.Second)
		defer cancel()
		if p, err := connections.Pick(ctx, peerId); err == nil && !accountp2p.IsIroh(p) {
			_ = p.Close()
		}
		return false
	}, stepTimeout, 200*time.Millisecond, "no iroh connection to %s after leaving the LAN", peerId)
}

func (d *device) createObject(spaceId, name string) string {
	d.t.Helper()
	resp := d.mw.ObjectCreate(d.ctx, &pb.RpcObjectCreateRequest{
		SpaceId:             spaceId,
		ObjectTypeUniqueKey: bundle.TypeKeyPage.URL(),
		Details:             &types.Struct{Fields: map[string]*types.Value{bundle.RelationKeyName.String(): pbtypes.String(name)}},
	})
	require.Equal(d.t, pb.RpcObjectCreateResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
	return resp.ObjectId
}

// awaitObject waits until the object opens: on a device that did not make
// it, head sync has to bring it first.
func (d *device) awaitObject(spaceId, objectId string) {
	d.t.Helper()
	var reason string
	require.Eventually(d.t, func() bool {
		ctx, cancel := context.WithTimeout(d.ctx, 20*time.Second)
		defer cancel()
		open := d.mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: spaceId, ObjectId: objectId})
		reason = open.GetError().GetDescription()
		return open.GetError().GetCode() == pb.RpcObjectOpenResponseError_NULL
	}, stepTimeout, 200*time.Millisecond, "object %s did not arrive: %s", objectId, reason)
}

// awaitBackedUp waits until the file object says the file node holds the
// file: the uploading device writes that status, and the others receive it.
func (d *device) awaitBackedUp(spaceId, objectId string) {
	d.t.Helper()
	require.Eventually(d.t, func() bool {
		ctx, cancel := context.WithTimeout(d.ctx, 20*time.Second)
		defer cancel()
		open := d.mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: spaceId, ObjectId: objectId})
		for _, details := range open.GetObjectView().GetDetails() {
			if details.Id != objectId {
				continue
			}
			status := details.Details.GetFields()[bundle.RelationKeyFileBackupStatus.String()].GetNumberValue()
			return filesyncstatus.Status(int(status)) == filesyncstatus.Synced
		}
		return false
	}, stepTimeout, 200*time.Millisecond, "file %s was not backed up", objectId)
}

func (d *device) uploadFile(spaceId, name string, content []byte) string {
	d.t.Helper()
	source := filepath.Join(d.dir, d.role+"-"+name)
	require.NoError(d.t, os.WriteFile(source, content, 0600))
	file := d.mw.FileUpload(d.ctx, &pb.RpcFileUploadRequest{SpaceId: spaceId, LocalPath: source})
	require.Equal(d.t, pb.RpcFileUploadResponseError_NULL, file.GetError().GetCode(), file.GetError().GetDescription())
	return file.ObjectId
}

func (d *device) downloadFile(spaceId, objectId string, want []byte) {
	d.t.Helper()
	d.awaitObject(spaceId, objectId)
	// under the app's temporary directory: a download may be written
	// nowhere else
	target := filepath.Join(app.MustComponent[libcore.TempDirProvider](d.app()).TempDir(), "downloads")
	require.NoError(d.t, os.MkdirAll(target, 0700))
	file := d.mw.FileDownload(d.ctx, &pb.RpcFileDownloadRequest{ObjectId: objectId, Path: target})
	require.Equal(d.t, pb.RpcFileDownloadResponseError_NULL, file.GetError().GetCode(), file.GetError().GetDescription())
	data, err := os.ReadFile(file.LocalPath)
	require.NoError(d.t, err)
	require.True(d.t, bytes.Equal(want, data), "downloaded bytes differ")
}

func (d *device) setGlobalP2P(enabled bool) {
	d.t.Helper()
	resp := d.mw.AccountGlobalP2PSet(d.ctx, &pb.RpcAccountGlobalP2PSetRequest{Enabled: enabled})
	require.Equal(d.t, pb.RpcAccountGlobalP2PSetResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
}
