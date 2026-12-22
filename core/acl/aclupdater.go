package acl

import (
	"context"
	"errors"
	"time"

	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/util/crypto"
	"go.uber.org/zap"

	"github.com/anyproto/anytype-heart/core/acl/retryscheduler"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/subscription"
	"github.com/anyproto/anytype-heart/core/subscription/crossspacesub"
)

// errWaitsForGrant is the result of a job that was not run for a missing write grant. It
// is retried like any failure.
var errWaitsForGrant = errors.New("waits for a write grant")

type participantGetter interface {
	Run(ctx context.Context) error
	Close() error
}

type participantRemover interface {
	ApproveLeave(ctx context.Context, spaceId string, identities []crypto.PubKey) error
	Leave(ctx context.Context, spaceId string) error
}

type MsgType int

const (
	MsgTypeRemoveOther MsgType = iota
	MsgTypeRemoveSelf
)

type Message struct {
	SpaceId  string
	Identity crypto.PubKey
	MsgType  MsgType
}

type aclUpdater struct {
	scheduler         *retryscheduler.RetryScheduler[Message]
	participantGetter participantGetter
	spaceSub          *spaceSubscription
	// canWrite tells whether the nodes take the writes of the account to the space; nil
	// means always
	canWrite func(spaceId string) bool
}

// aclUpdaterDeps is what the updater is built from.
type aclUpdaterDeps struct {
	id          string
	ownIdentity string
	techSpaceId string

	crossSpaceSubService crossspacesub.Service
	subscriptionService  subscription.Service
	remover              participantRemover
	// canWrite tells whether the nodes take the writes of the account to the space; nil
	// means always
	canWrite func(spaceId string) bool

	defaultTimeout time.Duration
	maxTimeout     time.Duration
	requestTimeout time.Duration
}

func newAclUpdater(deps aclUpdaterDeps) (*aclUpdater, error) {
	updater := &aclUpdater{canWrite: deps.canWrite}
	ownIdentity, techSpaceId, remover := deps.ownIdentity, deps.techSpaceId, deps.remover
	scheduler := retryscheduler.NewRetryScheduler[Message](
		func(ctx context.Context, msg Message) error {
			// While the nodes take no writes of the account to the space, the record of
			// the job would be refused: the job is not run and comes back at the pace
			// of a failed one, so it goes through by itself once a grant is there.
			if !updater.writable(msg.SpaceId) {
				return errWaitsForGrant
			}
			ctx, cancel := context.WithTimeout(ctx, deps.requestTimeout)
			defer cancel()
			switch msg.MsgType {
			case MsgTypeRemoveOther:
				return remover.ApproveLeave(ctx, msg.SpaceId, []crypto.PubKey{msg.Identity})
			case MsgTypeRemoveSelf:
				return remover.Leave(ctx, msg.SpaceId)
			default:
				return nil
			}
		},
		func(msg Message, err error) bool {
			switch msg.MsgType {
			case MsgTypeRemoveOther:
				return !errors.Is(err, ErrRequestNotExists)
			case MsgTypeRemoveSelf:
				stopRetryErrors := errors.Is(err, list.ErrPendingRequest) ||
					errors.Is(err, list.ErrIsOwner) ||
					errors.Is(err, list.ErrNoSuchAccount) ||
					errors.Is(err, coordinatorproto.ErrSpaceIsDeleted) ||
					errors.Is(err, coordinatorproto.ErrSpaceNotExists) ||
					errors.Is(err, spacesyncproto.ErrSpaceIsDeleted)
				return !stopRetryErrors
			default:
				return false
			}
		},
		retryscheduler.Config{
			DefaultTimeout: deps.defaultTimeout,
			MaxTimeout:     deps.maxTimeout,
		},
	)
	pubKey, err := crypto.DecodeAccountAddress(ownIdentity)
	if err != nil {
		return nil, err
	}
	participantGetter := newParticipantGetter(
		deps.id,
		ownIdentity,
		deps.crossSpaceSubService,
		func(identity crypto.PubKey, spaceId string) error {
			id := domain.NewParticipantId(spaceId, identity.Account())
			scheduler.Remove(id)
			return nil
		},
		func(identity crypto.PubKey, spaceId string) error {
			id := domain.NewParticipantId(spaceId, identity.Account())
			return scheduler.Schedule(id, Message{
				SpaceId:  spaceId,
				Identity: identity,
				MsgType:  MsgTypeRemoveOther,
			}, 0)
		},
	)

	deleteSpaceSub := newSpaceSubscription(
		deps.subscriptionService,
		ownIdentity,
		techSpaceId,
		func(sub *spaceViewObjectSubscription) {
			sub.Iterate(func(_ string, status spaceViewStatus) bool {
				// keyed per space: Schedule replaces the message behind an
				// existing key, so a shared key would lose all but the last
				// space when several deleted space views arrive in one
				// batch; OnRemoved cancels by the same per-space key
				scheduleId := domain.NewParticipantId(status.spaceId, ownIdentity)
				err := scheduler.Schedule(scheduleId, Message{
					SpaceId:  status.spaceId,
					Identity: pubKey,
					MsgType:  MsgTypeRemoveSelf,
				}, 0)
				if err != nil {
					log.Error("failed to schedule message", zap.Error(err))
				}
				return true
			})
		},
		func(status spaceViewStatus) {
			scheduleId := domain.NewParticipantId(status.spaceId, ownIdentity)
			err := scheduler.Schedule(scheduleId, Message{
				SpaceId:  status.spaceId,
				Identity: pubKey,
				MsgType:  MsgTypeRemoveSelf,
			}, 0)
			if err != nil {
				log.Error("failed to schedule message", zap.Error(err))
			}
		},
		func(_ string, status spaceViewStatus) {
			id := domain.NewParticipantId(status.spaceId, ownIdentity)
			scheduler.Remove(id)
		})

	updater.scheduler = scheduler
	updater.participantGetter = participantGetter
	updater.spaceSub = deleteSpaceSub
	return updater, nil
}

func (aw *aclUpdater) writable(spaceId string) bool {
	return aw.canWrite == nil || aw.canWrite(spaceId)
}

func (aw *aclUpdater) Run(ctx context.Context) error {
	aw.scheduler.Run()
	err := aw.spaceSub.Run()
	if err != nil {
		return err
	}
	return aw.participantGetter.Run(ctx)
}

func (aw *aclUpdater) Close() error {
	if err := aw.participantGetter.Close(); err != nil {
		log.Debug("failed to close participant getter", zap.Error(err))
	}
	aw.spaceSub.Close()
	return aw.scheduler.Close()
}
