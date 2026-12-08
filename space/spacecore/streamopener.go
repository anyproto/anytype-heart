package spacecore

import (
	"errors"
	"fmt"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/net/streampool/streamhandler"
	"go.uber.org/zap"
	"golang.org/x/net/context"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/space/spacecore/peermanager"
)

var (
	errUnexpectedMessage = errors.New("unexpected message")
)

func NewStreamOpener() streamhandler.StreamHandler {
	return &streamOpener{}
}

type streamOpener struct {
	spaceCore  *service
	streamPool streampool.StreamPool
}

func (s *streamOpener) Init(a *app.App) (err error) {
	s.spaceCore = app.MustComponent[SpaceCoreService](a).(*service)
	s.streamPool = app.MustComponent[streampool.StreamPool](a)
	return nil
}

func (s *streamOpener) Name() (name string) {
	return streamhandler.CName
}

func (s *streamOpener) OpenStream(ctx context.Context, p peer.Peer) (stream drpc.Stream, tags []string, queueSize int, err error) {
	spaceIds := s.spaceCore.getOpenedSpaceIds()
	if accountp2p.IsIroh(p) {
		// A stream to an own device over iroh opens with no subscription.
		// What such a device pushes is decided by leases: each space's peer
		// manager asks for its head updates while it has no node, on a
		// cadence, and an ask that is not renewed expires (peermanager
		// leases.go). A subscription sent here would be one more ask that
		// nothing renews or withdraws.
		spaceIds = nil
	}
	conn, err := p.AcquireDrpcConn(ctx)
	if err != nil {
		return
	}
	objectStream, err := spacesyncproto.NewDRPCSpaceSyncClient(conn).ObjectSyncStream(ctx)
	if err != nil {
		return
	}
	if len(spaceIds) > 0 {
		var msg = &spacesyncproto.SpaceSubscription{
			SpaceIds: spaceIds,
			Action:   spacesyncproto.SpaceSubscriptionAction_Subscribe,
		}
		payload, merr := msg.MarshalVT()
		if merr != nil {
			err = merr
			return
		}
		if err = objectStream.Send(&spacesyncproto.ObjectSyncMessage{
			Payload: payload,
		}); err != nil {
			return
		}
	}
	return objectStream, nil, 300, nil
}

// maxSubscriptionSpaces bounds the spaces one subscription message of a LAN
// peer or a node names.
const maxSubscriptionSpaces = 4096

// deviceLeaseRegistry is the part of the peer manager provider that keeps
// the asks of own devices for head updates.
type deviceLeaseRegistry interface {
	RecordDeviceAsk(peerId string, spaceIds []string)
	WithdrawDeviceAsk(peerId string, spaceIds []string)
}

func (s *streamOpener) HandleMessage(peerCtx context.Context, peerId string, msg drpc.Message) (err error) {
	syncMsg, ok := msg.(*objectmessages.HeadUpdate)
	if !ok {
		err = errUnexpectedMessage
		return
	}
	if syncMsg.SpaceId() == "" {
		var msg = &spacesyncproto.SpaceSubscription{}
		if err = msg.UnmarshalVT(syncMsg.Bytes); err != nil {
			return
		}
		if s.spaceCore.isOwnDeviceOverIroh(peerCtx, peerId) {
			s.handleDeviceLease(peerId, msg)
			return nil
		}
		if len(msg.SpaceIds) > maxSubscriptionSpaces {
			return fmt.Errorf("subscription names %d spaces, at most %d are accepted", len(msg.SpaceIds), maxSubscriptionSpaces)
		}
		log.InfoCtx(peerCtx, "got subscription message", zap.Int("spaceIds", len(msg.SpaceIds)))
		if msg.Action == spacesyncproto.SpaceSubscriptionAction_Subscribe {
			// Only spaces open here are tagged: a tag is used to push this
			// device's head updates, so one for a space it does not have open
			// is never read, and a peer could otherwise grow a stream's tags
			// without bound. The subscription is renewed after every head
			// sync round, so a space opened later is picked up then.
			return s.streamPool.AddTagsCtx(peerCtx, s.spaceCore.openedOf(msg.SpaceIds)...)
		}
		// every tag asked for goes, also of a space that is closed here by
		// now: it would be live again when the space reopens
		return s.streamPool.RemoveTagsCtx(peerCtx, msg.SpaceIds...)
	}
	sp, err := s.spaceCore.Pick(peerCtx, syncMsg.SpaceId())
	if err != nil {
		return
	}
	return sp.HandleMessage(peerCtx, syncMsg)
}

// handleDeviceLease takes a subscription message of an own device over
// iroh: Subscribe is an ask for the head updates of the spaces, which this
// device honours until it expires, and Unsubscribe withdraws it. The stream
// gets no tags. The ids are remote input: only well-formed ones count, at
// most a fixed number per message, and an ask is recorded only for spaces
// this device holds.
func (s *streamOpener) handleDeviceLease(peerId string, msg *spacesyncproto.SpaceSubscription) {
	registry, ok := s.spaceCore.poolManager.(deviceLeaseRegistry)
	if !ok {
		return
	}
	spaceIds := peermanager.ValidLeaseSpaceIds(msg.SpaceIds)
	if len(spaceIds) == 0 {
		return
	}
	if msg.Action != spacesyncproto.SpaceSubscriptionAction_Subscribe {
		registry.WithdrawDeviceAsk(peerId, spaceIds)
		return
	}
	registry.RecordDeviceAsk(peerId, s.spaceCore.heldOf(spaceIds))
}

func (s *streamOpener) NewReadMessage() drpc.Message {
	return &objectmessages.HeadUpdate{}
}
