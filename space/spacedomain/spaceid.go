package spacedomain

import "errors"

// ErrInvalidSpaceId is returned for a space id that is not well-formed.
var ErrInvalidSpaceId = errors.New("invalid space id")

// maxSpaceIdLen bounds a space id: a cid, a dot and a replication key.
const maxSpaceIdLen = 128

// ValidSpaceId reports whether id is a well-formed space id: not empty, not
// longer than a space id gets, and made of the alphabets of a cid and a
// replication key with the dot between them. An id is used as a cache key,
// as a stream tag and as a directory name, so one that comes from a peer is
// validated before any of those.
func ValidSpaceId(id string) bool {
	if id == "" || len(id) > maxSpaceIdLen || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '.':
		default:
			return false
		}
	}
	return true
}
