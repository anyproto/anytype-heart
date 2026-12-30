package builtinobjects

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/detailservice/mock_detailservice"
	importer "github.com/anyproto/anytype-heart/core/block/import"
	"github.com/anyproto/anytype-heart/core/block/process"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
)

type fakeImporter struct {
	importer.Importer
	requests []*importer.ImportRequest
}

func (f *fakeImporter) Import(_ context.Context, req *importer.ImportRequest) *importer.ImportResponse {
	f.requests = append(f.requests, req)
	return &importer.ImportResponse{}
}

type fakeProcessService struct {
	process.Service
}

func (fakeProcessService) Add(process.Process) error {
	return nil
}

type fixture struct {
	*builtinObjects
	importer *fakeImporter
}

func newFixture(t *testing.T) *fixture {
	detailsService := mock_detailservice.NewMockService(t)
	detailsService.EXPECT().SetSpaceInfo(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	imp := &fakeImporter{}
	return &fixture{
		builtinObjects: &builtinObjects{
			detailsService: detailsService,
			importer:       imp,
			store:          objectstore.NewStoreFixture(t),
			progress:       fakeProcessService{},
		},
		importer: imp,
	}
}

func TestCreateObjectsForExperience(t *testing.T) {
	for _, tc := range []struct {
		name       string
		isNewSpace bool
		isAi       bool
		want       bool
	}{
		{name: "existing space keeps its workspace", isNewSpace: false, want: false},
		{name: "new space takes the workspace from the archive", isNewSpace: true, want: true},
		{name: "ai experience still imports as a new space", isNewSpace: false, isAi: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newFixture(t)
			path := filepath.Join(t.TempDir(), "experience.zip")
			require.NoError(t, os.WriteFile(path, []byte("not a zip"), 0600))

			// when
			err := fx.CreateObjectsForExperience(context.Background(), "space1", path, "Experience", tc.isNewSpace, tc.isAi)

			// then
			require.NoError(t, err)
			require.Len(t, fx.importer.requests, 1)
			assert.Equal(t, tc.want, fx.importer.requests[0].IsNewSpace)
		})
	}
}
