package spacecore

import (
	"errors"
	"fmt"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/streampool"
	"github.com/anyproto/any-sync/net/streampool/streamhandler"
	"go.uber.org/zap"
	"golang.org/x/net/context"
	"storj.io/drpc"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/space/spacecore/peermanager"
	"github.com/anyproto/anytype-heart/space/spacedomain"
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
	// grants is told of the write-denied notices of nodes; nil in tests that
	// build the opener by hand
	grants syncgrants.Service
}

func (s *streamOpener) Init(a *app.App) (err error) {
	s.spaceCore = app.MustComponent[SpaceCoreService](a).(*service)
	s.streamPool = app.MustComponent[streampool.StreamPool](a)
	s.grants = syncgrants.FromApp(a)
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

const (
	// maxSubscriptionSpaces bounds the spaces one subscription message of a
	// LAN peer or a node tags a stream with.
	maxSubscriptionSpaces = 4096
	// maxSubscriptionPayload bounds a subscription message before it is
	// decoded. A message at the cap above is well under it.
	maxSubscriptionPayload = 512 * 1024
)

// deviceLeaseRegistry is the part of the peer manager provider that keeps
// the asks of own devices for head updates.
type deviceLeaseRegistry interface {
	RecordDeviceAsk(peerId string, spaceIds []string)
	WithdrawDeviceAsk(peerId string, spaceIds []string)
}

// passWriteDenied passes the notice of a node to the receipt client, which ignores one
// from a peer that is no node.
func (s *streamOpener) passWriteDenied(peerId string, wd *spacesyncproto.WriteDenied) {
	if s.grants == nil {
		return
	}
	perm := wd.GetPerm()
	if perm == authproto.Permission_PermUnspecified {
		perm = authproto.Permission_SyncWrite
	}
	s.grants.WriteDenied(peerId, perm, wd.GetSpaceId())
}

func (s *streamOpener) HandleMessage(peerCtx context.Context, peerId string, msg drpc.Message) (err error) {
	syncMsg, ok := msg.(*objectmessages.HeadUpdate)
	if !ok {
		err = errUnexpectedMessage
		return
	}
	if wd := syncMsg.WriteDenied(); wd != nil {
		// a node dropped a write of this account: the notice has no space id and no
		// payload of its own, and must not be read as a subscription
		if id, idErr := peer.CtxPeerId(peerCtx); peerId == "" && idErr == nil {
			peerId = id
		}
		s.passWriteDenied(peerId, wd)
		return nil
	}
	if syncMsg.SpaceId() == "" {
		// the size is checked on the raw bytes: decoding allocates for
		// every id the message claims to carry
		if len(syncMsg.Bytes) > maxSubscriptionPayload {
			return fmt.Errorf("subscription message of %d bytes, at most %d are accepted", len(syncMsg.Bytes), maxSubscriptionPayload)
		}
		var msg = &spacesyncproto.SpaceSubscription{}
		if err = msg.UnmarshalVT(syncMsg.Bytes); err != nil {
			return
		}
		if s.spaceCore.isOwnDeviceOverIroh(peerCtx, peerId) {
			s.handleDeviceLease(peerId, msg)
			return nil
		}
		// A LAN peer or a node: the stream is tagged with every valid space
		// id of the message, loaded here or not, as it always was. The ids
		// are validated, and the number one message may add is capped. An
		// unsubscribe is not capped: removing cannot grow anything, and a
		// tag that a cut-off list left behind would keep the updates
		// flowing. Its size is bounded by the message's.
		subscribe := msg.Action == spacesyncproto.SpaceSubscriptionAction_Subscribe
		ids := msg.SpaceIds
		if subscribe && len(ids) > maxSubscriptionSpaces {
			ids = ids[:maxSubscriptionSpaces]
		}
		spaceIds := validSpaceIds(ids)
		log.InfoCtx(peerCtx, "got subscription message", zap.Int("spaceIds", len(spaceIds)))
		if len(spaceIds) == 0 {
			return nil
		}
		if subscribe {
			return s.streamPool.AddTagsCtx(peerCtx, spaceIds...)
		}
		return s.streamPool.RemoveTagsCtx(peerCtx, spaceIds...)
	}
	sp, err := s.spaceCore.Pick(peerCtx, syncMsg.SpaceId())
	if err != nil {
		// A message for a space that is not loaded here (closed since the
		// peer learned of it, never opened, or not a space id at all) is
		// dropped. Returning the error would end the stream, which carries
		// every other space of this peer too.
		log.DebugCtx(peerCtx, "drop a message for a space that is not loaded", zap.Error(err))
		return nil
	}
	return sp.HandleMessage(peerCtx, syncMsg)
}

// validSpaceIds keeps the well-formed space ids of a list a peer sent.
func validSpaceIds(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if spacedomain.ValidSpaceId(id) {
			out = append(out, id)
		}
	}
	return out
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
