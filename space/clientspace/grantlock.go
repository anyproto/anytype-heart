package clientspace

import (
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/util/crypto"

	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/space/spacedomain"
)

// IsReadOnly is true for a role that cannot write and while the space is grant-locked.
func (s *space) IsReadOnly() bool {
	return s.IsReadOnlyByAcl() || s.GrantLocked()
}

func (s *space) IsReadOnlyByAcl() bool {
	acl := s.CommonSpace().Acl()
	acl.RLock()
	defer acl.RUnlock()
	return !acl.AclState().Permissions(s.aclIdentity).CanWrite()
}

// GrantLocked reads the refusal on every call, so the lock lifts the moment the receipt
// gives a grant, and reads it first: while nothing is refused the ACL is not asked.
func (s *space) GrantLocked() bool {
	return s.refused() && s.lockable()
}

func (s *space) WriteGate() error {
	if s.GrantLocked() {
		return syncgrants.ErrWriteGrantRequired
	}
	return nil
}

// refused reports whether the coordinator has clearly refused the sync writes of the
// account to the space. A lapsed receipt and the denial of a node are no refusal.
func (s *space) refused() bool {
	return s.grants != nil && s.grants.Refused(authproto.Permission_SyncWrite, s.Id())
}

// lockable is the ACL half of GrantLocked, with the refusal read once more under the lock
// of the ACL. It is read from the ACL at every question, and
// asked only while the coordinator refuses: no verdict is kept, so no ACL record, told of
// or not, leaves a stale one.
func (s *space) lockable() bool {
	if !s.lockableKind() {
		return false
	}
	acl := s.CommonSpace().Acl()
	if acl == nil {
		// virtual spaces carry no ACL
		return false
	}
	acl.RLock()
	defer acl.RUnlock()
	// the refusal is read again with the role: a grant that arrived since the first read,
	// and a role that changed with it, make no lock that neither state had
	return GrantLockableRole(acl.AclState(), s.aclIdentity) && s.refused()
}

// lockableKind is false for the tech space and the personal space: the account is their
// only member. Checked before the ACL, as readCanManageSpace does.
func (s *space) lockableKind() bool {
	return s.spaceType != spacedomain.SpaceTypeTech && !s.IsPersonal()
}

// GrantLockableRole reports whether the identity is a member who may write and does not own
// the space. In a one-to-one space both members are writers and the owner is a key of
// neither: it is never locked.
func GrantLockableRole(state *list.AclState, identity crypto.PubKey) bool {
	if state.IsOneToOne() {
		return false
	}
	perms := state.Permissions(identity)
	return perms.CanWrite() && !perms.IsOwner()
}
