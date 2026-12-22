package acl

import (
	"errors"
	"fmt"

	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"

	"github.com/anyproto/anytype-heart/core/inviteservice"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/space"
)

var (
	ErrRequestNotExists     = errors.New("request doesn't exist")
	ErrPersonalSpace        = errors.New("sharing of personal space is forbidden")
	ErrIncorrectPermissions = errors.New("incorrect permissions")
	ErrNoSuchAccount        = errors.New("no such user")
	ErrAclRequestFailed     = errors.New("acl request failed")
	ErrNotShareable         = errors.New("space is not shareable")
	ErrLimitReached         = errors.New("limit reached")
	ErrDifferentNetwork     = errors.New("different network")
	ErrInternal             = errors.New("internal error")
	// ErrGrantRequired answers a request that writes to the space while the nodes take no
	// writes of the account to it
	ErrGrantRequired = errors.New("write grant required")
	// ErrInviteAlreadyShared is returned when an invite that is shared within the space is asked to be
	// held by the owner instead. The workspace's change history has already handed its cid and key to
	// every member, and no amount of clearing details takes that back: the invite has to be revoked
	// and a new one generated.
	ErrInviteAlreadyShared = errors.New("invite is already shared within the space")
)

var passthroughErrors = []error{
	space.ErrSpaceStorageMissig,
	space.ErrSpaceDeleted,
	inviteservice.ErrInviteGet,
	inviteservice.ErrInviteGenerate,
	inviteservice.ErrInviteRemove,
	inviteservice.ErrInviteBadContent,
	inviteservice.ErrInviteNotShareable,
}

func convertErrorOrReturn(err, otherErr error) error {
	if err == nil {
		return nil
	}
	// first: a denial can come inside an error that is passed through
	if denied := grantDenied(err); denied != nil {
		return denied
	}
	for _, passthroughErr := range passthroughErrors {
		if errors.Is(err, passthroughErr) {
			return err
		}
	}
	switch {
	case errors.Is(err, coordinatorproto.ErrSpaceNotExists):
		return wrapError("acl service error", err, space.ErrSpaceNotExists)
	case errors.Is(err, coordinatorproto.ErrSpaceIsDeleted):
		return wrapError("acl service error", err, space.ErrSpaceDeleted)
	case errors.Is(err, coordinatorproto.ErrSpaceLimitReached):
		return wrapError("acl service error", err, ErrLimitReached)
	case errors.Is(err, coordinatorproto.ErrSpaceNotShareable):
		return wrapError("acl service error", err, ErrNotShareable)
	case errors.Is(err, list.ErrNoSuchRecord):
		return wrapError("acl service error", err, ErrRequestNotExists)
	case errors.Is(err, list.ErrNoSuchAccount):
		return wrapError("acl service error", err, ErrNoSuchAccount)
	default:
		return otherErr
	}
}

// grantDenied returns err as ErrGrantRequired when a node or the coordinator has denied
// the write for a missing grant, nil otherwise.
func grantDenied(err error) error {
	if err == nil {
		return nil
	}
	// converted already, on its way through another method of the service
	if errors.Is(err, ErrGrantRequired) {
		return err
	}
	if !syncgrants.IsDenied(err) {
		return nil
	}
	return wrapError("acl service error", err, ErrGrantRequired)
}

func wrapError(msg string, err, typedErr error) error {
	return fmt.Errorf("%s: %w, %w", msg, err, typedErr)
}

func wrapAclErr(err error) error {
	return fmt.Errorf("%w: %w", ErrAclRequestFailed, err)
}

func convertedOrSpaceErr(err error) error {
	return convertedOrInternalError("failed to get space", err)
}

func convertedOrInternalError(msg string, err error) error {
	return convertErrorOrReturn(err, wrapError(msg, err, ErrInternal))
}

func convertedOrAclRequestError(err error) error {
	return convertErrorOrReturn(err, wrapAclErr(err))
}
