package core

import (
	"context"
	"fmt"
	"slices"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"

	"github.com/anyproto/anytype-heart/core/block/object/idresolver"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/space"
	"github.com/anyproto/anytype-heart/space/spacecore/typeprovider"
)

// entryGate is the entry check of the requests of the user that change a space: a request
// for a space this device makes no changes in is refused in its handler, before it has
// any effect. Nothing the handlers call asks: what has begun is finished.
type entryGate struct {
	grants   syncgrants.Service
	spaces   space.Service
	resolver idresolver.Resolver
	types    typeprovider.SmartBlockTypeProvider
}

// entryGateOf returns the gate of the running account; nil when no account runs (the
// handler answers that itself).
func (mw *Middleware) entryGateOf() *entryGate {
	a := mw.applicationService.GetApp()
	if a == nil {
		return nil
	}
	return &entryGate{
		grants:   syncgrants.FromApp(a),
		spaces:   app.MustComponent[space.Service](a),
		resolver: app.MustComponent[idresolver.Resolver](a),
		types:    app.MustComponent[typeprovider.SmartBlockTypeProvider](a),
	}
}

// idle reports whether a check that is told objects has nothing to do: no account runs,
// or the coordinator refuses the account nothing (a refusal for a space is one for the
// account). The spaces of the objects are then not even resolved.
func (g *entryGate) idle() bool {
	return g == nil || !g.grants.Refused(authproto.Permission_SyncWrite, "")
}

// space asks for one space. Nothing is looked up unless the coordinator refuses the
// account's writes to the space (otherwise no space can be locked, and no request looked
// its space up here before), and never for the spaces that cannot be locked. Only a space
// that is loaded now is asked: the check starts no space and waits for none, and a request
// for a space that is not loaded goes on (best effort).
func (g *entryGate) space(ctx context.Context, spaceId string) error {
	if g == nil {
		return nil
	}
	if !g.grants.Refused(authproto.Permission_SyncWrite, spaceId) {
		return nil
	}
	if spaceId == g.spaces.TechSpaceId() || spaceId == g.spaces.PersonalSpaceId() {
		return nil
	}
	if domain.EntryDecided(ctx, spaceId) {
		// a step of a request of the local API, which was asked at its route and let in
		// as a whole: a refusal that arrives in the middle of it does not stop it halfway
		return nil
	}
	if spc, loaded := g.spaces.GetLoaded(spaceId); loaded {
		if err := spc.WriteGate(); err != nil {
			return fmt.Errorf("change space %s: %w", spaceId, err)
		}
	}
	return nil
}

// objects asks for every space the objects are in, before anything of the request
// begins. An object whose space cannot be told is not asked for: the request fails on it
// where it did before.
func (g *entryGate) objects(ctx context.Context, objectIds ...string) error {
	if g.idle() {
		return nil
	}
	asked := make(map[string]struct{}, 1)
	for _, objectId := range objectIds {
		spaceId, err := g.resolver.ResolveSpaceID(objectId)
		if err != nil {
			continue
		}
		if _, ok := asked[spaceId]; ok {
			continue
		}
		asked[spaceId] = struct{}{}
		if err = g.space(ctx, spaceId); err != nil {
			return fmt.Errorf("object %s: %w", objectId, err)
		}
	}
	return nil
}

// details asks for the store-backed objects (chats) among the objects whose details a
// request changes: their details are merged into their documents before their stores take
// them, so a refusal has to come before the first change. keys are the details the request
// names, nil when it does not name them; a request that names only details that are not
// stored with an object is not asked. The type of an object is read only in a loaded space
// the coordinator refuses the account's writes to, and not for a request its route let in.
func (g *entryGate) details(ctx context.Context, keys []domain.RelationKey, objectIds ...string) error {
	if g == nil || !g.grants.Refused(authproto.Permission_SyncWrite, "") {
		return nil
	}
	synced := keys == nil || slices.ContainsFunc(keys, func(key domain.RelationKey) bool {
		return !slices.Contains(bundle.LocalAndDerivedRelationKeys, key)
	})
	if !synced {
		return nil
	}
	techSpaceId, personalSpaceId := g.spaces.TechSpaceId(), g.spaces.PersonalSpaceId()
	asked := make(map[string]struct{}, 1)
	for _, objectId := range objectIds {
		spaceId, err := g.resolver.ResolveSpaceID(objectId)
		if err != nil {
			continue
		}
		if _, ok := asked[spaceId]; ok {
			continue
		}
		if !g.grants.Refused(authproto.Permission_SyncWrite, spaceId) || spaceId == techSpaceId || spaceId == personalSpaceId ||
			domain.EntryDecided(ctx, spaceId) {
			continue
		}
		// reading a type that is not kept yet opens the space of the object: it is read
		// only for a space that is loaded, and no other is asked anyway
		spc, loaded := g.spaces.GetLoaded(spaceId)
		if !loaded {
			continue
		}
		// the provider answers the type it read also when it could not keep it, with
		// the error of that; without a type it answers one that is not store-backed
		sbType, typeErr := g.types.Type(spaceId, objectId)
		if typeErr != nil {
			log.Debugf("entry check: type of %s: %s", objectId, typeErr)
		}
		if !sbType.IsStoreBacked() {
			continue
		}
		asked[spaceId] = struct{}{}
		if err = spc.WriteGate(); err != nil {
			return fmt.Errorf("object %s: change space %s: %w", objectId, spaceId, err)
		}
	}
	return nil
}

// linkedObject asks for a request that makes an object and puts a link to it into
// another: the space of the object that gets the link, whenever there is one, and the
// space the object is made in, unless it is the same or the object is a date, which is
// not made.
func (g *entryGate) linkedObject(ctx context.Context, req *pb.RpcBlockLinkCreateWithObjectRequest) error {
	makes := req.SpaceId != "" && createsObject(req.ObjectTypeUniqueKey)
	var linkSpaceId string
	if req.ContextId != "" && !g.idle() {
		if spaceId, err := g.resolver.ResolveSpaceID(req.ContextId); err == nil {
			linkSpaceId = spaceId
			if err = g.space(ctx, spaceId); err != nil {
				return fmt.Errorf("object %s: %w", req.ContextId, err)
			}
		}
	}
	if makes && req.SpaceId != linkSpaceId {
		return g.space(ctx, req.SpaceId)
	}
	return nil
}

func (mw *Middleware) spaceWriteGate(ctx context.Context, spaceId string) error {
	return mw.entryGateOf().space(ctx, spaceId)
}

func (mw *Middleware) objectWriteGate(ctx context.Context, objectIds ...string) error {
	return mw.entryGateOf().objects(ctx, objectIds...)
}

func (mw *Middleware) linkedObjectWriteGate(ctx context.Context, req *pb.RpcBlockLinkCreateWithObjectRequest) error {
	return mw.entryGateOf().linkedObject(ctx, req)
}

// detailsWriteGate asks for a request that changes the named details of the objects.
func (mw *Middleware) detailsWriteGate(ctx context.Context, keys []domain.RelationKey, objectIds ...string) error {
	return mw.entryGateOf().details(ctx, keys, objectIds...)
}

// createsObject reports whether a request to create an object of the type makes an object. A
// date is none: the request answers the id and the details of the date, and stores nothing.
func createsObject(objectTypeUniqueKey string) bool {
	typeKey, err := domain.GetTypeKeyFromRawUniqueKey(objectTypeUniqueKey)
	return err != nil || typeKey != bundle.TypeKeyDate
}
