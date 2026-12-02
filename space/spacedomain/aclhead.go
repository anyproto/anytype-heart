package spacedomain

import "context"

type expectedACLHeadKey struct{}

// WithExpectedACLHead carries the last grant/update observed in the SpaceView
// into the pull that creates or repairs the local Space.
func WithExpectedACLHead(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, expectedACLHeadKey{}, id)
}
func ExpectedACLHead(ctx context.Context) string {
	id, _ := ctx.Value(expectedACLHeadKey{}).(string)
	return id
}
