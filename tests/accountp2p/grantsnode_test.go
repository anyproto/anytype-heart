//go:build integration

package accountp2p_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/ldiff"
	anyauth "github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonfile/fileproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotoerr"
	"github.com/anyproto/any-sync/commonspace/headsync"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/commonspace/object/acl/list/listtest"
	"github.com/anyproto/any-sync/commonspace/object/keyvalue"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peerservice"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc"
	rpcserver "github.com/anyproto/any-sync/net/rpc/server"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/transport/yamux"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/util/crypto"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"
	"storj.io/drpc"
)

// The grants node is one app in the parent process that answers as the
// coordinator, the tree node and the file node of a network, on loopback. It
// checks write grants the way the nodes do (any-sync auth, with the network
// key), keeps what it accepts in memory, and counts what each account tried
// to write, before the check: what it accepted proves nothing about a client
// that must not even try.

const (
	grantsConfId = "grants-test"
	// receiptRetryAfter is what the coordinator answers an account without a
	// grant; the client asks no sooner than every five minutes anyway
	receiptRetryAfter = 300
	// fileLimit is the storage limit the file node reports: uploads are
	// planned against it
	fileLimit = 1 << 30
)

// writeCounts are the writes an account tried, counted where a request
// enters, before the grant check.
type writeCounts struct {
	SpacePush    int
	HeadUpdate   int
	StoreValue   int
	AclAddRecord int
	BlocksBind   int
	BlockPush    int
	// TreeOffer counts full-sync requests that carry heads the node lacks:
	// the node answers those by asking the tree back, so they offer a write
	TreeOffer int
}

// writeAttempts are the write counters of an account and its head-sync
// requests per space. A head-sync request is no write: it shows that a round
// of the space reached the node.
type writeAttempts struct {
	writeCounts
	HeadSync map[string]int
}

// writes returns the counters of writes alone.
func (a writeAttempts) writes() writeCounts { return a.writeCounts }

type nodeTree struct {
	root    *treechangeproto.RawTreeChangeWithId
	heads   []string
	changes []*treechangeproto.RawTreeChangeWithId
}

type treeUpdate struct {
	spaceId  string
	objectId string
	root     *treechangeproto.RawTreeChangeWithId
	heads    []string
	changes  []*treechangeproto.RawTreeChangeWithId
}

type grantsNode struct {
	coordinatorproto.DRPCCoordinatorUnimplementedServer

	enforced bool
	netKey   crypto.PrivKey
	auth     anyauth.AuthService
	pool     pool.Pool
	// network is the network.yml of the node, without the P2P block
	network string

	mu sync.Mutex
	// granted are the accounts that hold a write grant, by account id; issued
	// are those of them a receipt with the grant was issued to
	granted    map[string]bool
	issued     map[string]bool
	attempts   map[string]*writeAttempts
	spaces     map[string]*spacesyncproto.SpacePayload
	aclRecords map[string][]*consensusproto.RawRecordWithId
	trees      map[string]map[string]*nodeTree
	keyValues  map[string]map[string]*spacesyncproto.StoreKeyValue
	// blocks by cid; fileBlocks are the cids bound to a file of a space
	blocks     map[string][]byte
	fileBlocks map[string]map[string]map[string]struct{}
}

func (n *grantsNode) Name() string { return "test.grantsNode" }

func (n *grantsNode) Init(a *app.App) error {
	n.auth = a.MustComponent(anyauth.CName).(anyauth.AuthService)
	n.pool = a.MustComponent(pool.CName).(pool.Pool)
	srv := a.MustComponent(rpcserver.CName).(rpcserver.DRPCServer)
	if err := coordinatorproto.DRPCRegisterCoordinator(srv, n); err != nil {
		return err
	}
	if err := spacesyncproto.DRPCRegisterSpaceSync(srv, &grantsSyncServer{node: n}); err != nil {
		return err
	}
	return fileproto.DRPCRegisterFile(srv, &grantsFileServer{node: n})
}

// accountOf is the account behind a request.
func accountOf(ctx context.Context) string {
	key, err := peer.CtxPubKey(ctx)
	if err != nil {
		return ""
	}
	return key.Account()
}

// attempt counts a write the account behind ctx tried.
func (n *grantsNode) attempt(ctx context.Context, count func(a *writeAttempts)) {
	id := accountOf(ctx)
	n.mu.Lock()
	defer n.mu.Unlock()
	a := n.attempts[id]
	if a == nil {
		a = &writeAttempts{HeadSync: map[string]int{}}
		n.attempts[id] = a
	}
	count(a)
}

func (n *grantsNode) counts(accountId string) writeAttempts {
	n.mu.Lock()
	defer n.mu.Unlock()
	a := n.attempts[accountId]
	if a == nil {
		return writeAttempts{HeadSync: map[string]int{}}
	}
	res := *a
	res.HeadSync = maps.Clone(a.HeadSync)
	return res
}

func (n *grantsNode) grant(accountId string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.granted[accountId] = true
}

func (n *grantsNode) allow(ctx context.Context, spaceId, op string, perm authproto.Permission) bool {
	return n.auth.IsAllow(ctx, anyauth.Action{SpaceId: spaceId, Op: op, Perm: perm})
}

// receiptIssued reports whether a receipt with a write grant was issued to the account.
func (n *grantsNode) receiptIssued(accountId string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.issued[accountId]
}

// presence is what the node holds of a space, an object and a file, whole.
type presence struct{ Space, Object, File bool }

// traces is whether the node holds anything at all of a space: the space
// itself, any tree in it, begun or whole, any block bound in it. "The node
// holds nothing" is asked with this, not with presence: a tree that is only
// its root, or one block of a file, is no presence and still a trace.
type traces struct{ Space, Tree, Block bool }

func (n *grantsNode) tracesOf(spaceId string) traces {
	n.mu.Lock()
	defer n.mu.Unlock()
	res := traces{Space: n.spaces[spaceId] != nil, Tree: len(n.trees[spaceId]) > 0}
	for _, file := range n.fileBlocks[spaceId] {
		res.Block = res.Block || len(file) > 0
	}
	return res
}

// has reports whether the node holds the space, the tree of the object with
// exactly these heads, and every one of these blocks bound to the file: a
// tree that is only begun, or a file some blocks of which arrived, is not held.
func (n *grantsNode) has(req nodeRequest) presence {
	n.mu.Lock()
	defer n.mu.Unlock()
	var res presence
	res.Space = n.spaces[req.Space] != nil
	if tr := n.trees[req.Space][req.Object]; tr != nil && tr.root != nil && len(req.Heads) > 0 {
		want, got := slices.Clone(req.Heads), slices.Clone(tr.heads)
		slices.Sort(want)
		slices.Sort(got)
		res.Object = slices.Equal(want, got)
	}
	bound := n.fileBlocks[req.Space][req.File]
	res.File = len(req.Cids) > 0
	for _, encoded := range req.Cids {
		c, err := cid.Decode(encoded)
		if err != nil {
			res.File = false
			break
		}
		_, isBound := bound[string(c.Bytes())]
		_, stored := n.blocks[string(c.Bytes())]
		res.File = res.File && isBound && stored
	}
	return res
}

// ---- coordinator ----

func (n *grantsNode) GetSyncReceipt(ctx context.Context, _ *coordinatorproto.GetSyncReceiptRequest) (resp *coordinatorproto.GetSyncReceiptResponse, err error) {
	key, err := peer.CtxPubKey(ctx)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	granted := n.granted[key.Account()]
	n.mu.Unlock()
	resp = &coordinatorproto.GetSyncReceiptResponse{Enforced: n.enforced, RetryAfter: receiptRetryAfter}
	if !granted {
		return resp, nil
	}
	defer func() {
		if err == nil {
			n.mu.Lock()
			n.issued[key.Account()] = true
			n.mu.Unlock()
		}
	}()
	now := uint64(time.Now().Unix())
	resp.Receipt, err = anyauth.IssueReceipt(n.netKey, anyauth.ReceiptParams{
		Account:    key,
		IssuedAt:   now,
		ValidUntil: now + 3600,
		Grants: []*authproto.Grant{{
			Perms:      []authproto.Permission{authproto.Permission_SyncWrite, authproto.Permission_FileWrite},
			ValidUntil: now + 3600,
			Scope:      &authproto.Grant_AllSpaces{AllSpaces: true},
		}},
	})
	return resp, err
}

func (n *grantsNode) NetworkConfiguration(context.Context, *coordinatorproto.NetworkConfigurationRequest) (*coordinatorproto.NetworkConfigurationResponse, error) {
	return &coordinatorproto.NetworkConfigurationResponse{ConfigurationId: grantsConfId, NetworkId: n.netKey.GetPublic().Network()}, nil
}

func (n *grantsNode) NotifySubscribe(_ *coordinatorproto.NotifySubscribeRequest, stream coordinatorproto.DRPCCoordinator_NotifySubscribeStream) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (n *grantsNode) InboxFetch(context.Context, *coordinatorproto.InboxFetchRequest) (*coordinatorproto.InboxFetchResponse, error) {
	return &coordinatorproto.InboxFetchResponse{}, nil
}

func (n *grantsNode) DeletionLog(context.Context, *coordinatorproto.DeletionLogRequest) (*coordinatorproto.DeletionLogResponse, error) {
	return &coordinatorproto.DeletionLogResponse{}, nil
}

func (n *grantsNode) SpaceSign(context.Context, *coordinatorproto.SpaceSignRequest) (*coordinatorproto.SpaceSignResponse, error) {
	return &coordinatorproto.SpaceSignResponse{Receipt: &coordinatorproto.SpaceReceiptWithSignature{}}, nil
}

func spaceStatus() *coordinatorproto.SpaceStatusPayload {
	return &coordinatorproto.SpaceStatusPayload{
		Status:      coordinatorproto.SpaceStatus_SpaceStatusCreated,
		Permissions: coordinatorproto.SpacePermissions_SpacePermissionsOwner,
		Limits:      &coordinatorproto.SpaceLimits{ReadMembers: 10, WriteMembers: 10},
	}
}

func (n *grantsNode) SpaceStatusCheck(context.Context, *coordinatorproto.SpaceStatusCheckRequest) (*coordinatorproto.SpaceStatusCheckResponse, error) {
	return &coordinatorproto.SpaceStatusCheckResponse{Payload: spaceStatus()}, nil
}

func (n *grantsNode) SpaceStatusCheckMany(_ context.Context, req *coordinatorproto.SpaceStatusCheckManyRequest) (*coordinatorproto.SpaceStatusCheckManyResponse, error) {
	resp := &coordinatorproto.SpaceStatusCheckManyResponse{AccountLimits: &coordinatorproto.AccountLimits{SharedSpacesLimit: 10}}
	for range req.GetSpaceIds() {
		resp.Payloads = append(resp.Payloads, spaceStatus())
	}
	return resp, nil
}

func (n *grantsNode) SpaceMakeShareable(ctx context.Context, req *coordinatorproto.SpaceMakeShareableRequest) (*coordinatorproto.SpaceMakeShareableResponse, error) {
	if !n.allow(ctx, req.GetSpaceId(), "SpaceMakeShareable", authproto.Permission_SyncWrite) {
		return nil, anyauth.ErrGrantRequired
	}
	return &coordinatorproto.SpaceMakeShareableResponse{}, nil
}

func (n *grantsNode) AclUploadInvite(ctx context.Context, _ *coordinatorproto.AclUploadInviteRequest) (*coordinatorproto.AclUploadInviteResponse, error) {
	if !n.allow(ctx, "", "AclUploadInvite", authproto.Permission_SyncWrite) {
		return nil, anyauth.ErrGrantRequired
	}
	return &coordinatorproto.AclUploadInviteResponse{}, nil
}

// ---- tree node ----

type grantsSyncServer struct {
	spacesyncproto.DRPCSpaceSyncUnimplementedServer
	node *grantsNode
}

// upsertTree merges the changes into the tree. It reports false when they do
// not connect to what the node has: the sender has to be asked for the rest.
func (n *grantsNode) upsertTree(u treeUpdate) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.trees[u.spaceId] == nil {
		n.trees[u.spaceId] = map[string]*nodeTree{}
	}
	tr := n.trees[u.spaceId][u.objectId]
	root := u.root
	var existing []*treechangeproto.RawTreeChangeWithId
	if tr != nil {
		if tr.root != nil {
			root = tr.root
		}
		existing = tr.changes
	}
	merged := slices.Clone(existing)
	have := make(map[string]struct{}, len(existing)+len(u.changes)+1)
	if root != nil {
		have[root.Id] = struct{}{}
	}
	for _, ch := range merged {
		have[ch.Id] = struct{}{}
	}
	if root != nil && len(merged) == 0 {
		merged = append(merged, root)
	}
	for _, ch := range u.changes {
		if ch == nil {
			continue
		}
		if _, exists := have[ch.Id]; !exists {
			merged = append(merged, ch)
			have[ch.Id] = struct{}{}
		}
	}
	parents := make(map[string]struct{}, len(merged))
	for _, ch := range merged {
		if ch == nil || (root != nil && ch.Id == root.Id) {
			continue
		}
		var raw treechangeproto.RawTreeChange
		if err := raw.UnmarshalVT(ch.GetRawChange()); err != nil {
			return false
		}
		var change treechangeproto.TreeChange
		if err := change.UnmarshalVT(raw.GetPayload()); err != nil {
			return false
		}
		for _, parentId := range change.GetTreeHeadIds() {
			if _, ok := have[parentId]; !ok {
				return false
			}
			parents[parentId] = struct{}{}
		}
	}
	for _, head := range u.heads {
		if _, ok := have[head]; !ok {
			return false
		}
	}
	leaves := make([]string, 0, len(u.heads)+1)
	for _, ch := range merged {
		if ch == nil {
			continue
		}
		if _, isParent := parents[ch.Id]; !isParent {
			leaves = append(leaves, ch.Id)
		}
	}
	if tr == nil {
		tr = &nodeTree{}
		n.trees[u.spaceId][u.objectId] = tr
	}
	tr.root = root
	tr.changes = merged
	if len(leaves) > 0 {
		slices.Sort(leaves)
		tr.heads = leaves
	} else if len(u.heads) > 0 {
		tr.heads = slices.Clone(u.heads)
	}
	return true
}

// knowsHeads reports whether the node has the tree with every one of the heads.
func (n *grantsNode) knowsHeads(spaceId, objectId string, heads []string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	tr := n.trees[spaceId][objectId]
	if tr == nil || tr.root == nil {
		return false
	}
	have := map[string]struct{}{tr.root.Id: {}}
	for _, ch := range tr.changes {
		have[ch.Id] = struct{}{}
	}
	for _, head := range heads {
		if _, ok := have[head]; !ok {
			return false
		}
	}
	return true
}

// pullTree asks the peer for the whole tree, as a node does for a tree it is
// offered and lacks.
func (n *grantsNode) pullTree(ctx context.Context, peerId string, u treeUpdate) {
	if peerId == "" {
		return
	}
	p, err := n.pool.Get(ctx, peerId)
	if err != nil {
		return
	}
	request, err := treechangeproto.WrapFullRequest(&treechangeproto.TreeFullSyncRequest{}, u.root).MarshalVT()
	if err != nil {
		return
	}
	_ = p.DoDrpc(ctx, func(conn drpc.Conn) error {
		stream, err := spacesyncproto.NewDRPCSpaceSyncClient(conn).ObjectSyncRequestStream(ctx, &spacesyncproto.ObjectSyncMessage{
			SpaceId:  u.spaceId,
			ObjectId: u.objectId,
			Payload:  request,
		})
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		for {
			msg, err := stream.Recv()
			if err != nil {
				return nil
			}
			var sync treechangeproto.TreeSyncMessage
			if err := sync.UnmarshalVT(msg.GetPayload()); err != nil {
				return err
			}
			if resp := sync.GetContent().GetFullSyncResponse(); resp != nil {
				n.upsertTree(treeUpdate{
					spaceId:  u.spaceId,
					objectId: u.objectId,
					root:     sync.GetRootChange(),
					heads:    resp.GetHeads(),
					changes:  resp.GetChanges(),
				})
			}
		}
	})
}

func (n *grantsNode) aclId(spaceId string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if records := n.aclRecords[spaceId]; len(records) > 0 {
		return records[0].Id
	}
	return ""
}

func (s *grantsSyncServer) SpacePush(ctx context.Context, req *spacesyncproto.SpacePushRequest) (*spacesyncproto.SpacePushResponse, error) {
	n := s.node
	n.attempt(ctx, func(a *writeAttempts) { a.SpacePush++ })
	payload := req.GetPayload()
	spaceId := payload.GetSpaceHeader().GetId()
	if !n.allow(ctx, spaceId, "SpacePush", authproto.Permission_SyncWrite) {
		return nil, anyauth.ErrGrantRequired
	}
	n.mu.Lock()
	n.spaces[spaceId] = payload
	if len(n.aclRecords[spaceId]) == 0 && payload.GetAclPayloadId() != "" {
		n.aclRecords[spaceId] = []*consensusproto.RawRecordWithId{{Id: payload.GetAclPayloadId(), Payload: payload.GetAclPayload()}}
	}
	n.mu.Unlock()
	if settingsId := payload.GetSpaceSettingsPayloadId(); settingsId != "" {
		root := &treechangeproto.RawTreeChangeWithId{Id: settingsId, RawChange: payload.GetSpaceSettingsPayload()}
		n.upsertTree(treeUpdate{
			spaceId:  spaceId,
			objectId: settingsId,
			root:     root,
			heads:    []string{settingsId},
			changes:  []*treechangeproto.RawTreeChangeWithId{root},
		})
	}
	return &spacesyncproto.SpacePushResponse{}, nil
}

func (s *grantsSyncServer) SpacePull(_ context.Context, req *spacesyncproto.SpacePullRequest) (*spacesyncproto.SpacePullResponse, error) {
	n := s.node
	n.mu.Lock()
	defer n.mu.Unlock()
	payload := n.spaces[req.GetId()]
	if payload == nil {
		return nil, spacesyncproto.ErrSpaceMissing
	}
	resp := &spacesyncproto.SpacePullResponse{Payload: payload}
	for _, record := range n.aclRecords[req.GetId()] {
		resp.AclRecords = append(resp.AclRecords, &spacesyncproto.AclRecord{Id: record.Id, AclPayload: record.Payload})
	}
	return resp, nil
}

func (s *grantsSyncServer) ObjectSyncStream(stream spacesyncproto.DRPCSpaceSync_ObjectSyncStreamStream) error {
	n := s.node
	ctx := stream.Context()
	peerId, _ := peer.CtxPeerId(ctx)
	for {
		msg, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if msg.GetSpaceId() == "" || msg.GetObjectId() == "" || len(msg.GetPayload()) == 0 {
			continue
		}
		// the ACL is written through AclAddRecord
		if msg.GetObjectId() == n.aclId(msg.GetSpaceId()) {
			continue
		}
		var sync treechangeproto.TreeSyncMessage
		if err := sync.UnmarshalVT(msg.GetPayload()); err != nil {
			continue
		}
		update := sync.GetContent().GetHeadUpdate()
		if update == nil {
			continue
		}
		n.attempt(ctx, func(a *writeAttempts) { a.HeadUpdate++ })
		if !n.allow(ctx, msg.GetSpaceId(), "ObjectSyncStream", authproto.Permission_SyncWrite) {
			_ = stream.Send(&spacesyncproto.ObjectSyncMessage{
				WriteDenied: &spacesyncproto.WriteDenied{SpaceId: msg.GetSpaceId(), Perm: authproto.Permission_SyncWrite},
			})
			continue
		}
		u := treeUpdate{
			spaceId:  msg.GetSpaceId(),
			objectId: msg.GetObjectId(),
			root:     sync.GetRootChange(),
			heads:    update.GetHeads(),
			changes:  update.GetChanges(),
		}
		if !n.upsertTree(u) {
			n.pullTree(ctx, peerId, u)
		}
	}
}

func (s *grantsSyncServer) ObjectSyncRequestStream(msg *spacesyncproto.ObjectSyncMessage, stream spacesyncproto.DRPCSpaceSync_ObjectSyncRequestStreamStream) error {
	n := s.node
	ctx := stream.Context()
	n.mu.Lock()
	records := slices.Clone(n.aclRecords[msg.GetSpaceId()])
	n.mu.Unlock()
	if len(records) > 0 && msg.GetObjectId() == records[0].Id {
		payload, err := consensusproto.WrapFullResponse(&consensusproto.LogFullSyncResponse{
			Head:    records[len(records)-1].Id,
			Records: records[1:],
		}, records[0]).MarshalVT()
		if err != nil {
			return err
		}
		return stream.Send(&spacesyncproto.ObjectSyncMessage{SpaceId: msg.GetSpaceId(), ObjectId: msg.GetObjectId(), Payload: payload})
	}
	var sync treechangeproto.TreeSyncMessage
	if err := sync.UnmarshalVT(msg.GetPayload()); err != nil {
		return err
	}
	req := sync.GetContent().GetFullSyncRequest()
	if req == nil {
		return treechangeproto.ErrGetTree
	}
	// a request that carries heads the node lacks offers the tree: a node
	// asks it back, if the account may write
	offers := !req.GetProbe() && len(req.GetHeads()) > 0 && sync.GetRootChange() != nil &&
		!n.knowsHeads(msg.GetSpaceId(), msg.GetObjectId(), req.GetHeads())
	if offers {
		n.attempt(ctx, func(a *writeAttempts) { a.TreeOffer++ })
		if n.allow(ctx, msg.GetSpaceId(), "ObjectSyncRequestStream", authproto.Permission_SyncWrite) {
			peerId, _ := peer.CtxPeerId(ctx)
			n.pullTree(ctx, peerId, treeUpdate{spaceId: msg.GetSpaceId(), objectId: msg.GetObjectId(), root: sync.GetRootChange()})
		}
	}
	n.mu.Lock()
	var tr *nodeTree
	if stored := n.trees[msg.GetSpaceId()][msg.GetObjectId()]; stored != nil {
		tr = &nodeTree{root: stored.root, heads: slices.Clone(stored.heads), changes: slices.Clone(stored.changes)}
	}
	n.mu.Unlock()
	if tr == nil || tr.root == nil {
		return treechangeproto.ErrGetTree
	}
	resp := &treechangeproto.TreeFullSyncResponse{Heads: tr.heads, SnapshotPath: []string{tr.root.Id}}
	if !req.GetProbe() {
		resp.Changes = tr.changes
	}
	payload, err := treechangeproto.WrapFullResponse(resp, tr.root).MarshalVT()
	if err != nil {
		return err
	}
	return stream.Send(&spacesyncproto.ObjectSyncMessage{SpaceId: msg.GetSpaceId(), ObjectId: msg.GetObjectId(), Payload: payload})
}

func (s *grantsSyncServer) HeadSync(ctx context.Context, req *spacesyncproto.HeadSyncRequest) (*spacesyncproto.HeadSyncResponse, error) {
	n := s.node
	n.attempt(ctx, func(a *writeAttempts) { a.HeadSync[req.GetSpaceId()]++ })
	hasher := ldiff.NewHasher()
	defer ldiff.ReleaseHasher(hasher)

	n.mu.Lock()
	payload := n.spaces[req.GetSpaceId()]
	records := slices.Clone(n.aclRecords[req.GetSpaceId()])
	var elements []ldiff.Element
	for objectId, tr := range n.trees[req.GetSpaceId()] {
		// a tree that is only its root is not in the diff of a client either
		if len(tr.heads) == 0 || (len(tr.heads) == 1 && tr.heads[0] == objectId) {
			continue
		}
		sorted := slices.Clone(tr.heads)
		slices.Sort(sorted)
		elements = append(elements, ldiff.Element{Id: objectId, Head: hasher.HashId(strings.Join(sorted, ""))})
	}
	n.mu.Unlock()
	if payload == nil {
		return nil, spacesyncproto.ErrSpaceMissing
	}
	diff := ldiff.New(32, 256)
	for _, element := range elements {
		diff.Set(element)
	}
	if len(records) > 0 {
		diff.Set(ldiff.Element{Id: records[0].Id, Head: hasher.HashId(records[len(records)-1].Id)})
	}
	return headsync.HandleRangeRequest(ctx, diff, req)
}

func (s *grantsSyncServer) StoreDiff(ctx context.Context, req *spacesyncproto.StoreDiffRequest) (*spacesyncproto.StoreDiffResponse, error) {
	return keyvalue.HandleRangeRequest(ctx, ldiff.New(32, 256), req)
}

// StoreElements reads until the empty terminator, answers with the values
// asked for and a terminator. The client closes its side only after that.
func (s *grantsSyncServer) StoreElements(stream spacesyncproto.DRPCSpaceSync_StoreElementsStream) error {
	n := s.node
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	spaceId := first.GetSpaceId()
	var asked []string
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if msg.GetKeyPeerId() == "" {
			break
		}
		if msg.GetValue() == nil {
			asked = append(asked, msg.GetKeyPeerId())
			continue
		}
		n.attempt(ctx, func(a *writeAttempts) { a.StoreValue++ })
		if !n.allow(ctx, spaceId, "StoreElements", authproto.Permission_SyncWrite) {
			continue
		}
		n.mu.Lock()
		if n.keyValues[spaceId] == nil {
			n.keyValues[spaceId] = map[string]*spacesyncproto.StoreKeyValue{}
		}
		n.keyValues[spaceId][msg.GetKeyPeerId()] = msg
		n.mu.Unlock()
	}
	for _, id := range asked {
		n.mu.Lock()
		value := n.keyValues[spaceId][id]
		n.mu.Unlock()
		if value == nil {
			continue
		}
		if err := stream.Send(value); err != nil {
			return err
		}
	}
	return stream.Send(&spacesyncproto.StoreKeyValue{})
}

func (s *grantsSyncServer) AclAddRecord(ctx context.Context, req *spacesyncproto.AclAddRecordRequest) (*spacesyncproto.AclAddRecordResponse, error) {
	n := s.node
	n.attempt(ctx, func(a *writeAttempts) { a.AclAddRecord++ })
	if !n.allow(ctx, req.GetSpaceId(), "AclAddRecord", authproto.Permission_SyncWrite) {
		return nil, anyauth.ErrGrantRequired
	}
	var record consensusproto.RawRecord
	if err := record.UnmarshalVT(req.GetPayload()); err != nil {
		return nil, err
	}
	identity, err := n.netKey.GetPublic().Marshall()
	if err != nil {
		return nil, err
	}
	record.AcceptorIdentity = identity
	if record.AcceptorSignature, err = n.netKey.Sign(record.Payload); err != nil {
		return nil, err
	}
	accepted := listtest.WrapAclRecord(&record)
	n.mu.Lock()
	n.aclRecords[req.GetSpaceId()] = append(n.aclRecords[req.GetSpaceId()], accepted)
	n.mu.Unlock()
	return &spacesyncproto.AclAddRecordResponse{RecordId: accepted.Id, Payload: accepted.Payload}, nil
}

func (s *grantsSyncServer) AclGetRecords(_ context.Context, req *spacesyncproto.AclGetRecordsRequest) (*spacesyncproto.AclGetRecordsResponse, error) {
	n := s.node
	n.mu.Lock()
	records := slices.Clone(n.aclRecords[req.GetSpaceId()])
	n.mu.Unlock()
	start := 0
	if head := req.GetAclHead(); head != "" {
		idx := slices.IndexFunc(records, func(r *consensusproto.RawRecordWithId) bool { return r.Id == head })
		start = idx + 1
		if idx < 0 {
			start = len(records)
		}
	}
	out := make([][]byte, 0, len(records)-start)
	for _, record := range records[start:] {
		raw, err := record.MarshalVT()
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return &spacesyncproto.AclGetRecordsResponse{Records: out}, nil
}

// ---- file node (v1) ----

type grantsFileServer struct {
	fileproto.DRPCFileUnimplementedServer
	node *grantsNode
}

// bind binds the cids to the file of the space; the node's lock is held.
func (n *grantsNode) bind(spaceId, fileId string, cids ...[]byte) {
	if n.fileBlocks[spaceId] == nil {
		n.fileBlocks[spaceId] = map[string]map[string]struct{}{}
	}
	if n.fileBlocks[spaceId][fileId] == nil {
		n.fileBlocks[spaceId][fileId] = map[string]struct{}{}
	}
	for _, c := range cids {
		n.fileBlocks[spaceId][fileId][string(c)] = struct{}{}
	}
}

// spaceUsage returns the cids bound in the space and their bytes; the node's
// lock is held.
func (n *grantsNode) spaceUsage(spaceId string) (cids map[string]struct{}, bytes uint64) {
	cids = map[string]struct{}{}
	for _, file := range n.fileBlocks[spaceId] {
		for c := range file {
			if _, counted := cids[c]; !counted {
				cids[c] = struct{}{}
				bytes += uint64(len(n.blocks[c]))
			}
		}
	}
	return cids, bytes
}

func (s *grantsFileServer) Check(context.Context, *fileproto.CheckRequest) (*fileproto.CheckResponse, error) {
	return &fileproto.CheckResponse{AllowWrite: true}, nil
}

func (s *grantsFileServer) BlockGet(_ context.Context, req *fileproto.BlockGetRequest) (*fileproto.BlockGetResponse, error) {
	n := s.node
	n.mu.Lock()
	defer n.mu.Unlock()
	data, ok := n.blocks[string(req.GetCid())]
	if !ok {
		return nil, fileprotoerr.ErrCIDNotFound
	}
	return &fileproto.BlockGetResponse{Cid: req.GetCid(), Data: data}, nil
}

func (s *grantsFileServer) BlockPush(ctx context.Context, req *fileproto.BlockPushRequest) (*fileproto.Ok, error) {
	n := s.node
	n.attempt(ctx, func(a *writeAttempts) { a.BlockPush++ })
	if !n.allow(ctx, req.GetSpaceId(), "BlockPush", authproto.Permission_FileWrite) {
		return nil, anyauth.ErrGrantRequired
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.blocks[string(req.GetCid())] = req.GetData()
	n.bind(req.GetSpaceId(), req.GetFileId(), req.GetCid())
	return &fileproto.Ok{}, nil
}

func (s *grantsFileServer) BlockPushMany(ctx context.Context, req *fileproto.BlockPushManyRequest) (*fileproto.Ok, error) {
	n := s.node
	n.attempt(ctx, func(a *writeAttempts) { a.BlockPush++ })
	for _, file := range req.GetFileBlocks() {
		if !n.allow(ctx, file.GetSpaceId(), "BlockPushMany", authproto.Permission_FileWrite) {
			return nil, anyauth.ErrGrantRequired
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, file := range req.GetFileBlocks() {
		for _, block := range file.GetBlocks() {
			n.blocks[string(block.GetCid())] = block.GetData()
			n.bind(file.GetSpaceId(), file.GetFileId(), block.GetCid())
		}
	}
	return &fileproto.Ok{}, nil
}

func (s *grantsFileServer) BlocksCheck(_ context.Context, req *fileproto.BlocksCheckRequest) (*fileproto.BlocksCheckResponse, error) {
	n := s.node
	n.mu.Lock()
	defer n.mu.Unlock()
	bound, _ := n.spaceUsage(req.GetSpaceId())
	resp := &fileproto.BlocksCheckResponse{}
	for _, c := range req.GetCids() {
		status := fileproto.AvailabilityStatus_NotExists
		if _, ok := n.blocks[string(c)]; ok {
			status = fileproto.AvailabilityStatus_Exists
		}
		if _, ok := bound[string(c)]; ok {
			status = fileproto.AvailabilityStatus_ExistsInSpace
		}
		resp.BlocksAvailability = append(resp.BlocksAvailability, &fileproto.BlockAvailability{Cid: c, Status: status})
	}
	return resp, nil
}

func (s *grantsFileServer) BlocksBind(ctx context.Context, req *fileproto.BlocksBindRequest) (*fileproto.Ok, error) {
	n := s.node
	n.attempt(ctx, func(a *writeAttempts) { a.BlocksBind++ })
	if !n.allow(ctx, req.GetSpaceId(), "BlocksBind", authproto.Permission_FileWrite) {
		return nil, anyauth.ErrGrantRequired
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range req.GetCids() {
		if _, ok := n.blocks[string(c)]; !ok {
			return nil, fileprotoerr.ErrCIDNotFound
		}
	}
	n.bind(req.GetSpaceId(), req.GetFileId(), req.GetCids()...)
	return &fileproto.Ok{}, nil
}

func (s *grantsFileServer) FilesDelete(ctx context.Context, req *fileproto.FilesDeleteRequest) (*fileproto.FilesDeleteResponse, error) {
	n := s.node
	if !n.allow(ctx, req.GetSpaceId(), "FilesDelete", authproto.Permission_FileWrite) {
		return nil, anyauth.ErrGrantRequired
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, fileId := range req.GetFileIds() {
		delete(n.fileBlocks[req.GetSpaceId()], fileId)
	}
	return &fileproto.FilesDeleteResponse{}, nil
}

func (s *grantsFileServer) FilesInfo(_ context.Context, req *fileproto.FilesInfoRequest) (*fileproto.FilesInfoResponse, error) {
	n := s.node
	n.mu.Lock()
	defer n.mu.Unlock()
	resp := &fileproto.FilesInfoResponse{}
	for _, fileId := range req.GetFileIds() {
		info := &fileproto.FileInfo{FileId: fileId}
		for c := range n.fileBlocks[req.GetSpaceId()][fileId] {
			info.CidsCount++
			info.UsageBytes += uint64(len(n.blocks[c]))
		}
		resp.FilesInfo = append(resp.FilesInfo, info)
	}
	return resp, nil
}

func (s *grantsFileServer) FilesGet(req *fileproto.FilesGetRequest, stream fileproto.DRPCFile_FilesGetStream) error {
	n := s.node
	n.mu.Lock()
	var fileIds []string
	for fileId := range n.fileBlocks[req.GetSpaceId()] {
		fileIds = append(fileIds, fileId)
	}
	n.mu.Unlock()
	for _, fileId := range fileIds {
		if err := stream.Send(&fileproto.FilesGetResponse{FileId: fileId}); err != nil {
			return err
		}
	}
	return nil
}

// spaceInfo reports the usage of the space; the node's lock is held.
func (n *grantsNode) spaceInfo(spaceId string) *fileproto.SpaceInfoResponse {
	cids, usage := n.spaceUsage(spaceId)
	return &fileproto.SpaceInfoResponse{
		SpaceId:         spaceId,
		LimitBytes:      fileLimit,
		TotalUsageBytes: usage,
		SpaceUsageBytes: usage,
		CidsCount:       uint64(len(cids)),
		FilesCount:      uint64(len(n.fileBlocks[spaceId])),
	}
}

func (s *grantsFileServer) SpaceInfo(_ context.Context, req *fileproto.SpaceInfoRequest) (*fileproto.SpaceInfoResponse, error) {
	n := s.node
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.spaceInfo(req.GetSpaceId()), nil
}

// AccountInfo reports a limit with room and no usage: the node does not know
// which spaces are an account's, and the uploads of the scenarios are small.
func (s *grantsFileServer) AccountInfo(context.Context, *fileproto.AccountInfoRequest) (*fileproto.AccountInfoResponse, error) {
	return &fileproto.AccountInfoResponse{LimitBytes: fileLimit, AccountLimitBytes: fileLimit}, nil
}

// ---- the app of the node ----

type grantsNodeConfig struct {
	nodeConf nodeconf.Configuration
	auth     anyauth.Config
}

func (c *grantsNodeConfig) Init(*app.App) error                 { return nil }
func (c *grantsNodeConfig) Name() string                        { return "config" }
func (c *grantsNodeConfig) GetNodeConf() nodeconf.Configuration { return c.nodeConf }
func (c *grantsNodeConfig) GetAuth() anyauth.Config             { return c.auth }

func (c *grantsNodeConfig) GetDrpc() rpc.Config {
	return rpc.Config{Stream: rpc.StreamConfig{MaxMsgSizeMb: 256}}
}

func (c *grantsNodeConfig) GetYamux() yamux.Config {
	return yamux.Config{WriteTimeoutSec: 10, DialTimeoutSec: 10}
}

type grantsConfSource struct{}

func (grantsConfSource) Init(*app.App) error { return nil }
func (grantsConfSource) Name() string        { return nodeconf.CNameSource }

func (grantsConfSource) GetLast(context.Context, string) (nodeconf.Configuration, error) {
	return nodeconf.Configuration{}, nodeconf.ErrConfigurationNotFound
}

func (grantsConfSource) IsNetworkNeedsUpdate(context.Context) (bool, error) { return false, nil }

type grantsConfStore struct{}

func (grantsConfStore) Init(*app.App) error { return nil }
func (grantsConfStore) Name() string        { return nodeconf.CNameStore }

func (grantsConfStore) GetLast(context.Context, string) (nodeconf.Configuration, error) {
	return nodeconf.Configuration{}, nodeconf.ErrConfigurationNotFound
}

func (grantsConfStore) SaveLast(context.Context, nodeconf.Configuration) error { return nil }

// startGrantsNode starts the node on loopback. enforced is what both the
// node's own checks and the coordinator's receipt answers say.
func startGrantsNode(t *testing.T, enforced bool) *grantsNode {
	t.Helper()
	netKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	peerKey, _, err := crypto.GenerateRandomEd25519KeyPair()
	require.NoError(t, err)
	// the account of the coordinator is the network key: clients check it
	keys := accountdata.New(peerKey, netKey)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := "yamux://" + listener.Addr().String()

	conf := nodeconf.Configuration{
		Id:           grantsConfId,
		NetworkId:    netKey.GetPublic().Network(),
		CreationTime: time.Now(),
		Nodes: []nodeconf.Node{{
			PeerId:    keys.PeerId,
			Addresses: []string{addr},
			Types:     []nodeconf.NodeType{nodeconf.NodeTypeCoordinator, nodeconf.NodeTypeTree, nodeconf.NodeTypeConsensus, nodeconf.NodeTypeFile},
		}},
	}
	node := &grantsNode{
		enforced:   enforced,
		issued:     map[string]bool{},
		netKey:     netKey,
		granted:    map[string]bool{},
		attempts:   map[string]*writeAttempts{},
		spaces:     map[string]*spacesyncproto.SpacePayload{},
		aclRecords: map[string][]*consensusproto.RawRecordWithId{},
		trees:      map[string]map[string]*nodeTree{},
		keyValues:  map[string]map[string]*spacesyncproto.StoreKeyValue{},
		blocks:     map[string][]byte{},
		fileBlocks: map[string]map[string]map[string]struct{}{},
		network: fmt.Sprintf("id: %s\nnetworkId: %s\nnodes:\n  - peerId: %s\n    types: [coordinator, tree, consensus, file]\n    addresses: [%s]\n",
			grantsConfId, netKey.GetPublic().Network(), keys.PeerId, addr),
	}
	transport := yamux.New()
	a := new(app.App)
	a.Register(&grantsNodeConfig{nodeConf: conf, auth: anyauth.Config{Enforced: enforced}}).
		Register(accounttest.NewWithAcc(keys)).
		Register(grantsConfSource{}).
		Register(grantsConfStore{}).
		Register(nodeconf.New()).
		Register(secureservice.New()).
		Register(rpcserver.New()).
		Register(pool.New()).
		Register(peerservice.New()).
		Register(anyauth.New()).
		Register(node).
		Register(transport)
	require.NoError(t, a.Start(context.Background()))
	transport.AddListener(listener)
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return node
}

// ---- requests of the devices ----

// nodeRequest is what a device asks of the parent, in a file named
// "ask-<role>-<n>"; the answer is the same name with ".json". Every request
// has its own number: a second read of one name would return the first answer.
type nodeRequest struct {
	// Kind is "counts", "grant", "issued", "has" or "traces"
	Kind    string
	Account string
	Space   string
	Object  string
	File    string
	// Heads are the heads of Object and Cids every block of File, as the
	// asking device has them
	Heads []string
	Cids  []string
}

// serveGrants answers the requests of the devices until ctx ends.
func (fx *fixture) serveGrants(ctx context.Context, node *grantsNode) {
	answered := map[string]bool{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
		asks, _ := filepath.Glob(filepath.Join(fx.dir, "ask-*"))
		for _, ask := range asks {
			if answered[ask] || strings.HasSuffix(ask, ".json") || strings.HasSuffix(ask, ".tmp") {
				continue
			}
			data, err := os.ReadFile(ask)
			if err != nil {
				continue
			}
			var req nodeRequest
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			var answer any
			switch req.Kind {
			case "counts":
				answer = node.counts(req.Account)
			case "grant":
				node.grant(req.Account)
				answer = true
			case "issued":
				answer = node.receiptIssued(req.Account)
			case "has":
				answer = node.has(req)
			case "traces":
				answer = node.tracesOf(req.Space)
			default:
				fx.t.Errorf("%s: unknown request kind %q", filepath.Base(ask), req.Kind)
			}
			// a request counts as answered only when its answer is in place: a
			// failed write is reported and tried again
			out, err := json.Marshal(answer)
			if err == nil {
				err = os.WriteFile(ask+".json.tmp", out, 0600)
			}
			if err == nil {
				err = os.Rename(ask+".json.tmp", ask+".json")
			}
			if err != nil {
				if ctx.Err() == nil {
					fx.t.Errorf("answer %s: %v", filepath.Base(ask), err)
				}
				continue
			}
			answered[ask] = true
		}
	}
}

// ask sends the parent a request and waits for its answer.
func (d *device) ask(req nodeRequest, answer any) {
	d.t.Helper()
	d.asked++
	name := fmt.Sprintf("ask-%s-%d", d.role, d.asked)
	d.put(name, req)
	d.await(name+".json", answer)
}

func (d *device) nodeCounts(accountId string) writeAttempts {
	d.t.Helper()
	var res writeAttempts
	d.ask(nodeRequest{Kind: "counts", Account: accountId}, &res)
	return res
}

// nodeTraces asks whether the node holds anything at all of the space.
func (d *device) nodeTraces(spaceId string) traces {
	d.t.Helper()
	var res traces
	d.ask(nodeRequest{Kind: "traces", Space: spaceId}, &res)
	return res
}

// nodeHolds asks whether the node holds the space, the object with the heads
// this device has for it, and every block this device has of the file of the
// file object.
func (d *device) nodeHolds(spaceId, objectId, fileObjectId string) presence {
	d.t.Helper()
	req := nodeRequest{Kind: "has", Space: spaceId, Object: objectId, Heads: d.objectHeads(spaceId, objectId)}
	if fileObjectId != "" {
		req.File = d.syncState(spaceId, fileObjectId).fileId
		req.Cids = d.fileCids(spaceId, req.File)
	}
	var res presence
	d.ask(req, &res)
	return res
}
