package fileuploader

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/anytype-heart/core/block/cache/mock_cache"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore/spaceindex"
)

// The entry check of a drop into an object: the space the object is in is asked with the
// object at hand, before the drop starts its process. (A drop into a space is asked by
// the handler of the request.)
func TestService_DropFilesIntoAnObjectOfAGrantLockedSpace(t *testing.T) {
	// given: an object in a locked space, and a service with nothing to start a drop with
	sb := smarttest.New("object1")
	spc := smartblock.NewMockSpace(t)
	spc.EXPECT().WriteGate().Return(syncgrants.ErrWriteGrantRequired).Once()
	sb.SetSpace(spc)
	picker := mock_cache.NewMockObjectGetter(t)
	picker.EXPECT().GetObject(mock.Anything, "object1").Return(sb, nil)
	s := &service{picker: picker}

	// when
	count, err := s.DropFiles(pb.RpcFileDropRequest{ContextId: "object1", LocalFilePaths: []string{"/tmp/file.txt"}})

	// then
	require.ErrorIs(t, err, syncgrants.ErrWriteGrantRequired)
	assert.Zero(t, count)
}

type noIndexes struct{}

func (noIndexes) SpaceIndex(string) spaceindex.Store { return nil }

// While nothing is refused the drop into an object goes past its entry check, also on a
// receipt that ended without a renewal.
func TestService_DropFilesIntoAnObject_NothingRefused(t *testing.T) {
	const spaceId = "space1"
	for state, prepare := range map[string]func(grants *syncgrantstest.Fixture){
		"not enforced": func(*syncgrantstest.Fixture) {},
		"a lapsed receipt": func(grants *syncgrantstest.Fixture) {
			grants.SetWritable(authproto.Permission_SyncWrite, spaceId, false)
		},
	} {
		// given: an object in a member's space, and a path that is not there
		grants := syncgrantstest.New(t)
		prepare(grants)
		sb := smarttest.New("object1")
		spc := smartblock.NewMockSpace(t)
		spc.EXPECT().WriteGate().RunAndReturn(grants.WriteGate(spaceId)).Once()
		sb.SetSpace(spc)
		picker := mock_cache.NewMockObjectGetter(t)
		picker.EXPECT().GetObject(mock.Anything, "object1").Return(sb, nil)
		s := &service{picker: picker, objectStore: noIndexes{}}

		// when
		_, err := s.DropFiles(pb.RpcFileDropRequest{ContextId: "object1", LocalFilePaths: []string{filepath.Join(t.TempDir(), "missing")}})

		// then: the drop got to its files
		require.Error(t, err, state)
		require.NotErrorIs(t, err, syncgrants.ErrWriteGrantRequired, state)
	}
}
