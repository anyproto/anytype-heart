package nodeclient

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/peer/mock_peer"
	"github.com/anyproto/any-sync/net/pool/mock_pool"
	anynodeclient "github.com/anyproto/any-sync/node/nodeclient"
	"github.com/anyproto/any-sync/node/nodeclient/mock_nodeclient"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
)

const (
	spaceId    = "space1"
	nodePeerId = "treeNode1"
)

var ctx = context.Background()

type fixture struct {
	*nodeClient
	grants *syncgrantstest.Fixture
	pool   *mock_pool.MockService
	conf   *mock_nodeconf.MockService
	inner  *mock_nodeclient.MockNodeClient
	// sent are the requests that reached the node; answer is what it says
	sent   []*spacesyncproto.AclAddRecordRequest
	answer func() (*spacesyncproto.AclAddRecordResponse, error)
}

func newFixture(t *testing.T) *fixture {
	ctrl := gomock.NewController(t)
	fx := &fixture{
		grants: syncgrantstest.New(t),
		pool:   mock_pool.NewMockService(ctrl),
		conf:   mock_nodeconf.NewMockService(ctrl),
		inner:  mock_nodeclient.NewMockNodeClient(ctrl),
	}
	fx.answer = func() (*spacesyncproto.AclAddRecordResponse, error) {
		return &spacesyncproto.AclAddRecordResponse{RecordId: "rec1", Payload: []byte("stored")}, nil
	}
	fx.nodeClient = &nodeClient{
		NodeClient: fx.inner,
		pool:       fx.pool,
		nodeConf:   fx.conf,
		grants:     fx.grants,
		addRecord: func(_ context.Context, _ peer.Peer, req *spacesyncproto.AclAddRecordRequest) (*spacesyncproto.AclAddRecordResponse, error) {
			fx.sent = append(fx.sent, req)
			return fx.answer()
		},
	}
	return fx
}

// expectNode lets the pool give the tree node of the space once.
func (fx *fixture) expectNode(t *testing.T) {
	p := mock_peer.NewMockPeer(gomock.NewController(t))
	p.EXPECT().Id().Return(nodePeerId).AnyTimes()
	fx.conf.EXPECT().NodeIds(spaceId).Return([]string{nodePeerId})
	fx.pool.EXPECT().GetOneOf(gomock.Any(), []string{nodePeerId}).Return(p, nil)
}

func TestNodeClient_AclAddRecord(t *testing.T) {
	rec := &consensusproto.RawRecord{Payload: []byte("record")}
	t.Run("not enforced: the record is sent", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.expectNode(t)

		// when
		got, err := fx.AclAddRecord(ctx, spaceId, rec)

		// then
		require.NoError(t, err)
		want := &consensusproto.RawRecordWithId{Id: "rec1", Payload: []byte("stored")}
		assert.Equal(t, want, got)
		require.Len(t, fx.sent, 1)
		data, err := rec.MarshalVT()
		require.NoError(t, err)
		assert.Equal(t, spaceId, fx.sent[0].SpaceId)
		assert.Equal(t, data, fx.sent[0].Payload)
	})
	t.Run("refused: no connection is made and ErrGrantRequired returns", func(t *testing.T) {
		// given: the pool and the configuration expect no call
		fx := newFixture(t)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)

		// when
		got, err := fx.AclAddRecord(ctx, spaceId, rec)

		// then
		require.ErrorIs(t, err, auth.ErrGrantRequired)
		assert.Nil(t, got)
		assert.Empty(t, fx.sent)
	})
	t.Run("only the file writes are refused: the record is sent", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.grants.SetWritable(authproto.Permission_FileWrite, spaceId, false)
		fx.expectNode(t)

		// when
		_, err := fx.AclAddRecord(ctx, spaceId, rec)

		// then
		require.NoError(t, err)
		assert.Len(t, fx.sent, 1)
	})
	t.Run("the node denies: WriteDenied with its peer id, ErrGrantRequired returns", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.expectNode(t)
		fx.answer = func() (*spacesyncproto.AclAddRecordResponse, error) { return nil, auth.ErrGrantRequired }
		fx.grants.Client.EXPECT().WriteDenied(nodePeerId, authproto.Permission_SyncWrite, spaceId)

		// when
		got, err := fx.AclAddRecord(ctx, spaceId, rec)

		// then
		require.ErrorIs(t, err, auth.ErrGrantRequired)
		assert.Nil(t, got)
	})
	t.Run("another error passes through and is not reported", func(t *testing.T) {
		// given: WriteDenied has no expectation
		fx := newFixture(t)
		fx.expectNode(t)
		nodeErr := errors.New("the node is busy")
		fx.answer = func() (*spacesyncproto.AclAddRecordResponse, error) { return nil, nodeErr }

		// when
		_, err := fx.AclAddRecord(ctx, spaceId, rec)

		// then: the error of the node as it is, as any-sync's client returns it
		assert.Equal(t, nodeErr, err)
	})
	t.Run("no node is reachable: the error of the pool returns", func(t *testing.T) {
		// given
		fx := newFixture(t)
		poolErr := errors.New("no connection")
		fx.conf.EXPECT().NodeIds(spaceId).Return([]string{nodePeerId})
		fx.pool.EXPECT().GetOneOf(gomock.Any(), []string{nodePeerId}).Return(nil, poolErr)

		// when
		_, err := fx.AclAddRecord(ctx, spaceId, rec)

		// then: as it is, text and all
		assert.Equal(t, poolErr, err)
		assert.Empty(t, fx.sent)
	})
}

func TestNodeClient_AclGetRecords(t *testing.T) {
	t.Run("reading the records is never gated", func(t *testing.T) {
		// given
		fx := newFixture(t)
		fx.grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)
		want := []*consensusproto.RawRecordWithId{{Id: "rec1"}}
		fx.inner.EXPECT().AclGetRecords(gomock.Any(), spaceId, "head1").Return(want, nil)

		// when
		got, err := fx.AclGetRecords(ctx, spaceId, "head1")

		// then
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

func TestNodeClient_Name(t *testing.T) {
	// the space ACL client and the joining client look the component up by this name
	assert.Equal(t, anynodeclient.CName, New().Name())
}
