package space

import (
	"context"
	"fmt"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/util/crypto"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/loader"
	"github.com/anyproto/anytype-heart/space/spacedomain"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

// for initiator (e.g. from ui avatar, qrcode)
func (s *service) CreateOneToOneSendInbox(ctx context.Context, description *spaceinfo.SpaceDescription) (sp clientspace.Space, err error) {
	if description.OneToOneIdentity == "" {
		return nil, fmt.Errorf("create onetoone: details, OneToOneIdentity is missing")
	}

	bobProfile, err := s.identityService.WaitProfileWithKey(ctx, description.OneToOneIdentity)
	if err != nil {
		return
	}

	description.Name = bobProfile.IdentityProfile.Name
	description.IconImage = bobProfile.IdentityProfile.IconCid
	description.OneToOneInboxSentStatus = spaceinfo.OneToOneInboxSentStatusToSend
	sp, err = s.CreateOneToOne(ctx, description, bobProfile)
	if err != nil {
		err = fmt.Errorf("create onetoone: %w", err)
		return
	}

	err = s.inboxSender.ResendFailedOneToOneInvites(ctx)
	if err != nil {
		log.Error("failed to reschedule onetoone inbox resend", zap.Error(err))
	}

	return sp, nil
}

func (s *service) CreateOneToOne(ctx context.Context, description *spaceinfo.SpaceDescription, bobProfile *model.IdentityProfileWithKey) (sp clientspace.Space, err error) {
	myIdentity := s.accountService.Account().SignKey.GetPublic().Account()
	if description.OneToOneIdentity == myIdentity {
		return nil, fmt.Errorf("can't create OneToOne chat with self")
	}

	bPk, err := crypto.DecodeAccountAddress(bobProfile.IdentityProfile.Identity)
	if err != nil {
		return
	}

	ctx, end, err := s.beginCreate(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	coreSpace, err := s.spaceCore.CreateOneToOneSpace(ctx, bPk)
	if err != nil {
		err = fmt.Errorf("spacecore: create onetoone: %w", err)
		return
	}
	id := coreSpace.Id()
	s.mu.Lock()
	if inFlight, ok := s.oneToOneCreates[id]; ok {
		// the id is derived from the two identities, so a retry or a second
		// request makes the same space: wait for the attempt in flight
		// rather than start a second controller for it
		s.mu.Unlock()
		if s.waitHook != nil {
			s.waitHook(id)
		}
		select {
		case <-inFlight:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return s.Get(ctx, id)
	}
	if s.oneToOneCreates == nil {
		s.oneToOneCreates = map[string]chan struct{}{}
	}
	attempt := make(chan struct{})
	s.oneToOneCreates[id] = attempt
	defer func() {
		s.mu.Lock()
		delete(s.oneToOneCreates, id)
		s.mu.Unlock()
		close(attempt)
	}()
	wait := make(chan struct{})
	s.waiting[id] = controllerWaiter{
		wait: wait,
	}
	s.mu.Unlock()

	participantData := spaceinfo.OneToOneParticipantData{
		Identity:           bobProfile.IdentityProfile.Identity,
		RequestMetadataKey: bobProfile.RequestMetadata,
	}
	ctrl, err := s.factory.CreateOneToOneSpace(ctx, id, description, participantData)
	if err != nil {
		s.failCreate(id, wait, err)
		err = fmt.Errorf("factory: create onetoone: %w", err)
		return nil, err
	}

	load := ctrl.Current().(loader.LoadWaiter)
	if err = s.publishCreated(id, wait, ctrl); err != nil {
		return nil, err
	}
	sp, err = load.WaitLoad(ctx)
	if err != nil {
		err = fmt.Errorf("loader: create onetoone: %w", err)
		return nil, err
	}

	s.updater.UpdateCoordinatorStatus()

	return
}

func (s *service) create(ctx context.Context, description *spaceinfo.SpaceDescription) (sp clientspace.Space, err error) {
	ctx, end, err := s.beginCreate(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	var spaceType = spacedomain.SpaceTypeRegular
	coreSpace, err := s.spaceCore.Create(ctx, spaceType, s.repKey, s.AccountMetadataPayload())
	if err != nil {
		return nil, err
	}
	id := coreSpace.Id()
	s.mu.Lock()
	wait := make(chan struct{})
	s.waiting[id] = controllerWaiter{
		wait: wait,
	}
	s.mu.Unlock()
	ctrl, err := s.factory.CreateShareableSpace(ctx, id, description)
	if err != nil {
		s.failCreate(id, wait, err)
		return nil, err
	}
	load := ctrl.Current().(loader.LoadWaiter)
	if err = s.publishCreated(id, wait, ctrl); err != nil {
		return nil, err
	}
	sp, err = load.WaitLoad(ctx)
	if err != nil {
		return nil, err
	}
	s.updater.UpdateCoordinatorStatus()
	return
}

// beginCreate admits a create. One whose caller has already gone is refused
// before anything is made, and so is one that arrives while the service
// closes; an admitted one is counted, so Close waits for it. The returned
// context also ends when the service closes, so a create waiting on its
// first load cannot hold Close up.
func (s *service) beginCreate(ctx context.Context) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	if s.isClosing.Load() {
		s.mu.Unlock()
		return nil, nil, ErrSpaceIsClosing
	}
	s.creating.Add(1)
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		s.creating.Done()
	}, nil
}

// publishCreated registers the controller the factory started for a new
// space. From here the space exists, whatever its first load does: waiters
// get the controller and wait on the load themselves, and Close closes it.
// A wait that fails or is abandoned is that waiter's error, never the
// space's. (Registering only after the creator's own wait succeeded is what
// let a creator that stopped waiting leave a listed space whose every Get
// failed with "context canceled" until restart.) A create that gets here
// while the service closes closes the controller itself, as Close has
// already taken its list.
func (s *service) publishCreated(id string, wait chan struct{}, ctrl spacecontroller.SpaceController) error {
	s.mu.Lock()
	close(wait)
	if s.isClosing.Load() {
		s.waiting[id] = controllerWaiter{wait: wait, err: ErrSpaceIsClosing}
		s.mu.Unlock()
		if err := ctrl.Close(context.Background()); err != nil {
			log.Error("close the controller of a space created during shutdown", zap.String("spaceId", id), zap.Error(err))
		}
		return ErrSpaceIsClosing
	}
	s.spaceControllers[ctrl.SpaceId()] = ctrl
	s.mu.Unlock()
	return nil
}

// failCreate records that a new space's controller could not be started:
// the factory's error is the space's own.
func (s *service) failCreate(id string, wait chan struct{}, err error) {
	s.mu.Lock()
	close(wait)
	s.waiting[id] = controllerWaiter{wait: wait, err: err}
	s.mu.Unlock()
}
