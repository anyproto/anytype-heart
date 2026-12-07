//go:build integration

package accountp2p_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/anyproto/anytype-heart/core"
	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/event"
	"github.com/anyproto/anytype-heart/core/files/filestorage"
	"github.com/anyproto/anytype-heart/metrics"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/spacecore/localdiscovery"
	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/relayserver"
	"gopkg.in/yaml.v3"
)

type seed struct{ Mnemonic, Account, Space, File, DonorPeerID string }

var responseAttachment = bytes.Repeat([]byte("Another device made this file with its own encryption keys.\n"), 23000)

var attachment = bytes.Repeat([]byte("An encrypted attachment shared by two account devices.\n"), 24000)

type scenario struct {
	relayOnly, joined, localOnly, reconnect, priority, autoDownload, interruptRecovery, emptyFirst, liveNode, joinedLAN bool
}

func TestAccountP2PColdRecovery(t *testing.T) { runProcesses(t, scenario{}) }
func TestAccountP2PEmptyDeviceFirst(t *testing.T) {
	runProcesses(t, scenario{relayOnly: true, emptyFirst: true})
}
func TestAccountP2PRestartDuringRecovery(t *testing.T) {
	runProcesses(t, scenario{relayOnly: true, interruptRecovery: true})
}
func TestAccountP2PFiles(t *testing.T) {
	runProcesses(t, scenario{relayOnly: true, autoDownload: true})
}
func TestAccountP2PJoinedSpace(t *testing.T) {
	runProcesses(t, scenario{relayOnly: true, joined: true})
}
func TestAccountP2PJoinedSpaceOverLAN(t *testing.T) {
	runProcesses(t, scenario{joined: true, joinedLAN: true})
}
func TestAccountP2PReconnect(t *testing.T) {
	runProcesses(t, scenario{relayOnly: true, reconnect: true})
}
func TestAccountP2PModesAndAdmission(t *testing.T)   { runProcesses(t, scenario{localOnly: true}) }
func TestAccountP2PLiveNodeConvergence(t *testing.T) { runProcesses(t, scenario{liveNode: true}) }

func TestAccountP2PSourcePriority(t *testing.T) {
	for _, path := range []string{"automatic", "relay"} {
		t.Run(path, func(t *testing.T) {
			if path == "relay" && runtime.GOOS != "darwin" {
				t.Skip("forced relay requires the Darwin UDP-denial profile")
			}
			runProcesses(t, scenario{relayOnly: path == "relay", priority: true})
		})
	}
}

func runProcesses(t *testing.T, sc scenario) {
	relayOnly, joined, localOnly, reconnect, priority := sc.relayOnly, sc.joined, sc.localOnly, sc.reconnect, sc.priority
	if role := os.Getenv("HEART_TEST_ACCOUNT_DEVICE_ROLE"); role != "" {
		device(t, role, sc)
		return
	}
	dir := t.TempDir()
	relay := httptest.NewUnstartedServer(relayserver.New())
	relayBytes := &atomic.Int64{}
	listener := &countListener{Listener: relay.Listener, bytes: relayBytes}
	relay.Listener = listener
	relay.StartTLS()
	defer relay.Close()
	var mu sync.Mutex
	packets := map[string][]byte{}
	var pkarrCalls atomic.Int64
	discovery := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pkarrCalls.Add(1)
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err != nil {
				http.Error(w, "invalid record", 400)
				return
			}
			packets[r.URL.Path] = data
			if localOnly {
				_ = os.WriteFile(filepath.Join(dir, "published"), nil, 0600)
			}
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
	defer discovery.Close()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cert.der"), relay.Certificate().Raw, 0600))
	_, key, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	networkID, nodeID := key.Network(), key.PeerId()
	var stopNode func()
	if joined || priority || sc.liveNode {
		var live []byte
		live, stopNode = startNode(t, dir)
		var cfg nodeconf.Configuration
		require.NoError(t, yaml.Unmarshal(live, &cfg))
		require.NotEmpty(t, cfg.Nodes)
		networkID, nodeID = cfg.NetworkId, cfg.Nodes[0].PeerId
		require.NoError(t, os.WriteFile(filepath.Join(dir, "live.yml"), live, 0600))
	}
	conf := fmt.Sprintf("id: offline-test\nnetworkId: %s\nnodes:\n  - peerId: %s\n    types: [tree, consensus, file, coordinator]\n    addresses: [yamux://127.0.0.1:1]\np2p:\n  global:\n    enabled: true\n    relayUrls: [%s]\n    pkarrRelayUrls: [%s]\n", networkID, nodeID, relay.URL, discovery.URL)
	if priority || sc.liveNode {
		live, e := os.ReadFile(filepath.Join(dir, "live.yml"))
		require.NoError(t, e)
		conf = string(live) + "\np2p:\n  global:\n    enabled: true\n    relayUrls: [" + relay.URL + "]\n    pkarrRelayUrls: [" + discovery.URL + "]\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "network.yml"), []byte(conf), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	start := func(role string) <-chan error {
		out, err := os.Create(filepath.Join(dir, role+".log"))
		require.NoError(t, err)
		args := []string{os.Args[0], "-test.run=^" + t.Name() + "$", "-test.v"}
		if sc.relayOnly && runtime.GOOS == "darwin" {
			args = append([]string{"/usr/bin/sandbox-exec", "-p", "(version 1) (allow default) (deny network-outbound (remote udp))"}, args...)
		}
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Env = append(os.Environ(), "HEART_TEST_ACCOUNT_DEVICE_ROLE="+role, "HEART_TEST_ACCOUNT_DEVICE_DIR="+dir, "GODEBUG=x509usefallbackroots=1", "ANYTYPE_PUSH_PEERID="+key.PeerId(), "ANYTYPE_PUSH_ADDRESS=127.0.0.1:1", "ANYTYPE_PUBLISH_PEERID="+key.PeerId(), "ANYTYPE_PUBLISH_ADDRESS=127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=localhost,127.0.0.1,::1")
		cmd.Stdout, cmd.Stderr = out, out
		require.NoError(t, cmd.Start())
		done := make(chan error, 1)
		go func() { err := cmd.Wait(); _ = out.Close(); done <- err }()
		return done
	}
	failure := func(role string, err error) {
		stage, _ := os.ReadFile(filepath.Join(dir, role+".stage"))
		data, _ := os.ReadFile(filepath.Join(dir, role+".log"))
		var diagnostics []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "priority_test.go:") || strings.Contains(line, `"msg":"can't run service"`) || strings.Contains(line, "invalid cid") || strings.Contains(line, "missing Object") || strings.Contains(line, "Messages:") || strings.Contains(line, "panic:") || strings.Contains(line, "Error:") || strings.Contains(line, "recovery_test.go:") {
				diagnostics = append(diagnostics, line)
			}
		}
		t.Fatalf("%s process stopped during %s (%v) %s", role, string(stage), err, strings.Join(diagnostics, "\n"))
	}
	var owner <-chan error
	if joined {
		owner = start("owner")
	}
	donor := start("donor")
	for {
		if joined && stopNode != nil {
			if _, err := os.Stat(filepath.Join(dir, "join-ready")); err == nil {
				stopNode()
				stopNode = nil
				require.NoError(t, os.WriteFile(filepath.Join(dir, "node-offline"), nil, 0600))
			}
		}
		if localOnly {
			if _, err := os.Stat(filepath.Join(dir, "profile-disabled")); err == nil {
				if _, err = os.Stat(filepath.Join(dir, "profile-checked")); os.IsNotExist(err) {
					calls, sessions := pkarrCalls.Load(), listener.sessions.Load()
					require.Never(t, func() bool { return pkarrCalls.Load() != calls || listener.sessions.Load() != sessions }, 300*time.Millisecond, 20*time.Millisecond)
					require.NoError(t, os.WriteFile(filepath.Join(dir, "profile-checked"), nil, 0600))
				}
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "seed.json")); err == nil {
			break
		}
		select {
		case err := <-owner:
			if err != nil {
				failure("owner", err)
			}
			owner = nil
		case err := <-donor:
			failure("donor", err)
		case <-ctx.Done():
			failure("donor", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	offlineCalls, priorRelaySessions := pkarrCalls.Load(), listener.sessions.Load()
	if sc.interruptRecovery {
		err := <-start("interrupted")
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		if exit.ExitCode() != 81 {
			failure("interrupted", err)
		}

	}
	var empty <-chan error
	if sc.emptyFirst {
		empty = start("empty")
	}
	receiver := start("receiver")
	select {
	case err := <-receiver:
		if err != nil {
			failure("receiver", err)
		}
	case err := <-donor:
		failure("donor", err)
	case <-ctx.Done():
		failure("receiver", ctx.Err())
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "done"), nil, 0600))
	select {
	case err := <-donor:
		if err != nil {
			failure("donor", err)
		}
	case <-ctx.Done():
		failure("donor", ctx.Err())
	}
	for role, child := range map[string]<-chan error{"empty": empty, "owner": owner} {
		if child != nil {
			if err := <-child; err != nil {
				failure(role, err)
			}
		}
	}

	if reconnect {
		err := <-start("offline")
		if err != nil {
			failure("offline", err)
		}
	}
	if priority {
		results, e := os.ReadFile(filepath.Join(dir, "routing.tsv"))
		require.NoError(t, e)
		t.Logf("\n%s", results)
	}
	if localOnly {
		require.Equal(t, offlineCalls, pkarrCalls.Load(), "pkarr used with global disabled")
		require.Equal(t, priorRelaySessions, listener.sessions.Load(), "relay contacted with global disabled")
	}
	if relayOnly && runtime.GOOS == "darwin" && !priority {
		require.GreaterOrEqual(t, relayBytes.Load(), int64(len(attachment)+len(responseAttachment)), "relay did not carry the attachment payload")
	}
	t.Logf("UDP blocked=%v relay bytes received=%d", relayOnly && runtime.GOOS == "darwin", relayBytes.Load())
}

type countListener struct {
	sessions atomic.Int64
	net.Listener
	bytes *atomic.Int64
}

func (l *countListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.sessions.Add(1)
	return &countConn{Conn: c, bytes: l.bytes}, nil
}

type countConn struct {
	net.Conn
	bytes *atomic.Int64
}

func (c *countConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.bytes.Add(int64(n))
	return n, err
}

func device(t *testing.T, role string, sc scenario) {
	relayOnly, joined, localOnly, reconnect, priority := sc.relayOnly, sc.joined, sc.localOnly, sc.reconnect, sc.priority
	dir := os.Getenv("HEART_TEST_ACCOUNT_DEVICE_DIR")
	var served atomic.Int64
	filestorage.ObserveIntegrationBlockRead(func(ctx context.Context) error {
		if !strings.HasPrefix(peer.CtxPeerAddr(ctx), "iroh://") {
			return nil
		}
		served.Add(1)
		if sc.autoDownload && role == "donor" {
			if name, err := os.ReadFile(filepath.Join(dir, "public-read")); err == nil {
				if err = os.WriteFile(filepath.Join(dir, "served-"+string(name)), nil, 0600); err != nil {
					return err
				}
			}
		}
		if !sc.autoDownload || role != "donor" {
			return nil
		}
		gate := filepath.Join(dir, "hold-file-read")
		if _, err := os.Stat(gate); err != nil {
			return nil
		}
		if err := os.WriteFile(filepath.Join(dir, "file-read-started"), nil, 0600); err != nil {
			return err
		}
		timer := time.NewTicker(10 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				if _, err := os.Stat(gate); os.IsNotExist(err) {
					return nil
				}
			}
		}
	})
	stage := func(name string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, role+".stage"), []byte(name), 0600))
	}
	der, err := os.ReadFile(filepath.Join(dir, "cert.der"))
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	x509.SetFallbackRoots(roots)
	localdiscovery.SetNotifierProvider(&testLAN{dir: dir, role: role})
	repo := filepath.Join(dir, role)
	if role == "interrupted" {
		repo = filepath.Join(dir, "receiver")
	}
	require.NoError(t, os.MkdirAll(repo, 0700))
	netPath := filepath.Join(dir, "network.yml")
	ctx, stop := context.WithTimeout(context.Background(), 220*time.Second)
	defer stop()
	mw := core.New()
	var peerStatus sync.Map // Space ID to the latest p2pStatusUpdate
	mw.SetEventSender(event.NewCallbackSender(func(ev *pb.Event) {
		for _, msg := range ev.Messages {
			if status := msg.GetP2PStatusUpdate(); status != nil {
				peerStatus.Store(status.SpaceId, status)
			}
			update := msg.GetAccountRecoveryUpdate()
			if role == "interrupted" && update.GetAccountFetchStarted() != nil {
				_ = os.WriteFile(filepath.Join(dir, "interrupted-account-fetch"), nil, 0600)
				os.Exit(81)
			}
			if sc.emptyFirst && (role == "receiver" || role == "empty") && update.GetPeerConnected().GetKind() == pb.EventAccountRecovery_GlobalPeer {
				// The full holder is still disabled. Both empty accounts observed
				// an authenticated sibling before it can come online.
				_ = os.WriteFile(filepath.Join(dir, role+".empty-connected"), nil, 0600)
			}

		}
	}))
	init := mw.InitialSetParameters(ctx, &pb.RpcInitialSetParametersRequest{Platform: "integration-test", Version: "1.0.0"})
	require.Equal(t, pb.RpcInitialSetParametersResponseError_NULL, init.GetError().GetCode())
	stopAccount := func() {
		stage("AccountStop")
		resp := mw.AccountStop(ctx, &pb.RpcAccountStopRequest{})
		require.Equal(t, pb.RpcAccountStopResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
	}
	metrics.Service.InitWithKeys(metrics.DefaultInHouseKey)
	network := func(kind model.DeviceNetworkType) {
		reply := mw.DeviceNetworkStateSet(ctx, &pb.RpcDeviceNetworkStateSetRequest{DeviceNetworkType: kind, NetworkId: kind.String()})
		require.Equal(t, pb.RpcDeviceNetworkStateSetResponseError_NULL, reply.GetError().GetCode())
	}
	if role == "offline" {
		var original seed
		require.NoError(t, json.Unmarshal(awaitFile(t, ctx, dir, "seed.json"), &original))
		w := mw.WalletRecover(ctx, &pb.RpcWalletRecoverRequest{RootPath: repo, Mnemonic: original.Mnemonic})
		require.Equal(t, pb.RpcWalletRecoverResponseError_NULL, w.GetError().GetCode())
		timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		start := time.Now()
		reply := mw.AccountSelect(timeout, &pb.RpcAccountSelectRequest{Id: original.Account, RootPath: repo, NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: netPath, GlobalP2P: pb.RpcAccount_GlobalP2PEnabled, DisableLocalNetworkSync: true})
		require.NotEqual(t, pb.RpcAccountSelectResponseError_NULL, reply.GetError().GetCode())
		require.Less(t, time.Since(start), 8*time.Second)
		return
	}
	if role == "owner" {
		stage("owner creation and invitation")
		w := mw.WalletCreate(ctx, &pb.RpcWalletCreateRequest{RootPath: repo})
		require.Equal(t, pb.RpcWalletCreateResponseError_NULL, w.GetError().GetCode(), w.GetError().GetDescription())
		a := mw.AccountCreate(ctx, &pb.RpcAccountCreateRequest{Name: "other account", StorePath: repo, DisableLocalNetworkSync: true, NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: filepath.Join(dir, "live.yml")})
		require.Equal(t, pb.RpcAccountCreateResponseError_NULL, a.GetError().GetCode(), a.GetError().GetDescription())
		sp := mw.WorkspaceCreate(ctx, &pb.RpcWorkspaceCreateRequest{})
		require.Equal(t, pb.RpcWorkspaceCreateResponseError_NULL, sp.GetError().GetCode(), sp.GetError().GetDescription())
		share := mw.SpaceMakeShareable(ctx, &pb.RpcSpaceMakeShareableRequest{SpaceId: sp.SpaceId})
		require.Equal(t, pb.RpcSpaceMakeShareableResponseError_NULL, share.GetError().GetCode(), share.GetError().GetDescription())
		inv := mw.SpaceInviteGenerate(ctx, &pb.RpcSpaceInviteGenerateRequest{SpaceId: sp.SpaceId, InviteType: model.InviteType_WithoutApprove, Permissions: model.ParticipantPermissions_Writer})
		require.Equal(t, pb.RpcSpaceInviteGenerateResponseError_NULL, inv.GetError().GetCode(), inv.GetError().GetDescription())
		data, e := json.Marshal(pb.RpcSpaceJoinRequest{SpaceId: sp.SpaceId, NetworkId: a.Account.Info.NetworkId, InviteCid: inv.InviteCid, InviteFileKey: inv.InviteFileKey})
		require.NoError(t, e)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "invite.json"), data, 0600))
		awaitFile(t, ctx, dir, "join-ready")
		awaitFile(t, ctx, dir, "node-offline")
		restart := mw.AccountChangeNetworkConfigAndRestart(ctx, &pb.RpcAccountChangeNetworkConfigAndRestartRequest{NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: netPath, GlobalP2P: pb.RpcAccount_GlobalP2PEnabled})
		require.Equal(t, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_NULL, restart.GetError().GetCode(), restart.GetError().GetDescription())
		if !sc.joinedLAN {
			checkForeignAccount(t, ctx, mw, dir, role, "donor")
		}
		resp := mw.AccountStop(ctx, &pb.RpcAccountStopRequest{})
		require.Equal(t, pb.RpcAccountStopResponseError_NULL, resp.GetError().GetCode())
		return
	}
	if role == "donor" {
		stage("WalletCreate")
		w := mw.WalletCreate(ctx, &pb.RpcWalletCreateRequest{RootPath: repo})
		require.Equal(t, pb.RpcWalletCreateResponseError_NULL, w.GetError().GetCode())
		stage("AccountCreate")
		create := &pb.RpcAccountCreateRequest{Name: "Existing profile", StorePath: repo, DisableLocalNetworkSync: true, NetworkMode: pb.RpcAccount_LocalOnly}
		if joined || priority || sc.liveNode {
			create.NetworkMode = pb.RpcAccount_CustomConfig
			create.NetworkCustomConfigFilePath = filepath.Join(dir, "live.yml")
		}
		if priority || sc.liveNode || sc.joinedLAN {
			create.DisableLocalNetworkSync = false
			if !sc.joinedLAN {
				create.NetworkCustomConfigFilePath = netPath
			}
		}
		a := mw.AccountCreate(ctx, create)
		require.Equal(t, pb.RpcAccountCreateResponseError_NULL, a.GetError().GetCode(), a.GetError().GetDescription())
		spaceID := a.Account.Info.AccountSpaceId
		if joined {
			stage("join foreign-owned Space")
			var req pb.RpcSpaceJoinRequest
			require.NoError(t, json.Unmarshal(awaitFile(t, ctx, dir, "invite.json"), &req))
			resp := mw.SpaceJoin(ctx, &req)
			require.Equal(t, pb.RpcSpaceJoinResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
			spaceID = req.SpaceId
			open := mw.WorkspaceOpen(ctx, &pb.RpcWorkspaceOpenRequest{SpaceId: spaceID})
			require.Equal(t, pb.RpcWorkspaceOpenResponseError_NULL, open.GetError().GetCode(), open.GetError().GetDescription())
			require.NoError(t, os.WriteFile(filepath.Join(dir, "join-ready"), nil, 0600))
			awaitFile(t, ctx, dir, "node-offline")
		}
		stage("FileUpload")
		source := filepath.Join(dir, "source.bin")
		require.NoError(t, os.WriteFile(source, attachment, 0600))
		file := mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: spaceID, LocalPath: source})
		require.Equal(t, pb.RpcFileUploadResponseError_NULL, file.GetError().GetCode(), file.GetError().GetDescription())
		if sc.autoDownload {
			uploadPublicReadFiles(t, ctx, mw, spaceID, dir)
		}
		if sc.interruptRecovery {
			// Generate enough distinct signed changes to exceed two normal 1 MiB frames.
			for i := range 6 {
				data := make([]byte, 512<<10)
				_, err := rand.Read(data)
				require.NoError(t, err)
				description := base64.StdEncoding.EncodeToString(data)
				if i == 5 {
					digest := sha256.Sum256([]byte(description))
					require.NoError(t, os.WriteFile(filepath.Join(dir, "description.sha256"), digest[:], 0600))
				}
				set := mw.ObjectSetDetails(ctx, &pb.RpcObjectSetDetailsRequest{ContextId: file.ObjectId, Details: []*model.Detail{{Key: "description", Value: domain.String(description).ToProto()}}})
				require.Equal(t, pb.RpcObjectSetDetailsResponseError_NULL, set.GetError().GetCode())
			}
		}
		stage("ChangeNetworkConfigAndRestart")
		pref := pb.RpcAccount_GlobalP2PEnabled
		if sc.joinedLAN {
			pref = pb.RpcAccount_GlobalP2PDisabled
		}
		resp := mw.AccountChangeNetworkConfigAndRestart(ctx, &pb.RpcAccountChangeNetworkConfigAndRestartRequest{NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: netPath, GlobalP2P: pref})
		require.Equal(t, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
		if joined && !sc.joinedLAN {
			checkForeignAccount(t, ctx, mw, dir, role, "owner")
		}
		if localOnly {
			stage("opt out on live reselect")
			awaitFile(t, ctx, dir, "published")
			r := mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: a.Account.Id, RootPath: repo, GlobalP2P: pb.RpcAccount_GlobalP2PDisabled})
			require.Equal(t, pb.RpcAccountSelectResponseError_NULL, r.GetError().GetCode(), r.GetError().GetDescription())
			r = mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: a.Account.Id, RootPath: repo})
			require.Equal(t, pb.RpcAccountSelectResponseError_NULL, r.GetError().GetCode())
			require.False(t, app.MustComponent[*accountp2p.Service](mw.GetApp()).Enabled())
			t.Setenv("ANYTYPE_NETWORKMODE", "0")
			reselect := func(mode pb.RpcAccountNetworkMode, path string, pref pb.RpcAccountGlobalP2PPreference) {
				t.Helper()
				resp := mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: a.Account.Id, RootPath: repo, NetworkMode: mode, NetworkCustomConfigFilePath: path, GlobalP2P: pref})
				require.Equal(t, pb.RpcAccountSelectResponseError_NULL, resp.GetError().GetCode(), resp.GetError().GetDescription())
				active := app.MustComponent[*config.Config](mw.GetApp())
				require.Equal(t, mode, active.NetworkMode)
				require.Equal(t, path, active.NetworkCustomConfigFilePath)
			}
			copyPath := filepath.Join(dir, "alternate.yml")
			netData, err := os.ReadFile(netPath)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(copyPath, netData, 0600))
			reselect(pb.RpcAccount_CustomConfig, copyPath, pb.RpcAccount_GlobalP2PEnabled)
			before := mw.GetApp()
			reselect(pb.RpcAccount_CustomConfig, copyPath, pb.RpcAccount_GlobalP2PUseSaved)
			require.Same(t, before, mw.GetApp(), "unchanged custom profile must retain the running account")
			require.True(t, app.MustComponent[*accountp2p.Service](before).Enabled())
			require.NoError(t, os.WriteFile(copyPath, []byte("nodes: ["), 0600))
			bad := mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: a.Account.Id, RootPath: repo, NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: copyPath})
			require.NotEqual(t, pb.RpcAccountSelectResponseError_NULL, bad.GetError().GetCode())
			require.Same(t, before, mw.GetApp())
			require.NoError(t, os.WriteFile(copyPath, bytes.Replace(netData, []byte("enabled: true"), []byte("enabled: false"), 1), 0600))
			reselect(pb.RpcAccount_CustomConfig, copyPath, pb.RpcAccount_GlobalP2PUseSaved)
			require.False(t, app.MustComponent[*accountp2p.Service](mw.GetApp()).Enabled())
			require.NoError(t, os.WriteFile(filepath.Join(dir, "profile-disabled"), nil, 0600))
			awaitFile(t, ctx, dir, "profile-checked")
			reselect(pb.RpcAccount_LocalOnly, "", pb.RpcAccount_GlobalP2PDisabled)
			reselect(pb.RpcAccount_CustomConfig, netPath, pb.RpcAccount_GlobalP2PDisabled)
			reselect(pb.RpcAccount_LocalOnly, "", pb.RpcAccount_GlobalP2PEnabled)
			require.False(t, app.MustComponent[*accountp2p.Service](mw.GetApp()).Enabled())
			lan := mw.AccountEnableLocalNetworkSync(ctx, &pb.RpcAccountEnableLocalNetworkSyncRequest{})
			require.Equal(t, pb.RpcAccountEnableLocalNetworkSyncResponseError_NULL, lan.GetError().GetCode())
		}
		if sc.emptyFirst {
			off := mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: a.Account.Id, RootPath: repo, GlobalP2P: pb.RpcAccount_GlobalP2PDisabled})
			require.Equal(t, pb.RpcAccountSelectResponseError_NULL, off.GetError().GetCode(), off.GetError().GetDescription())
		}
		state := seed{
			Mnemonic: w.Mnemonic, Account: a.Account.Id, Space: spaceID, File: file.ObjectId,
			DonorPeerID: app.MustComponent[accountservice.Service](mw.GetApp()).Account().PeerId,
		}
		data, err := json.Marshal(state)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "seed.tmp"), data, 0600))
		require.NoError(t, os.Rename(filepath.Join(dir, "seed.tmp"), filepath.Join(dir, "seed.json")))
		if sc.emptyFirst {
			awaitFile(t, ctx, dir, "receiver.empty-connected")
			awaitFile(t, ctx, dir, "empty.empty-connected")
			on := mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: a.Account.Id, RootPath: repo, GlobalP2P: pb.RpcAccount_GlobalP2PEnabled})
			require.Equal(t, pb.RpcAccountSelectResponseError_NULL, on.GetError().GetCode(), on.GetError().GetDescription())
		}
		if priority {
			awaitFile(t, ctx, dir, "matrix-start")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "donor-path-observed"), nil, 0600))
			awaitFile(t, ctx, dir, "done")
			stopAccount()
			return
		}
		stage("receiving device edit and upload")
		if reconnect {
			awaitFile(t, ctx, dir, "receiver-warm")
			off := mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: state.Account, RootPath: repo, GlobalP2P: pb.RpcAccount_GlobalP2PDisabled})
			require.Equal(t, pb.RpcAccountSelectResponseError_NULL, off.GetError().GetCode(), off.GetError().GetDescription())
			checkDownload(t, ctx, mw, state.Space, state.File, attachment)
			set := mw.ObjectSetDetails(ctx, &pb.RpcObjectSetDetailsRequest{ContextId: state.File, Details: []*model.Detail{{Key: "name", Value: domain.String("offline donor name").ToProto()}}})
			require.Equal(t, pb.RpcObjectSetDetailsResponseError_NULL, set.GetError().GetCode(), set.GetError().GetDescription())
			require.NoError(t, os.WriteFile(filepath.Join(dir, "donor-offline"), nil, 0600))
			awaitFile(t, ctx, dir, "reverse.id")
			on := mw.AccountSelect(ctx, &pb.RpcAccountSelectRequest{Id: state.Account, RootPath: repo, GlobalP2P: pb.RpcAccount_GlobalP2PEnabled})
			require.Equal(t, pb.RpcAccountSelectResponseError_NULL, on.GetError().GetCode(), on.GetError().GetDescription())
			network(model.DeviceNetworkType_WIFI)
		}
		reverse := awaitFile(t, ctx, dir, "reverse.id")
		if sc.emptyFirst {
			routes := app.MustComponent[*peerstore.AccountRoutes](mw.GetApp())
			require.Eventually(t, func() bool { return len(routes.All()) == 1 }, 30*time.Second, 100*time.Millisecond)
		}
		checkDownload(t, ctx, mw, state.Space, string(reverse), responseAttachment)
		require.Eventually(t, func() bool {
			open := mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: state.Space, ObjectId: state.File})
			for _, d := range open.GetObjectView().GetDetails() {
				if d.Id == state.File && d.Details.GetFields()["description"].GetStringValue() == "edited on receiver" {
					return true
				}
			}
			return false
		}, 30*time.Second, 200*time.Millisecond)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "reverse-complete"), nil, 0600))
		awaitFile(t, ctx, dir, "done")
	} else {
		data, err := os.ReadFile(filepath.Join(dir, "seed.json"))
		require.NoError(t, err)
		var state seed
		require.NoError(t, json.Unmarshal(data, &state))
		stage("WalletRecover")
		w := mw.WalletRecover(ctx, &pb.RpcWalletRecoverRequest{RootPath: repo, Mnemonic: state.Mnemonic})
		require.Equal(t, pb.RpcWalletRecoverResponseError_NULL, w.GetError().GetCode())
		stage("AccountSelect")
		sel := &pb.RpcAccountSelectRequest{Id: state.Account, RootPath: repo, NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: netPath, GlobalP2P: pb.RpcAccount_GlobalP2PEnabled, DisableLocalNetworkSync: true}
		if priority || sc.liveNode || sc.joinedLAN {
			sel.DisableLocalNetworkSync = false
		}
		if localOnly {
			sel.NetworkMode = pb.RpcAccount_LocalOnly
			sel.DisableLocalNetworkSync = false
			sel.NetworkCustomConfigFilePath = ""
		}
		a := mw.AccountSelect(ctx, sel)
		require.Equal(t, pb.RpcAccountSelectResponseError_NULL, a.GetError().GetCode(), a.GetError().GetDescription())
		require.Equal(t, state.Account, a.Account.Id)
		if role == "empty" {
			awaitFile(t, ctx, dir, "original-restored")
			stopAccount()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "empty-stopped"), nil, 0600))
			return
		}
		if !localOnly && !priority && !sc.liveNode {
			stage("waiting for recovered SpaceView")
			require.Eventually(t, func() bool {
				snapshot := mw.AccountRecoveryState(ctx, &pb.RpcAccountRecoveryStateRequest{}).GetSnapshot()
				for _, view := range snapshot.GetSpaces() {
					if view.GetSpaceId() == state.Space && view.GetSpaceViewId() != "" {
						return true
					}
				}
				return false
			}, 30*time.Second, 100*time.Millisecond)
		}
		stage("ObjectOpen and FileDownload")
		if sc.autoDownload {
			stage("uncached gateway and API reads")
			checkPublicReadFiles(t, ctx, mw, state.Space, dir)
			stage("cancel stalled FileDownload")
			open := mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: state.Space, ObjectId: state.File})
			require.Equal(t, pb.RpcObjectOpenResponseError_NULL, open.GetError().GetCode())
			gate := filepath.Join(dir, "hold-file-read")
			require.NoError(t, os.WriteFile(gate, nil, 0600))
			call, cancel := context.WithCancel(ctx)
			finished := make(chan *pb.RpcFileDownloadResponse, 1)
			go func() { finished <- mw.FileDownload(call, &pb.RpcFileDownloadRequest{ObjectId: state.File}) }()
			awaitFile(t, ctx, dir, "file-read-started")
			cancel()
			select {
			case result := <-finished:
				require.NotEqual(t, pb.RpcFileDownloadResponseError_NULL, result.GetError().GetCode())
			case <-time.After(3 * time.Second):
				t.Fatal("public FileDownload did not return after cancellation")
			}
			require.NoError(t, os.Remove(gate))
			stage("automatic unbacked attachment download")
			network(model.DeviceNetworkType_CELLULAR)
			limit := mw.FileAutoDownloadSetLimit(ctx, &pb.RpcFileAutoDownloadSetLimitRequest{SizeLimitMebibytes: 1})
			require.Equal(t, pb.RpcFileAutoDownloadSetLimitResponseError_NULL, limit.GetError().GetCode())
			on := mw.FileSetAutoDownload(ctx, &pb.RpcFileSetAutoDownloadRequest{Enabled: true, WifiOnly: true})
			require.Equal(t, pb.RpcFileSetAutoDownloadResponseError_NULL, on.GetError().GetCode())
			available := func() bool {
				open := mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: state.Space, ObjectId: state.File})
				for _, d := range open.GetObjectView().GetDetails() {
					if d.Id == state.File {
						return d.Details.GetFields()["fileAvailableOffline"].GetBoolValue()
					}
				}
				return false
			}
			require.Never(t, available, 350*time.Millisecond, 50*time.Millisecond)
			network(model.DeviceNetworkType_WIFI)
			require.Never(t, available, 350*time.Millisecond, 50*time.Millisecond)
			limit = mw.FileAutoDownloadSetLimit(ctx, &pb.RpcFileAutoDownloadSetLimitRequest{SizeLimitMebibytes: 2})
			require.Equal(t, pb.RpcFileAutoDownloadSetLimitResponseError_NULL, limit.GetError().GetCode())
			require.Eventually(t, available, 25*time.Second, 100*time.Millisecond)
		}
		checkDownload(t, ctx, mw, state.Space, state.File, attachment)
		if sc == (scenario{}) || localOnly {
			var local, iroh []string
			if localOnly {
				local = []string{state.DonorPeerID}
			} else {
				iroh = []string{state.DonorPeerID}
			}
			require.Eventually(t, func() bool {
				value, ok := peerStatus.Load(state.Space)
				if !ok {
					return false
				}
				status := value.(*pb.EventP2PStatusUpdate)
				return status.Status == pb.EventP2PStatus_Connected && status.DevicesCounter == 1 &&
					slices.Equal(status.LocalDiscoveryPeerIds, local) && slices.Equal(status.IrohPeerIds, iroh)
			}, 10*time.Second, 100*time.Millisecond, "expected the donor's route in the public P2P status event")
		}
		if sc.emptyFirst {
			// All three devices participate through restoration of the original bytes.
			// The reverse Object is new and has only one holder when this leg starts.
			require.NoError(t, os.WriteFile(filepath.Join(dir, "original-restored"), nil, 0600))
			awaitFile(t, ctx, dir, "empty-stopped")
			routes := app.MustComponent[*peerstore.AccountRoutes](mw.GetApp())
			require.Eventually(t, func() bool { return len(routes.All()) == 1 }, 30*time.Second, 100*time.Millisecond)
		}
		if reconnect {
			network(model.DeviceNetworkType_WIFI)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "receiver-warm"), nil, 0600))
			awaitFile(t, ctx, dir, "donor-offline")
			network(model.DeviceNetworkType_CELLULAR)
			checkDownload(t, ctx, mw, state.Space, state.File, attachment)
		}
		if priority {
			stage("measuring sources")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "matrix-start"), nil, 0600))
			measureSources(t, ctx, mw, state, dir, relayOnly && runtime.GOOS == "darwin")
			awaitFile(t, ctx, dir, "donor-path-observed")
			stopAccount()
			return
		}
		if sc.interruptRecovery {
			open := mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: state.Space, ObjectId: state.File})
			require.Equal(t, pb.RpcObjectOpenResponseError_NULL, open.GetError().GetCode())
			var description string
			for _, d := range open.GetObjectView().GetDetails() {
				if d.Id == state.File {
					description = d.Details.GetFields()["description"].GetStringValue()
				}
			}
			digest := sha256.Sum256([]byte(description))
			require.Equal(t, awaitFile(t, ctx, dir, "description.sha256"), digest[:])
		}
		stage("reverse edit and upload")
		set := mw.ObjectSetDetails(ctx, &pb.RpcObjectSetDetailsRequest{ContextId: state.File, Details: []*model.Detail{{Key: "description", Value: domain.String("edited on receiver").ToProto()}}})
		require.Equal(t, pb.RpcObjectSetDetailsResponseError_NULL, set.GetError().GetCode(), set.GetError().GetDescription())
		source := filepath.Join(dir, "reverse.bin")
		require.NoError(t, os.WriteFile(source, responseAttachment, 0600))
		file := mw.FileUpload(ctx, &pb.RpcFileUploadRequest{SpaceId: state.Space, LocalPath: source})
		require.Equal(t, pb.RpcFileUploadResponseError_NULL, file.GetError().GetCode(), file.GetError().GetDescription())
		require.NoError(t, os.WriteFile(filepath.Join(dir, "reverse.id"), []byte(file.ObjectId), 0600))
		if reconnect {
			network(model.DeviceNetworkType_WIFI)
			mw.AppSetDeviceState(ctx, &pb.RpcAppSetDeviceStateRequest{DeviceState: pb.RpcAppSetDeviceStateRequest_FOREGROUND})
		}
		awaitFile(t, ctx, dir, "reverse-complete")
		if reconnect {
			require.Eventually(t, func() bool {
				open := mw.ObjectOpen(ctx, &pb.RpcObjectOpenRequest{SpaceId: state.Space, ObjectId: state.File})
				for _, d := range open.GetObjectView().GetDetails() {
					if d.Id == state.File && d.Details.GetFields()["name"].GetStringValue() == "offline donor name" {
						return true
					}
				}
				return false
			}, 30*time.Second, 100*time.Millisecond)
		}
		if localOnly {
			require.False(t, app.MustComponent[*accountp2p.Service](mw.GetApp()).Enabled())
		} else {
			stage("recovery completion")
			require.Eventually(t, func() bool { return mw.AccountRecoveryState(ctx, &pb.RpcAccountRecoveryStateRequest{}).Snapshot.Done }, 45*time.Second, 100*time.Millisecond)
			ss := mw.AccountRecoveryState(ctx, &pb.RpcAccountRecoveryStateRequest{}).Snapshot
			if sc.interruptRecovery {
				// The first process exited on the account-fetch event. The restarted
				// receiver finishes recovery using the same account directory.
				require.FileExists(t, filepath.Join(dir, "interrupted-account-fetch"))
			} else {
				require.True(t, ss.AccountFetchStarted, "no observed sibling Tech Space pull")
			}
			if !sc.liveNode {
				require.False(t, ss.ViewsConfirmed)
			}
			for _, p := range ss.Peers {
				if !sc.liveNode && !sc.joinedLAN && p.OpenConnections > 0 {
					require.Equal(t, pb.EventAccountRecovery_GlobalPeer, p.Kind, "unexpected route %s %s discovery=%v exchanged=%v nodeTypes=%v", p.Kind, p.Transport, p.DiscoveredLocally, p.Exchanged, p.NodeTypes)
				}
			}
		}
	}
	if !sc.localOnly && !sc.liveNode && !sc.joinedLAN {
		require.Positive(t, served.Load(), "no Heart BlockGet served over the admitted iroh connection")
	}
	stopAccount()
}

func awaitFile(t *testing.T, ctx context.Context, dir, name string) (data []byte) {
	t.Helper()
	for {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil {
			return data
		}
		require.ErrorIs(t, err, os.ErrNotExist)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func checkDownload(t *testing.T, ctx context.Context, mw *core.Middleware, space, id string, want []byte) {
	t.Helper()
	var reason string
	opened := func() bool {
		call, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		open := mw.ObjectOpen(call, &pb.RpcObjectOpenRequest{SpaceId: space, ObjectId: id})
		reason = open.GetError().GetDescription()
		return open.GetError().GetCode() == pb.RpcObjectOpenResponseError_NULL
	}
	// A killed donor may leave a QUIC connection open on its sibling until its
	// idle timeout. Allow the connector's regular 30-second retry to run.
	deadline := time.Now().Add(90 * time.Second)
	for !opened() {
		if ctx.Err() != nil || time.Now().After(deadline) {
			routes := app.MustComponent[*peerstore.AccountRoutes](mw.GetApp())
			proven, _ := routes.Peers(space, false)
			lan := app.MustComponent[peerstore.PeerStore](mw.GetApp()).LocalPeerIds(space)
			t.Fatalf("open replicated Object: %s (global connections=%d, proven for Space=%d, LAN peers=%d)", reason, len(routes.All()), len(proven), len(lan))
		}
		time.Sleep(100 * time.Millisecond)
	}
	file := mw.FileDownload(ctx, &pb.RpcFileDownloadRequest{ObjectId: id})
	require.Equal(t, pb.RpcFileDownloadResponseError_NULL, file.GetError().GetCode(), file.GetError().GetDescription())
	data, err := os.ReadFile(file.LocalPath)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, data), "downloaded bytes differ")
}
