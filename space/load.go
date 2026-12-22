package space

import (
	"context"
	"errors"
	"fmt"

	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"

	"github.com/anyproto/anytype-heart/space/clientspace"
	"github.com/anyproto/anytype-heart/space/internal/spacecontroller"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/loader"
	"github.com/anyproto/anytype-heart/space/internal/spaceprocess/mode"
	"github.com/anyproto/anytype-heart/space/spaceinfo"
)

type controllerWaiter struct {
	wait chan struct{}
	err  error
}

func (s *service) getCtrl(ctx context.Context, spaceId string) (ctrl spacecontroller.SpaceController, err error) {
	// Lazy multi-space loading: build the space now if it was deferred at
	// startup. Idempotent / no-op if already started or in eager mode.
	s.ensureSpaceStarted(spaceId)
	s.mu.Lock()
	if ctrl, ok := s.spaceControllers[spaceId]; ok {
		s.mu.Unlock()
		return ctrl, nil
	}
	if w, ok := s.waiting[spaceId]; ok {
		s.mu.Unlock()
		if s.waitHook != nil {
			s.waitHook(spaceId)
		}
		select {
		case <-w.wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.mu.Lock()
		err := s.waiting[spaceId].err
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
		ctrl := s.spaceControllers[spaceId]
		s.mu.Unlock()
		return ctrl, nil
	}
	s.mu.Unlock()
	return nil, ErrSpaceNotExists
}

// loadedSpace returns the space if it is loaded now. It starts nothing and waits for
// nothing: a space the lazy start has put off stays put off, and a space whose load has
// not ended answers with an error.
func (s *service) loadedSpace(spaceId string) (clientspace.Space, error) {
	s.mu.Lock()
	ctrl, ok := s.spaceControllers[spaceId]
	s.mu.Unlock()
	if !ok {
		return nil, ErrSpaceNotExists
	}
	return nowLoaded(ctrl)
}

func nowLoaded(ctrl spacecontroller.SpaceController) (clientspace.Space, error) {
	// the process of the controller is read once, and only its answer that does not wait
	// is used: WaitLoad takes the lock of the loader, which the loader holds while it
	// writes the status of a space it has loaded. A process that is no loader (joining,
	// offloading, deleting) has no loaded space
	if now, ok := ctrl.Current().(loader.NowLoaded); ok {
		if sp, loaded := now.LoadedNow(); loaded {
			return sp, nil
		}
	}
	return nil, ErrFailedToLoad
}

// IsSpaceReadOnly reports whether the account's role in the space cannot write (a reader,
// a guest); a space that is read-only only for want of a write grant is not. Like
// loadedSpace it starts nothing and waits for nothing: a space that is not loaded now
// answers with an error, and removed tells that this device has no such space any more
// (or has not started it). The tech space, which has no controller, is the account's own.
func (s *service) IsSpaceReadOnly(spaceId string) (readOnly, removed bool, err error) {
	if spaceId == s.techSpaceId {
		return false, false, nil
	}
	s.mu.Lock()
	ctrl, ok := s.spaceControllers[spaceId]
	s.mu.Unlock()
	if !ok {
		return false, true, ErrSpaceNotExists
	}
	sp, err := nowLoaded(ctrl)
	if err != nil {
		return false, ctrl.Mode() == mode.ModeOffloading, err
	}
	return sp.IsReadOnlyByAcl(), false, nil
}

func (s *service) GetLoaded(spaceId string) (clientspace.Space, bool) {
	sp, err := s.loadedSpace(spaceId)
	return sp, err == nil
}

func (s *service) startStatus(ctx context.Context, info spaceinfo.SpacePersistentInfo) (ctrl spacecontroller.SpaceController, err error) {
	s.mu.Lock()
	if ctrl, ok := s.spaceControllers[info.SpaceID]; ok {
		s.mu.Unlock()
		return ctrl, nil
	}
	if w, ok := s.waiting[info.SpaceID]; ok {
		s.mu.Unlock()
		select {
		case <-w.wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.mu.Lock()
		err := s.waiting[info.SpaceID].err
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
		ctrl := s.spaceControllers[info.SpaceID]
		s.mu.Unlock()
		return ctrl, nil
	}
	wait := make(chan struct{})
	s.waiting[info.SpaceID] = controllerWaiter{
		wait: wait,
	}
	s.mu.Unlock()
	if info.SpaceID == s.personalSpaceId {
		ctrl, err = s.factory.NewPersonalSpace(ctx, s.accountMetadataPayload)
	} else if info.EncodedKey == "" {
		ctrl, err = s.factory.NewShareableSpace(ctx, info.SpaceID, info)
	} else {
		ctrl, err = s.factory.NewStreamableSpace(ctx, info.SpaceID, info, s.accountMetadataPayload)
	}
	s.mu.Lock()
	close(wait)
	if err != nil {
		s.waiting[info.SpaceID] = controllerWaiter{
			wait: wait,
			err:  err,
		}
		s.mu.Unlock()
		return nil, err
	}
	s.spaceControllers[info.SpaceID] = ctrl
	s.mu.Unlock()
	return ctrl, nil
}

func (s *service) waitLoad(ctx context.Context, ctrl spacecontroller.SpaceController) (sp clientspace.Space, err error) {
	if ld, ok := ctrl.Current().(loader.LoadWaiter); ok {
		sp, err = ld.WaitLoad(ctx)
		if err != nil {
			err = convertSpaceError(err)
		}
		return
	}
	md := ctrl.Mode()
	err = fmt.Errorf("failed to load space, mode is %d: %w", md, ErrFailedToLoad)
	if md == mode.ModeOffloading {
		err = fmt.Errorf("%w: %w", ErrSpaceOffloaded, err)
	}
	return nil, err
}

// IsRemoved reports whether err from Get means the space is gone from this device: it was deleted,
// left, or the member was removed. Work queued for the space before that has nothing to apply to.
func IsRemoved(err error) bool {
	return errors.Is(err, ErrSpaceOffloaded) || errors.Is(err, ErrSpaceDeleted)
}

func convertSpaceError(err error) error {
	switch {
	case errors.Is(err, spacesyncproto.ErrSpaceIsDeleted):
		return ErrSpaceDeleted
	case errors.Is(err, spacestorage.ErrSpaceStorageMissing):
		return ErrSpaceStorageMissig
	default:
		return err
	}
}
