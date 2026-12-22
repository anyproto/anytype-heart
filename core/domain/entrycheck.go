package domain

import (
	"context"
	"slices"
)

type entryDecidedKey struct{}

// entryDecided is what a route of the local API decided for a request it let in.
type entryDecided struct {
	// spaceIds are the spaces the route asked about
	spaceIds []string
	// everywhere is set when the account was refused nothing when the request came in:
	// no space was asked about, and none was locked
	everywhere bool
}

// CtxWithEntryDecided marks ctx as the context of a request whose entry was decided for
// the spaces where the request came in: the local API asks once, at its route, whether a
// space takes changes on this device (the space of the route, and the spaces of the
// targets the route names by id), and lets a request in as a whole. What the request goes
// on to call (the handlers of the middleware, which ask the requests of the apps) is then
// not asked again for those spaces, so a refusal that arrives in the middle of a request
// of several steps leaves no half of it.
func CtxWithEntryDecided(ctx context.Context, spaceIds ...string) context.Context {
	return context.WithValue(ctx, entryDecidedKey{}, entryDecided{spaceIds: spaceIds})
}

// CtxWithEntryDecidedEverywhere is CtxWithEntryDecided for a request that came in while
// the account was refused nothing: no space was locked then, wherever its targets are,
// and no id was looked up to learn where they are.
func CtxWithEntryDecidedEverywhere(ctx context.Context) context.Context {
	return context.WithValue(ctx, entryDecidedKey{}, entryDecided{everywhere: true})
}

// EntryDecided reports whether the request of ctx was let into the space at its route.
func EntryDecided(ctx context.Context, spaceId string) bool {
	decided, ok := ctx.Value(entryDecidedKey{}).(entryDecided)
	return ok && (decided.everywhere || slices.Contains(decided.spaceIds, spaceId))
}
