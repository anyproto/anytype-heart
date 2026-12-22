// Package nodeclient is the node client of any-sync for heart: it sends an ACL record
// to a tree node only while the nodes take the writes of the account to the space, and
// tells the receipt client which node has refused one.
package nodeclient

import (
	"context"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/pool"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
	"github.com/anyproto/any-sync/node/nodeclient"
	"github.com/anyproto/any-sync/nodeconf"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/syncgrants"
)

const CName = nodeclient.CName

type nodeClient struct {
	// NodeClient reads the records: reads need no grant
	nodeclient.NodeClient
	pool     pool.Service
	nodeConf nodeconf.Service
	grants   syncgrants.Service
	// addRecord sends the request to the peer; the tests answer it themselves
	addRecord func(ctx context.Context, p peer.Peer, req *spacesyncproto.AclAddRecordRequest) (*spacesyncproto.AclAddRecordResponse, error)
}

func New() nodeclient.NodeClient {
	return &nodeClient{NodeClient: nodeclient.New(), addRecord: addRecordOverDrpc}
}

func (c *nodeClient) Init(a *app.App) (err error) {
	c.pool = a.MustComponent(pool.CName).(pool.Service)
	c.nodeConf = a.MustComponent(nodeconf.CName).(nodeconf.Service)
	c.grants = syncgrants.FromApp(a)
	return c.NodeClient.Init(a)
}

func (c *nodeClient) Name() string {
	return CName
}

// AclAddRecord sends the record to a tree node of the space. It answers
// auth.ErrGrantRequired without a call while the nodes refuse the account's writes to
// the space, and when the node denies the record.
func (c *nodeClient) AclAddRecord(ctx context.Context, spaceId string, rec *consensusproto.RawRecord) (*consensusproto.RawRecordWithId, error) {
	if !c.grants.CanWrite(authproto.Permission_SyncWrite, spaceId) {
		return nil, auth.ErrGrantRequired
	}
	data, err := rec.MarshalVT()
	if err != nil {
		return nil, err
	}
	p, err := c.pool.GetOneOf(ctx, c.nodeConf.NodeIds(spaceId))
	if err != nil {
		return nil, err
	}
	resp, err := c.addRecord(ctx, p, &spacesyncproto.AclAddRecordRequest{SpaceId: spaceId, Payload: data})
	if syncgrants.IsDenied(err) {
		c.grants.WriteDenied(p.Id(), authproto.Permission_SyncWrite, spaceId)
		return nil, auth.ErrGrantRequired
	}
	// every other error is the node's, as any-sync's client returns it: the requests
	// answer it to the app as it is
	if err != nil {
		return nil, err
	}
	return &consensusproto.RawRecordWithId{Payload: resp.Payload, Id: resp.RecordId}, nil
}

func addRecordOverDrpc(ctx context.Context, p peer.Peer, req *spacesyncproto.AclAddRecordRequest) (resp *spacesyncproto.AclAddRecordResponse, err error) {
	err = p.DoDrpc(ctx, func(conn drpc.Conn) error {
		var callErr error
		resp, callErr = spacesyncproto.NewDRPCSpaceSyncClient(conn).AclAddRecord(ctx, req)
		return rpcerr.Unwrap(callErr)
	})
	return resp, err
}
