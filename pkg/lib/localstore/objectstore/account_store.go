package objectstore

import (
	"errors"

	anystore "github.com/anyproto/any-store/v2"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"

	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoreprovider"
)

const (
	accountStatusKey = "account_status"
)

func (s *dsObjectStore) SaveAccountStatus(status *coordinatorproto.SpaceStatusPayload) error {
	return s.accountStatus.Set(s.componentCtx, anystoreprovider.SystemKeys.AccountStatus(), status)
}

func (s *dsObjectStore) GetAccountStatus() (*coordinatorproto.SpaceStatusPayload, error) {
	return s.accountStatus.Get(s.componentCtx, anystoreprovider.SystemKeys.AccountStatus())
}

// SetParticipantGrantFlagSpaces keeps, in the system collection of the account, the mark of
// the grant flags: the spaces on whose own participant record the flag
// (participantWriteGrantRequired) may be set. A space is put into it before its flag is
// set and taken out when its record was read without one: an account that never had a
// flag has no mark, and nobody reads its participant records for the flag. The mark is of
// this device and is never synced.
func (s *dsObjectStore) SetParticipantGrantFlagSpaces(spaceIds []string) error {
	return s.grantFlagSpaces.Set(s.componentCtx, anystoreprovider.SystemKeys.ParticipantGrantFlags(), spaceIds)
}

// ParticipantGrantFlagSpaces returns the spaces of the mark; none when there is no mark.
func (s *dsObjectStore) ParticipantGrantFlagSpaces() ([]string, error) {
	spaceIds, err := s.grantFlagSpaces.Get(s.componentCtx, anystoreprovider.SystemKeys.ParticipantGrantFlags())
	if errors.Is(err, anystore.ErrDocNotFound) {
		return nil, nil
	}
	return spaceIds, err
}
