package builder

import (
	"context"
	"errors"
	"testing"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/object/objectcache"
	"github.com/anyproto/anytype-heart/core/syncgrants/syncgrantstest"
	dependencies2 "github.com/anyproto/anytype-heart/space/internal/components/dependencies"
	"github.com/anyproto/anytype-heart/space/internal/components/spacestatus"
	"github.com/anyproto/anytype-heart/space/internal/components/spacestatus/mock_spacestatus"
	"github.com/anyproto/anytype-heart/space/spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/mock_spacecore"
	"github.com/anyproto/anytype-heart/space/spacecore/storage"
)

func TestBuildSpaceAllowsTheSpaceToLoad(t *testing.T) {
	// given: a space offloaded earlier in this run, joined or loaded again now
	spaceCore := mock_spacecore.NewMockSpaceCoreService(t)
	status := mock_spacestatus.NewMockSpaceStatus(t)
	status.EXPECT().SpaceId().Return("space1")
	var calls []string
	spaceCore.EXPECT().AllowLoad("space1").Run(func(string) { calls = append(calls, "allow load") })
	loadErr := errors.New("load stopped by the test")
	spaceCore.EXPECT().Get(mock.Anything, "space1").RunAndReturn(func(context.Context, string) (*spacecore.AnySpace, error) {
		calls = append(calls, "get")
		return nil, loadErr
	})
	b := &spaceBuilder{spaceCore: spaceCore, status: status}

	// when
	_, err := b.BuildSpace(context.Background(), false)

	// then: loading is allowed before the space is loaded
	require.ErrorIs(t, err, loadErr)
	assert.Equal(t, []string{"allow load", "get"}, calls)
}

// part is a component of the builder's app that is never called.
type part struct{ name string }

func (p part) Init(*app.App) error { return nil }
func (p part) Name() string        { return p.name }

type (
	stubStatus struct {
		part
		spacestatus.SpaceStatus
	}
	stubIndexer struct {
		part
		dependencies2.SpaceIndexer
	}
	stubInstaller struct {
		part
		dependencies2.BundledObjectsInstaller
	}
	stubAccount struct {
		part
		accountservice.Service
	}
	stubFactory struct {
		part
		objectcache.ObjectFactory
	}
	stubStorage struct {
		part
		storage.ClientStorage
	}
	stubMigration struct {
		part
		dependencies2.MigrationService
	}
)

func (s stubStatus) Init(a *app.App) error  { return s.part.Init(a) }
func (s stubStatus) Name() string           { return s.part.Name() }
func (s stubIndexer) Init(a *app.App) error { return s.part.Init(a) }
func (s stubIndexer) Name() string          { return s.part.Name() }
func (s stubAccount) Init(a *app.App) error { return s.part.Init(a) }
func (s stubAccount) Name() string          { return s.part.Name() }
func (s stubStorage) Init(a *app.App) error { return s.part.Init(a) }
func (s stubStorage) Name() string          { return s.part.Name() }

// builderApp is an app with everything the builder needs but the grants.
func builderApp(t *testing.T) *app.App {
	spaceCore := mock_spacecore.NewMockSpaceCoreService(t)
	spaceCore.EXPECT().Name().Return(spacecore.CName).Maybe()
	spaceCore.EXPECT().DeriveID(mock.Anything, mock.Anything).Return("personal", nil)
	a := new(app.App)
	a.Register(stubStatus{part: part{"status"}}).
		Register(stubIndexer{part: part{"indexer"}}).
		Register(stubInstaller{part: part{"installer"}}).
		Register(stubAccount{part: part{"account"}}).
		Register(stubFactory{part: part{"factory"}}).
		Register(stubStorage{part: part{"storage"}}).
		Register(stubMigration{part: part{"migration"}}).
		Register(spaceCore)
	return a
}

func TestBuilderGivesTheSpaceItsGrants(t *testing.T) {
	t.Run("the space is built with the grants of the app", func(t *testing.T) {
		// given
		a := builderApp(t)
		grants := syncgrantstest.New(t)
		grants.Register(a)
		grants.SetRefused(authproto.Permission_SyncWrite, "space1", true)
		b := New(nil).(*spaceBuilder)

		// when
		require.NoError(t, b.Init(a))
		deps := b.spaceDeps(&spacecore.AnySpace{})

		// then
		require.NotNil(t, deps.Grants)
		assert.True(t, deps.Grants.Refused(authproto.Permission_SyncWrite, "space1"))
		assert.False(t, deps.Grants.Refused(authproto.Permission_SyncWrite, "space2"))
	})

	t.Run("an app without grants: the space is never refused", func(t *testing.T) {
		// given
		b := New(nil).(*spaceBuilder)

		// when
		require.NoError(t, b.Init(builderApp(t)))
		deps := b.spaceDeps(&spacecore.AnySpace{})

		// then
		require.NotNil(t, deps.Grants)
		assert.False(t, deps.Grants.Refused(authproto.Permission_SyncWrite, "space1"))
	})
}
