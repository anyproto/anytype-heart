package application

import (
	"fmt"

	"github.com/anyproto/any-sync/app"

	"github.com/anyproto/anytype-heart/net/accountp2p"
	"github.com/anyproto/anytype-heart/pb"
)

// SetGlobalP2P turns discovery and sync with this account's other devices
// over the global network on or off for this device. It is persisted and
// applied at once, without a restart.
func (s *Service) SetGlobalP2P(enabled bool) error {
	s.lock.RLock()
	defer s.lock.RUnlock()

	if s.app == nil {
		return ErrApplicationIsNotRunning
	}
	return s.setGlobalP2P(enabled)
}

// setGlobalP2P is SetGlobalP2P for a caller that holds s.lock.
func (s *Service) setGlobalP2P(enabled bool) error {
	if err := app.MustComponent[*accountp2p.Service](s.app).SetEnabled(enabled); err != nil {
		return fmt.Errorf("set global p2p: %w", err)
	}
	return nil
}

// applyGlobalP2PPreference applies the initial value a request for an
// already running account carries.
func (s *Service) applyGlobalP2PPreference(pref pb.RpcAccountGlobalP2PPreference) error {
	switch pref {
	case pb.RpcAccount_GlobalP2PUseSaved:
		return nil
	case pb.RpcAccount_GlobalP2PEnabled:
		return s.setGlobalP2P(true)
	case pb.RpcAccount_GlobalP2PDisabled:
		return s.setGlobalP2P(false)
	}
	return fmt.Errorf("unknown global p2p preference %d", pref)
}
