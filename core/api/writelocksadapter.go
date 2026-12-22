package api

import (
	"github.com/anyproto/any-sync/auth/authproto"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	"github.com/anyproto/anytype-heart/core/syncgrants"
)

// spaceWriteLocks is the part of the space service the adapter asks.
type spaceWriteLocks interface {
	WriteGrantRequired(spaceId string) bool
}

// spaceIdResolver tells the space of an object without opening it.
type spaceIdResolver interface {
	ResolveSpaceID(objectId string) (string, error)
}

// writeLocksAdapter implements apicore.SpaceWriteLocks: which spaces take no changes on
// this device until the account has a write grant, by space and by an object in it.
type writeLocksAdapter struct {
	spaces   spaceWriteLocks
	resolver spaceIdResolver
	grants   syncgrants.Service
}

func newWriteLocksAdapter(spaces spaceWriteLocks, resolver spaceIdResolver, grants syncgrants.Service) apicore.SpaceWriteLocks {
	return &writeLocksAdapter{spaces: spaces, resolver: resolver, grants: grants}
}

func (a *writeLocksAdapter) WriteGrantRequired(spaceId string) bool {
	return a.spaces.WriteGrantRequired(spaceId)
}

func (a *writeLocksAdapter) WritesRefused() bool {
	return a.grants.Refused(authproto.Permission_SyncWrite, "")
}

// ObjectWriteGrantRequired looks every id up: whether anything is looked up at all is
// decided once per request by the route that asks (it reads WritesRefused), not here, so
// a receipt that changes in the middle of a request cannot hide a target the route let in.
func (a *writeLocksAdapter) ObjectWriteGrantRequired(objectId string) (spaceId string, required bool) {
	if objectId == "" {
		return "", false
	}
	spaceId, err := a.resolver.ResolveSpaceID(objectId)
	if err != nil {
		return "", false
	}
	return spaceId, a.spaces.WriteGrantRequired(spaceId)
}
