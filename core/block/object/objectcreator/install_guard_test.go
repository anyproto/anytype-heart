package objectcreator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/editor/smartblock"
	"github.com/anyproto/anytype-heart/core/block/editor/smartblock/smarttest"
	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/object/objectcache"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/relationutils"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/addr"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/space/clientspace/mock_clientspace"
)

// These tests pin the install guard (install_guard.go). Without the
// guardBundledInstall call in InstallBundledObjects, or the check in
// createRelation's bundled branch, every "refused" case below writes the
// built-in next to the space's own property.

type installGuardFixture struct {
	*fixture
	creator *service
	market  *mock_clientspace.MockSpace
	// created records every tree the creator wrote, in order
	created []*state.State
}

func newInstallGuardFixture(t *testing.T) *installGuardFixture {
	t.Helper()
	f := &installGuardFixture{fixture: newFixture(t)}
	f.creator = f.service.(*service)
	f.market = mock_clientspace.NewMockSpace(t)
	f.spaceService.EXPECT().Get(mock.Anything, addr.AnytypeMarketplaceWorkspace).Return(f.market, nil).Maybe()
	f.spaceService.EXPECT().Get(mock.Anything, apiKeySpaceId).Return(f.spc, nil).Maybe()
	f.spc.EXPECT().Id().Return(apiKeySpaceId).Maybe()
	f.spc.EXPECT().IsReadOnly().Return(false).Maybe()
	f.spc.EXPECT().DeriveObjectID(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, key domain.UniqueKey) (string, error) { return key.Marshal(), nil }).Maybe()
	f.spc.EXPECT().GetRelationIdByKey(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, key domain.RelationKey) (string, error) { return key.URL(), nil }).Maybe()
	f.spc.EXPECT().GetTypeIdByKey(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, key domain.TypeKey) (string, error) { return key.URL(), nil }).Maybe()
	// the marketplace serves every built-in definition, as it does in the app
	f.market.EXPECT().Do(mock.Anything, mock.Anything).RunAndReturn(func(id string, apply func(smartblock.SmartBlock) error) error {
		var details *domain.Details
		if key, err := bundle.RelationKeyFromID(id); err == nil && bundle.HasRelation(key) {
			details = (&relationutils.Relation{Relation: bundle.MustGetRelation(key)}).ToDetails()
			details.SetString(bundle.RelationKeyId, id)
		} else if typeKey, err := bundle.TypeKeyFromUrl(id); err == nil {
			details = (&relationutils.ObjectType{ObjectType: bundle.MustGetType(typeKey)}).BundledTypeDetails()
		}
		require.NotNil(t, details, "unexpected marketplace object %s", id)
		sb := smarttest.New(id)
		st := sb.NewState()
		st.SetDetails(details)
		require.NoError(t, sb.Apply(st))
		return apply(sb)
	}).Maybe()
	return f
}

// expectWrites lets the creator write trees and records each of them.
// Without it any write fails the test: the mock has no DeriveTreeObject.
func (f *installGuardFixture) expectWrites() {
	f.spc.EXPECT().DeriveTreeObject(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, params objectcache.TreeDerivationParams) (smartblock.SmartBlock, error) {
			id := params.Key.Marshal()
			sb := smarttest.New(id)
			initCtx := params.InitFunc(id)
			f.created = append(f.created, initCtx.State)
			return sb, sb.Init(initCtx)
		})
}

func (f *installGuardFixture) createdRelationKeys() []string {
	var keys []string
	for _, st := range f.created {
		if key := st.Details().GetString(bundle.RelationKeyRelationKey); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

func (f *installGuardFixture) assertNothingWritten(t *testing.T) {
	t.Helper()
	f.spc.AssertNotCalled(t, "DeriveTreeObject", mock.Anything, mock.Anything)
	f.spc.AssertNotCalled(t, "Do", mock.Anything, mock.Anything)
	f.spc.AssertNotCalled(t, "DoCtx", mock.Anything, mock.Anything, mock.Anything)
}

func ownProperty(id, key, slug, name string) objectstore.TestObject {
	obj := relationRecord(id, key, slug)
	obj[bundle.RelationKeyName] = domain.String(name)
	return obj
}

func liveBundledProperty(key domain.RelationKey) objectstore.TestObject {
	obj := relationRecord(key.URL(), key.String(), "")
	obj[bundle.RelationKeySourceObject] = domain.String(key.BundledURL())
	return obj
}

func TestInstallBundledObjects_RefusesHeldProperty(t *testing.T) {
	for _, tc := range []struct {
		name            string
		ownKey, ownSlug string
		install         domain.RelationKey
	}{
		{"own property holds the api key", "68b1c0aa4e1f0d0011223344", "author", bundle.RelationKeyAuthor},
		{"own property holds the derived api key", "68b1c0aa4e1f0d0011223344", "due_date", bundle.RelationKeyDueDate},
		{"own property holds the internal spelling as its api key", "68b1c0aa4e1f0d0011223344", "dueDate", bundle.RelationKeyDueDate},
		{"own property is stored under the derived api key", "due_date", "another_slug", bundle.RelationKeyDueDate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			f := newInstallGuardFixture(t)
			f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
				ownProperty("own", tc.ownKey, tc.ownSlug, "My property"),
			})
			want := &domain.BundledPropertyKeyHeldError{
				Key:        tc.install,
				HolderId:   "own",
				HolderKey:  tc.ownKey,
				HolderName: "My property",
			}

			// when
			ids, objects, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{tc.install.BundledURL()})

			// then
			var got *domain.BundledPropertyKeyHeldError
			require.ErrorAs(t, err, &got)
			assert.Equal(t, want, got)
			assert.Empty(t, ids)
			assert.Empty(t, objects)
			f.assertNothingWritten(t)
		})
	}

	t.Run("the refusal names the holder", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("ownId", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"Author"`)
		assert.Contains(t, err.Error(), "68b1c0aa4e1f0d0011223344")
		assert.Contains(t, err.Error(), "ownId")
	})

	t.Run("one held property refuses the whole batch", func(t *testing.T) {
		// given: genre is free, author is held
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{
			bundle.RelationKeyGenre.BundledURL(),
			bundle.RelationKeyAuthor.BundledURL(),
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, bundle.RelationKeyAuthor, got.Key)
		f.assertNothingWritten(t)
	})

	t.Run("a type whose dependency is held is refused with the rest of the batch", func(t *testing.T) {
		// given: Book brings author; genre comes in the same batch and is free
		f := newInstallGuardFixture(t)
		require.Contains(t, relationKeysOf(bundle.MustGetType(bundle.TypeKeyBook)), bundle.RelationKeyAuthor.String())
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{
			bundle.RelationKeyGenre.BundledURL(),
			bundle.TypeKeyBook.BundledURL(),
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, bundle.RelationKeyAuthor, got.Key)
		assert.Equal(t, "own", got.HolderId)
		f.assertNothingWritten(t)
	})

	t.Run("an uninstalled built-in is not brought back over the holder", func(t *testing.T) {
		// given: the built-in was removed, then the space's own took the key
		f := newInstallGuardFixture(t)
		removed := liveBundledProperty(bundle.RelationKeyAuthor)
		removed[bundle.RelationKeyIsUninstalled] = domain.Bool(true)
		removed[bundle.RelationKeyIsArchived] = domain.Bool(true)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			removed,
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		f.assertNothingWritten(t)
	})
}

func relationKeysOf(t *model.ObjectType) []string {
	keys := make([]string, 0, len(t.RelationLinks))
	for _, link := range t.RelationLinks {
		keys = append(keys, link.Key)
	}
	return keys
}

func TestInstallBundledObjects_AllowedInstalls(t *testing.T) {
	t.Run("a built-in that is already live is an idempotent success", func(t *testing.T) {
		// given: a legacy space where both answer to the key already
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
			liveBundledProperty(bundle.RelationKeyAuthor),
		})

		// when
		ids, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.NoError(t, err)
		assert.Empty(t, ids)
		f.assertNothingWritten(t)
	})

	t.Run("a built-in nobody holds is installed", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "writer", "Writer"),
		})
		want := []string{bundle.RelationKeyAuthor.String()}

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, f.createdRelationKeys())
	})

	t.Run("import and restore install the exact identity over a holder", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		ctx := domain.WithBundledInstallPolicy(context.Background(), domain.KeepBundledIdentity)

		// when
		_, _, err := f.creator.InstallBundledObjects(ctx, f.spc, []string{bundle.RelationKeyAuthor.BundledURL()})

		// then
		require.NoError(t, err)
		require.Len(t, f.created, 1)
		got := f.created[0].Details()
		assert.Equal(t, bundle.RelationKeyAuthor.String(), got.GetString(bundle.RelationKeyRelationKey))
		assert.Equal(t, bundle.RelationKeyAuthor.String(), f.created[0].UniqueKeyInternal())
		assert.Equal(t, bundle.RelationKeyAuthor.BundledURL(), got.GetString(bundle.RelationKeySourceObject))
	})

	t.Run("a built-in that keeps its key everywhere is not subject to the guard", func(t *testing.T) {
		// given: a legacy row spelled like a system property's key
		f := newInstallGuardFixture(t)
		f.expectWrites()
		require.True(t, bundle.RelationKeepsApiSlug(bundle.RelationKeyLastModifiedDate))
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "last_modified_date", "Last modified date"),
		})
		want := []string{bundle.RelationKeyLastModifiedDate.String()}

		// when
		_, _, err := f.creator.InstallBundledObjects(context.Background(), f.spc, []string{bundle.RelationKeyLastModifiedDate.BundledURL()})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, f.createdRelationKeys())
	})
}

func TestCreateRelation_BundledKey(t *testing.T) {
	bundledDetails := func(key domain.RelationKey) *domain.Details {
		return (&relationutils.Relation{Relation: bundle.MustGetRelation(key)}).ToDetails()
	}

	t.Run("creating under a held built-in key is refused", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		want := &domain.BundledPropertyKeyHeldError{
			Key:        bundle.RelationKeyAuthor,
			HolderId:   "own",
			HolderKey:  "68b1c0aa4e1f0d0011223344",
			HolderName: "Author",
		}

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       bundledDetails(bundle.RelationKeyAuthor),
		})

		// then
		var got *domain.BundledPropertyKeyHeldError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, want, got)
		f.assertNothingWritten(t)
	})

	t.Run("creating under a free built-in key installs it", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		want := []string{bundle.RelationKeyAuthor.String()}

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       bundledDetails(bundle.RelationKeyAuthor),
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, f.createdRelationKeys())
	})

	t.Run("restore creates under a held built-in key", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "author", "Author"),
		})
		ctx := domain.WithBundledInstallPolicy(context.Background(), domain.KeepBundledIdentity)
		want := []string{bundle.RelationKeyAuthor.String()}

		// when
		_, _, err := f.service.CreateObject(ctx, apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyRelation,
			Details:       bundledDetails(bundle.RelationKeyAuthor),
		})

		// then
		require.NoError(t, err)
		assert.Equal(t, want, f.createdRelationKeys())
	})
}

// A property the user creates in a client still takes the key of a built-in
// the space has not installed: the guard is about installs, not about mints.
func TestCreateRelation_OwnPropertyStillTakesUninstalledBuiltInKey(t *testing.T) {
	// given: a space without the built-in Author
	f := newInstallGuardFixture(t)
	f.expectWrites()
	details := domain.NewDetails()
	details.SetString(bundle.RelationKeyName, "Author")
	details.SetInt64(bundle.RelationKeyRelationFormat, int64(model.RelationFormat_longtext))

	// when
	_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
		ObjectTypeKey: bundle.TypeKeyRelation,
		Details:       details,
	})

	// then
	require.NoError(t, err)
	require.Len(t, f.created, 1)
	got := f.created[0].Details()
	assert.Equal(t, "author", got.GetString(bundle.RelationKeyApiObjectKey))
	assert.NotEqual(t, "author", got.GetString(bundle.RelationKeyRelationKey))
	assert.Empty(t, got.GetString(bundle.RelationKeySourceObject))
}

func TestCreateObjectType_DefaultPropertiesSkipHeldBuiltIn(t *testing.T) {
	newTypeDetails := func() *domain.Details {
		details := domain.NewDetails()
		details.SetString(bundle.RelationKeyName, "Recipe")
		return details
	}

	t.Run("a held default is left out and the type is created", func(t *testing.T) {
		// given: the built-in Tag is not live and the space's own Tag holds its key
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.templateService.EXPECT().TemplateCloneInSpace(mock.Anything, mock.Anything).Return("", nil).Maybe()
		f.objectStore.AddObjects(t, apiKeySpaceId, []objectstore.TestObject{
			ownProperty("own", "68b1c0aa4e1f0d0011223344", "tag", "Tag"),
		})
		wantFeatured := []string{bundle.RelationKeyType.URL(), bundle.RelationKeyBacklinks.URL()}

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyObjectType,
			Details:       newTypeDetails(),
		})

		// then
		require.NoError(t, err)
		assert.NotContains(t, f.createdRelationKeys(), bundle.RelationKeyTag.String())
		require.NotEmpty(t, f.created)
		typeState := f.created[len(f.created)-1]
		assert.Equal(t, wantFeatured, typeState.Details().GetStringList(bundle.RelationKeyRecommendedFeaturedRelations))
	})

	t.Run("a free default is installed as before", func(t *testing.T) {
		// given
		f := newInstallGuardFixture(t)
		f.expectWrites()
		f.templateService.EXPECT().TemplateCloneInSpace(mock.Anything, mock.Anything).Return("", nil).Maybe()
		wantFeatured := []string{bundle.RelationKeyType.URL(), bundle.RelationKeyBacklinks.URL(), bundle.RelationKeyTag.URL()}

		// when
		_, _, err := f.service.CreateObject(context.Background(), apiKeySpaceId, CreateObjectRequest{
			ObjectTypeKey: bundle.TypeKeyObjectType,
			Details:       newTypeDetails(),
		})

		// then
		require.NoError(t, err)
		assert.Contains(t, f.createdRelationKeys(), bundle.RelationKeyTag.String())
		typeState := f.created[len(f.created)-1]
		assert.Equal(t, wantFeatured, typeState.Details().GetStringList(bundle.RelationKeyRecommendedFeaturedRelations))
	})
}
