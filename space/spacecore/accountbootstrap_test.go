package spacecore

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool/mock_pool"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/space/spacecore/peerstore"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/mock_storage"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

func TestStockPoolResolvesSpaceProofOnExactConnection(t *testing.T) {
	ctrl := gomock.NewController(t)
	base := mock_pool.NewMockService(ctrl)
	routes := peerstore.NewAccountRoutes()
	p := &spacePeerPool{Service: base, space: "space", routes: routes}
	lan := &rpctest.MockPeer{Ctx: t.Context()}
	first := &rpctest.MockPeer{}
	ids := []string{first.Id()}
	base.EXPECT().GetOneOf(gomock.Any(), ids).Return(lan, nil).Times(2)
	routes.Track(first)
	routes.Proof(first, []string{"other"}, "")
	got, err := p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, lan, got)
	routes.Proof(first, []string{"space"}, "")
	got, err = p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, first, got)
	held := context.WithValue(t.Context(), accountObjectRoute{}, peer.Peer(first))
	next := &rpctest.MockPeer{Ctx: context.Background()}
	routes.Track(next)
	got, err = p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, lan, got)
	routes.Proof(next, []string{"space"}, "")
	_, err = p.GetOneOf(held, ids)
	require.ErrorIs(t, err, net.ErrUnableToConnect)
	got, err = p.GetOneOf(t.Context(), ids)
	require.NoError(t, err)
	require.Same(t, next, got)
}

type testTechSpace struct { // Only Id is used by account profile recovery.
	AnySpace
}

func (*testTechSpace) Id() string { return "tech" }

func TestStockAccountProfileAmbiguousMissUsesExistingReplica(t *testing.T) {
	node := mock_nodeconf.NewMockService(gomock.NewController(t))
	s := &AnySpace{Space: &testTechSpace{}, accountCore: &service{nodeConf: node}}
	node.EXPECT().NodeIds("tech").Return([]string{"empty", "owner"}).Times(2)
	var tried []string
	err := s.RecoverAccountObject(t.Context(), treechangeproto.ErrGetTree, func(ctx context.Context) error {
		id, err := peer.CtxPeerId(ctx)
		require.NoError(t, err)
		tried = append(tried, id)
		if id == "owner" {
			return nil
		}
		return treechangeproto.ErrGetTree
	})
	require.NoError(t, err)
	require.Equal(t, []string{"empty", "owner"}, tried)
	err = s.RecoverAccountObject(t.Context(), treechangeproto.ErrGetTree, func(context.Context) error { return treechangeproto.ErrGetTree })
	require.ErrorIs(t, err, treechangeproto.ErrGetTree)
	validation := errors.New("invalid change")
	err = s.RecoverAccountObject(t.Context(), validation, func(context.Context) error { t.Fatal("retried a validation failure"); return nil })
	require.ErrorIs(t, err, validation)
}

func TestStockSpaceGrantRequiresValidRootMembershipAndExpectedHead(t *testing.T) {
	store := mock_storage.NewMockClientStorage(t)
	s := newKeyedService(t, 1, store)
	payload, err := s.deriveStoragePayload(spacedomain.SpaceTypeTech)
	require.NoError(t, err)
	id := payload.SpaceHeaderWithId.Id
	resp := &spacesyncproto.SpacePullResponse{Payload: &spacesyncproto.SpacePayload{
		SpaceHeader: payload.SpaceHeaderWithId, AclPayloadId: payload.AclWithId.Id, AclPayload: payload.AclWithId.Payload,
		SpaceSettingsPayloadId: payload.SpaceSettingsWithId.Id, SpaceSettingsPayload: payload.SpaceSettingsWithId.RawChange,
	}}
	verify := recordverifier.NewValidateFull()
	_, records, err := validateSpaceGrant(t.Context(), id, resp, s.accountKeys, verify, payload.AclWithId.Id)
	require.NoError(t, err)
	require.Empty(t, records)
	_, _, err = validateSpaceGrant(t.Context(), "wrong", resp, s.accountKeys, verify, "")
	require.ErrorIs(t, err, spacestorage.ErrIncorrectSpaceHeader)
	_, _, err = validateSpaceGrant(t.Context(), id, resp, s.accountKeys, verify, "missing-grant")
	require.ErrorIs(t, err, errMissingGrant)
	other := newKeyedService(t, 99, store)
	_, _, err = validateSpaceGrant(t.Context(), id, resp, other.accountKeys, verify, "")
	require.ErrorIs(t, err, list.ErrNoReadKey)
	resp.AclRecords = []*spacesyncproto.AclRecord{{Id: "bad", AclPayload: []byte("malformed")}}
	_, _, err = validateSpaceGrant(t.Context(), id, resp, s.accountKeys, verify, "")
	require.Error(t, err)
}
