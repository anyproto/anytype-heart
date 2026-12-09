package space

import (
	"context"

	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/space/clientspace"
)

func (s *service) initMarketplaceSpace(ctx context.Context) error {
	ctrl, err := s.factory.CreateMarketplaceSpace(ctx)
	if err != nil {
		return err
	}
	err = ctrl.Start(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	wait := make(chan struct{})
	close(wait)
	s.waiting[addr.AnytypeMarketplaceWorkspace] = controllerWaiter{
		wait: wait,
	}
	s.spaceControllers[addr.AnytypeMarketplaceWorkspace] = ctrl
	return nil
}

func (s *service) createTechSpace(ctx context.Context) (err error) {
	if s.techSpace, err = s.factory.CreateAndSetTechSpace(ctx); err != nil {
		return err
	}
	close(s.techSpaceReady)
	s.notifyAccountReady()
	return
}

func (s *service) loadTechSpace(ctx context.Context) (err error) {
	if s.techSpace, err = s.factory.LoadAndSetTechSpace(ctx); err != nil {
		return err
	}
	close(s.techSpaceReady)
	// from here on everybody gets the tech space the ordinary way
	s.startingTechSpace.Store(nil)
	s.notifyAccountReady()
	return
}

// notifyAccountReady is the AccountReady producer: it follows every
// close(techSpaceReady) — load, create, and the create-for-old-accounts
// fallback — so the milestone fires exactly once whichever path ran.
func (s *service) notifyAccountReady() {
	if s.recovery != nil {
		s.recovery.OnAccountReady()
	}
	if s.devices != nil {
		// from here on this device may publish itself to its siblings
		s.devices.AccountReady()
	}
}

// SetStartingTechSpace is called by the space factory with the Tech Space of
// a start that waits for its account Object, and with nil when that start
// failed.
func (s *service) SetStartingTechSpace(ts *clientspace.TechSpace) {
	s.startingTechSpace.Store(ts)
}

// StartingTechSpace returns the Tech Space of a start that still waits for
// its account Object, for the sync of that Object only.
//
// Everything else waits for the account to be ready (getTechSpace). The
// account Object cannot: the start waits for its changes, they are applied
// by tree sync, and tree sync finds the tree through the tree manager. If
// that waited for the account to be ready, a device that holds only the
// Object's derived root would wait for itself.
func (s *service) StartingTechSpace(spaceId, objectId string) (clientspace.Space, bool) {
	if spaceId != s.techSpaceId {
		return nil, false
	}
	ts := s.startingTechSpace.Load()
	if ts == nil {
		return nil, false
	}
	accountObjectId, err := ts.AccountObjectId()
	if err != nil || accountObjectId != objectId {
		return nil, false
	}
	return ts, true
}
