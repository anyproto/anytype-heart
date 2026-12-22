package coordinatorclient

/*
AI generated

Name: Coordinator Client Wrapper
Scope: global

## Responsibility
- Wraps any-sync CoordinatorClient with rate limiting for SpaceSign (concurrency=1)
- Triggers DeletionController status update after successful SpaceSign calls
- Sends the calls that share a space only while the nodes take the account's writes to it
*/

import (
	"context"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorclient"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/util/crypto"
	blocks "github.com/ipfs/go-block-format"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/space/deletioncontroller"
)

const CName = coordinatorclient.CName

type coordinatorClient struct {
	limiter chan struct{}
	coordinatorclient.CoordinatorClient
	delController deletioncontroller.DeletionController
	grants        syncgrants.Service
}

func New() coordinatorclient.CoordinatorClient {
	return &coordinatorClient{limiter: make(chan struct{}, 1)}
}

func (c *coordinatorClient) Init(a *app.App) (err error) {
	c.delController = a.MustComponent(deletioncontroller.CName).(deletioncontroller.DeletionController)
	c.grants = syncgrants.FromApp(a)
	c.CoordinatorClient = coordinatorclient.New()
	return c.CoordinatorClient.Init(a)
}

func (c *coordinatorClient) Name() string {
	return CName
}

func (c *coordinatorClient) SpaceSign(ctx context.Context, payload coordinatorclient.SpaceSignPayload) (receipt *coordinatorproto.SpaceReceiptWithSignature, err error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case c.limiter <- struct{}{}:
	}

	res, err := c.CoordinatorClient.SpaceSign(ctx, payload)
	<-c.limiter
	if err != nil {
		return nil, err
	}
	c.delController.UpdateCoordinatorStatus()
	return res, nil
}

// SpaceMakeShareable needs a write grant: see gated.
func (c *coordinatorClient) SpaceMakeShareable(ctx context.Context, spaceId string) error {
	return c.gated(spaceId, func() error {
		return c.CoordinatorClient.SpaceMakeShareable(ctx, spaceId)
	})
}

// AclUploadInvite needs a write grant: see gated.
func (c *coordinatorClient) AclUploadInvite(ctx context.Context, spaceId string, inviteKey crypto.PubKey, block blocks.Block) error {
	return c.gated(spaceId, func() error {
		return c.CoordinatorClient.AclUploadInvite(ctx, spaceId, inviteKey, block)
	})
}

// gated makes a call the coordinator takes only from an account with a write grant. It
// answers auth.ErrGrantRequired without the call while the nodes refuse the account's
// writes to the space. A denial of the coordinator means that the receipt here is
// behind: it is fetched again.
func (c *coordinatorClient) gated(spaceId string, call func() error) error {
	if !c.grants.CanWrite(authproto.Permission_SyncWrite, spaceId) {
		return auth.ErrGrantRequired
	}
	err := call()
	if syncgrants.IsDenied(err) {
		c.grants.CoordinatorDenied(spaceId)
	}
	return err
}
