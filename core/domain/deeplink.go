package domain

import "net/url"

// ObjectDeepLink is the deep link that opens an object in the Anytype app:
// anytype://object?objectId=<id>&spaceId=<space id>, in the parameter order
// the desktop's own links use. Both values are query-encoded, so an id that
// holds &, # or a space cannot change which object the link names. Every
// heart-side builder of this link goes through here.
func ObjectDeepLink(spaceId, objectId string) string {
	return "anytype://object?" + url.Values{"objectId": {objectId}, "spaceId": {spaceId}}.Encode()
}
